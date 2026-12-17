package configgen

import (
	"encoding/json"
	"testing"

	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/stretchr/testify/require"
)

func dnsRulesOf(t *testing.T, in *SingboxInput) []map[string]any {
	t.Helper()
	raw, err := BuildSingbox(in)
	require.NoError(t, err)
	var doc struct {
		DNS struct {
			Rules []map[string]any `json:"rules"`
		} `json:"dns"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	return doc.DNS.Rules
}

func ipRuleModel(action rules.Action, serverID string) rules.Model {
	m := rules.DefaultModel()
	m.Groups = append(m.Groups, rules.Group{ID: "u", Name: "u", Enabled: true, Rules: []rules.Rule{
		{ID: "ads", Enabled: true, Action: rules.ActionBlock, Conditions: rules.Conditions{Geo: []string{"geosite:category-ads-all"}}},
		{ID: "ru", Enabled: true, Action: action, ServerID: serverID, Conditions: rules.Conditions{
			Geo:     []string{"geosite:category-ru", "geoip:ru"},
			IPCIDRs: []string{"185.224.11.73"},
		}},
	}})
	return m
}

func tunFakeIP(m rules.Model) *SingboxInput {
	return &SingboxInput{
		Mode: ModeTun, FakeIP: true, TunName: "ITGRay-TUN", TunIPv4: "198.18.0.1/15",
		XraySOCKSHost: "127.0.0.1", XraySOCKSPort: 1081, Rules: m,
		GeoRuleSets: map[string]string{
			"geosite-category-ads-all": "/x/ads.srs", "geosite-category-ru": "/x/ru.srs", "geoip-ru": "/x/geoip-ru.srs",
		},
	}
}

func TestDNS_ResolveForAddressRulesAtRoutingTime(t *testing.T) {
	for _, action := range []rules.Action{rules.ActionDirect, rules.ActionBlock, rules.ActionProxy} {
		m := ipRuleModel(action, "")
		g := &m.Groups[len(m.Groups)-1]
		g.SourceID, g.Locked = "provider", true
		g.Rules[1].Conditions.Processes = []string{"browser"}
		in := tunFakeIP(m)
		raw, err := BuildSingbox(in)
		require.NoError(t, err)
		_, rs := routeOf(t, raw)
		before := indexWhere(rs, func(r map[string]any) bool { return r["action"] == "resolve" && r["server"] == "remote" })
		after := indexWhere(rs, func(r map[string]any) bool {
			return r["mode"] == "and" && (r["outbound"] == string(action) || action == rules.ActionBlock && r["action"] == "reject")
		})
		require.GreaterOrEqual(t, before, 0)
		require.Greater(t, after, before)
		dns := dnsRulesOf(t, in)
		require.Len(t, dns, 1)
		require.Equal(t, "fakeip", dns[0]["server"])
	}
}

func TestDNS_FakeIPUnchangedWithoutQualifyingIPRules(t *testing.T) {
	for name, m := range map[string]rules.Model{
		"default model (Safety only)": rules.DefaultModel(),
		"ip rule to main proxy":       ipRuleModel(rules.ActionProxy, ""),
	} {
		rs := dnsRulesOf(t, tunFakeIP(m))
		require.Len(t, rs, 1, name)
		require.Equal(t, "fakeip", rs[0]["server"], name)
	}
}

func TestDNS_FakeIPResolvesForIPRuleBoundToOtherServer(t *testing.T) {
	in := tunFakeIP(ipRuleModel(rules.ActionProxy, "x"))
	in.RuleOutbound = func(r *rules.Rule) string {
		if r.ServerID == "x" {
			return "proxy-x"
		}
		return ""
	}
	raw, err := BuildSingbox(in)
	require.NoError(t, err)
	_, rs := routeOf(t, raw)
	idx := indexWhere(rs, func(r map[string]any) bool { return r["action"] == "resolve" })
	require.GreaterOrEqual(t, idx, 0)
	require.Greater(t, indexWhere(rs, func(r map[string]any) bool { return r["outbound"] == "proxy-x" }), idx)
}

func TestDNS_DisabledIPRuleIgnored(t *testing.T) {
	m := ipRuleModel(rules.ActionDirect, "")
	m.Groups[len(m.Groups)-1].Rules[1].Enabled = false
	rs := dnsRulesOf(t, tunFakeIP(m))
	require.Len(t, rs, 1)
	_, address := ruleIndices(tunFakeIP(m))
	require.Equal(t, -1, address)
}

func TestDNS_NonDirectIPRulesNeverQueryLocal(t *testing.T) {
	for name, action := range map[string]rules.Action{"block": rules.ActionBlock, "other server": rules.ActionProxy} {
		in := tunFakeIP(ipRuleModel(action, "x"))
		in.RuleOutbound = func(r *rules.Rule) string {
			if r.ServerID == "x" {
				return "proxy-x"
			}
			return ""
		}
		rs := dnsRulesOf(t, in)
		for _, r := range rs {
			require.NotEqual(t, "local", r["server"], "%s: %v", name, rs)
		}
		require.Equal(t, "fakeip", rs[0]["server"], name)
	}
}

func TestDNS_AmbiguousIPRulesNeverSelectDirectDNS(t *testing.T) {
	m := ipRuleModel(rules.ActionDirect, "")
	m.Groups = append(m.Groups, rules.Group{ID: "b", Name: "b", Enabled: true, Rules: []rules.Rule{
		{ID: "blk", Enabled: true, Action: rules.ActionBlock, Conditions: rules.Conditions{IPCIDRs: []string{"203.0.113.0/24"}}},
	}})
	rs := dnsRulesOf(t, tunFakeIP(m))
	require.Len(t, rs, 1)
	require.Equal(t, "fakeip", rs[0]["server"])
}
