package refresh

import (
	"context"
	"log/slog"
	"time"

	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
)

// syncOne executes one sync attempt for sub (with level-1 in-attempt retries
// on transient failures). servers.json is updated only on success. Status meta
// is written on success and on failure, but skipped when ctx is cancelled
// mid-call (shutdown is not a sync result). It returns retryable=true when the
// attempt failed transiently, so the scheduler can back off to a sooner retry
// instead of waiting the full update interval.
func (d *Driver) syncOne(ctx context.Context, sub subscription.Stored) (retryable bool) {
	start := d.now()
	release, err := datastore.LockSource(ctx, d.commit.Dir, sub.ID)
	if err != nil {
		d.log.Warn("refresh source lock failed", "id", sub.ID, "err", logging.RedactError(err))
		return ctx.Err() == nil
	}
	defer release()
	incoming, meta, syncErr := d.syncWithRetry(ctx, sub)
	if ctx.Err() != nil {
		return false
	}
	committed := false
	retryable = func() bool {
		d.serversMu.Lock()
		defer d.serversMu.Unlock()
		if ctx.Err() != nil {
			return false
		}
		_, committed, err = d.commit.Apply(ctx, sub, incoming, meta, syncErr, d.now())
		if err != nil {
			d.log.Error("refresh commit failed", "scope", "refresh", "id", sub.ID, "err", logging.RedactError(err))
			return ctx.Err() == nil
		}
		return committed && subscription.IsTransient(syncErr)
	}()
	if committed {
		d.log.Info("refresh sync done", slog.String("scope", "refresh"), slog.String("id", sub.ID), slog.String("status", meta.Status), slog.String("message", truncate(meta.Message, 80)), slog.Duration("duration", d.now().Sub(start)))
		if d.onSync != nil {
			d.onSync(sub.ID)
		}
	}
	return retryable
}

func (d *Driver) syncWithRetry(ctx context.Context, sub subscription.Stored) ([]server.Server, subscription.SyncMeta, error) {
	var (
		merged  []server.Server
		meta    subscription.SyncMeta
		syncErr error
	)
	for attempt := 0; ; attempt++ {
		input, err := d.resolveInput(sub)
		if err != nil {
			return nil, subscription.SyncMeta{LastUpdate: d.now(), Status: "error", Message: logging.RedactError(err)}, err
		}
		merged, meta, syncErr = d.syncFunc(ctx, input, nil, syncFetchTimeout)
		if syncErr == nil || !subscription.IsTransient(syncErr) || attempt >= len(d.subFetchRetryBackoff) {
			return merged, meta, syncErr
		}
		wait := d.subFetchRetryBackoff[attempt]
		if ra := subscription.RetryAfterHint(syncErr); ra > wait {
			if ra > maxInAttemptRetryWait {
				return merged, meta, syncErr
			}
			wait = ra
		}
		d.log.Warn("refresh sync: transient failure, retrying",
			slog.String("scope", "refresh"),
			slog.String("id", sub.ID),
			slog.Int("attempt", attempt+1),
			slog.Duration("wait", wait),
			slog.String("err", logging.RedactError(syncErr)),
		)
		select {
		case <-ctx.Done():
			return merged, meta, syncErr
		case <-time.After(wait):
		}
	}
}

func (d *Driver) interval(s subscription.Stored) time.Duration {
	return s.Interval(d.defaultSubInterval)
}

// truncate clips s to at most n bytes; appending "…" (3 bytes in UTF-8) if cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const ellipsis = "…"
	if n <= len(ellipsis) {
		return s[:n]
	}
	return s[:n-len(ellipsis)] + ellipsis
}

// runSub is the per-subscription scheduler. The first tick fires after a
// random delay in [0, firstSubJitterMax) to stagger startup with multiple
// subs; subsequent ticks fire after the effective interval (with ±10% jitter)
// elapsed since the previous tick completed.
func (d *Driver) runSub(ctx context.Context, s subscription.Stored) {
	defer func() {
		if r := recover(); r != nil {
			d.log.Error("refresh sync panic",
				slog.String("scope", "refresh"),
				slog.String("id", s.ID),
				slog.Any("panic", r),
			)
		}
	}()

	interval := d.interval(s)

	d.randMu.Lock()
	first := time.Duration(d.rand.Int63n(int64(d.firstSubJitterMax)))
	d.randMu.Unlock()
	timer := time.NewTimer(first)
	defer timer.Stop()

	fails := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			subs, err := d.loadSubscriptions()
			if err != nil {
				d.log.Error("refresh sync: load subscriptions failed",
					slog.String("scope", "refresh"),
					slog.String("id", s.ID),
					slog.String("err", logging.RedactError(err)),
				)
				timer.Reset(d.nextTick(interval, true, &fails))
				continue
			}
			found := false
			for _, current := range subs {
				if current.ID == s.ID {
					s = current
					found = true
					break
				}
			}
			if !found {
				return
			}
			interval = d.interval(s)
			retryable := d.syncOne(ctx, s)
			if latest, err := d.loadSubscriptions(); err == nil {
				for _, sub := range latest {
					if sub.ID == s.ID && sub.URL == s.URL {
						interval = d.interval(sub)
						break
					}
				}
			}
			timer.Reset(d.nextTick(interval, retryable, &fails))
		}
	}
}

// nextTick computes the delay until the next sync attempt. On a transient
// failure it applies the level-2 backoff schedule — the delay grows with the
// consecutive-failure count (*fails) but never exceeds interval — so a sub that
// failed recovers in minutes rather than after the full update interval. On
// success or a permanent failure it resets *fails and returns the full interval.
// Both cases carry the usual ±tickJitterPct jitter.
func (d *Driver) nextTick(interval time.Duration, retryable bool, fails *int) time.Duration {
	base := interval
	if retryable && len(d.subRetryBackoff) > 0 {
		base = min(d.subRetryBackoff[min(*fails, len(d.subRetryBackoff)-1)], interval)
		*fails++
	} else {
		*fails = 0
	}
	next := d.jittered(base, tickJitterPct)
	if next <= 0 {
		next = base
	}
	return next
}
