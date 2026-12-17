package chainctl

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/sysproxy"
	"github.com/itg-team/itg-ray/internal/vless"

	"github.com/stretchr/testify/require"
)

// memStore is a tiny in-memory ServerStore for tests. The bindings package
// uses Load/Save free functions; chainctl needs only Get(id), so we don't
// reuse that adapter here.
type memStore struct {
	mu sync.Mutex
	m  map[string]*server.Server
}

func newMemStore(seed ...*server.Server) *memStore {
	s := &memStore{m: make(map[string]*server.Server, len(seed))}
	for _, srv := range seed {
		s.m[srv.ID] = srv
	}
	return s
}

func (s *memStore) Get(id string) (*server.Server, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[id], nil
}

// staticNetwork builds a chainctl.Deps.Network closure that returns the
// supplied config.Network on every call. Used by Tier 2b tests to feed
// non-default values into bringUp without spinning up a config.FileStore.
func staticNetwork(net config.Network) func() (config.Network, error) {
	return func() (config.Network, error) { return net, nil }
}

// errNetwork builds a Network closure that always returns err. Pinned
// to the spec wording so chain:error assertions can match on
// "config.Load: <err>" without coupling to the closure's call site.
func errNetwork(err error) func() (config.Network, error) {
	return func() (config.Network, error) { return config.Network{}, err }
}

// fixtureServer is the canonical seed used across the suite.
func fixtureServer() *server.Server {
	return &server.Server{
		ID:     "a",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address:   "127.0.0.1",
			Port:      443,
			UUID:      "00000000-0000-0000-0000-000000000000",
			Transport: vless.TransportTCP,
			Security:  vless.SecurityNone,
		},
	}
}

// setup wires a Controller against the fake helper and an in-memory
// store seeded with one server (id "a").
func setup(t *testing.T) (*Controller, *fakeHelper, *hub.Hub, *memStore) {
	t.Helper()
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake()
	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      fh,
		Sysproxy:    &fakeSysproxy{},
		Hub:         h,
	})
	return c, fh, h, store
}

func TestLocalReadinessDoesNotImplyProxyTraffic(t *testing.T) {
	c, fh, h, _ := setup(t)
	events := h.Subscribe(16)
	require.NoError(t, c.Start(t.Context(), "a", ModeTUN))
	defer func() { require.NoError(t, c.Stop(context.Background())) }()
	ready := waitForVpnStatus(t, events, string(hub.StatusConnected), time.Second)
	require.Equal(t, true, ready.Payload["localReady"])
	_, _, _, session := c.SessionStatus()
	require.Zero(t, session.LastProxyDownlinkAt)
	fh.mu.Lock()
	fh.downBytes = 10
	fh.mu.Unlock()
	waitForEvent(t, events, hub.EventVPNSpeed, 2*time.Second)
	_, _, _, observed := c.SessionStatus()
	require.Positive(t, observed.LastProxyDownlinkAt)
	require.Equal(t, observed.LastConfirmedAt, observed.LastProxyDownlinkAt)
	waitForEvent(t, events, hub.EventVPNSpeed, 2*time.Second)
	_, _, _, idle := c.SessionStatus()
	require.Equal(t, observed.LastProxyDownlinkAt, idle.LastProxyDownlinkAt)
}

// minWait is the floor for every "wait until X happens" helper below. The
// per-call budgets (1-2s) are plenty locally but not on windows-latest under
// -race, where these waits timed out at random across unrelated PRs. A longer
// deadline never slows a passing test, since the helpers return as soon as the
// condition holds; it only delays the report of a real failure. Negative
// checks ("no event within N ms") use their own select and are unaffected.
const minWait = 10 * time.Second

func withSlack(d time.Duration) time.Duration {
	if d < minWait {
		return minWait
	}
	return d
}

// waitFor polls fn until it returns true or the deadline elapses.
func waitFor(t *testing.T, d time.Duration, fn func() bool) {
	t.Helper()
	require.Eventually(t, fn, withSlack(d), 10*time.Millisecond)
}

// waitForEvent drains rcv until it sees an event with name == want or
// the deadline elapses. Returns the matching event or fails the test.
func waitForEvent(t *testing.T, rcv <-chan hub.Event, want string, d time.Duration) hub.Event {
	t.Helper()
	return waitForEventWithin(t, rcv, want, withSlack(d))
}

