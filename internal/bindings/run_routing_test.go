package bindings

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/itg-team/itg-ray/internal/hub"
)

type fakeRouting struct {
	mode     string
	calls    []string
	setErr   error
	closeErr error
}

func (f *fakeRouting) Mode(context.Context) (string, error) { return f.mode, nil }
func (f *fakeRouting) SetMode(_ context.Context, m string) error {
	f.calls = append(f.calls, "set:"+m)
	if f.setErr != nil {
		return f.setErr
	}
	f.mode = m
	return nil
}
func (f *fakeRouting) CloseConnections(context.Context) error {
	f.calls = append(f.calls, "close")
	return f.closeErr
}

func routingSvc(t *testing.T, connected bool, api RoutingAPI) (*RunService, <-chan hub.Event) {
	t.Helper()
	h := hub.New()
	t.Cleanup(h.Close)
	events := h.Subscribe(8)
	svc := NewRunService(RunDeps{Hub: h, Routing: api, Connected: func() bool { return connected }})
	return svc, events
}

func TestSetRoutingMode_RejectsUnknownAndIdle(t *testing.T) {
	api := &fakeRouting{mode: "rule"}
	svc, _ := routingSvc(t, true, api)
	require.Error(t, svc.SetRoutingMode("turbo"))
	idle, _ := routingSvc(t, false, api)
	require.Error(t, idle.SetRoutingMode("global"))
	require.Empty(t, api.calls)
}

func TestSetRoutingMode_ClosesConnectionsAndPublishes(t *testing.T) {
	api := &fakeRouting{mode: "rule"}
	svc, events := routingSvc(t, true, api)
	require.NoError(t, svc.SetRoutingMode("direct"))
	require.Equal(t, []string{"set:direct", "close"}, api.calls)
	select {
	case e := <-events:
		require.Equal(t, hub.EventRoutingMode, e.Name)
		require.Equal(t, "direct", e.Payload["mode"])
	case <-time.After(2 * time.Second):
		t.Fatal("routing:mode not published")
	}
}

func TestSetRoutingMode_FailureDoesNotCloseOrPublish(t *testing.T) {
	api := &fakeRouting{mode: "rule", setErr: errors.New("boom")}
	svc, events := routingSvc(t, true, api)
	require.Error(t, svc.SetRoutingMode("global"))
	require.Equal(t, []string{"set:global"}, api.calls)
	select {
	case e := <-events:
		t.Fatalf("unexpected event %s", e.Name)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestGetRoutingMode(t *testing.T) {
	api := &fakeRouting{mode: "global"}
	svc, _ := routingSvc(t, true, api)
	m, err := svc.GetRoutingMode()
	require.NoError(t, err)
	require.Equal(t, "global", m)
	idle, _ := routingSvc(t, false, api)
	m, err = idle.GetRoutingMode()
	require.NoError(t, err)
	require.Equal(t, "rule", m)
}

type unreachableRouting struct{ fakeRouting }

func (*unreachableRouting) Mode(context.Context) (string, error) {
	return "", errors.New(`clash api GET /configs: dial tcp 127.0.0.1:13356: connect: connection refused`)
}

func TestGetRoutingMode_ChainWithoutClashAPIReportsError(t *testing.T) {
	svc, _ := routingSvc(t, true, &unreachableRouting{})
	m, err := svc.GetRoutingMode()
	require.Error(t, err)
	require.Empty(t, m)
}

func TestPublishRoutingModeRequiresConfirmedCurrentSession(t *testing.T) {
	api := &fakeRouting{mode: "direct"}
	svc, events := routingSvc(t, true, api)
	require.NoError(t, svc.PublishRoutingMode("previous"))
	require.Empty(t, events)
	require.NoError(t, svc.PublishRoutingMode(""))
	require.Equal(t, "direct", (<-events).Payload["mode"])
	api.mode = "invalid"
	require.Error(t, svc.PublishRoutingMode(""))
	require.Empty(t, events)
	svc.d.Routing = &unreachableRouting{}
	require.Error(t, svc.PublishRoutingMode(""))
	require.Empty(t, events)
	checks := 0
	svc.d.Routing = api
	api.mode = "global"
	svc.d.Connected = func() bool { checks++; return checks == 1 }
	require.ErrorIs(t, svc.PublishRoutingMode(""), errSessionChanged)
	require.Empty(t, events)
}

func TestRoutingCloseFailureReportsPartialChange(t *testing.T) {
	api := &fakeRouting{closeErr: errors.New("close failed")}
	svc, events := routingSvc(t, true, api)
	require.ErrorContains(t, svc.SetRoutingMode("direct"), "applied")
	e := <-events
	require.Equal(t, "direct", e.Payload["mode"])
	require.Equal(t, false, e.Payload["connectionsClosed"])
}
