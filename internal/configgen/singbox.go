// Package configgen generates sing-box and xray JSON from the single UI model.
package configgen

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/netip"
	"reflect"
	"strings"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/rules"
)

// Mode selects the sing-box inbound shape.
type Mode string

const (
	// ModeSysProxy is the default — sing-box exposes a mixed HTTP+SOCKS5
	// inbound on a loopback port that user apps target via the Windows
	// "system proxy" registry knob.
	ModeSysProxy Mode = ""
	// ModeTun attaches sing-box to an externally-created WinTUN adapter
	// by interface name. The Helper has already created the adapter,
	// configured its IPv4 and routes, and (optionally) overridden DNS.
	ModeTun Mode = "tun"
)

// SingboxInput collects everything BuildSingbox needs to emit a sing-box config.
// TunName and TunIPv4 are only consumed when Mode == ModeTun.
type SingboxProxy struct {
	Tag  string
	Port int
}

type ClashAPI struct {
	Port   int
	Secret string
}

type SingboxInput struct {
	Mode Mode
	// SocksInboundPort / HTTPInboundPort are the loopback proxy listeners.
	// In ModeSysProxy they are the only inbounds; in ModeTun they are added
	// alongside the TUN inbound so apps pointed at an explicit proxy still
	// have somewhere to connect. 0 → that listener is omitted.
	SocksInboundPort int
	HTTPInboundPort  int
	TunName          string
	TunStack         string
	TunIPv4          string
	MTU              int // Tier 2b: TUN interface MTU; 0 → OS default
	XraySOCKSHost    string
	XraySOCKSPort    int
	Rules            rules.Model
	DNSUpstreams     []string
	DirectDNS        string
	PeerDomains      []string
	AllowLAN         bool   // Tier 2b: prepend LAN-bypass rule
	IPv6Strategy     string // Tier 2b: dns.strategy override
	// TunIPv6, when non-empty and Mode==ModeTun, is appended to the TUN
	// inbound "address" so auto_route captures ::/0. Empty ⇒ v4-only TUN
	// (byte-identical to pre-IPv6 output).
	TunIPv6 string
	// FakeIPv6Range, when non-empty and Mode==ModeTun with FakeIP, is the
	// fakeip server "inet6_range" so AAAA queries get synthetic v6. Empty ⇒
	// no v6 fake-IP (the "disabled" mode: v6 is captured but not tunnelled).
	FakeIPv6Range string
	FakeIP        bool
	// LogLevel sets the sing-box log block's "level". Valid sing-box
	// values: trace|debug|info|warn|error|fatal|panic. Empty → "info".
	LogLevel string
	// GeoRuleSets maps each referenced geo rule_set tag (e.g. "geosite-ru")
	// to the absolute path of a pre-downloaded .srs file. The bridge fills
	// this in before BuildSingbox so sing-box loads rule-sets locally with
	// no network at startup. Empty → no geo rules referenced.
	GeoRuleSets map[string]string

	ExtraProxies []SingboxProxy
	RuleOutbound func(r *rules.Rule) string
	ClashAPI     *ClashAPI
	MarkRules    bool
}

// logLevelOrDefault returns a valid sing-box log level, defaulting to
// "info" for empty/unknown values so a stale setting can never produce an
// invalid config the library rejects.
func logLevelOrDefault(level string) string {
	switch level {
	case "trace", "debug", "info", "warn", "error", "fatal", "panic":
		return level
	default:
		return "info"
	}
}

const localGeoResolver = "8.8.8.8"
const FakeIPv4Range = config.FakeIPv4Range
const FakeIPv6Range = config.FakeIPv6Range
const FakeIPTTL = 5

func buildDNSBlock(in *SingboxInput, upstream, direct string) map[string]any {
	dot := func(tag, server, detour string) map[string]any {
		return map[string]any{"tag": tag, "type": "tls", "server": server, "server_port": 853, "detour": detour}
	}
	strategy := in.IPv6Strategy
	if strategy == "" {
		strategy = "prefer_ipv4"
	}
	if in.Mode == ModeTun && in.FakeIP {
		fakeipServer := map[string]any{"tag": "fakeip", "type": "fakeip", "inet4_range": FakeIPv4Range}
		if in.FakeIPv6Range != "" {
			fakeipServer["inet6_range"] = in.FakeIPv6Range
		}
		return map[string]any{
			"servers": []map[string]any{
				dot("remote", upstream, "proxy"),
				fakeipServer,
				dot("local", direct, "direct"),
			},
			"rules": fakeIPDNSRules(in),
			// No independent_cache: sing-box 1.14 deprecated it (removal in
			// 1.16) because the DNS cache is now always keyed per transport,
			// which is the isolation FakeIP needs.
			"final":    "remote",
			"strategy": strategy,
		}
	}
	return map[string]any{
		"servers": []map[string]any{
			dot("default", upstream, "proxy"),
			dot("local", direct, "direct"),
		},
		"final":    "default",
		"strategy": strategy,
	}
}

