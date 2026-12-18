package server

import (
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	sbrule "github.com/sagernet/sing-box/route/rule"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/require"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

type memoryRules map[int][]policyRule

func (m memoryRules) list(family int) ([]policyRule, error) {
	return m[family], nil
}

func (m memoryRules) add(r *netlink.Rule) error {
	item := policyRule{family: r.Family, priority: r.Priority, table: r.Table, protocol: r.Protocol, action: r.Type, mark: r.Mark, iif: r.IifName, oif: r.OifName}
	if r.Mark != 0 {
		item.mask = ^uint32(0)
	}
	m[r.Family] = append(m[r.Family], item)
	return nil
}

func (m memoryRules) remove(r *netlink.Rule) error {
	m[r.Family] = slices.DeleteFunc(m[r.Family], func(v policyRule) bool { return v.priority == r.Priority && v.table == r.Table })
	return nil
}

func TestPolicyRecoveryAtEachWriteAndLostAcknowledgement(t *testing.T) {
	useTempRuntimeDir(t)
	withActiveSess(t, nil)
	template := linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true, SessionID: "owned"}
	for fail := range template.rules() {
		p := template
		foreign := policyRule{family: unix.AF_INET, priority: 9001, table: 500}
		m := memoryRules{unix.AF_INET: {foreign}}
		err := p.installRules(func(r *netlink.Rule) error {
			b, err := os.ReadFile(policyPath())
			require.NoError(t, err)
			var j linuxPolicy
			require.NoError(t, json.Unmarshal(b, &j))
			require.Equal(t, p.Installed, j.Installed)
			require.NoError(t, m.add(r))
			if j.Installed == fail+1 {
				return errors.New("ack interrupted")
			}
			return nil
		})
		require.ErrorContains(t, err, "ack interrupted")
		require.NoError(t, recoverLinuxPolicy(m.list, m.remove))
		if fail == len(template.rules())-1 {
			require.True(t, IsCleanupPending())
			require.True(t, activeSess.policy.guardConfirmed)
			require.NoError(t, activeSess.policy.removeRules(m.list, m.remove))
		}
		require.Equal(t, []policyRule{foreign}, m[unix.AF_INET])
		require.Empty(t, m[unix.AF_INET6])
		require.NoFileExists(t, policyPath())
	}
}

func TestPolicyCleanupConflictAndUnconfirmedRemoval(t *testing.T) {
	useTempRuntimeDir(t)
	withActiveSess(t, nil)
	p := linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true, SessionID: "owned"}
	m := memoryRules{}
	require.NoError(t, p.installRules(m.add))
	m[unix.AF_INET6][3].protocol = 42
	require.NoError(t, recoverLinuxPolicy(m.list, m.remove))
	require.True(t, IsCleanupPending())
	require.False(t, activeSess.policy.guardConfirmed)
	require.ErrorContains(t, p.removeRules(m.list, m.remove), "changed or is ambiguous")
	require.Len(t, m[unix.AF_INET6], 4)
	require.FileExists(t, policyPath())
	m[unix.AF_INET6][3].protocol = policyProtocol
	require.ErrorContains(t, p.removeRules(m.list, func(*netlink.Rule) error { return nil }), "not removed")
	require.FileExists(t, policyPath())
	require.NoError(t, p.removeRules(m.list, m.remove))
	require.NoFileExists(t, policyPath())
}

