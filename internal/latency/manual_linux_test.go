package latency

import (
	"context"
	"encoding/json"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/helper/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestManualUsesCurrentTUNSession(t *testing.T) {
	addr := filepath.Join(t.TempDir(), "helper.sock")
	ln, err := net.Listen("unix", addr)
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	d := server.NewDispatcher()
	d.Register(protocol.OpServiceStatus, func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"chain_active":true,"mode":"tun","session_id":"current"}`), nil
	})
	ctx := t.Context()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.Serve(ctx, conn)
		}
	}()
	probe := Manual(t.Context(), addr)
	target := "vpn.example:443"
	_, err = probe(t.Context(), target, time.Second)
	require.ErrorIs(t, err, ErrUnavailable)
	d.Register("ProbeLatency", func(_ context.Context, b json.RawMessage) (json.RawMessage, error) {
		assert.JSONEq(t, `{"session_id":"current","address":"vpn.example:443"}`, string(b))
		return json.RawMessage(`{"elapsed_ns":37000000}`), nil
	})
	dur, err := probe(t.Context(), target, time.Second)
	require.NoError(t, err)
	require.Equal(t, 37*time.Millisecond, dur)
}
