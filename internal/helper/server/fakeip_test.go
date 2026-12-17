package server

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/dns/transport/fakeip"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	sbrule "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
)

func reserveFakeIP(a *StartChainArgs, path string, now time.Time) error {
	var pool poolReservation
	return pool.reserve(a, path, now)
}

func TestFailedLaunchDoesNotExhaustFakeIP(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pools.json")
	raw, err := configgen.BuildSingbox(&configgen.SingboxInput{
		Mode: configgen.ModeTun, TunName: "demo", TunIPv4: "198.18.0.1/30", FakeIP: true,
		XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: rules.DefaultModel(),
	})
	require.NoError(t, err)
	now := time.Now()
	for slot := range 2 {
		var expected []byte
		for range 2 * poolCount {
			a := StartChainArgs{SingboxConfig: raw}
			var pool poolReservation
			require.NoError(t, pool.reserve(&a, path, now))
			if expected == nil {
				expected = a.SingboxConfig
			}
			require.Equal(t, string(expected), string(a.SingboxConfig))
			require.NoError(t, pool.releaseUnused())
			if slot == 0 {
				require.NoFileExists(t, path)
			}
		}
		a := StartChainArgs{SingboxConfig: raw}
		require.NoError(t, reserveFakeIP(&a, path, now))
		require.Contains(t, string(a.SingboxConfig), poolPrefix(configgen.FakeIPv4Range, slot))
	}
}

func TestFakeIPRestart(t *testing.T) {
	ctx := include.Context(t.Context())
	newStore := func(v4, v6 netip.Prefix) *fakeip.Store {
		s, err := fakeip.NewStore(ctx, nil, v4, v6)
		require.NoError(t, err)
		require.NoError(t, s.Start())
		t.Cleanup(func() { require.NoError(t, s.Close()) })
		return s
	}
	v4, v6 := netip.MustParsePrefix(configgen.FakeIPv4Range), netip.MustParsePrefix(configgen.FakeIPv6Range)
	a, b := newStore(v4, v6), newStore(v4, v6)
	for _, is6 := range []bool{false, true} {
		old, err := a.Create("first.example", is6)
		require.NoError(t, err)
		reused, err := b.Create("second.example", is6)
		require.NoError(t, err)
		require.Equal(t, old, reused)
		host, ok := b.Lookup(old)
		require.True(t, ok)
		require.Equal(t, "second.example", host)
	}
	path := filepath.Join(t.TempDir(), "pools.json")
	raw, err := configgen.BuildSingbox(&configgen.SingboxInput{
		Mode: configgen.ModeTun, TunName: "demo", TunIPv4: "198.18.0.1/30", TunIPv6: "fdfe:dcba:9876::1/126",
		FakeIP: true, FakeIPv6Range: configgen.FakeIPv6Range, AllowLAN: true, XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: rules.DefaultModel(),
	})
	require.NoError(t, err)
	now := time.Now()
	var previous []netip.Addr
	for i := range poolCount {
		args := StartChainArgs{SingboxConfig: raw}
		require.NoError(t, reserveFakeIP(&args, path, now))
		var opt option.Options
		require.NoError(t, opt.UnmarshalJSONContext(ctx, args.SingboxConfig))
		pool := opt.DNS.Servers[1].Options.(*option.FakeIPDNSServerOptions)
		store := newStore(pool.Inet4Range.Build(netip.Prefix{}), pool.Inet6Range.Build(netip.Prefix{}))
		reject, err := sbrule.NewRule(ctx, nil, opt.Route.Rules[0], true)
		require.NoError(t, err)
		require.Equal(t, "reject", reject.Action().Type())
		for _, ip := range previous {
			require.False(t, store.Contains(ip))
			require.True(t, reject.Match(&adapter.InboundContext{Destination: M.Socksaddr{Addr: ip, Port: 443}}))
		}
		require.False(t, reject.Match(&adapter.InboundContext{Destination: M.Socksaddr{Fqdn: "first.example", Port: 443}, FakeIP: true}))
		for _, is6 := range []bool{false, true} {
			ip, err := store.Create("first.example", is6)
			require.NoError(t, err)
			require.True(t, v4.Contains(ip) || v6.Contains(ip))
			previous = append(previous, ip)
		}
		if i == 0 {
			now = now.Add(time.Hour)
		}
	}
	args := StartChainArgs{SingboxConfig: raw}
	require.ErrorContains(t, reserveFakeIP(&args, path, now), "recently")
	require.NoError(t, reserveFakeIP(&args, path, now.Add(poolDelay)))
	history, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotContains(t, string(history), "example")
	require.Greater(t, poolDelay, configgen.FakeIPTTL*time.Second)
}

func TestRapidFakeIPReservationsAndIPv6ModeSwitch(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "pools.json")
	seen := map[netip.Prefix]bool{}
	for i := range poolCount + 1 {
		in := configgen.SingboxInput{
			Mode: configgen.ModeTun, TunName: "demo", TunIPv4: "198.18.0.1/30", TunIPv6: "fdfe:dcba:9876::1/126",
			FakeIP: true, AllowLAN: true, XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: rules.DefaultModel(),
		}
		if i%2 == 0 {
			in.FakeIPv6Range = configgen.FakeIPv6Range
		}
		raw, err := configgen.BuildSingbox(&in)
		require.NoError(t, err)
		a := StartChainArgs{SingboxConfig: raw}
		err = reserveFakeIP(&a, path, now)
		if i == poolCount {
			require.ErrorContains(t, err, "recently")
			require.Equal(t, string(raw), string(a.SingboxConfig))
			break
		}
		require.NoError(t, err)
		ctx := include.Context(t.Context())
		var opt option.Options
		require.NoError(t, opt.UnmarshalJSONContext(ctx, a.SingboxConfig))
		pool := opt.DNS.Servers[1].Options.(*option.FakeIPDNSServerOptions)
		v4 := pool.Inet4Range.Build(netip.Prefix{})
		require.False(t, seen[v4])
		seen[v4] = true
		require.Equal(t, i%2 == 0, pool.Inet6Range.Build(netip.Prefix{}).IsValid())
		reject, err := sbrule.NewRule(ctx, nil, opt.Route.Rules[0], true)
		require.NoError(t, err)
		require.True(t, reject.Match(&adapter.InboundContext{Destination: M.Socksaddr{Addr: netip.MustParseAddr("fc00::2"), Port: 443}}))
	}
}
