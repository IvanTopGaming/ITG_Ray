package connectplan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/vless"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"
)

func TestPlanTUNStack(t *testing.T) {
	dir := t.TempDir()
	b := Builder{ConfigPath: filepath.Join(dir, "config.json"), DataDir: dir, TunName: "demo", XrayPort: DefaultXrayPort}
	s := server.New(vless.Config{Address: "192.0.2.1", UUID: "00000000-0000-0000-0000-000000000001", Port: 443, Security: vless.SecurityTLS, Transport: vless.TransportTCP}, server.OriginManual, "")
	require.NoError(t, server.Save(filepath.Join(dir, "servers.json"), []server.Server{s}))
	for _, tc := range []struct{ tun, want string }{
		{`{"mtu":1400}`, "system"},
		{`{"stack":"invalid"}`, "system"},
		{`{"stack":"mixed"}`, "mixed"},
		{`{"stack":"gvisor"}`, "gvisor"},
	} {
		t.Run(tc.tun, func(t *testing.T) {
			require.NoError(t, os.WriteFile(b.ConfigPath, []byte(`{"network":{"tun":`+tc.tun+`}}`), 0o600))
			plan, err := b.Prepare(t.Context(), &s, chainctl.ModeTUN)
			require.NoError(t, err)
			var opt option.Options
			require.NoError(t, opt.UnmarshalJSONContext(include.Context(t.Context()), plan.Singbox))
			require.IsType(t, &option.TunInboundOptions{}, opt.Inbounds[0].Options)
			require.Equal(t, tc.want, opt.Inbounds[0].Options.(*option.TunInboundOptions).Stack)
			require.Equal(t, tc.want, plan.Revision.TUNStack)
		})
	}
	t.Run("system proxy ignores stack changes", func(t *testing.T) {
		var revisions []config.Revision
		for _, stack := range []string{"system", "mixed"} {
			cfg := config.Defaults()
			cfg.Network.TUN.Stack = stack
			require.NoError(t, config.Save(b.ConfigPath, cfg))
			proxy, err := b.Prepare(t.Context(), &s, chainctl.ModeSysProxy)
			require.NoError(t, err)
			revisions = append(revisions, proxy.Revision)
		}
		require.Empty(t, revisions[0].Changes(revisions[1]))
	})
}

func TestLargeProbeListDoesNotPreventTUNStartup(t *testing.T) {
	dir := t.TempDir()
	b := Builder{ConfigPath: filepath.Join(dir, "config.json"), DataDir: dir, TunName: "demo", XrayPort: DefaultXrayPort, Clash: true,
		Lookup: func(context.Context, string) (string, error) { return "192.0.2.1", nil },
	}
	main := server.New(vless.Config{Address: "vpn.example", UUID: "00000000-0000-0000-0000-000000000001", Port: 443, Security: vless.SecurityTLS, Transport: vless.TransportTCP}, server.OriginManual, "")
	servers := make([]server.Server, 0, 4001)
	for i := range 4000 {
		host := fmt.Sprintf("%d.%s.example", i, strings.Repeat(strings.Repeat("a", 50)+".", 3)+"node")
		servers = append(servers, server.New(vless.Config{Address: host, Port: 443}, server.OriginManual, ""))
	}
	servers = append(servers, main)
	require.NoError(t, server.Save(filepath.Join(dir, "servers.json"), servers))
	plan, err := b.Prepare(t.Context(), &main, chainctl.ModeTUN)
	require.NoError(t, err)
	targets, err := json.Marshal(plan.ProbeTargets)
	require.NoError(t, err)
	require.Less(t, len(targets)+len(plan.Singbox)+len(plan.Xray), protocol.MaxFrame)
	require.Contains(t, plan.ProbeTargets, "vpn.example:443")
	require.Contains(t, string(plan.Singbox), "vpn.example")
}

