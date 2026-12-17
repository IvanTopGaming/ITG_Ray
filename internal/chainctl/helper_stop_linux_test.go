package chainctl

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/helper/client"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/stretchr/testify/require"
)

func rpcRequest(t *testing.T, c net.Conn, op protocol.Op) protocol.Request {
	t.Helper()
	require.NoError(t, c.SetDeadline(time.Now().Add(3*time.Second)))
	raw, err := protocol.ReadFrame(c, protocol.MaxFrame)
	require.NoError(t, err)
	var req protocol.Request
	require.NoError(t, json.Unmarshal(raw, &req))
	require.Equal(t, op, req.Op)
	return req
}

func rpcOK(t *testing.T, c net.Conn, req protocol.Request, data string) {
	t.Helper()
	raw, err := json.Marshal(protocol.NewOK(req.ID, json.RawMessage(data)))
	require.NoError(t, err)
	require.NoError(t, protocol.WriteFrame(c, raw))
}

func TestLostStartAndStopReplyKeepsSessionIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rpc.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	defer ln.Close()
	accept := func() net.Conn {
		require.NoError(t, ln.SetDeadline(time.Now().Add(3*time.Second)))
		conn, err := ln.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	a := &HelperAdapter{address: path, tunName: "demo"}
	done := make(chan error, 1)
	id := newSessionID()
	go func() {
		done <- a.StartChain(ctx, []byte(`{}`), []byte(`{"outbounds":[{"settings":{"vnext":[{"address":"192.0.2.1","port":443}]}}]}`), ModeTUN, SessionOptions{AttemptID: id})
	}()
	first := accept()
	rpcOK(t, first, rpcRequest(t, first, protocol.OpServiceStatus), `{"start_token":"once"}`)
	start := rpcRequest(t, first, protocol.OpStartChain)
	require.Contains(t, string(start.Args), `"session_id":"`+id+`"`)
	require.Contains(t, string(start.Args), `"start_token":"once"`)
	require.NoError(t, first.Close())
	second := accept()
	stop := rpcRequest(t, second, protocol.OpStopChain)
	require.JSONEq(t, `{"session_id":"`+id+`"}`, string(stop.Args))
	require.NoError(t, second.Close())
	require.ErrorIs(t, <-done, errCleanupPending)
	require.Equal(t, id, a.sessionID)
	go func() { done <- a.StopChain(ctx) }()
	third := accept()
	retry := rpcRequest(t, third, protocol.OpStopChain)
	require.JSONEq(t, string(stop.Args), string(retry.Args))
	rpcOK(t, third, retry, `{"status":"no-active-chain"}`)
	require.NoError(t, <-done)
	require.Empty(t, a.sessionID)
	require.NoError(t, a.c.Close())
}

func TestStartRequiresCompatibleHelper(t *testing.T) {
	clientSide, service := net.Pipe()
	defer service.Close()
	defer clientSide.Close()
	a := NewHelperAdapter(client.NewWithConn(clientSide), "demo")
	done := make(chan error, 1)
	go func() {
		done <- a.StartChain(t.Context(), []byte(`{}`), []byte(`{"outbounds":[{"settings":{"vnext":[{"address":"192.0.2.1","port":443}]}}]}`), ModeTUN, SessionOptions{})
	}()
	rpcOK(t, service, rpcRequest(t, service, protocol.OpServiceStatus), `{"version":"legacy"}`)
	require.ErrorContains(t, <-done, "needs an update")
	require.Empty(t, a.sessionID)
}

func TestStartRejectsOversizeEnvelopeBeforeSending(t *testing.T) {
	clientSide, service := net.Pipe()
	defer service.Close()
	defer clientSide.Close()
	a := NewHelperAdapter(client.NewWithConn(clientSide), "demo")
	sb := []byte(`{"data":"` + strings.Repeat("x", protocol.MaxFrame-100) + `"}`)
	xr := []byte(`{"outbounds":[{"settings":{"vnext":[{"address":"192.0.2.1","port":443}]}}]}`)
	done := make(chan error, 1)
	go func() { done <- a.StartChain(t.Context(), sb, xr, ModeTUN, SessionOptions{}) }()
	rpcOK(t, service, rpcRequest(t, service, protocol.OpServiceStatus), `{"start_token":"once"}`)
	select {
	case err := <-done:
		require.ErrorContains(t, err, "exceeds helper limit")
	case <-time.After(3 * time.Second):
		t.Fatal("attempt to send oversized frame")
	}
	require.Empty(t, a.sessionID)
	require.NoError(t, a.StopChain(t.Context()))
}

type reportedSession struct {
	*fakeHelper
	state ChainState
}

func (r reportedSession) ServiceStatus(context.Context) (ChainState, error) { return r.state, nil }

func TestReconcileFromHelperWithoutSessionFile(t *testing.T) {
	for _, removed := range []bool{false, true} {
		c, fh, h, _ := setup(t)
		if removed {
			c.d.ServerStore = newMemStore()
		}
		state := ChainState{Running: true, ServerID: "a", SessionID: "owned", Mode: ModeTUN, ConnectedAt: 42, GuardActive: true, Revision: config.Revision{Network: "applied"}}
		c.d.Helper = reportedSession{fh, state}
		events := h.Subscribe(16)
		require.NoError(t, c.Reconcile(t.Context()))
		st, _, mode, session := c.SessionStatus()
		require.Equal(t, ModeTUN, mode)
		require.Equal(t, state.SessionID, session.ID)
		require.True(t, session.GuardActive)
		require.Equal(t, state.Revision, session.Revision)
		require.Equal(t, state.ConnectedAt, session.ConnectedAt)
		require.Equal(t, removed, session.CleanupPending)
		if removed {
			require.Equal(t, hub.StatusError, st)
		} else {
			require.Equal(t, hub.StatusConnected, st)
			ev := waitForVpnStatus(t, events, string(st), time.Second)
			require.NotContains(t, ev.Payload, "network")
		}
		require.NoError(t, c.Stop(t.Context()))
		require.Contains(t, fh.calls, "StopChain")
	}
}

