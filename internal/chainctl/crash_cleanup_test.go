package chainctl

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/stretchr/testify/require"
)

type unavailableHelper struct {
	*fakeHelper
	polls atomic.Int32
}

func (h *unavailableHelper) ServiceStatus(context.Context) (ChainState, error) {
	h.polls.Add(1)
	return ChainState{}, errFail
}

func TestPollFailurePreservesLastConfirmedGuardUntilStop(t *testing.T) {
	c, fh, h, _ := setup(t)
	helper := &unavailableHelper{fakeHelper: fh}
	c.d.Helper = helper
	events := h.Subscribe(16)
	require.NoError(t, c.Start(t.Context(), "a", ModeTUN))
	waitForVpnStatus(t, events, string(hub.StatusConnected), time.Second)
	_, _, _, connected := c.SessionStatus()
	require.True(t, connected.GuardActive)
	e := waitForVpnStatus(t, events, string(hub.StatusError), 5*time.Second)
	require.EqualValues(t, 3, helper.polls.Load())
	require.Equal(t, connected.ID, e.Payload["sessionId"])
	require.Equal(t, true, e.Payload["statusUnavailable"])
	status, _, _, info := c.SessionStatus()
	require.Equal(t, hub.StatusError, status)
	require.True(t, info.Unavailable && info.CleanupPending && info.GuardActive)
	require.Equal(t, connected.LastConfirmedAt, info.LastConfirmedAt)
	require.Error(t, c.Start(t.Context(), "a", ModeTUN))
	fh.mu.Lock()
	fh.stopErr = errFail
	fh.mu.Unlock()
	require.ErrorIs(t, c.Stop(t.Context()), errFail)
	_, _, _, info = c.SessionStatus()
	require.True(t, info.CleanupPending && info.GuardActive)
	fh.mu.Lock()
	fh.stopErr = nil
	fh.mu.Unlock()
	require.NoError(t, c.Stop(t.Context()))
	status, _, _, info = c.SessionStatus()
	require.Equal(t, hub.StatusIdle, status)
	require.Zero(t, info)
}

func TestStopCancelsPlanAndBoundsWaitForWorker(t *testing.T) {
	c, fh, _, _ := setup(t)
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	c.d.BuildConfigs = func(ctx context.Context, _ *server.Server, _ Mode) (Plan, error) {
		close(started)
		<-ctx.Done()
		close(cancelled)
		<-release
		return Plan{}, ctx.Err()
	}
	require.NoError(t, c.Start(t.Context(), "a", ModeTUN))
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	err := c.Stop(ctx)
	close(release)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	<-cancelled
	status, _, _, info := c.SessionStatus()
	require.Equal(t, hub.StatusError, status)
	require.True(t, info.CleanupPending)
	require.NoError(t, c.Stop(t.Context()))
	require.NotContains(t, fh.calls, "StartChain")
	status, _, _, info = c.SessionStatus()
	require.Equal(t, hub.StatusIdle, status)
	require.Zero(t, info)
}

func TestStopDeadlineIncludesConcurrentOperation(t *testing.T) {
	c, _, _, _ := setup(t)
	require.NoError(t, c.begin(t.Context()))
	defer c.end()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, c.Stop(ctx), context.DeadlineExceeded)
}

func TestController_DisconnectClearsProxyAfterCrash(t *testing.T) {
	c, fh, h, _ := setup(t)
	proxy := &fakeSysproxy{}
	c.d.Sysproxy = proxy
	c.d.KillSwitch = func() (config.KillSwitch, error) { return config.KillSwitch{Enabled: true}, nil }
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	fh.mu.Lock()
	fh.running = false
	fh.mu.Unlock()
	waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)
	c.wg.Wait()
	require.NoError(t, c.Stop(context.Background()))
	enabled, err := proxy.IsSet()
	require.NoError(t, err)
	status, _, _ := c.Status()
	t.Logf("after explicit Disconnect: proxy enabled=%v clear calls=%d controller status=%s", enabled, proxy.ClearCalls(), status)
	require.False(t, enabled, "explicit disconnect must restore networking after crash")
}

func TestController_RestartAfterCrashCleansPreviousMode(t *testing.T) {
	c, fh, h, _ := setup(t)
	proxy := &fakeSysproxy{}
	c.d.Sysproxy = proxy
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	fh.mu.Lock()
	fh.running = false
	fh.mu.Unlock()
	waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)
	c.wg.Wait()
	enabled, err := proxy.IsSet()
	require.NoError(t, err)
	require.True(t, enabled)
	require.NoError(t, c.Start(context.Background(), "a", ModeTUN))
	defer func() { _ = c.Stop(context.Background()) }()
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	enabled, err = proxy.IsSet()
	require.NoError(t, err)
	require.False(t, enabled, "switching to TUN after a crash must release the previous OS proxy")
}

