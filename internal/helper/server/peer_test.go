package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/itg-team/itg-ray/internal/helper/xrayapi"
	"github.com/stretchr/testify/require"
)

type peerRoundTrip func(*http.Request) (*http.Response, error)

func (f peerRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPeerLookupOnlyAcceptsPublicAnswers(t *testing.T) {
	r := peerResolver{secret: "demo", client: &http.Client{Transport: peerRoundTrip(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "127.0.0.1:13356", req.Host)
		require.Equal(t, "Bearer demo", req.Header.Get("Authorization"))
		require.Equal(t, "demo.example", req.URL.Query().Get("name"))
		var raw string
		switch req.URL.Query().Get("type") {
		case "A":
			raw = `{"Status":0,"Answer":[{"type":1,"data":"198.19.64.2"},{"type":1,"data":"10.0.0.1"},{"type":1,"data":"192.0.2.5"},{"type":5,"data":"alias.example."}]}`
		case "AAAA":
			raw = `{"Status":0,"Answer":[{"type":28,"data":"fc00::3"},{"type":28,"data":"2001:db8::5"}]}`
		default:
			raw = `{"TC":true}`
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	for kind, want := range map[string]string{"A": "192.0.2.5", "AAAA": "2001:db8::5"} {
		ips, err := r.lookup(t.Context(), "demo.example", kind)
		require.NoError(t, err)
		require.Equal(t, []netip.Addr{netip.MustParseAddr(want)}, ips)
	}
	_, err := r.lookup(t.Context(), "demo.example", "truncated")
	require.Error(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Empty(t, r.resolve(ctx, map[string]string{}))
}

func TestTransportRefreshPreservesBindingAndSNI(t *testing.T) {
	raw, err := bindTransports(testXrayConfig(t), func(netip.Addr) (string, any, error) { return "mark", 123, nil })
	require.NoError(t, err)
	p := peerMonitor{domains: map[string]string{"proxy": "vpn.example", "proxy-extra": "extra.example"}}
	answers := map[string][]netip.Addr{
		"vpn.example":   {netip.MustParseAddr("203.0.113.1"), netip.MustParseAddr("192.0.2.1")},
		"extra.example": {netip.MustParseAddr("2001:db8::2")},
	}
	for _, response := range []map[string][]netip.Addr{answers, nil, answers} {
		_, changed, err := p.update(raw, response)
		require.NoError(t, err)
		require.False(t, changed)
	}
	next, changed, err := p.update(raw, answers)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, string(next), `"address":"192.0.2.1"`)
	require.Contains(t, string(next), `"address":"2001:db8::2"`)
	require.NotContains(t, string(next), `"address":"192.0.2.2"`)
	require.Equal(t, 2, strings.Count(string(next), `"serverName":"vpn.example"`))
	require.Equal(t, 2, strings.Count(string(next), `"mark":123`))
	_, changed, err = p.update(next, answers)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestTransportRefreshAfterUplinkChange(t *testing.T) {
	raw, err := bindTransports(testXrayConfig(t), func(netip.Addr) (string, any, error) { return "interface", "old", nil })
	require.NoError(t, err)
	p := peerMonitor{routes: func() ([]transportRoute, error) {
		return []transportRoute{
			{netip.MustParsePrefix("0.0.0.0/0"), 40, "old"},
			{netip.MustParsePrefix("0.0.0.0/0"), 30, "new"},
			{netip.MustParsePrefix("192.0.2.2/32"), 50, "special"},
		}, nil
	}}
	next, changed, err := p.update(raw, nil)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, string(next), `"interface":"new"`)
	require.Contains(t, string(next), `"interface":"special"`)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(next, &doc))
	_, changed, err = p.update(next, nil)
	require.NoError(t, err)
	require.False(t, changed)
}

func TestRefreshSkipsUnroutableAnswersForMarkedTransport(t *testing.T) {
	raw, err := bindTransports(testXrayConfig(t), func(netip.Addr) (string, any, error) { return "mark", 123, nil })
	require.NoError(t, err)
	p := peerMonitor{domains: map[string]string{"proxy": "vpn.example"}, routable: netip.Addr.Is6}
	answer := map[string][]netip.Addr{"vpn.example": {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}}
	_, changed, err := p.update(raw, answer)
	require.NoError(t, err)
	require.False(t, changed)
	next, changed, err := p.update(raw, answer)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, string(next), `"address":"2001:db8::1"`)
	require.Contains(t, string(next), `"mark":123`)
	require.NotContains(t, string(next), `"interface"`)
}

func TestTransportRefreshRequiresCompleteDNS(t *testing.T) {
	resolver := peerResolver{secret: "demo", client: &http.Client{Transport: peerRoundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("type") == "AAAA" {
			return nil, errors.New("temporary resolver failure")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"Status":0,"Answer":[{"type":1,"data":"192.0.2.9"}]}`))}, nil
	})}}
	require.Empty(t, resolver.resolve(t.Context(), map[string]string{"proxy": "vpn.example"}))
}

func TestTransportRefreshWhenCurrentAddressLosesItsRoute(t *testing.T) {
	raw, err := bindTransports(testXrayConfig(t), func(netip.Addr) (string, any, error) { return "interface", "v4", nil })
	require.NoError(t, err)
	routes := []transportRoute{{netip.MustParsePrefix("::/0"), 10, "v6"}}
	p := peerMonitor{domains: map[string]string{"proxy": "vpn.example"}, routes: func() ([]transportRoute, error) { return routes, nil }}
	answer := map[string][]netip.Addr{"vpn.example": {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("2001:db8::1")}}
	_, changed, err := p.update(raw, answer)
	require.NoError(t, err)
	require.False(t, changed)
	routes = nil
	_, changed, err = p.update(raw, answer)
	require.NoError(t, err)
	require.False(t, changed)
	require.Empty(t, p.pending)
	routes = []transportRoute{{netip.MustParsePrefix("::/0"), 10, "v6"}}
	_, changed, err = p.update(raw, answer)
	require.NoError(t, err)
	require.False(t, changed)
	next, changed, err := p.update(raw, answer)
	require.NoError(t, err)
	require.True(t, changed)
	require.Contains(t, string(next), `"address":"2001:db8::1"`)
	require.Contains(t, string(next), `"interface":"v6"`)
	require.Contains(t, string(next), `"address":"192.0.2.2"`)
}

func TestTransportRefreshOnStalledPeerStillInDNS(t *testing.T) {
	raw, err := bindTransports(testXrayConfig(t), func(netip.Addr) (string, any, error) { return "mark", 123, nil })
	require.NoError(t, err)
	p := peerMonitor{domains: map[string]string{"proxy": "vpn.example", "proxy-extra": "extra.example"}}
	answers := map[string][]netip.Addr{
		"vpn.example":   {netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.3")},
		"extra.example": {netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.4")},
	}
	step := func(in, sent, down uint64, change bool) {
		t.Helper()
		p.observe(map[string]xrayapi.PeerTraffic{
			"proxy":       {Inbound: in, Sent: sent, Received: down},
			"proxy-extra": {Inbound: in, Sent: in},
		})
		next, changed, err := p.update(raw, answers)
		require.NoError(t, err)
		require.Equal(t, change, changed)
		if changed {
			raw = next
		}
	}
	for range 5 {
		step(0, 0, 0, false)
	}
	step(1, 0, 0, false)
	step(2, 0, 0, false)
	step(3, 0, 1, false)
	step(4, 0, 1, false)
	step(5, 0, 1, false)
	p.observe(nil)
	step(6, 0, 1, false)
	step(7, 0, 1, false)
	step(8, 0, 1, false)
	step(9, 0, 1, true)
	require.Contains(t, string(raw), `"address":"192.0.2.3"`)
	require.Contains(t, string(raw), `"address":"192.0.2.2"`)
	require.NotContains(t, string(raw), `"address":"192.0.2.1"`)
	require.Empty(t, p.activity)
	step(10, 0, 1, false)
}
