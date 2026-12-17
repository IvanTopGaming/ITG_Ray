package chainctl

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logtest"
	"github.com/stretchr/testify/require"
)

type interruptedProxy struct{ *fakeSysproxy }

func (interruptedProxy) CheckApplied() error { return errFail }

type journalProxy struct{ *fakeSysproxy }

func (p journalProxy) RestorePending() (bool, error) { return p.IsSet() }

type recoveryHelper struct {
	*fakeHelper
	state ChainState
	err   error
}

func (h *recoveryHelper) ServiceStatus(context.Context) (ChainState, error) {
	return h.state, h.err
}

func TestReconcileTUNWithPreviousProxyJournal(t *testing.T) {
	for _, step := range []string{"running", "restore-error", "pending"} {
		t.Run(step, func(t *testing.T) {
			c, fh, _, _ := setup(t)
			state := ChainState{SessionID: "tun-id", ServerID: "a", Mode: ModeTUN, GuardActive: true, Running: step != "pending", CleanupPending: step == "pending"}
			c.d.Helper = &recoveryHelper{fakeHelper: fh, state: state}
			proxy := journalProxy{&fakeSysproxy{on: true, clearIneffective: step == "restore-error"}}
			c.d.Sysproxy = proxy
			require.NoError(t, c.Reconcile(t.Context()))
			defer func() { _ = c.Stop(context.Background()) }()
			status, _, mode, info := c.SessionStatus()
			require.Equal(t, ModeTUN, mode)
			require.Equal(t, state.SessionID, info.ID)
			require.True(t, info.GuardActive)
			if step == "running" {
				require.Equal(t, hub.StatusConnected, status)
				require.Equal(t, 1, proxy.ClearCalls())
			} else {
				require.Equal(t, hub.StatusError, status)
				require.True(t, info.CleanupPending)
				require.Error(t, c.Start(t.Context(), "a", ModeTUN))
				if step == "pending" {
					require.Zero(t, proxy.ClearCalls())
				}
				proxy.clearIneffective = true
				require.Error(t, c.Stop(t.Context()))
				_, _, _, retry := c.SessionStatus()
				require.True(t, retry.CleanupPending)
				require.False(t, retry.GuardActive)
				proxy.clearIneffective = false
			}
			require.NoError(t, c.Stop(t.Context()))
			on, err := proxy.RestorePending()
			require.NoError(t, err)
			require.False(t, on)
			require.Contains(t, fh.calls, "StopChain")
		})
	}
}

func TestTUNRetryRequiresStopIfPreviousProxyRestoreFails(t *testing.T) {
	c, fh, h, _ := setup(t)
	proxy := journalProxy{&fakeSysproxy{on: true, clearIneffective: true}}
	c.d.Sysproxy = proxy
	require.NoError(t, c.Reconcile(t.Context()))
	events := h.Subscribe(16)
	defer h.Unsubscribe(events)
	defer func() { _ = c.Stop(context.Background()) }()
	require.NoError(t, c.Start(t.Context(), "a", ModeTUN))
	start := waitForVpnStatus(t, events, string(hub.StatusConnecting), time.Second)
	next := waitForEvent(t, events, hub.EventVPNStatus, time.Second)
	require.Equal(t, string(hub.StatusError), next.Payload["status"])
	require.Equal(t, start.Payload["sessionId"], next.Payload["sessionId"])
	require.Equal(t, true, next.Payload["cleanupPending"])
	require.Equal(t, true, next.Payload["guardActive"])
	status, _, mode, info := c.SessionStatus()
	require.Equal(t, hub.StatusError, status)
	require.Equal(t, ModeTUN, mode)
	require.True(t, info.CleanupPending && info.GuardActive)
	require.Error(t, c.Start(t.Context(), "a", ModeSysProxy))
	require.Error(t, c.Stop(t.Context()))
	require.False(t, fh.running)
	require.Error(t, c.Start(t.Context(), "a", ModeTUN))
	proxy.clearIneffective = false
	require.NoError(t, c.Stop(t.Context()))
	on, err := proxy.RestorePending()
	require.NoError(t, err)
	require.False(t, on)
	status, _, _, info = c.SessionStatus()
	require.Equal(t, hub.StatusIdle, status)
	require.Zero(t, info)
}

func TestReconcileUnknownModePreservesProxyUntilStop(t *testing.T) {
	c, fh, _, _ := setup(t)
	fh.running = true
	proxy := journalProxy{&fakeSysproxy{on: true}}
	c.d.Sysproxy = proxy
	require.NoError(t, c.Reconcile(t.Context()))
	status, _, _, info := c.SessionStatus()
	require.Equal(t, hub.StatusError, status)
	require.True(t, info.CleanupPending)
	require.Zero(t, proxy.ClearCalls())
	require.Error(t, c.Start(t.Context(), "a", ModeTUN))
	require.NoError(t, c.Stop(t.Context()))
	require.Equal(t, 1, proxy.ClearCalls())
	require.False(t, fh.running)
}

func TestStopRechecksUnavailableHelperAfterStartup(t *testing.T) {
	c, fh, _, _ := setup(t)
	helper := &recoveryHelper{fakeHelper: fh, err: errFail}
	c.d.Helper = helper
	proxy := journalProxy{&fakeSysproxy{on: true}}
	c.d.Sysproxy = proxy
	require.ErrorIs(t, c.Reconcile(t.Context()), errFail)
	require.ErrorIs(t, c.Stop(t.Context()), errFail)
	require.Zero(t, proxy.ClearCalls())
	require.Empty(t, fh.calls)
	helper.err = nil
	helper.state = ChainState{SessionID: "active", Mode: ModeTUN, Running: true, GuardActive: true}
	require.NoError(t, c.Stop(t.Context()))
	require.Contains(t, fh.calls, "StopChain")
	require.Equal(t, 1, proxy.ClearCalls())
	status, _, _, info := c.SessionStatus()
	require.Equal(t, hub.StatusIdle, status)
	require.Zero(t, info)
}