func fakeIPDNSRules(in *SingboxInput) []map[string]any {
	var out []map[string]any
	if len(in.PeerDomains) > 0 {
		out = append(out, map[string]any{
			"inbound": []string{""}, "domain": in.PeerDomains, "query_type": []string{"A", "AAAA"}, "server": "local",
		})
	}
	if in.FakeIPv6Range == "" && in.TunIPv6 != "" {
		return append(out,
			map[string]any{"query_type": []string{"AAAA"}, "action": "predefined", "rcode": "NOERROR"},
			map[string]any{"query_type": []string{"A"}, "server": "fakeip", "rewrite_ttl": FakeIPTTL},
		)
	}
	return append(out, map[string]any{"query_type": []string{"A", "AAAA"}, "server": "fakeip", "rewrite_ttl": FakeIPTTL})
}

func ruleIndices(in *SingboxInput) (lan, address int) {
	lan, address = -1, -1
	safety := rules.DefaultModel().Groups[0].Rules[0]
	index := 0
	for gi := range in.Rules.Groups {
		g := &in.Rules.Groups[gi]
		if !g.Enabled {
			continue
		}
		for ri := range g.Rules {
			r := &g.Rules[ri]
			if !r.Enabled {
				continue
			}
			if g.ID == "safety" && g.Locked && r.ID == safety.ID && r.Action == safety.Action && reflect.DeepEqual(r.Conditions, safety.Conditions) {
				lan = index
			} else if address < 0 {
				if len(r.Conditions.IPCIDRs) > 0 {
					address = index
				}
				for _, geo := range r.Conditions.Geo {
					if strings.HasPrefix(geo, "geoip:") {
						address = index
					}
				}
			}
			index++
		}
	}
	return lan, address
}

// defaultDomainResolverFor picks the server tag that route.default_domain_resolver
// should reference. In 1.12+ this field is mandatory-warned; in 1.14 it
// becomes hard-required. We point it at the upstream resolver so any
// outbound that needs domain resolution (or any DNS query that doesn't
// match a rule) routes through the proxy-detoured server in TUN+FakeIP
// mode, or the plain default server otherwise.
func defaultDomainResolverFor(in *SingboxInput) string {
	if in.Mode == ModeTun && in.FakeIP {
		return "remote"
	}
	return "default"
}

// GeoTags compiles the model and returns the deduped geo rule_set tags
// (those prefixed geosite-/geoip-) referenced by its enabled rules, so the
// bridge knows which .srs files to pre-download. Returns nil on compile or
// unmarshal error.
func GeoTags(m rules.Model) []string {
	raw, err := rules.Compile(m)
	if err != nil {
		return nil
	}
	var route map[string]any
	if err := json.Unmarshal(raw, &route); err != nil {
		return nil
	}
	all := collectRuleSetTags(route)
	tags := make([]string, 0, len(all))
	for _, t := range all {
		if strings.HasPrefix(t, "geosite-") || strings.HasPrefix(t, "geoip-") {
			tags = append(tags, t)
		}
	}
	return tags
}

// collectRuleSetTags returns the deduped set of rule_set tags referenced by
// the route's rules, preserving first-seen order.
func collectRuleSetTags(route map[string]any) []string {
	var rules []any
	switch rs := route["rules"].(type) {
	case []any:
		rules = rs
	case []map[string]any:
		for _, m := range rs {
			rules = append(rules, m)
		}
	}
	seen := map[string]bool{}
	var tags []string
	appendTag := func(s string) {
		if !seen[s] {
			seen[s] = true
			tags = append(tags, s)
		}
	}
	var walk func(r any)
	walk = func(r any) {
		m, ok := r.(map[string]any)
		if !ok {
			return
		}
		if nested, ok := m["rules"].([]any); ok {
			for _, n := range nested {
				walk(n)
			}
		}
		switch v := m["rule_set"].(type) {
		case []any:
			for _, t := range v {
				if s, ok := t.(string); ok {
					appendTag(s)
				}
			}
		case []string:
			for _, s := range v {
				appendTag(s)
			}
		}
	}
	for _, r := range rules {
		walk(r)
	}
	return tags
}

var lanBypassCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"127.0.0.0/8",
	"fc00::/7",
	"fe80::/10",
	"224.0.0.0/4",
}

// lanBypassRule returns the {ip_cidr, outbound:"direct"} rule that drops
// LAN-bound traffic out of the proxy path.
func lanBypassRule() map[string]any {
	cidrs := make([]any, len(lanBypassCIDRs))
	for i, s := range lanBypassCIDRs {
		cidrs[i] = s
	}
	return map[string]any{"ip_cidr": cidrs, "outbound": "direct"}
}

func applyRouting(route map[string]any, in *SingboxInput) {
	user, _ := route["rules"].([]any)
	ordered := make([]any, 0, len(user)+8)
	if in.Mode == ModeTun {
		ordered = append(ordered, map[string]any{
			"inbound": "in-tun", "network": []string{"tcp", "udp"}, "port": 53, "action": "hijack-dns",
		})
	}
	ordered = append(ordered, map[string]any{"action": "sniff"})
	if in.Mode == ModeTun {
		route["auto_detect_interface"] = true
		ordered = append(ordered, map[string]any{"protocol": "dns", "action": "hijack-dns"})
	}
	if in.IPv6Strategy == "ipv4_only" || (in.Mode == ModeTun && in.TunIPv6 != "" && in.FakeIPv6Range == "") {
		ordered = append(ordered, map[string]any{
			"type": "logical", "mode": "and", "action": "reject",
			"rules": []map[string]any{
				{"ip_cidr": []string{"::/0"}},
				{"ip_cidr": []string{"::1/128", "fc00::/7", "fe80::/10"}, "invert": true},
			},
		})
	}
	lan, address := ruleIndices(in)
	if lan >= 0 {
		if in.AllowLAN {
			ordered = append(ordered, user[lan])
		}
		user = append(user[:lan], user[lan+1:]...)
		if address > lan {
			address--
		}
	} else if in.AllowLAN {
		ordered = append(ordered, lanBypassRule())
	}
	if in.ClashAPI != nil {
		ordered = append(ordered,
			map[string]any{"clash_mode": "Direct", "outbound": "direct"},
			map[string]any{"clash_mode": "Global", "outbound": "proxy"})
	}
	if address >= 0 {
		ordered = append(ordered, user[:address]...)
		user = user[address:]
		resolver := map[string]any{"action": "resolve", "server": defaultDomainResolverFor(in)}
		if in.IPv6Strategy != "" {
			resolver["strategy"] = in.IPv6Strategy
		}
		ordered = append(ordered, resolver)
	}
	route["rules"] = append(ordered, user...)
}

func validateTunPrefix(cidr, pool string, ipv4 bool) error {
	p, err := netip.ParsePrefix(cidr)
	if err != nil || p.Addr().Is4() != ipv4 || p.Addr().Is4In6() || !p.Addr().IsGlobalUnicast() || !p.Contains(p.Addr().Next()) {
		return fmt.Errorf("invalid TUN subnet or no room for DNS: %q", cidr)
	}
	if pool != "" {
		fake, err := netip.ParsePrefix(pool)
		if err != nil || fake.Addr().Is4() != ipv4 || p.Overlaps(fake) {
			return fmt.Errorf("invalid FakeIP pool %q for TUN subnet %q", pool, cidr)
		}
	}
	return nil
}

func validateListeners(in *SingboxInput) error {
	seen := map[int]string{}
	add := func(port int, name string) error {
		if port < 1 || port > 65535 {
			return fmt.Errorf("%s: invalid port %d", name, port)
		}
		if owner, ok := seen[port]; ok {
			return fmt.Errorf("port %d used by both %s and %s", port, owner, name)
		}
		seen[port] = name
		return nil
	}
	if err := add(in.XraySOCKSPort, "Xray SOCKS"); err != nil {
		return err
	}
	if err := add(XrayAPIPort, "Xray API"); err != nil {
		return err
	}
	if in.ClashAPI != nil {
		if err := add(in.ClashAPI.Port, "Clash API"); err != nil {
			return err
		}
	}
	if in.SocksInboundPort != 0 || in.Mode == ModeSysProxy {
		if err := add(in.SocksInboundPort, "SOCKS"); err != nil {
			return err
		}
	}
	if in.HTTPInboundPort != 0 && in.HTTPInboundPort != in.SocksInboundPort {
		if err := add(in.HTTPInboundPort, "HTTP"); err != nil {
			return err
		}
	}
	for _, p := range in.ExtraProxies {
		if err := add(p.Port, p.Tag); err != nil {
			return err
		}
	}
	return nil
}