// waitForEventWithin is waitForEvent with an exact budget, for callers that
// already applied the slack to an overall deadline.
func waitForEventWithin(t *testing.T, rcv <-chan hub.Event, want string, d time.Duration) hub.Event {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case <-deadline:
			t.Fatalf("timeout waiting for %q event", want)
			return hub.Event{}
		case e, ok := <-rcv:
			if !ok {
				t.Fatalf("hub closed before %q arrived", want)
				return hub.Event{}
			}
			if e.Name == want {
				return e
			}
		}
	}
}

// waitForVpnStatus waits up to timeout for a vpn:status event whose
// "status" payload equals want. It drains intermediate states
// (e.g. connecting -> connected) under a single overall deadline,
// avoiding the re-arming-per-iteration flake risk of looping
// waitForEvent calls with fresh deadlines.
func waitForVpnStatus(t *testing.T, rcv <-chan hub.Event, want string, timeout time.Duration) hub.Event {
	t.Helper()
	timeout = withSlack(timeout)
	deadline := time.Now().Add(timeout)
	for time.Until(deadline) > 0 {
		ev := waitForEventWithin(t, rcv, hub.EventVPNStatus, time.Until(deadline))
		if ev.Payload["status"] == want {
			return ev
		}
	}
	t.Fatalf("vpn:status %q not seen within %v", want, timeout)
	return hub.Event{}
}

func TestController_Start_Stop_TUN_HappyPath(t *testing.T) {
	c, fh, h, _ := setup(t)
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	require.NoError(t, c.Start(context.Background(), "a", ModeTUN))
	// Wait for the connected status event — it's published after bringUp
	// + saveSession, so observing it implies last-session.json is on disk.
	e := waitForEvent(t, rcv, hub.EventVPNStatus, time.Second)
	for e.Payload["status"] != string(hub.StatusConnected) {
		e = waitForEvent(t, rcv, hub.EventVPNStatus, time.Second)
	}

	// last-session.json should now exist.
	rec, err := loadSession(c.d.DataDir)
	require.NoError(t, err)
	require.Equal(t, "a", rec.ServerID)
	require.Equal(t, string(ModeTUN), rec.Mode)

	// Status reports connected.
	st, srv, mode := c.Status()
	require.Equal(t, hub.StatusConnected, st)
	require.NotNil(t, srv)
	require.Equal(t, "a", srv.ID)
	require.Equal(t, ModeTUN, mode)

	// Verify the bringup ordering: snapshot → tun → start → route → dns.
	fh.mu.Lock()
	calls := append([]string(nil), fh.calls...)
	fh.mu.Unlock()
	require.Contains(t, calls, "RouteSnapshot")
	require.Contains(t, calls, "TunCreate")
	require.Contains(t, calls, "StartChain")
	require.Contains(t, calls, "RouteAdd")
	require.Contains(t, calls, "DnsSet")

	require.NoError(t, c.Stop(context.Background()))
	waitFor(t, time.Second, func() bool {
		fh.mu.Lock()
		defer fh.mu.Unlock()
		return !fh.running
	})

	// Session cleared.
	rec, err = loadSession(c.d.DataDir)
	require.NoError(t, err)
	require.Empty(t, rec.ServerID)
}

func TestController_Start_StartChainFails_Rollback(t *testing.T) {
	c, fh, h, _ := setup(t)
	fh.failOn = "StartChain"
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	require.NoError(t, c.Start(context.Background(), "a", ModeTUN))

	e := waitForEvent(t, rcv, hub.EventChainError, time.Second)
	require.Equal(t, "bringup_failed", e.Payload["kind"])

	// After the bringup-failed event, controller should reset to idle.
	waitFor(t, time.Second, func() bool {
		st, _, _ := c.Status()
		return st == hub.StatusIdle
	})

	fh.mu.Lock()
	defer fh.mu.Unlock()
	require.Contains(t, fh.calls, "RouteRestore", "rollback should restore routes")
	require.Contains(t, fh.calls, "TunDestroy", "rollback should destroy TUN")
	require.False(t, fh.running, "chain should not be running after rollback")
}

