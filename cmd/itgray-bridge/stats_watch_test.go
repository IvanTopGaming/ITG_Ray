package main

import (
	"context"
	"io"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/itg-team/itg-ray/internal/stats"
)

type statsSource struct {
	starts    atomic.Int32
	stops     atomic.Int32
	dropFirst bool
}

func (s *statsSource) WatchRejects(ctx context.Context, receive func(string)) error {
	defer s.stops.Add(1)
	if s.starts.Add(1) == 1 && s.dropFirst {
		return io.EOF
	}
	<-ctx.Done()
	return ctx.Err()
}

func (*statsSource) Connections(context.Context) (stats.Snapshot, error) {
	return stats.Snapshot{Conns: []stats.Conn{{ID: "old", Chains: []string{"direct"}}}}, nil
}

func TestStatsReconcilesSessionsAfterMissedStatusEvents(t *testing.T) {
	store, err := stats.OpenStore(filepath.Join(t.TempDir(), "s.db"))
	require.NoError(t, err)
	defer store.Close()
	now := time.Date(2026, 11, 12, 12, 0, 0, 0, time.UTC)
	src := &statsSource{}
	col := stats.NewCollector(src, store, func() string { return "" }, func() time.Time { return now })
	var session statsSession
	update := func(id string, at time.Time) { session.update(t.Context(), id, col, src, at) }
	update("a", now)
	require.Eventually(t, func() bool { return src.starts.Load() == 1 }, time.Second, time.Millisecond)
	since, ok := col.ActiveSince()
	require.True(t, ok)
	require.True(t, since.Equal(now))
	col.Tick(t.Context())
	update("a", now.Add(time.Minute))
	require.Len(t, col.Live(), 1)
	update("b", now.Add(30*time.Minute))
	require.Empty(t, col.Live())
	require.EqualValues(t, 1, src.stops.Load())
	require.Eventually(t, func() bool { return src.starts.Load() == 2 }, time.Second, time.Millisecond)
	col.Tick(t.Context())
	update("", now.Add(time.Hour))
	require.Empty(t, col.Live())
	require.EqualValues(t, 2, src.stops.Load())
	_, ok = col.ActiveSince()
	require.False(t, ok)
	ov, err := store.Overview(stats.PeriodToday, now.Add(2*time.Hour), time.UTC)
	require.NoError(t, err)
	require.Equal(t, int64(3600), ov.OnlineSeconds)
}

func TestRejectStreamResubscribesAndStops(t *testing.T) {
	src := &statsSource{dropFirst: true}
	col := stats.NewCollector(nil, nil, nil, time.Now)
	stop := watchRejects(t.Context(), src, col)
	require.Eventually(t, func() bool { return src.starts.Load() == 2 }, 3*time.Second, 10*time.Millisecond)
	stop()
	require.EqualValues(t, 2, src.stops.Load())
}
