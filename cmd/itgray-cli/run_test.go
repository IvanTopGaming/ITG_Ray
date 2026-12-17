package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/stretchr/testify/require"
)

type watchedHelper struct {
	chainctl.HelperClient
	state   chainctl.ChainState
	polled  chan struct{}
	stopped bool
	stopErr error
}

func (w *watchedHelper) ServiceStatus(context.Context) (chainctl.ChainState, error) {
	select {
	case w.polled <- struct{}{}:
	default:
	}
	return w.state, nil
}
func (w *watchedHelper) StopChain(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok || ctx.Err() != nil {
		return errors.New("missing independent cleanup budget")
	}
	w.stopped = true
	return w.stopErr
}

func TestWatchHelperExitAndGuard(t *testing.T) {
	for _, tc := range []struct{ requested, confirmed bool }{{false, false}, {true, true}, {true, false}} {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		w := &watchedHelper{polled: make(chan struct{}, 1), state: chainctl.ChainState{CleanupPending: true, GuardActive: tc.confirmed}, stopErr: errors.New("cleanup failed")}
		done := make(chan error, 1)
		go func() { done <- watchHelper(ctx, w, time.Millisecond, tc.requested) }()
		if tc.requested {
			select {
			case <-w.polled:
			case <-ctx.Done():
				t.Fatal("status not checked")
			}
			select {
			case <-done:
				t.Fatal("guard removed before explicit disconnect")
			case <-time.After(20 * time.Millisecond):
			}
			cancel()
		}
		err := <-done
		cancel()
		require.ErrorContains(t, err, "stopped unexpectedly")
		require.ErrorIs(t, err, w.stopErr)
		require.True(t, w.stopped)
	}
}
