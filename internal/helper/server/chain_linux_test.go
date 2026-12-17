//go:build linux

package server

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/logtest"
	"github.com/stretchr/testify/require"
)

func TestStatusDiscardsCountersFromPreviousSession(t *testing.T) {
	stats := &ctxBlockingStatsClient{started: make(chan struct{})}
	withActiveSess(t, &chainState{sessionID: "old", xrayAPI: stats, cachedUp: 123, cachedDown: 456})
	h := NewServiceStatusHandler("test", time.Now())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan json.RawMessage, 1)
	go func() {
		res, _ := h(ctx, nil)
		done <- res
	}()
	select {
	case <-stats.started:
	case <-time.After(2 * time.Second):
		t.Fatal("missing counters request")
	}
	chainMu.Lock()
	activeSess = &chainState{sessionID: "new", serverID: "demo", mode: "tun"}
	chainMu.Unlock()
	cancel()
	var got ServiceStatusResult
	require.NoError(t, json.Unmarshal(<-done, &got))
	require.True(t, got.ChainActive)
	require.Equal(t, "new", got.SessionID)
	require.Equal(t, "demo", got.ServerID)
	require.Empty(t, got.StartToken)
	require.Zero(t, got.UpBytes)
	require.Zero(t, got.DownBytes)
}

// useTempRuntimeDir points the package-level runtimeDir at a writable temp
// directory for the duration of a test, so StartChain can write its core
// configs without needing the root-owned /run path (which fails on CI runners
// and any non-root machine).
func useTempRuntimeDir(t *testing.T) {
	t.Helper()
	orig := runtimeDir
	runtimeDir = t.TempDir()
	t.Cleanup(func() { runtimeDir = orig })
}

func TestStatusReportsExitBeforeWatcherTakesLock(t *testing.T) {
	dir := t.TempDir()
	child, err := supervisor.Spawn("test", "/bin/true", nil, filepath.Join(dir, "test.log"))
	require.NoError(t, err)
	<-child.Done()
	withActiveSess(t, &chainState{sessionID: "owned", xray: child})
	raw, err := NewServiceStatusHandler("test", time.Now())(t.Context(), nil)
	require.NoError(t, err)
	var status ServiceStatusResult
	require.NoError(t, json.Unmarshal(raw, &status))
	require.False(t, status.ChainActive)
	require.True(t, status.CleanupPending)
	require.Equal(t, "owned", status.SessionID)
	require.Empty(t, status.StartToken)
}

func TestTransportRestartFailureKeepsGuard(t *testing.T) {
	dir := t.TempDir()
	newChild := func(name string) *supervisor.Child {
		child, err := supervisor.Spawn(name, "/bin/sleep", []string{"30"}, filepath.Join(dir, name+".log"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, child.Stop(time.Second)) })
		return child
	}
	xr, sb := newChild("xray"), newChild("sing-box")
	s := &chainState{sessionID: "owned", mode: "tun", xray: xr, singbox: sb,
		policy: &linuxPolicy{Guard: true, guardConfirmed: true}}
	withActiveSess(t, s)
	w := coreWatch{sb: sb, xr: &s.xray, dir: dir, exe: filepath.Join(dir, "missing"),
		active: func() bool { return activeSess == s && !s.stopping },
		onExit: func() { _ = stopChainLocked(s.policy.Guard) },
	}
	updates := make(chan json.RawMessage, 1)
	updates <- testXrayConfig(t)
	w.watch(t.Context(), xr, updates)
	require.FileExists(t, filepath.Join(dir, "xray.json"))
	require.True(t, IsCleanupPending())
	require.False(t, IsChainActive())
	require.True(t, s.policy.guardConfirmed)
	require.Nil(t, s.singbox)
	require.Nil(t, s.xray)
	for _, child := range []*supervisor.Child{sb, xr} {
		select {
		case <-child.Done():
		case <-time.After(time.Second):
			t.Fatal("child still running after failed transport restart")
		}
	}
}