// newReconcileTestController builds a Controller wired to a fake helper
// that reports an already-running chain, with a last-session.json on disk
// pointing at server "a" in TUN mode from 2h ago. Reconcile called against
// it takes the "adopted running chain" branch. Shared by
// TestController_Reconcile_AfterCrash and TestReconcile_LogsRecoveryOutcome.
func newReconcileTestController(t *testing.T) *Controller {
	t.Helper()
	c, fh, _, _ := setup(t)
	fh.mu.Lock()
	fh.running = true
	fh.mu.Unlock()
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeTUN),
		At:       time.Now().Add(-2 * time.Hour),
	}))
	return c
}

func TestController_Reconcile_AfterCrash(t *testing.T) {
	// Helper survived a GUI crash and reports an active chain. Reconcile
	// must adopt: rebind picker, emit a connected vpn:status (including
	// the original session start time so the duration counter resumes
	// from when the chain *actually* started, not from now), claim
	// ownership, and start the poller.
	c := newReconcileTestController(t)
	rec, err := loadSession(c.d.DataDir)
	require.NoError(t, err)

	rcv := c.d.Hub.Subscribe(8)
	defer c.d.Hub.Unsubscribe(rcv)

	c.Reconcile(context.Background())

	ev := waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	require.Equal(t, "a", ev.Payload["serverId"])
	require.Equal(t, string(ModeTUN), ev.Payload["mode"])
	require.NotContains(t, ev.Payload, "network", "legacy helper cannot confirm the applied network")
	require.Equal(t, rec.At.UnixMilli(), ev.Payload["connectedAt"],
		"adopted connected event must carry the original session start time, not now()")

	st, srv, mode := c.Status()
	require.Equal(t, hub.StatusConnected, st)
	require.NotNil(t, srv)
	require.Equal(t, "a", srv.ID)
	require.Equal(t, ModeTUN, mode)
}

// TestController_Reconcile_NoActiveHelperChain pins the negative path:
// when the helper reports no chain, Reconcile pre-fills the picker
// selection from last-session.json but must NOT claim ownership or
// emit a status transition.
func TestController_Reconcile_NoActiveHelperChain(t *testing.T) {
	c, fh, h, _ := setup(t)
	fh.mu.Lock()
	fh.running = false
	fh.mu.Unlock()
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeTUN),
		At:       time.Now(),
	}))

	rcv := h.Subscribe(8)
	defer h.Unsubscribe(rcv)

	c.Reconcile(context.Background())

	c.mu.Lock()
	srv := c.current
	mode := c.mode
	cancel := c.cancel
	c.mu.Unlock()
	require.NotNil(t, srv, "Reconcile should still pre-fill current server from session")
	require.Equal(t, "a", srv.ID)
	require.Equal(t, ModeTUN, mode)
	require.Nil(t, cancel, "Reconcile must not claim ownership when helper has no chain")

	select {
	case e := <-rcv:
		if e.Name == hub.EventVPNStatus {
			t.Fatalf("unexpected vpn:status event from Reconcile when helper idle: %v", e.Payload)
		}
	case <-time.After(100 * time.Millisecond):
	}
}

// driveToConnectedTUN adopts an already-running TUN chain via Reconcile so
// the poller is live. Reuses the Reconcile-after-crash mechanics: the fake
// reports a running chain, a session is on disk, Reconcile claims ownership
// and launches runPoller. Returns once the connected vpn:status is observed.
func driveToConnectedTUN(t *testing.T, c *Controller, fh *fakeHelper, rcv <-chan hub.Event) {
	t.Helper()
	fh.mu.Lock()
	fh.running = true
	fh.mu.Unlock()
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{
		ServerID: "a",
		Mode:     string(ModeTUN),
		At:       time.Now(),
	}))
	c.Reconcile(context.Background())
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
}