func TestPlanUsesCustomDoTForBothPaths(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.Network.DNS = config.DNS{Mode: "custom", Servers: []string{"2001:db8::53"}}
	b := Builder{ConfigPath: filepath.Join(dir, "config.json"), DataDir: dir, TunName: "demo", XrayPort: DefaultXrayPort, Clash: true,
		Lookup: func(context.Context, string) (string, error) { return "192.0.2.1", nil },
	}
	require.NoError(t, config.Save(b.ConfigPath, cfg))
	s := server.New(vless.Config{Address: "vpn.example", UUID: "00000000-0000-0000-0000-000000000001", Port: 443, Security: vless.SecurityTLS, Transport: vless.TransportTCP}, server.OriginManual, "")
	other := server.New(vless.Config{Address: "spare.example", Port: 8443}, server.OriginManual, "")
	require.NoError(t, server.Save(filepath.Join(dir, "servers.json"), []server.Server{s, other}))
	for _, mode := range []chainctl.Mode{chainctl.ModeSysProxy, chainctl.ModeTUN} {
		plan, err := b.Prepare(t.Context(), &s, mode)
		require.NoError(t, err)
		var opt option.Options
		require.NoError(t, opt.UnmarshalJSONContext(include.Context(t.Context()), plan.Singbox))
		seen := map[string]string{}
		for _, resolver := range opt.DNS.Servers {
			if resolver.Type == "fakeip" {
				continue
			}
			require.Equal(t, "tls", resolver.Type)
			dot := resolver.Options.(*option.RemoteTLSDNSServerOptions)
			require.Equal(t, "2001:db8::53", dot.Server)
			require.EqualValues(t, 853, dot.ServerPort)
			seen[resolver.Tag] = dot.Detour
		}
		require.Equal(t, map[string]string{"local": "direct", opt.DNS.Final: "proxy"}, seen)
		if mode == chainctl.ModeTUN {
			require.Equal(t, "vpn.example", plan.PeerDomains["proxy"])
			require.Len(t, plan.PeerDomains, 1)
			require.ElementsMatch(t, []string{"vpn.example:443", "spare.example:8443"}, plan.ProbeTargets)
			require.Contains(t, string(plan.Singbox), "spare.example")
			require.Contains(t, string(plan.Xray), "192.0.2.1")
		} else {
			require.NotContains(t, string(plan.Singbox), "spare.example")
			require.Empty(t, plan.PeerDomains)
			require.Empty(t, plan.ProbeTargets)
			require.NotContains(t, string(plan.Xray), "192.0.2.1")
		}
	}
}

// TestResolveServerIPv4_IPLiteral verifies that an IPv4 literal input
// is returned as-is, since net.LookupIP short-circuits IP literals.
// This is the most reliable assertion (no system resolver dependency).
func TestResolveServerIPv4_IPLiteral(t *testing.T) {
	got, err := ResolvePeer(t.Context(), "8.8.8.8")
	if err != nil {
		t.Fatalf("resolveServerIPv4(\"8.8.8.8\") error: %v", err)
	}
	if got != "8.8.8.8" {
		t.Fatalf("got %q, want %q", got, "8.8.8.8")
	}
}

// TestResolveServerIPv4_Localhost asserts the helper resolves "localhost"
// successfully and returns something that parses as IPv4. We don't pin a
// specific octet value because /etc/hosts on some systems maps localhost
// to ::1 first, but To4() filtering should still find an IPv4 entry.
// If "localhost" has no IPv4 mapping at all (very unusual CI env), skip.
func TestResolveServerIPv4_Localhost(t *testing.T) {
	got, err := ResolvePeer(t.Context(), "localhost")
	if err != nil {
		// Not all minimal CI environments resolve "localhost" to IPv4.
		t.Skipf("system resolver unable to resolve localhost to IPv4: %v", err)
	}
	if !strings.Contains(got, ".") {
		t.Fatalf("expected IPv4-looking string, got %q", got)
	}
	if ip := net.ParseIP(got); ip == nil || ip.To4() == nil {
		t.Fatalf("expected parseable IPv4, got %q", got)
	}
}

func TestResolveServerIPv4_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ResolvePeer(ctx, "example.invalid")
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestResolveIPv6Literal(t *testing.T) {
	got, err := ResolvePeer(t.Context(), "2001:db8::1")
	if err != nil || got != "2001:db8::1" {
		t.Fatal(got, err)
	}
}