func TestStopBeforePendingTransportUpdate(t *testing.T) {
	dir := t.TempDir()
	xr, sb := &supervisor.Child{}, &supervisor.Child{}
	s := &chainState{sessionID: "old", xray: xr, singbox: sb}
	withActiveSess(t, s)
	original := stopChainCores
	t.Cleanup(func() { stopChainCores = original })
	stopChainCores = func(time.Duration, coreStopper, coreStopper) (error, error) { return nil, nil }
	w := coreWatch{sb: sb, xr: &s.xray, dir: dir,
		active: func() bool { return activeSess == s && !s.stopping },
		onExit: func() { t.Error("watcher touched a stopped session") },
	}
	updates := make(chan json.RawMessage)
	done := make(chan struct{})
	raw := testXrayConfig(t)
	chainMu.Lock()
	go func() {
		defer close(done)
		w.watch(t.Context(), xr, updates)
	}()
	updates <- raw
	errs := stopActiveChainLocked()
	activeSess = &chainState{sessionID: "new"}
	chainMu.Unlock()
	require.Empty(t, errs)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("stale watcher did not exit")
	}
	require.NoFileExists(t, filepath.Join(dir, "xray.json"))
	require.True(t, IsChainActive())
	require.Nil(t, s.xray)
}

func TestStartChain_RejectsMissingServer(t *testing.T) {
	h := NewStartChainHandler()
	_, err := h(context.Background(), mustJSON(t, StartChainArgs{TunName: "t", Mode: "tun"}))
	if err == nil {
		t.Fatal("expected error when server_host/server_port missing")
	}
}

func TestStartChain_SpawnFailureRollsBack(t *testing.T) {
	useTempRuntimeDir(t)
	orig := spawnCore
	spawnCore = func(name, exe string, args []string, logPath string) (*supervisor.Child, error) {
		return nil, errors.New("boom")
	}
	defer func() { spawnCore = orig }()

	h := NewStartChainHandler()
	_, err := h(context.Background(), mustJSON(t, StartChainArgs{
		SessionID: "00000000000000000000000000000001", StartToken: startToken,
		SingboxConfig: json.RawMessage(`{}`), XrayConfig: json.RawMessage(`{}`),
		ServerHost: "203.0.113.7", ServerPort: 443, Mode: "sysproxy",
	}))
	if err == nil {
		t.Fatal("expected StartChain to fail when spawn fails")
	}
	if IsChainActive() {
		t.Fatal("no chain should be active after a failed StartChain")
	}
}