// TestController_Drop_KillSwitchOff_GoesDirect pins the kill-switch-OFF
// runtime reaction: when the helper reports the chain dropped, the poller
// must tear the tunnel down (restore direct networking) and transition to
// idle rather than wedging the UI in error.
func TestController_Drop_KillSwitchOff_GoesDirect(t *testing.T) {
	c, fh, h, _ := setup(t)
	c.d.KillSwitch = func() (config.KillSwitch, error) {
		return config.KillSwitch{Enabled: false}, nil
	}
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	driveToConnectedTUN(t, c, fh, rcv)

	// Simulate the chain dropping out from under us.
	fh.mu.Lock()
	fh.running = false
	fh.mu.Unlock()

	waitForVpnStatus(t, rcv, string(hub.StatusIdle), 2*time.Second)

	fh.mu.Lock()
	calls := append([]string(nil), fh.calls...)
	fh.mu.Unlock()
	require.Contains(t, calls, "StopChain", "kill-switch OFF must tear the chain down")
	require.Contains(t, calls, "RouteRestore", "TUN teardown must restore routes")
}

// TestController_Drop_KillSwitchOn_StaysBlocked pins the protective path:
// when the kill-switch is ON and the chain drops, the poller keeps the
// blocked posture — no teardown, status goes to error.
func TestController_Drop_KillSwitchOn_StaysBlocked(t *testing.T) {
	c, fh, h, _ := setup(t)
	c.d.KillSwitch = func() (config.KillSwitch, error) {
		return config.KillSwitch{Enabled: true}, nil
	}
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	driveToConnectedTUN(t, c, fh, rcv)

	fh.mu.Lock()
	before := len(fh.calls)
	fh.running = false
	fh.mu.Unlock()

	waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)

	fh.mu.Lock()
	after := append([]string(nil), fh.calls[before:]...)
	fh.mu.Unlock()
	require.NotContains(t, after, "RouteRestore", "kill-switch ON must not restore routes")
	require.NotContains(t, after, "StopChain", "kill-switch ON must not tear the chain down")
}

// TestController_Drop_KillSwitchLoadError_FailsClosed pins the security-
// critical fail-closed path: if the kill-switch loader errors on a drop, the
// poller must keep the blocked posture (status error, no teardown) rather
// than fall open to direct.
func TestController_Drop_KillSwitchLoadError_FailsClosed(t *testing.T) {
	c, fh, h, _ := setup(t)
	c.d.KillSwitch = func() (config.KillSwitch, error) {
		return config.KillSwitch{}, errors.New("config load failed")
	}
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	driveToConnectedTUN(t, c, fh, rcv)

	fh.mu.Lock()
	before := len(fh.calls)
	fh.running = false
	fh.mu.Unlock()

	waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)

	fh.mu.Lock()
	after := append([]string(nil), fh.calls[before:]...)
	fh.mu.Unlock()
	require.NotContains(t, after, "RouteRestore", "loader error must fail closed (no route restore)")
	require.NotContains(t, after, "StopChain", "loader error must fail closed (no teardown)")
}

func TestController_Stop_IsIdempotent(t *testing.T) {
	c, _, _, _ := setup(t)
	// Calling Stop on a never-started controller must not panic and
	// must not emit a transition.
	require.NoError(t, c.Stop(context.Background()))
	require.NoError(t, c.Stop(context.Background()))
	st, srv, mode := c.Status()
	require.Equal(t, hub.StatusIdle, st)
	require.Nil(t, srv)
	require.Equal(t, Mode(""), mode)
}

// TestController_ActiveServerID_IdleAndConnected pins the contract used
// by bindings.ServersService.Remove (Tier 6 Task 5): "" while idle, the
// active server's id while connected.
func TestController_ActiveServerID_IdleAndConnected(t *testing.T) {
	c, _, h, _ := setup(t)
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)

	if got := c.ActiveServerID(); got != "" {
		t.Fatalf("idle ActiveServerID = %q, want \"\"", got)
	}

	if err := c.Start(context.Background(), "a", ModeTUN); err != nil {
		t.Fatalf("Start: %v", err)
	}
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)

	if got := c.ActiveServerID(); got != "a" {
		t.Fatalf("connected ActiveServerID = %q, want %q", got, "a")
	}
}

