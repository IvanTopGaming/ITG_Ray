package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestProbeOnlyDialsCurrentPublicTargets(t *testing.T) {
	a := StartChainArgs{SessionOptions: SessionOptions{ProbeTargets: []string{"192.0.2.1:443", "127.0.0.1:443", "198.19.1.2:443", "10.0.0.1:443", "[::1]:443"}}}
	s := &chainState{sessionID: "session", mode: "tun"}
	withActiveSess(t, s)
	var calls []netip.AddrPort
	s.probes = newProbeSession(&a, func(ctx context.Context, dst netip.AddrPort) (time.Duration, error) {
		calls = append(calls, dst)
		return 56 * time.Millisecond, nil
	})
	defer s.probes.stop()
	check := func(sid, addr string) (json.RawMessage, error) {
		return ProbeLatency(t.Context(), fmt.Appendf(nil, `{"session_id":%q,"address":%q}`, sid, addr))
	}
	for _, dst := range []string{"192.0.2.1:8443", "192.0.2.2:443", "127.0.0.1:443", "198.19.1.2:443", "10.0.0.1:443", "[::1]:443"} {
		_, err := check("session", dst)
		require.Error(t, err)
	}
	_, err := check("old", "192.0.2.1:443")
	require.Error(t, err)
	require.Empty(t, calls)
	raw, err := check("session", "192.0.2.1:443")
	require.NoError(t, err)
	require.JSONEq(t, `{"elapsed_ns":56000000}`, string(raw))
	s.stopping = true
	_, err = check("session", "192.0.2.1:443")
	require.Error(t, err)
	require.Equal(t, []netip.AddrPort{netip.MustParseAddrPort("192.0.2.1:443")}, calls)
}

func TestProbeTriesOtherAddressesAndRejectsFakeIP(t *testing.T) {
	a := StartChainArgs{SessionOptions: SessionOptions{ProbeTargets: []string{"demo.example:443"}}}
	s := &chainState{sessionID: "session", mode: "tun"}
	withActiveSess(t, s)
	var calls []string
	s.probes = newProbeSession(&a, func(ctx context.Context, dst netip.AddrPort) (time.Duration, error) {
		calls = append(calls, dst.String())
		if dst.Addr().Is4() {
			return 0, errors.New("refused")
		}
		return 25 * time.Millisecond, nil
	})
	defer s.probes.stop()
	s.probes.resolver = peerResolver{secret: "demo", client: &http.Client{Transport: peerRoundTrip(func(req *http.Request) (*http.Response, error) {
		raw := `{"Answer":[{"type":1,"data":"198.19.1.1"},{"type":1,"data":"192.0.2.1"},{"type":1,"data":"192.0.2.2"}]}`
		if req.URL.Query().Get("type") == "AAAA" {
			raw = `{"Answer":[{"type":28,"data":"2001:db8::1"}]}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	raw, err := ProbeLatency(t.Context(), json.RawMessage(`{"session_id":"session","address":"demo.example:443"}`))
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.1:443", "192.0.2.2:443", "[2001:db8::1]:443"}, calls)
	require.JSONEq(t, `{"elapsed_ns":25000000}`, string(raw))
}

func TestStopCancelsActiveProbe(t *testing.T) {
	a := StartChainArgs{SessionOptions: SessionOptions{ProbeTargets: []string{"192.0.2.1:443"}}}
	s := &chainState{sessionID: "session", mode: "tun"}
	withActiveSess(t, s)
	started := make(chan struct{})
	s.probes = newProbeSession(&a, func(ctx context.Context, _ netip.AddrPort) (time.Duration, error) {
		close(started)
		<-ctx.Done()
		return 0, ctx.Err()
	})
	done := make(chan error, 1)
	go func() {
		_, err := ProbeLatency(t.Context(), json.RawMessage(`{"session_id":"session","address":"192.0.2.1:443"}`))
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("probe did not start")
	}
	chainMu.Lock()
	errs := stopChainLocked(false)
	chainMu.Unlock()
	require.Empty(t, errs)
	require.ErrorIs(t, <-done, errProbeUnavailable)
}

func TestProbeHonorsIPv4Only(t *testing.T) {
	a := StartChainArgs{SingboxConfig: json.RawMessage(`{"dns":{"strategy":"ipv4_only"}}`), SessionOptions: SessionOptions{ProbeTargets: []string{"[2001:db8::1]:443"}}}
	s := &chainState{sessionID: "session", mode: "tun"}
	withActiveSess(t, s)
	s.probes = newProbeSession(&a, func(context.Context, netip.AddrPort) (time.Duration, error) {
		t.Fatal("IPv6 disabled")
		return 0, nil
	})
	defer s.probes.stop()
	_, err := ProbeLatency(t.Context(), json.RawMessage(`{"session_id":"session","address":"[2001:db8::1]:443"}`))
	require.ErrorIs(t, err, errProbeUnavailable)
}