func TestLinuxPolicyOwnership(t *testing.T) {
	p := linuxPolicy{Table: 0x40000002, Guard: true}
	route := p.rules()[2]
	msg := nl.NewRtMsg()
	msg.Family = unix.AF_INET
	msg.Type = unix.FR_ACT_TO_TBL
	buf := append([]byte(nil), msg.Serialize()...)
	for _, a := range []*nl.RtAttr{
		nl.NewRtAttr(nl.FRA_PRIORITY, nl.Uint32Attr(uint32(route.Priority))),
		nl.NewRtAttr(nl.FRA_TABLE, nl.Uint32Attr(uint32(p.Table))),
		nl.NewRtAttr(nl.FRA_PROTOCOL, []byte{policyProtocol}),
		nl.NewRtAttr(nl.FRA_IIFNAME, []byte("lo\x00")),
		nl.NewRtAttr(nl.FRA_SUPPRESS_PREFIXLEN, nl.Uint32Attr(^uint32(0))),
	} {
		buf = append(buf, a.Serialize()...)
	}
	parsed, err := decodePolicyRule(buf)
	require.NoError(t, err)
	ok, err := ownedRule([]policyRule{parsed}, route)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = ownedRule([]policyRule{parsed, parsed}, route)
	require.Error(t, err)
	for _, attr := range []*nl.RtAttr{
		nl.NewRtAttr(nl.FRA_PROTOCOL, []byte{1}),
		nl.NewRtAttr(nl.FRA_TABLE, nl.Uint32Attr(123)),
		nl.NewRtAttr(nl.FRA_IP_PROTO, []byte{17}),
	} {
		foreign, err := decodePolicyRule(append(buf, attr.Serialize()...))
		require.NoError(t, err)
		_, err = ownedRule([]policyRule{foreign}, route)
		require.Error(t, err)
	}
}

func TestResolverWithoutResolved(t *testing.T) {
	tun := netlink.Route{LinkIndex: 7, Type: unix.RTN_UNICAST}
	raw := "nameserver 192.168.1.1\nnameserver 2001:db8::1\n"
	routes := []netlink.Route{tun}
	lookup := func(ip net.IP) ([]netlink.Route, error) {
		if ip.To4() != nil {
			return []netlink.Route{tun}, nil
		}
		return routes, nil
	}
	require.NoError(t, checkResolver(raw, 7, lookup))
	for _, invalid := range []string{"", "nameserver ::1", "nameserver 127.0.0.53", "nameserver 192.0.2.1\nnameserver invalid"} {
		require.Error(t, checkResolver(invalid, 7, lookup))
	}
	for _, routes = range [][]netlink.Route{nil, {{LinkIndex: 7, Type: unix.RTN_LOCAL}}, {tun, {LinkIndex: 4, Type: unix.RTN_UNICAST}}} {
		require.ErrorContains(t, checkResolver(raw, 7, lookup), "TUN interface")
	}
}

func TestLinuxDNSIsCapturedWithoutSniffing(t *testing.T) {
	p := linuxPolicy{Tun: "demo", Table: 0x40000002}
	sb, err := configgen.BuildSingbox(&configgen.SingboxInput{
		Mode: configgen.ModeTun, TunName: p.Tun, TunIPv4: "198.18.0.1/30", TunIPv6: "fdfe:dcba:9876::1/126",
		FakeIP: true, AllowLAN: true, XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: rules.DefaultModel(),
	})
	require.NoError(t, err)
	args := StartChainArgs{SingboxConfig: sb, XrayConfig: testXrayConfig(t)}
	require.NoError(t, p.configure(&args))
	ctx := include.Context(t.Context())
	var opt option.Options
	require.NoError(t, opt.UnmarshalJSONContext(ctx, args.SingboxConfig))
	require.Equal(t, "disabled", opt.Inbounds[0].Options.(*option.TunInboundOptions).DNSMode)
	capture, err := sbrule.NewRule(ctx, nil, opt.Route.Rules[0], true)
	require.NoError(t, err)
	require.Equal(t, "hijack-dns", capture.Action().Type())
	for _, host := range []string{p.dns, "192.168.1.1", "2001:db8::1"} {
		for _, network := range []string{"tcp", "udp"} {
			meta := adapter.InboundContext{Inbound: "in-tun", Network: network, Destination: M.Socksaddr{Addr: netip.MustParseAddr(host), Port: 53}}
			require.True(t, capture.Match(&meta))
			meta.ResetRuleCache()
			meta.Inbound = "in-local"
			require.False(t, capture.Match(&meta))
			meta.ResetRuleCache()
			meta.Inbound, meta.Destination.Port = "in-tun", 443
			require.False(t, capture.Match(&meta))
		}
	}
}