func TestController_Start_Stop_SysProxy_HappyPath(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake()
	fsp := &fakeSysproxy{}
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

	// Wait for the connected status — bringUp emits it after sysproxy.Set.
	e := waitForEvent(t, rcv, hub.EventVPNStatus, time.Second)
	for e.Payload["status"] != string(hub.StatusConnected) {
		e = waitForEvent(t, rcv, hub.EventVPNStatus, time.Second)
	}

	// Sysproxy bringup invariants: Set called at least once, helper started.
	require.GreaterOrEqual(t, fsp.SetCalls(), 1, "sysproxy.Set must be called during bringUp")
	fh.mu.Lock()
	calls := append([]string(nil), fh.calls...)
	fh.mu.Unlock()
	require.Contains(t, calls, "StartChain", "helper.StartChain must run in sysproxy mode")
	// Sysproxy mode must NOT touch TUN/route ops.
	require.NotContains(t, calls, "RouteSnapshot")
	require.NotContains(t, calls, "TunCreate")
	require.NotContains(t, calls, "RouteAdd")
	require.NotContains(t, calls, "DnsSet")

	// Stop must clear the sysproxy and stop the chain.
	require.NoError(t, c.Stop(context.Background()))
	waitFor(t, time.Second, func() bool {
		fh.mu.Lock()
		defer fh.mu.Unlock()
		return !fh.running
	})
	require.GreaterOrEqual(t, fsp.ClearCalls(), 1, "sysproxy.Clear must be called during tearDown")
}

// TestBringUpPassesSysProxyModeToHelper pins that bringUp threads the
// requested Mode through to HelperClient.StartChain — Task 3 of Tier 4.5
// extended the interface so the helper can skip TUN-only steps when the
// GUI requests sysproxy mode. Without this assertion, a future refactor
// could drop the mode argument at the bringUp call site and the helper
// would silently fall back to TUN behavior.
func TestBringUpPassesSysProxyModeToHelper(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	fh := newFake()
	fsp := &fakeSysproxy{}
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
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)

	fh.mu.Lock()
	got := fh.gotMode
	fh.mu.Unlock()
	require.Equal(t, string(ModeSysProxy), got, "StartChain must receive ModeSysProxy when bringUp runs in sysproxy mode")
}

// TestStart_PassesNetworkValuesToSysproxy pins that the config-driven
// SOCKS/HTTP ports on Network.SysProxy flow into the sysproxy.Manager
// argument during a sysproxy-mode bringup. This is the Tier 2b
// runtime-wiring smoke test — without it, the new accessor could be
// silently ignored and the sysproxy would still get the old hardcoded
// "127.0.0.1:1080" / no-HTTP literal pair.
func TestStart_PassesNetworkValuesToSysproxy(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	spy := &fakeSysproxy{}
	net := config.Defaults().Network
	net.SysProxy.SOCKSPort = 1090
	net.SysProxy.HTTPPort = 8889

	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      newFake(),
		Sysproxy:    spy,
		Hub:         h,
		Network:     staticNetwork(net),
	})
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	// bringUp is async; wait for the connected event so we know
	// sysproxy.Set has run before reading spy.last.
	_ = waitForVpnStatus(t, rcv, string(hub.StatusConnected), 2*time.Second)

	spy.mu.Lock()
	got := spy.last
	spy.mu.Unlock()
	require.Equal(t, sysproxy.Settings{Socks: "127.0.0.1:1090", HTTP: "127.0.0.1:8889"}, got)
}

// TestStart_NetworkLoaderError_PublishesChainError pins the failure
// surface for a corrupt config.json: bringUp must emit chain:error with
// "config.Load: <err>" and bounce back to idle. Without this contract
// a partially-init Controller could wedge the UI on connecting.
func TestStart_NetworkLoaderError_PublishesChainError(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)

	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      newFake(),
		Sysproxy:    sysproxy.New(),
		Hub:         h,
		Network:     errNetwork(errors.New("disk corrupt")),
	})
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	// Start kicks off bringUp on a goroutine; the loader error surfaces
	// via chain:error rather than the synchronous Start return.
	require.NoError(t, c.Start(context.Background(), "a", ModeTUN))
	ev := waitForEvent(t, rcv, hub.EventChainError, 2*time.Second)
	require.Contains(t, ev.Payload["message"].(string), "config.Load")
}

