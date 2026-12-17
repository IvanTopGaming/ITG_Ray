package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/stats"
)

const statsRetention = 30 * 24 * time.Hour

type statsSession struct {
	id          string
	stopRejects func()
}

func (s *statsSession) update(ctx context.Context, id string, col *stats.Collector, src rejectSource, now time.Time) {
	if id == s.id {
		return
	}
	if s.stopRejects != nil {
		s.stopRejects()
		s.stopRejects = nil
		col.SessionEnd(now)
		if err := col.Flush(); err != nil {
			slog.Warn("stats flush failed", "scope", "stats", "err", err.Error())
		}
	}
	s.id = id
	if id != "" {
		col.SessionStart(now)
		s.stopRejects = watchRejects(ctx, src, col)
	}
}

type rejectSource interface {
	WatchRejects(context.Context, func(string)) error
}

func watchRejects(ctx context.Context, src rejectSource, col *stats.Collector) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			_ = src.WatchRejects(ctx, col.OnReject)
			if ctx.Err() != nil {
				return
			}
			slog.Warn("block statistics may be incomplete; reconnecting to Clash", "scope", "stats")
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}()
	return func() { cancel(); <-done }
}

func runStats(ctx context.Context, h *hub.Hub, col *stats.Collector, store *stats.Store, sessionID func() string, src rejectSource) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	events := h.Subscribe(64)
	_ = store.Prune(time.Now(), statsRetention)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var session statsSession
		update := func() { session.update(ctx, sessionID(), col, src, time.Now()) }
		update()
		defer func() { session.update(ctx, "", col, src, time.Now()) }()
		tick := time.NewTicker(time.Second)
		flush := time.NewTicker(time.Minute)
		prune := time.NewTicker(24 * time.Hour)
		defer tick.Stop()
		defer flush.Stop()
		defer prune.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case e, ok := <-events:
				if !ok {
					return
				}
				if e.Name == hub.EventVPNStatus {
					update()
				}
			case <-tick.C:
				update()
				if session.id != "" {
					col.Tick(ctx)
					update()
				}
			case <-flush.C:
				if err := col.Flush(); err != nil {
					slog.Warn("stats flush failed", slog.String("scope", "stats"), slog.String("err", err.Error()))
				}
			case <-prune.C:
				_ = store.Prune(time.Now(), statsRetention)
			}
		}
	}()
	return func() {
		cancel()
		h.Unsubscribe(events)
		<-done
		_ = col.Flush()
		_ = store.Close()
	}
}
