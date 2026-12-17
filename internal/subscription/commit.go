package subscription

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/server"
)

type ServerStore interface {
	Load() ([]server.Server, error)
	Save([]server.Server) error
}

type Committer struct {
	Dir          string
	Subs         Store
	Servers      ServerStore
	ApplyRouting func(id, name, link string) error
}

func (c Committer) Apply(ctx context.Context, sub Stored, incoming []server.Server, meta SyncMeta, fetchErr error, at time.Time) (count int, applied bool, err error) {
	unlock, err := datastore.Acquire(ctx, c.Dir)
	if err != nil {
		return 0, false, err
	}
	defer unlock()
	current, err := c.Subs.Load()
	if err != nil {
		return 0, false, fmt.Errorf("sub.Load: %w", err)
	}
	match := false
	for i := range current {
		s := &current[i]
		if s.ID == sub.ID && s.URL == sub.URL && s.UserAgent == sub.UserAgent && s.LastSyncAt.Equal(sub.LastSyncAt) {
			match = true
			break
		}
	}
	if !match {
		return 0, false, nil
	}
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	update := func(status, message string, headers *Headers) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(message) > 120 {
			message = message[:117] + "…"
		}
		return c.Subs.UpdateMeta(sub.ID, sub.URL, at, status, message, headers)
	}
	if fetchErr != nil {
		err := update("error", meta.Message, nil)
		return 0, err == nil, err
	}
	existing, err := c.Servers.Load()
	if err != nil {
		return 0, false, errors.Join(fmt.Errorf("load servers: %w", err), update("error", "load servers: "+logging.RedactError(err), nil))
	}
	merged := server.Merge(existing, incoming, sub.ID)
	var writeFailed bool
	err = datastore.Transaction(c.Dir, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := c.Servers.Save(merged); err != nil {
			writeFailed = true
			return fmt.Errorf("server.Save: %w", err)
		}
		rollback := func(err error) error {
			if c.Dir == "" {
				return errors.Join(err, c.Servers.Save(existing), c.Subs.Save(current))
			}
			return err
		}
		if err := update(meta.Status, meta.Message, &meta.Headers); err != nil {
			return rollback(fmt.Errorf("update subscription: %w", err))
		}
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		if c.ApplyRouting != nil {
			if err := c.ApplyRouting(sub.ID, sub.Name, meta.RoutingLink); err != nil {
				return rollback(fmt.Errorf("apply subscription rules: %w", err))
			}
		}
		if err := ctx.Err(); err != nil {
			return rollback(err)
		}
		return nil
	})
	if err != nil {
		if writeFailed {
			err = errors.Join(err, update("error", logging.RedactError(err), &meta.Headers))
		}
		return 0, false, err
	}
	for i := range merged {
		if merged[i].SourceID == sub.ID && merged[i].Origin == server.OriginSubscription {
			count++
		}
	}
	return count, true, nil
}