func TestControllerStopReportsDaemonPartialCleanup(t *testing.T) {
	c, _, _, _ := setup(t)
	cc, sc := net.Pipe()
	defer func() { _ = cc.Close() }()
	defer func() { _ = sc.Close() }()
	adapter := &HelperAdapter{c: client.NewWithConn(cc), sessionID: "synthetic"}
	c.d.Helper = adapter
	c.mode = ModeTUN
	c.cleanupMode = ModeTUN
	c.cleanupPending = true
	require.NoError(t, saveSession(c.d.DataDir, sessionRecord{ServerID: "a", Mode: string(ModeTUN), At: time.Now()}))
	done := make(chan error, 1)
	go func() { done <- c.Stop(context.Background()) }()
	require.NoError(t, sc.SetDeadline(time.Now().Add(time.Second)))
	raw, err := protocol.ReadFrame(sc, protocol.MaxFrame)
	require.NoError(t, err)
	var req protocol.Request
	require.NoError(t, json.Unmarshal(raw, &req))
	require.Equal(t, protocol.OpStopChain, req.Op)
	body, err := json.Marshal(protocol.NewOK(req.ID, json.RawMessage(`{"status":"stopped","partial_errors":["singbox.Stop: process still alive"]}`)))
	require.NoError(t, err)
	require.NoError(t, protocol.WriteFrame(sc, body))
	err = <-done
	status, _, _ := c.Status()
	id, _ := c.LastSession()
	t.Logf("Stop error=%v status=%s cleanupPending=%v last-session=%q", err, status, c.cleanupPending, id)
	require.Error(t, err, "partial cleanup failure must not be discarded by the adapter")
	require.Equal(t, "synthetic", adapter.sessionID)
	require.Equal(t, "a", id)
	require.True(t, c.cleanupPending)
	go func() { done <- c.Stop(context.Background()) }()
	raw, err = protocol.ReadFrame(sc, protocol.MaxFrame)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &req))
	var args struct {
		SessionID string `json:"session_id"`
	}
	require.NoError(t, json.Unmarshal(req.Args, &args))
	require.Equal(t, "synthetic", args.SessionID)
	body, err = json.Marshal(protocol.NewOK(req.ID, json.RawMessage(`{"status":"stopped"}`)))
	require.NoError(t, err)
	require.NoError(t, protocol.WriteFrame(sc, body))
	require.NoError(t, <-done)
	require.Empty(t, adapter.sessionID)
	require.False(t, c.cleanupPending)
}

func TestReconcilePendingDaemonCleanupCanDisconnect(t *testing.T) {
	for _, name := range []string{"present-server", "missing-server"} {
		t.Run(name, func(t *testing.T) {
			c, _, _, _ := setup(t)
			if name == "missing-server" {
				c.d.ServerStore = newMemStore()
			}
			cc, sc := net.Pipe()
			defer func() { _ = cc.Close() }()
			defer func() { _ = sc.Close() }()
			daemon := &HelperAdapter{c: client.NewWithConn(cc)}
			c.d.Helper = newModeRoutingHelperClient(newFake(), daemon)
			require.NoError(t, saveSession(c.d.DataDir, sessionRecord{ServerID: "a", Mode: string(ModeTUN), At: time.Now()}))
			done := make(chan struct{})
			go func() { c.Reconcile(context.Background()); close(done) }()
			require.NoError(t, sc.SetDeadline(time.Now().Add(time.Second)))
			raw, err := protocol.ReadFrame(sc, protocol.MaxFrame)
			require.NoError(t, err)
			var req protocol.Request
			require.NoError(t, json.Unmarshal(raw, &req))
			require.Equal(t, protocol.OpServiceStatus, req.Op)
			raw, err = json.Marshal(protocol.NewOK(req.ID, json.RawMessage(`{"chain_active":false,"cleanup_pending":true}`)))
			require.NoError(t, err)
			require.NoError(t, protocol.WriteFrame(sc, raw))
			<-done
			status, _, _ := c.Status()
			require.Equal(t, hub.StatusError, status, "pending cleanup must be recoverable without adopting a running VPN")
			stopped := make(chan error, 1)
			go func() { stopped <- c.Stop(context.Background()) }()
			raw, err = protocol.ReadFrame(sc, protocol.MaxFrame)
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(raw, &req))
			require.Equal(t, protocol.OpStopChain, req.Op)
			raw, err = json.Marshal(protocol.NewOK(req.ID, json.RawMessage(`{"status":"stopped"}`)))
			require.NoError(t, err)
			require.NoError(t, protocol.WriteFrame(sc, raw))
			require.NoError(t, <-stopped)
			status, _, _ = c.Status()
			require.Equal(t, hub.StatusIdle, status)
			id, _ := c.LastSession()
			require.Empty(t, id)

		})
	}
}