// TestStart_ConnectedEvent_PayloadIncludesNetwork pins that the
// vpn:status connected event carries a "network" key projecting the
// config.Network the runtime ACTUALLY used during this Connect cycle.
// Frontend (Tier 2b Task 7) snapshots from this payload to drive the
// reconnect-required pill, avoiding the edit-during-connect race
// where a user could change a Network field between chainctl's
// Network() read and the publish.
//
// Subscribe BEFORE Start: the connected event is published from the
// bringUp goroutine, and a late subscribe could miss it.
func TestStart_ConnectedEvent_PayloadIncludesNetwork(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	net := config.Defaults().Network
	net.SysProxy.SOCKSPort = 1090

	c := New(&Deps{
		DataDir:     dir,
		ServerStore: store,
		Helper:      newFake(),
		Sysproxy:    &fakeSysproxy{},
		Hub:         h,
		Network:     staticNetwork(net),
	})
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	before := time.Now().UnixMilli()
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))

	ev := waitForVpnStatus(t, rcv, string(hub.StatusConnected), 2*time.Second)
	after := time.Now().UnixMilli()
	netView, ok := ev.Payload["network"]
	require.True(t, ok, "connected event must carry network payload")
	require.NotNil(t, netView)
	view, ok := netView.(map[string]any)
	require.True(t, ok, "network payload must be map[string]any")
	require.EqualValues(t, 1090, view["socksPort"])
	ts, ok := ev.Payload["connectedAt"].(int64)
	require.True(t, ok, "connected event must carry connectedAt int64")
	require.GreaterOrEqual(t, ts, before)
	require.LessOrEqual(t, ts, after)
}

func TestStart_ReportsBuiltNetworkAndRevision(t *testing.T) {
	dir := t.TempDir()
	store := newMemStore(fixtureServer())
	h := hub.New()
	t.Cleanup(h.Close)
	net := config.Defaults().Network
	net.TUN.MTU = 1400
	rev := config.Revision{Network: config.Digest(net)}
	builder := func(_ context.Context, _ *server.Server, _ Mode) (Plan, error) {
		return Plan{Network: net, Revision: rev}, nil
	}

	c := New(&Deps{
		DataDir:      dir,
		ServerStore:  store,
		Helper:       newFake(),
		Sysproxy:     sysproxy.New(),
		Hub:          h,
		BuildConfigs: builder,
		Network:      errNetwork(errors.New("unexpected second load")),
	})
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeTUN))
	ev := waitForVpnStatus(t, rcv, string(hub.StatusConnected), 2*time.Second)
	require.Equal(t, 1400, ev.Payload["network"].(map[string]any)["tunMtu"])
	require.Equal(t, rev.ID(), ev.Payload["appliedRevision"])
	require.NoError(t, c.Stop(t.Context()))
}

// fakeSysproxy records Set/Clear/IsSet invocations so tests can assert
// the bringUp/tearDown sequence drove the sysproxy.Manager. The last
// Settings argument is captured for Tier 2b assertions that pin the
// config-driven SOCKS/HTTP ports landing on the manager. Safe for
// concurrent use because the Controller's bringUp runs on a worker
// goroutine while the test asserts from the main goroutine.
//
// setErr simulates a Set() failure (e.g. a partial/failed registry write
// or a notifyWinInet hiccup) so backend-review finding 1's rollback gap
// (bringUp not calling Clear() when Set fails) can be exercised. Mirrors
// winManager.Set's worst case: a partial write leaves the proxy "on" even
// though Set returned an error, so Set still flips f.on = true on failure.
//
// clearIneffective simulates a Clear() that runs (and may report success)
// without actually flipping the OS proxy off — mirrors winManager.Clear()
// swallowing its own SetDWordValue error (finding 5) — so tests can pin
// that callers verify with IsSet() after Clear() and warn if still set.
type fakeSysproxy struct {
	mu               sync.Mutex
	setCalls         int
	clearCalls       int
	isSetCalls       int
	on               bool
	last             sysproxy.Settings
	setErr           error
	clearErr         error
	clearIneffective bool
}

func (f *fakeSysproxy) Set(s sysproxy.Settings) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.setCalls++
	f.on = true
	f.last = s
	return f.setErr
}

func (f *fakeSysproxy) Clear() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clearCalls++
	if !f.clearIneffective {
		f.on = false
	}
	return f.clearErr
}

func (f *fakeSysproxy) IsSet() (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.isSetCalls++
	return f.on, nil
}

func (f *fakeSysproxy) SetCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.setCalls
}

func (f *fakeSysproxy) ClearCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clearCalls
}

func (f *fakeSysproxy) IsSetCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.isSetCalls
}