func TestStartChain_RollbackWarnsOnSwallowedCoreStopFailure(t *testing.T) {
	useTempRuntimeDir(t)
	withActiveSess(t, nil)
	buf := logtest.Capture(t)

	origSpawn := spawnCore
	spawnCore = func(name, exe string, args []string, logPath string) (*supervisor.Child, error) {
		if name == "sing-box" {
			return &supervisor.Child{}, nil
		}
		return nil, errors.New("xray spawn boom")
	}
	defer func() { spawnCore = origSpawn }()

	origStop := stopChildBestEffort
	stopChildBestEffort = func(c *supervisor.Child, grace time.Duration) error {
		return errors.New("stop boom")
	}
	defer func() { stopChildBestEffort = origStop }()

	h := NewStartChainHandler()
	_, err := h(context.Background(), mustJSON(t, StartChainArgs{
		SessionID: "00000000000000000000000000000002", StartToken: startToken,
		SingboxConfig: json.RawMessage(`{}`), XrayConfig: json.RawMessage(`{}`),
		ServerHost: "203.0.113.7", ServerPort: 443, Mode: "sysproxy",
	}))
	if err == nil {
		t.Fatal("expected StartChain to fail when xray spawn fails")
	}
	if IsChainActive() {
		t.Fatal("no chain should be active after a failed StartChain")
	}

	if !IsCleanupPending() {
		t.Fatal("failed rollback must be retriable")
	}
	out := buf.String()
	if !strings.Contains(out, "[helper]") {
		t.Fatalf("missing helper scope in log: %q", out)
	}
	if !strings.Contains(out, "chain teardown: singbox stop failed") {
		t.Fatalf("swallowed rollback stop failure not logged: %q", out)
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ctxBlockingStatsClient is a fake statsClient whose Counters call blocks
// until the given ctx is cancelled/times out, then returns ctx.Err(). This
// stands in for a wedged xray-core StatsService without needing a real gRPC
// server: readChainCounters's own bounded context (once fixed) is what
// eventually frees it, exactly as it would for a genuinely hung xray.
type ctxBlockingStatsClient struct {
	started chan struct{}
	once    sync.Once
}

func (f *ctxBlockingStatsClient) Counters(ctx context.Context) (up, down uint64, err error) {
	if f.started != nil {
		f.once.Do(func() { close(f.started) })
	}
	<-ctx.Done()
	return 0, 0, ctx.Err()
}

func (f *ctxBlockingStatsClient) Close() error { return nil }

// withActiveSess installs sess as activeSess for the duration of the test,
// restoring whatever was there before on cleanup. Direct package-var
// manipulation is legitimate here (test runs in-package): it lets the H4
// tests exercise readChainCounters/OpStopChain's chainMu contract without
// spawning real sing-box/xray processes.
func withActiveSess(t *testing.T, sess *chainState) {
	t.Helper()
	chainMu.Lock()
	prev := activeSess
	activeSess = sess
	chainMu.Unlock()
	t.Cleanup(func() {
		chainMu.Lock()
		activeSess = prev
		chainMu.Unlock()
	})
}

// TestReadChainCounters_DoesNotWedgeStopChain is the H4 regression test.
// readChainCounters must not hold chainMu across the xray stats RPC: while
// one goroutine is wedged inside a hung Counters() call, OpStopChain must
// still be able to acquire chainMu and complete. Before the fix,
// readChainCounters holds chainMu for the entire (here: unbounded, since we
// pass context.Background() exactly as status.go's real caller chain does
// upstream of any deadline) Counters call, so StopChain queues behind it
// forever and this test times out.
func TestReadChainCounters_DoesNotWedgeStopChain(t *testing.T) {
	fake := &ctxBlockingStatsClient{started: make(chan struct{})}
	withActiveSess(t, &chainState{sessionID: "wedge-test", xrayAPI: fake})

	go func() { _, _, _ = readChainCounters(context.Background()) }()

	select {
	case <-fake.started:
	case <-time.After(testWait):
		t.Fatal("fake Counters was never invoked")
	}

	stop := NewStopChainHandler()
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := stop(context.Background(), json.RawMessage(`{"session_id":"wedge-test"}`)); err != nil {
			t.Errorf("StopChain: %v", err)
		}
	}()

	select {
	case <-done:
	case <-time.After(testWait):
		t.Fatal("OpStopChain wedged behind an in-flight counters read (chainMu held across the gRPC call)")
	}
}

// TestReadChainCounters_BoundsCountersCallAt1s is the H4 timeout-bound
// assertion: readChainCounters must wrap the caller's ctx (which, per
// status.go's real call chain, carries no deadline of its own) in a bounded
// context.WithTimeout so a wedged xray can't block a single status poll
// forever either. Falls back to the cached counters on timeout.
func TestReadChainCounters_BoundsCountersCallAt1s(t *testing.T) {
	fake := &ctxBlockingStatsClient{}
	withActiveSess(t, &chainState{sessionID: "timeout-test", xrayAPI: fake, cachedUp: 111, cachedDown: 222})

	start := time.Now()
	up, down, ok := readChainCounters(context.Background())
	elapsed := time.Since(start)

	if !ok {
		t.Fatal("ok=false, want true (chain active)")
	}
	if up != 111 || down != 222 {
		t.Fatalf("up=%d down=%d, want cached 111/222 on timeout", up, down)
	}
	if elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("elapsed=%v, want ~1s (bounded by context.WithTimeout, not unbounded)", elapsed)
	}
}