func BuildSingbox(in *SingboxInput) ([]byte, error) {
	if err := validateListeners(in); err != nil {
		return nil, err
	}
	if in.Mode == ModeTun && in.TunName == "" {
		return nil, fmt.Errorf("TUN name required")
	}
	ruleBytes, err := rules.CompileOpts(in.Rules, rules.CompileOptions{OutboundFor: in.RuleOutbound, Mark: in.MarkRules})
	if err != nil {
		slog.Error("singbox build failed", slog.String("scope", "configgen"),
			slog.String("stage", "compile rules"), slog.String("err", err.Error()))
		return nil, err
	}
	var route map[string]any
	if err := json.Unmarshal(ruleBytes, &route); err != nil {
		slog.Error("singbox build failed", slog.String("scope", "configgen"),
			slog.String("stage", "unmarshal route"), slog.String("err", err.Error()))
		return nil, err
	}

	applyRouting(route, in)

	upstream, direct := "1.1.1.1", localGeoResolver
	if len(in.DNSUpstreams) > 1 {
		return nil, fmt.Errorf("expected a single DNS-over-TLS server")
	}
	if len(in.DNSUpstreams) == 1 {
		upstream = in.DNSUpstreams[0]
	}
	if in.DirectDNS != "" {
		direct = in.DirectDNS
	}
	for _, text := range []string{upstream, direct} {
		if err := (config.DNS{Mode: "custom", Servers: []string{text}}).Validate(); err != nil {
			return nil, fmt.Errorf("invalid DNS-over-TLS server IP: %w", err)
		}
	}

	// 1.12+ schema requires route.default_domain_resolver (or per-outbound
	// domain_resolver) — the legacy {outbound:any, server:remote} DNS rule
	// is deprecated. Without this, sing-box logs a WARN and outbounds that
	// dial domain names fall back to system DNS, which can leak.
	route["default_domain_resolver"] = defaultDomainResolverFor(in)

	var inbound map[string]any
	switch in.Mode {
	case ModeTun:
		v4 := in.TunIPv4
		if v4 == "198.18.0.1/15" {
			v4 = "198.18.0.1/30"
		}
		var pool4, pool6 string
		if in.FakeIP {
			pool4, pool6 = FakeIPv4Range, in.FakeIPv6Range
			if pool6 == "" {
				pool6 = FakeIPv6Range
			}
		}
		if err := validateTunPrefix(v4, pool4, true); err != nil {
			return nil, err
		}
		address := []string{v4}
		if in.TunIPv6 != "" {
			if err := validateTunPrefix(in.TunIPv6, pool6, false); err != nil {
				return nil, err
			}
			address = append(address, in.TunIPv6)
		}
		// Sniffing is configured via the route-rule action prepended above
		// (sing-box 1.13 removed legacy per-inbound sniff fields).
		inbound = map[string]any{
			"type":           "tun",
			"tag":            "in-tun",
			"interface_name": in.TunName,
			"stack":          config.NormalizeTUNStack(in.TunStack),
			"address":        address,
			"auto_route":     true,
			"strict_route":   false,
		}
		if in.MTU > 0 {
			inbound["mtu"] = in.MTU
		}
	default:
		// Note: legacy inbound `sniff` / `sniff_override_destination` fields
		// were removed in sing-box 1.13; sniffing is now a route-rule action
		// (see sniffRule prepended above), so we deliberately omit them here.
		inbound = map[string]any{
			"type":        "mixed",
			"tag":         "in-local",
			"listen":      "127.0.0.1",
			"listen_port": in.SocksInboundPort,
		}
	}

	doc := map[string]any{
		"log": map[string]any{"level": logLevelOrDefault(in.LogLevel), "timestamp": true},
		"dns": buildDNSBlock(in, upstream, direct),
		"outbounds": []map[string]any{
			{
				"type":        "socks",
				"tag":         "proxy",
				"server":      in.XraySOCKSHost,
				"server_port": in.XraySOCKSPort,
				"version":     "5",
			},
			{"type": "direct", "tag": "direct", "domain_resolver": "local"},
		},
		"route": route,
	}
	if in.MarkRules {
		route["find_process"] = true
	}
	if len(in.ExtraProxies) > 0 {
		outbounds := doc["outbounds"].([]map[string]any)
		for _, p := range in.ExtraProxies {
			outbounds = append(outbounds, map[string]any{
				"type":        "socks",
				"tag":         p.Tag,
				"server":      in.XraySOCKSHost,
				"server_port": p.Port,
				"version":     "5",
			})
		}
		doc["outbounds"] = outbounds
	}
	if in.ClashAPI != nil {
		doc["experimental"] = map[string]any{
			"clash_api": map[string]any{
				"external_controller": fmt.Sprintf("127.0.0.1:%d", in.ClashAPI.Port),
				"secret":              in.ClashAPI.Secret,
				"default_mode":        "Rule",
			},
		}
	}
	if tags := collectRuleSetTags(route); len(tags) > 0 {
		decls := make([]map[string]any, 0, len(tags))
		for _, tag := range tags {
			path, ok := in.GeoRuleSets[tag]
			if !ok {
				slog.Error("singbox build failed", slog.String("scope", "configgen"),
					slog.String("reason", "missing rule_set srs path"), slog.String("tag", tag))
				return nil, fmt.Errorf("BuildSingbox: no local .srs path for rule_set tag %q", tag)
			}
			decls = append(decls, map[string]any{
				"tag":    tag,
				"type":   "local",
				"format": "binary",
				"path":   path,
			})
		}
		route["rule_set"] = decls
	}
	inbounds := buildInbounds(in, inbound)
	doc["inbounds"] = inbounds
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	ruleSetCount := 0
	if rs, ok := route["rule_set"].([]map[string]any); ok {
		ruleSetCount = len(rs)
	}
	slog.Debug("singbox config built", slog.String("scope", "configgen"),
		slog.Int("bytes", len(out)), slog.Int("rule_sets", ruleSetCount))
	return out, nil
}