func TestLinuxPolicyDualStackAndTransportMarks(t *testing.T) {
	p := linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true}
	sb, err := configgen.BuildSingbox(&configgen.SingboxInput{
		Mode: configgen.ModeTun, TunName: p.Tun, TunIPv4: "198.18.0.1/30", TunIPv6: "fdfe:dcba:9876::1/126",
		FakeIP: true, FakeIPv6Range: "fc00::/18", AllowLAN: true, XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: rules.DefaultModel(),
	})
	require.NoError(t, err)
	args := StartChainArgs{SingboxConfig: sb, XrayConfig: testXrayConfig(t)}
	require.NoError(t, p.configure(&args))
	var opt option.Options
	require.NoError(t, opt.UnmarshalJSONContext(include.Context(t.Context()), args.SingboxConfig))
	tun := opt.Inbounds[0].Options.(*option.TunInboundOptions)
	require.False(t, tun.AutoRoute)
	require.Equal(t, p.Table, tun.IPRoute2TableIndex)
	require.Equal(t, []netip.Prefix{netip.MustParsePrefix("::/0")}, []netip.Prefix(tun.RouteAddress))
	require.Equal(t, "198.18.0.2", p.dns)
	require.EqualValues(t, p.Table, opt.Route.DefaultMark)
	require.False(t, opt.Route.AutoDetectInterface)
	require.Contains(t, string(args.XrayConfig), `"mark":1073741826`)
	rs := p.rules()
	require.Len(t, rs, 8)
	for i, family := range []int{unix.AF_INET, unix.AF_INET6} {
		core, noUplink, tunnel, guard := rs[i*4], rs[i*4+1], rs[i*4+2], rs[i*4+3]
		for _, r := range rs[i*4 : i*4+4] {
			require.Equal(t, family, r.Family)
			require.EqualValues(t, policyProtocol, r.Protocol)
			require.Equal(t, "lo", r.IifName)
			require.Nil(t, r.Dst)
		}
		require.Equal(t, unix.RT_TABLE_MAIN, core.Table)
		require.EqualValues(t, p.Table, core.Mark)
		require.Less(t, core.Priority, noUplink.Priority)
		require.Equal(t, core.Mark, noUplink.Mark)
		require.EqualValues(t, unix.FR_ACT_UNREACHABLE, noUplink.Type)
		require.Less(t, noUplink.Priority, tunnel.Priority)
		require.Equal(t, p.Table, tunnel.Table)
		require.Less(t, tunnel.Priority, guard.Priority)
		require.EqualValues(t, unix.FR_ACT_UNREACHABLE, guard.Type)
	}
	p.Guard = false
	require.Len(t, p.rules(), 6)
	require.NoError(t, p.configure(&args))
	var unguarded option.Options
	require.NoError(t, unguarded.UnmarshalJSONContext(include.Context(t.Context()), args.SingboxConfig))
	require.ElementsMatch(t, []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")}, unguarded.Inbounds[0].Options.(*option.TunInboundOptions).RouteAddress)
}

func TestGuardRejectsInterveningForeignRule(t *testing.T) {
	p := linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true, SessionID: "owned"}
	m := memoryRules{}
	for _, r := range p.rules() {
		require.NoError(t, m.add(r))
	}
	require.NoError(t, p.verifyRules(m.list))
	m[unix.AF_INET] = append(m[unix.AF_INET], policyRule{family: unix.AF_INET, priority: 2, table: unix.RT_TABLE_MAIN, action: unix.FR_ACT_TO_TBL})
	require.ErrorContains(t, p.verifyRules(m.list), "unexpected routing rule")
	require.False(t, p.guardConfirmed)
}

