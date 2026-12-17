package configgen

import (
	"net/netip"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/itg-team/itg-ray/internal/rules"
	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	sbrule "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

func TestEmbeddedProxyConstruction(t *testing.T) {
	in := SingboxInput{
		Mode: ModeSysProxy, SocksInboundPort: 1080, HTTPInboundPort: 8889,
		XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081,
		Rules: rules.DefaultModel(), MarkRules: true,
	}
	info, ok := debug.ReadBuildInfo()
	require.True(t, ok)
	for _, setting := range info.Settings {
		if setting.Key == "-tags" && strings.Contains(setting.Value, "with_clash_api") {
			in.ClashAPI = &ClashAPI{Port: ClashAPIPort, Secret: "demo"}
			t.Log("constructing embedded proxy with Clash API")
		}
	}
	ctx := include.Context(t.Context())
	raw, err := BuildSingbox(&in)
	require.NoError(t, err)
	var opt option.Options
	require.NoError(t, opt.UnmarshalJSONContext(ctx, raw))
	engine, err := box.New(box.Options{Options: opt, Context: ctx})
	require.NoError(t, err)
	defer func() { require.NoError(t, engine.Close()) }()
	require.Len(t, engine.Inbound().Inbounds(), 2)
	_, ok = engine.Outbound().Outbound("proxy")
	require.True(t, ok)
}

func TestRoutingWithSingBoxMatcher(t *testing.T) {
	ctx := include.Context(t.Context())
	for _, marked := range []bool{false, true} {
		in := tunFakeIP(rules.Model{DefaultAction: rules.ActionBlock, Groups: []rules.Group{{
			ID: "user", Enabled: true, Rules: []rules.Rule{{
				ID: "combined", Enabled: true, Action: rules.ActionDirect,
				Conditions: rules.Conditions{
					Domains:   []rules.DomainMatcher{{Kind: "exact", Value: "demo.example"}},
					IPCIDRs:   []string{"192.0.2.0/24"},
					Protocols: []string{"tcp", "quic"},
				},
			}},
		}}})
		in.TunIPv6 = "fdfe:dcba:9876::1/126"
		in.IPv6Strategy = "ipv4_only"
		in.MarkRules = marked
		raw, err := BuildSingbox(in)
		require.NoError(t, err)
		var opt option.Options
		require.NoError(t, opt.UnmarshalJSONContext(ctx, raw))
		last := len(opt.Route.Rules) - 1
		final, err := sbrule.NewRule(ctx, nil, opt.Route.Rules[last], true)
		require.NoError(t, err)
		require.Equal(t, "reject", final.Action().Type())
		require.True(t, final.Match(&adapter.InboundContext{Network: "udp"}))
		last--
		require.Equal(t, "resolve", opt.Route.Rules[last-1].DefaultOptions.Action)
		matcher, err := sbrule.NewRule(ctx, nil, opt.Route.Rules[last], true)
		require.NoError(t, err)
		for _, tc := range []struct {
			domain, ip, network, protocol string
			match                         bool
		}{
			{"demo.example", "192.0.2.1", "tcp", "", true},
			{"demo.example", "192.0.2.1", "udp", "quic", true},
			{"demo.example", "192.0.2.1", "udp", "", false},
			{"demo.example", "203.0.113.1", "tcp", "", false},
			{"other.example", "192.0.2.1", "tcp", "", false},
		} {
			metadata := adapter.InboundContext{
				Destination:          M.Socksaddr{Fqdn: tc.domain, Port: 443},
				DestinationAddresses: []netip.Addr{netip.MustParseAddr(tc.ip)},
				Network:              tc.network, Protocol: tc.protocol,
			}
			require.Equal(t, tc.match, matcher.Match(&metadata), "%+v marked=%v", tc, marked)
		}
	}
}

func TestRejectOverlappingListeners(t *testing.T) {
	in := tunFakeIP(rules.DefaultModel())
	in.ClashAPI = &ClashAPI{Port: ClashAPIPort}
	for _, port := range []int{in.XraySOCKSPort, XrayAPIPort, ClashAPIPort} {
		in.HTTPInboundPort = port
		_, err := BuildSingbox(in)
		require.ErrorContains(t, err, "used by both")
	}
}

func TestPeerResolutionDoesNotChangeApplicationDNS(t *testing.T) {
	ctx := include.Context(t.Context())
	in := tunFakeIP(rules.DefaultModel())
	in.PeerDomains = []string{"vpn.example"}
	raw, err := BuildSingbox(in)
	require.NoError(t, err)
	var opt option.Options
	require.NoError(t, opt.UnmarshalJSONContext(ctx, raw))
	r, err := sbrule.NewDNSRule(ctx, nil, opt.DNS.Rules[0], true, false)
	require.NoError(t, err)
	for _, tc := range []struct {
		inbound, name string
		query         uint16
		match         bool
	}{
		{"", "vpn.example", 1, true}, {"", "vpn.example", 28, true}, {"", "vpn.example", 65, false},
		{"", "other.example", 1, false}, {"in-tun", "vpn.example", 1, false}, {"in-local", "vpn.example", 28, false},
	} {
		meta := adapter.InboundContext{Inbound: tc.inbound, Domain: tc.name, QueryType: tc.query}
		require.Equal(t, tc.match, r.Match(&meta), "%+v", tc)
	}
	require.Equal(t, "local", dnsRulesOf(t, in)[0]["server"])
	require.Equal(t, "fakeip", dnsRulesOf(t, in)[1]["server"])
}

func TestTUNMixedProxyAndLANPolicy(t *testing.T) {
	in := tunFakeIP(rules.DefaultModel())
	in.SocksInboundPort, in.HTTPInboundPort = 1080, 1080
	in.ClashAPI = &ClashAPI{Port: ClashAPIPort, Secret: "demo"}
	in.MarkRules = true
	for _, allow := range []bool{false, true} {
		in.AllowLAN = allow
		raw, err := BuildSingbox(in)
		require.NoError(t, err)
		doc, _ := routeOf(t, raw)
		inbounds := doc["inbounds"].([]any)
		require.Len(t, inbounds, 2)
		require.Equal(t, "mixed", inbounds[1].(map[string]any)["type"])
		if allow {
			require.Contains(t, string(raw), "192.168.0.0/16")
		} else {
			require.NotContains(t, string(raw), "192.168.0.0/16")
		}
	}
}