// localProxyInbounds emits loopback socks/http listeners for the given ports.
// A zero port means "not wanted" and yields no inbound for that protocol.
func localProxyInbounds(socksPort, httpPort int) []map[string]any {
	var out []map[string]any
	if socksPort > 0 && socksPort == httpPort {
		return []map[string]any{{"type": "mixed", "tag": "in-local", "listen": "127.0.0.1", "listen_port": socksPort}}
	}
	if socksPort > 0 {
		out = append(out, map[string]any{
			"type":        "socks",
			"tag":         "in-socks",
			"listen":      "127.0.0.1",
			"listen_port": socksPort,
		})
	}
	if httpPort > 0 && httpPort != socksPort {
		out = append(out, map[string]any{
			"type":        "http",
			"tag":         "in-http",
			"listen":      "127.0.0.1",
			"listen_port": httpPort,
		})
	}
	return out
}

// buildInbounds selects the inbound list for the mode. `primary` is the
// mode-specific inbound already assembled by the caller (tun, or the mixed
// loopback listener for sysproxy).
func buildInbounds(in *SingboxInput, primary map[string]any) []map[string]any {
	var inbounds []map[string]any
	switch in.Mode {
	case ModeTun:
		// TUN captures traffic transparently, but apps that are configured
		// to reach the internet through an explicit proxy (and anything the
		// TUN cannot capture) still need a loopback endpoint to target. Only
		// emitted when the caller supplies ports, so configs that leave them
		// at zero stay byte-identical to the TUN-only shape.
		inbounds = []map[string]any{primary}
		inbounds = append(inbounds, localProxyInbounds(in.SocksInboundPort, in.HTTPInboundPort)...)
	case ModeSysProxy:
		if in.HTTPInboundPort > 0 && in.HTTPInboundPort != in.SocksInboundPort {
			inbounds = localProxyInbounds(in.SocksInboundPort, in.HTTPInboundPort)
		} else {
			if in.HTTPInboundPort > 0 && in.HTTPInboundPort == in.SocksInboundPort {
				slog.Warn("configgen: SocksInboundPort==HTTPInboundPort, falling back to single mixed inbound",
					slog.String("scope", "configgen.singbox"),
					slog.Int("port", in.SocksInboundPort))
			}
			inbounds = []map[string]any{primary} // mixed fallback
		}
	default:
		inbounds = []map[string]any{primary}
	}
	return inbounds
}