func TestController_FailedRetryKeepsCrashProxyBlocked(t *testing.T) {
	for _, stage := range []string{"build", "start", "sysproxy"} {
		t.Run(stage, func(t *testing.T) {
			c, fh, h, _ := setup(t)
			proxy := &fakeSysproxy{}
			c.d.Sysproxy = proxy
			rcv := h.Subscribe(64)
			defer h.Unsubscribe(rcv)
			require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
			waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
			fh.mu.Lock()
			fh.running = false
			fh.mu.Unlock()
			waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)
			c.wg.Wait()
			mode := ModeTUN
			switch stage {
			case "build":
				c.d.BuildConfigs = func(_ context.Context, _ *server.Server, _ Mode) (Plan, error) {
					return Plan{}, errors.New("build failed")
				}
			case "start":
				fh.failOn = "StartChain"
			case "sysproxy":
				mode = ModeSysProxy
				proxy.setErr = errFail
			}
			require.NoError(t, c.Start(context.Background(), "a", mode))
			c.wg.Wait()
			enabled, err := proxy.IsSet()
			require.NoError(t, err)
			require.True(t, enabled, "failed reconnect must retain fail-closed proxy")
			require.Zero(t, proxy.ClearCalls())
			require.NoError(t, c.Stop(context.Background()))
			enabled, err = proxy.IsSet()
			require.NoError(t, err)
			require.False(t, enabled)
		})
	}
}

type deadlineHelper struct {
	*fakeHelper
	deadline time.Time
}

func (h *deadlineHelper) StopChain(ctx context.Context) error {
	h.deadline, _ = ctx.Deadline()
	return h.fakeHelper.StopChain(ctx)
}

func TestController_DisconnectBoundsHelperTeardown(t *testing.T) {
	c, fh, h, _ := setup(t)
	helper := &deadlineHelper{fakeHelper: fh}
	c.d.Helper = helper
	c.d.Sysproxy = &fakeSysproxy{}
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	require.NoError(t, c.Stop(context.Background()))
	require.False(t, helper.deadline.IsZero(), "Disconnect must not wait indefinitely for an unresponsive helper")
}

type blockedStopHelper struct {
	*fakeHelper
	blocked atomic.Bool
}

func (h *blockedStopHelper) StopChain(ctx context.Context) error {
	if h.blocked.Load() {
		<-ctx.Done()
		return ctx.Err()
	}
	return h.fakeHelper.StopChain(ctx)
}

func TestController_DisconnectTimeoutRetainsCleanupForRetry(t *testing.T) {
	c, fh, h, _ := setup(t)
	helper := &blockedStopHelper{fakeHelper: fh}
	helper.blocked.Store(true)
	proxy := &fakeSysproxy{}
	c.d.Helper = helper
	c.d.Sysproxy = proxy
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, c.Stop(ctx), context.DeadlineExceeded)
	enabled, err := proxy.IsSet()
	require.NoError(t, err)
	require.False(t, enabled)
	status, _, _ := c.Status()
	require.Equal(t, hub.StatusError, status)
	id, _ := c.LastSession()
	require.Equal(t, "a", id)
	helper.blocked.Store(false)
	require.NoError(t, c.Stop(context.Background()))
	status, _, _ = c.Status()
	require.Equal(t, hub.StatusIdle, status)
	id, _ = c.LastSession()
	require.Empty(t, id)
}

type delayedStopHelper struct {
	*fakeHelper
	started chan struct{}
	release chan struct{}
	count   atomic.Int32
}

func (h *delayedStopHelper) StopChain(ctx context.Context) error {
	if h.count.Add(1) == 1 {
		close(h.started)
		<-h.release
	}
	return h.fakeHelper.StopChain(ctx)
}

func TestStopBoundsUninterruptibleCleanupAndJoinsOnRetry(t *testing.T) {
	c, fh, h, _ := setup(t)
	helper := &delayedStopHelper{fakeHelper: fh, started: make(chan struct{}), release: make(chan struct{})}
	c.d.Helper = helper
	c.d.Sysproxy = &fakeSysproxy{}
	events := h.Subscribe(16)
	require.NoError(t, c.Start(t.Context(), "a", ModeSysProxy))
	waitForVpnStatus(t, events, string(hub.StatusConnected), time.Second)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- c.Stop(ctx) }()
	<-helper.started
	cancel()
	select {
	case err := <-stopped:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		close(helper.release)
		<-stopped
		t.Fatal("Stop waited for uncancellable cleanup past the deadline")
	}
	_, _, _, session := c.SessionStatus()
	require.True(t, session.CleanupPending)
	require.Error(t, c.Start(t.Context(), "a", ModeTUN))
	retry, stop := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stop()
	require.ErrorIs(t, c.Stop(retry), context.DeadlineExceeded)
	close(helper.release)
	require.NoError(t, c.Stop(t.Context()))
	require.EqualValues(t, 1, helper.count.Load())
	status, _, _, session := c.SessionStatus()
	require.Equal(t, hub.StatusIdle, status)
	require.Zero(t, session)
}

func TestController_ConcurrentRetriesStartOnlyOneChain(t *testing.T) {
	c, fh, h, _ := setup(t)
	c.d.Sysproxy = &fakeSysproxy{}
	rcv := h.Subscribe(64)
	defer h.Unsubscribe(rcv)
	require.NoError(t, c.Start(context.Background(), "a", ModeSysProxy))
	waitForVpnStatus(t, rcv, string(hub.StatusConnected), time.Second)
	fh.mu.Lock()
	fh.running = false
	fh.mu.Unlock()
	waitForVpnStatus(t, rcv, string(hub.StatusError), 2*time.Second)
	c.wg.Wait()
	c.wg.Add(1)
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() { <-start; results <- c.Start(context.Background(), "a", ModeSysProxy) }()
	}
	close(start)
	time.Sleep(20 * time.Millisecond)
	c.wg.Done()
	first, second := <-results, <-results
	require.True(t, (first == nil) != (second == nil), "only one concurrent retry may acquire the chain: %v, %v", first, second)
	require.NoError(t, c.Stop(context.Background()))
}