func TestGuardCoexistsWithSingTunIPv6Rule(t *testing.T) {
	useTempRuntimeDir(t)
	p := linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true, SessionID: "owned"}
	m := memoryRules{}
	require.NoError(t, p.installRules(m.add))
	first := 32766
	for _, r := range m[unix.AF_INET6] {
		if r.priority > 1 {
			first = min(first, r.priority)
		}
	}
	tun := policyRule{family: unix.AF_INET6, priority: max(2, first-1), table: p.Table, oif: p.Tun, action: unix.FR_ACT_TO_TBL, protocol: unix.RTPROT_BOOT}
	m[unix.AF_INET6] = append(m[unix.AF_INET6], tun)
	require.NoError(t, p.verifyRules(m.list))
	for _, foreign := range []policyRule{
		{family: unix.AF_INET6, priority: tun.priority, table: p.Table, oif: "other", action: unix.FR_ACT_TO_TBL},
		{family: unix.AF_INET6, priority: tun.priority, table: 42, oif: p.Tun, action: unix.FR_ACT_TO_TBL},
		tun,
	} {
		m[unix.AF_INET6] = append(m[unix.AF_INET6], foreign)
		require.Error(t, p.verifyRules(m.list))
		require.False(t, p.guardConfirmed)
		m[unix.AF_INET6] = m[unix.AF_INET6][:len(m[unix.AF_INET6])-1]
	}
	require.NoError(t, p.removeRules(m.list, m.remove))
	require.Empty(t, m[unix.AF_INET6])
}

func TestGuardSurvivesCoreExitAndRecovery(t *testing.T) {
	useTempRuntimeDir(t)
	p := &linuxPolicy{Tun: "demo", Table: 0x40000002, Guard: true, SessionID: "owned"}
	m := memoryRules{}
	require.NoError(t, p.installRules(m.add))
	require.NoError(t, p.verifyRules(m.list))
	withActiveSess(t, &chainState{sessionID: p.SessionID, policy: p, mode: "tun"})
	chainMu.Lock()
	errs := stopChainLocked(true)
	chainMu.Unlock()
	require.Empty(t, errs)
	require.True(t, IsCleanupPending())
	require.NoError(t, recoverLinuxPolicy(m.list, m.remove))
	status, err := NewServiceStatusHandler("test", time.Now())(t.Context(), nil)
	require.NoError(t, err)
	var res ServiceStatusResult
	require.NoError(t, json.Unmarshal(status, &res))
	require.True(t, res.GuardActive)
	require.True(t, res.CleanupPending)
	require.False(t, res.ChainActive)
	require.Equal(t, "owned", res.SessionID)
	m[unix.AF_INET6] = m[unix.AF_INET6][:3]
	status, err = NewServiceStatusHandler("test", time.Now())(t.Context(), nil)
	require.NoError(t, err)
	res = ServiceStatusResult{}
	require.NoError(t, json.Unmarshal(status, &res))
	require.False(t, res.GuardActive)
	require.True(t, res.CleanupPending)
	require.Equal(t, "owned", res.SessionID)
	for _, raw := range []string{`{}`, `{"session_id":"other"}`} {
		_, err := NewStopChainHandler()(t.Context(), json.RawMessage(raw))
		require.Error(t, err)
		require.True(t, IsCleanupPending())
	}
}

func TestStopBeforeStartInvalidatesToken(t *testing.T) {
	withActiveSess(t, nil)
	a := StartChainArgs{StartToken: startToken, SessionID: "1234567890abcdef1234567890abcdef"}
	_, err := NewStopChainHandler()(t.Context(), json.RawMessage(`{"session_id":"1234567890abcdef1234567890abcdef"}`))
	require.NoError(t, err)
	require.Error(t, claimStart(&a))
}
