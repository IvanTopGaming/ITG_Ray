package main

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/itg-team/itg-ray/internal/clashapi"
	"github.com/itg-team/itg-ray/internal/hub"
)

func TestOnRoutingEvent_ConnectedForwardsSession(t *testing.T) {
	var got []string
	publish := func(id string) error { got = append(got, id); return nil }
	onRoutingEvent(hub.Event{Name: hub.EventVPNStatus, Payload: map[string]any{"status": "connected", "sessionId": "current"}}, publish)
	onRoutingEvent(hub.Event{Name: hub.EventVPNStatus, Payload: map[string]any{"status": "idle"}}, publish)
	require.Equal(t, []string{"current"}, got)
}

func TestRoutingClient_SurvivesBridgeRestart(t *testing.T) {
	dir := t.TempDir()
	a, err := newRoutingClient(dir)
	require.NoError(t, err)
	b, err := newRoutingClient(dir)
	require.NoError(t, err)
	secret, err := clashapi.LoadOrCreateSecret(dir)
	require.NoError(t, err)
	require.Equal(t, a.Secret(), secret)
	require.Equal(t, b.Secret(), secret)
}