func TestReconcileInterruptedProxySetupKeepsStopAvailable(t *testing.T) {
	c, fh, h, _ := setup(t)
	fh.running = true
	proxy := interruptedProxy{&fakeSysproxy{}}
	c.d.Sysproxy = proxy
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{ServerID: "a", Mode: string(ModeSysProxy), At: time.Now()}))
	events := h.Subscribe(16)
	defer h.Unsubscribe(events)
	require.NoError(t, c.Reconcile(t.Context()))
	st, _, mode, info := c.SessionStatus()
	require.Equal(t, ModeSysProxy, mode)
	require.Equal(t, hub.StatusError, st)
	require.True(t, info.CleanupPending)
	require.Equal(t, "sysproxy_unconfirmed", waitForEvent(t, events, hub.EventChainError, time.Second).Payload["kind"])
	require.Zero(t, proxy.ClearCalls())
	require.NoError(t, c.Stop(t.Context()))
	require.Equal(t, 1, proxy.ClearCalls())
	require.False(t, fh.running)
}

// TestController_BringUp_SysproxySetFails_ClearsProxy pins backend-review
// finding 1 (CRITICAL): a failed sysproxy.Set during a sysproxy-mode
// Connect must not leave the OS proxy enabled and pointing at a port
// StopChain just killed. bringUp's sysproxy-mode error branch must call
// Sysproxy.Clear() alongside Helper.StopChain, mirroring every other
// rollback branch already in bringUp (TUN mode's TunCreate/RouteAdd/DnsSet
// failures all roll back their own side effects).
func TestController_BringUp_SysproxySetFails_ClearsProxy(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake()
	fsp := &fakeSysproxy{setErr: errFail}
	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      fh,
		Sysproxy:    fsp,
		Hub:         h,
	})
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))

	ev := waitForEvent(t, rcv, hub.EventChainError, time.Second)
	require.Equal(t, "bringup_failed", ev.Payload["kind"])
	require.Contains(t, ev.Payload["message"].(string), "sysproxy.Set",
		"rollback must not change the error surfaced to the caller")

	waitFor(t, time.Second, func() bool { return fsp.ClearCalls() >= 1 })

	fh.mu.Lock()
	calls := append([]string(nil), fh.calls...)
	fh.mu.Unlock()
	require.Contains(t, calls, "StopChain", "helper chain must still be stopped on sysproxy.Set failure")
}

// TestController_Reconcile_StaleSysproxy_NotRunning_Clears pins finding 2
// (HIGH): when Reconcile finds the helper chain is not running (e.g. the
// previous GUI process and the helper's managed chain both went down
// together while the last session was ModeSysProxy), it must clear any
// stale OS proxy left behind rather than silently no-op'ing.
func TestController_Reconcile_StaleSysproxy_NotRunning_Clears(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake() // running defaults false: "chain not running" path
	fsp := &fakeSysproxy{on: true}
	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      fh,
		Sysproxy:    fsp,
		Hub:         h,
	})
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeSysProxy),
		At:       time.Now(),
	}))

	c.Reconcile(context.Background())

	require.GreaterOrEqual(t, fsp.ClearCalls(), 1,
		"Reconcile must clear a stale sysproxy left by a session whose chain died while the GUI was down")
}

// TestController_Reconcile_StaleTUNSession_NotRunning_DoesNotTouchSysproxy
// pins the negative case: a stale TUN-mode session has no sysproxy state to
// clean up, so the finding-2 fix must not call Sysproxy.Clear() at all for
// ModeTUN sessions.
func TestController_Reconcile_StaleTUNSession_NotRunning_DoesNotTouchSysproxy(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake() // running defaults false
	fsp := &fakeSysproxy{}
	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      fh,
		Sysproxy:    fsp,
		Hub:         h,
	})
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeTUN),
		At:       time.Now(),
	}))

	c.Reconcile(context.Background())

	require.Equal(t, 0, fsp.ClearCalls(), "Reconcile must not touch sysproxy for a stale TUN-mode session")
}

// TestController_Reconcile_StaleSysproxy_StillSetAfterClear_LogsWarn pins
// finding 5 (LOW): after Clear() runs, the caller must re-verify with
// IsSet() and log a Warn if the OS proxy is still enabled — Clear() can
// itself swallow a registry-write failure and report success anyway (see
// sysproxy_windows.go's Clear), so nothing else in the app would otherwise
// ever notice.
func TestController_Reconcile_StaleSysproxy_StillSetAfterClear_LogsWarn(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake()
	fsp := &fakeSysproxy{on: true, clearIneffective: true}
	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      fh,
		Sysproxy:    fsp,
		Hub:         h,
	})
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeSysProxy),
		At:       time.Now(),
	}))

	buf := logtest.Capture(t)
	c.Reconcile(context.Background())
	out := buf.String()

	require.GreaterOrEqual(t, fsp.ClearCalls(), 1)
	require.GreaterOrEqual(t, fsp.IsSetCalls(), 1, "must verify with IsSet() after Clear()")
	if !strings.Contains(out, "[chainctl]") || !strings.Contains(out, "still") {
		t.Fatalf("missing still-set warn after clear: %q", out)
	}
}
