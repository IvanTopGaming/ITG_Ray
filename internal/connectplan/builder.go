package connectplan

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/clashapi"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/core"
	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/geo"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/routebind"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/vless"
)

type Builder struct {
	Override   func(*config.Network)
	DataDir    string
	ConfigPath string
	Store      *rules.Store
	Geo        *geo.Manager
	Issues     *routebind.Issues
	TunName    string
	XrayPort   int
	Clash      bool
	Lookup     func(context.Context, string) (string, error)
}

type boundPlan struct {
	xray        []configgen.XrayServer
	proxies     []configgen.SingboxProxy
	tagByServer map[string]string
}

func (b *Builder) planBoundServers(ctx context.Context, model rules.Model, servers []server.Server, mainID string, bindings map[string]routebind.Binding) (boundPlan, error) {
	plan := boundPlan{tagByServer: map[string]string{}}
	lookup, portBase := b.Lookup, b.XrayPort
	byID := make(map[string]*server.Server, len(servers))
	for i := range servers {
		byID[servers[i].ID] = &servers[i]
	}
	failed := map[string]string{}
	for _, g := range model.Groups {
		if !g.Enabled {
			continue
		}
		for _, r := range g.Rules {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			if !r.Enabled || r.Action != rules.ActionProxy || r.ServerID == "" || r.ServerID == mainID {
				continue
			}
			b, ok := bindings[r.ID]
			if !ok || (b.State != routebind.StateOK && b.State != routebind.StateRebound) {
				continue
			}
			if _, done := plan.tagByServer[r.ServerID]; done {
				continue
			}
			if reason, bad := failed[r.ServerID]; bad {
				b.State, b.Reason = routebind.StateUnusable, reason
				bindings[r.ID] = b
				continue
			}
			reason := ""
			srv := byID[r.ServerID]
			var vc vless.Config
			var ip string
			if srv == nil {
				reason = "missing"
			} else {
				vc = srv.Vless
				if _, err := vc.Normalize(); err != nil {
					reason = "config"
				} else if resolved, err := lookup(ctx, vc.Address); err != nil {
					reason = "dns"
				} else if err := vc.ValidatePeer(resolved); err != nil {
					reason = "config"
				} else {
					ip = resolved
				}
			}
			if reason != "" {
				failed[r.ServerID] = reason
				b.State, b.Reason = routebind.StateUnusable, reason
				bindings[r.ID] = b
				continue
			}
			tag := configgen.ExtraTag(r.ServerID)
			port := portBase + 1 + len(plan.xray)
			plan.tagByServer[r.ServerID] = tag
			plan.xray = append(plan.xray, configgen.XrayServer{Tag: tag, Server: vc, ServerIP: ip, SocksPort: port})
			plan.proxies = append(plan.proxies, configgen.SingboxProxy{Tag: tag, Port: port})
		}
	}
	for id, b := range bindings {
		if b.State == routebind.StateOK || b.State == routebind.StateRebound {
			if reason, bad := failed[b.ServerID]; bad {
				b.State, b.Reason = routebind.StateUnusable, reason
				bindings[id] = b
			}
		}
	}
	return plan, ctx.Err()
}

func confineSourceRules(model rules.Model, servers []server.Server, bindings map[string]routebind.Binding) rules.Model {
	sourceOf := make(map[string]string, len(servers))
	for i := range servers {
		sourceOf[servers[i].ID] = servers[i].SourceID
	}
	out := rules.Model{DefaultAction: model.DefaultAction, Groups: make([]rules.Group, 0, len(model.Groups))}
	for _, g := range model.Groups {
		if !g.FromSource() {
			out.Groups = append(out.Groups, g)
			continue
		}
		kept := make([]rules.Rule, 0, len(g.Rules))
		for _, r := range g.Rules {
			if r.Action != rules.ActionProxy || (r.ServerID == "" && r.ServerName == "") {
				kept = append(kept, r)
				continue
			}
			b, ok := bindings[r.ID]
			switch {
			case !ok, b.State == routebind.StateMissing:
				continue
			case b.State == routebind.StateUnusable && b.Reason == "disabled":
				continue
			case sourceOf[r.ServerID] != g.SourceID:
				continue
			case b.State == routebind.StateUnusable:
				r.Action = rules.ActionBlock
				r.ClearServerBinding()
			}
			kept = append(kept, r)
		}
		g.Rules = kept
		out.Groups = append(out.Groups, g)
	}
	return out
}

const (
	DefaultXrayPort = 1081
	DefaultTunName  = "ITGRay-TUN"
)

func ResolvePeer(ctx context.Context, host string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return "", fmt.Errorf("lookup %q: %w", host, err)
	}
	var v6 string
	for _, ip := range ips {
		ip = ip.Unmap()
		if config.SyntheticIP(ip) || ip.IsUnspecified() || ip.IsMulticast() {
			continue
		}
		if ip.Is4() {
			return ip.String(), nil
		}
		if ip.Is6() && ip.Zone() == "" && v6 == "" {
			v6 = ip.String()
		}
	}
	if v6 != "" {
		return v6, nil
	}
	return "", fmt.Errorf("no usable transport address for server host %q", host)
}

func LoadRules(dataDir string, store *rules.Store) (rules.Model, error) {
	if store == nil {
		store = rules.NewStore(dataDir)
	}
	return store.Load()
}

func revision(cfg *config.Config, model rules.Model, servers []server.Server, mainID string, sets map[string]string) config.Revision {
	needed := map[string]bool{mainID: true}
	for _, g := range model.Groups {
		if !g.Enabled {
			continue
		}
		for _, r := range g.Rules {
			if r.Enabled && r.ServerID != "" {
				needed[r.ServerID] = true
			}
		}
	}
	identities := map[string]string{}
	for i := range servers {
		s := &servers[i]
		if needed[s.ID] {
			identities[s.ID] = config.Digest([]any{s.SourceID, s.Disabled, server.ConnectionID(s.Vless)})
		}
	}
	return config.Revision{
		Network: cfg.Network.RevisionDigest(), TUNStack: cfg.Network.TUN.Stack,
		Rules: config.Digest(model), Servers: config.Digest(identities),
		KillSwitch: config.Digest(cfg.KillSwitch), Debug: config.Digest(cfg.Debug), Geo: config.Digest(sets),
	}
}

func (b Builder) SavedRevision(servers []server.Server, mainID string) (config.Revision, error) {
	cfg, err := config.Load(b.ConfigPath)
	if err != nil {
		return config.Revision{}, err
	}
	saved, err := LoadRules(b.DataDir, b.Store)
	if err != nil {
		return config.Revision{}, err
	}
	model, bindings := routebind.Resolve(saved, servers)
	sets := map[string]string{}
	if b.Geo != nil {
		src := cfg.Network.GeoSource
		tags := configgen.GeoTags(confineSourceRules(model, servers, bindings))
		sets, err = b.Geo.CurrentPaths(geo.Source{Preset: src.Preset, CustomURL: src.CustomURL}, tags)
		if err != nil {
			sets = nil
		}
	}
	return revision(&cfg, model, servers, mainID, sets), nil
}

func (b Builder) Prepare(ctx context.Context, requested *server.Server, mode chainctl.Mode) (chainctl.Plan, error) {
	var plan chainctl.Plan
	unlock, err := datastore.Acquire(ctx, b.DataDir)
	if err != nil {
		return plan, err
	}
	cfg, err := config.Load(b.ConfigPath)
	if err != nil {
		unlock()
		return plan, fmt.Errorf("config.Load: %w", err)
	}
	saved, err := LoadRules(b.DataDir, b.Store)
	if err != nil {
		unlock()
		return plan, fmt.Errorf("load routing rules: %w", err)
	}
	servers, err := server.Load(filepath.Join(b.DataDir, "servers.json"))
	unlock()
	if err != nil {
		return plan, fmt.Errorf("load servers: %w", err)
	}
	if b.Override != nil {
		b.Override(&cfg.Network)
	}
	if err := cfg.Network.DNS.Validate(); err != nil {
		return plan, err
	}
	if cfg.KillSwitch.AlwaysOn {
		return plan, fmt.Errorf("always-on protection is unavailable; disable alwaysOn before connecting")
	}
	var srv *server.Server
	for i := range servers {
		if servers[i].ID != requested.ID {
			continue
		}
		if srv != nil {
			return plan, fmt.Errorf("duplicate server id %q", requested.ID)
		}
		srv = &servers[i]
	}
	if srv == nil {
		return plan, fmt.Errorf("server id %q not found", requested.ID)
	}
	if requested.Vless.Address != "" && (requested.SourceID != srv.SourceID || server.ConnectionID(requested.Vless) != server.ConnectionID(srv.Vless)) {
		return plan, fmt.Errorf("selected server changed during startup; retry connection")
	}
	plan.Network, plan.KillSwitch = cfg.Network, cfg.KillSwitch
	model, bindings := routebind.Resolve(saved, servers)
	plan.Revision = revision(&cfg, model, servers, srv.ID, nil)
	if mode != chainctl.ModeTUN {
		plan.Revision.TUNStack = ""
	}
	plan.Singbox, plan.Xray, err = b.build(ctx, srv, mode, &cfg, servers, model, bindings, &plan)
	return plan, err
}

func probeTargets(servers []server.Server) (targets, domains []string) {
	seen := make(map[string]bool)
	for i := range servers {
		vc := &servers[i].Vless
		host := strings.ToLower(strings.TrimSuffix(vc.Address, "."))
		if host == "" || len(host) > 253 || vc.Port == 0 {
			continue
		}
		target := net.JoinHostPort(vc.Address, strconv.Itoa(int(vc.Port)))
		if !seen[target] {
			targets = append(targets, target)
			seen[target] = true
		}
		if _, err := netip.ParseAddr(host); err != nil && !seen[host] && strings.Contains(host, ".") && !strings.HasSuffix(host, ".local") {
			domains = append(domains, host)
			seen[host] = true
		}
	}
	return targets, domains
}

func (b Builder) build(ctx context.Context, srv *server.Server, mode chainctl.Mode, cfg *config.Config, servers []server.Server, model rules.Model, bindings map[string]routebind.Binding, result *chainctl.Plan) ([]byte, []byte, error) {
	net := cfg.Network
	if b.Lookup == nil {
		b.Lookup = ResolvePeer
	}
	if srv.Disabled {
		return nil, nil, fmt.Errorf("selected server is disabled")
	}
	vc := srv.Vless
	if _, nerr := vc.Normalize(); nerr != nil {
		return nil, nil, fmt.Errorf("server %q has an incompatible config: %w", srv.Name, nerr)
	}
	logLevel := cfg.Debug.LogLevel
	serverIP, err := b.Lookup(ctx, vc.Address)
	if err != nil {
		return nil, nil, fmt.Errorf("resolve server host %q: %w", srv.Vless.Address, err)
	}
	if err := vc.ValidatePeer(serverIP); err != nil {
		return nil, nil, fmt.Errorf("server %q: %w", srv.Name, err)
	}

	model = confineSourceRules(model, servers, bindings)
	plan, err := b.planBoundServers(ctx, model, servers, srv.ID, bindings)
	if err != nil {
		return nil, nil, err
	}
	model = confineSourceRules(model, servers, bindings)
	for gi := range model.Groups {
		g := &model.Groups[gi]
		for ri := range g.Rules {
			r := &g.Rules[ri]
			if r.Action != rules.ActionProxy {
				continue
			}
			if r.ServerID == "" && r.ServerName == "" {
				if g.FromSource() && g.SourceID != srv.SourceID {
					r.Enabled = false
				}
				continue
			}
			b := bindings[r.ID]
			if (b.State != routebind.StateOK && b.State != routebind.StateRebound) ||
				(r.ServerID != srv.ID && plan.tagByServer[r.ServerID] == "") {
				r.Action = rules.ActionBlock
				r.ClearServerBinding()
			}
		}
	}
	var clash *configgen.ClashAPI
	if b.Clash {
		secret, err := clashapi.LoadOrCreateSecret(b.DataDir)
		if err != nil {
			return nil, nil, err
		}
		clash = &configgen.ClashAPI{Port: configgen.ClashAPIPort, Secret: secret}
	}
	outboundFor := func(r *rules.Rule) string { return plan.tagByServer[r.ServerID] }
	geoSets := map[string]string{}
	if tags := configgen.GeoTags(model); len(tags) > 0 && b.Geo != nil {
		geoSets, err = b.Geo.Resolve(ctx, geo.Source{
			Preset:    net.GeoSource.Preset,
			CustomURL: net.GeoSource.CustomURL,
		}, tags)
		if err != nil {
			return nil, nil, fmt.Errorf("geo resolve: %w", err)
		}
	}

	result.Revision.Geo = config.Digest(geoSets)
	sbInput := configgen.SingboxInput{
		SocksInboundPort: net.SysProxy.SOCKSPort,
		HTTPInboundPort:  net.SysProxy.HTTPPort,
		XraySOCKSHost:    "127.0.0.1",
		XraySOCKSPort:    b.XrayPort,
		DNSUpstreams:     chainctl.ResolveDNS(net.DNS),
		AllowLAN:         net.AllowLAN,
		IPv6Strategy:     chainctl.MapIPv6Strategy(net.IPv6Mode),
		GeoRuleSets:      geoSets,
		Rules:            model,
		LogLevel:         logLevel,
		ExtraProxies:     plan.proxies,
		RuleOutbound:     outboundFor,
		ClashAPI:         clash,
		MarkRules:        true,
	}
	if net.DNS.Mode == "custom" {
		sbInput.DirectDNS = net.DNS.Servers[0]
	}
	preparePeer := func(tag string, vc *vless.Config, ip *string) {
		host := strings.ToLower(strings.TrimSuffix(vc.Address, "."))
		addr, err := netip.ParseAddr(*ip)
		if err != nil || !addr.IsGlobalUnicast() || addr.IsPrivate() || config.SyntheticIP(addr) || !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") {
			return
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return
		}
		if mode == chainctl.ModeSysProxy {
			*ip = ""
			return
		}
		if b.Clash {
			if result.PeerDomains == nil {
				result.PeerDomains = make(map[string]string)
			}
			result.PeerDomains[tag] = host
			sbInput.PeerDomains = append(sbInput.PeerDomains, host)
		}
	}
	preparePeer("proxy", &vc, &serverIP)
	for i := range plan.xray {
		x := &plan.xray[i]
		preparePeer(x.Tag, &x.Server, &x.ServerIP)
	}
	transportDomains := sbInput.PeerDomains
	switch mode {
	case chainctl.ModeTUN:
		if b.Clash {
			result.ProbeTargets, sbInput.PeerDomains = probeTargets(servers)
		}
		sbInput.Mode = configgen.ModeTun
		sbInput.FakeIP = true
		sbInput.TunName = b.TunName
		sbInput.TunIPv4 = net.TUN.IPv4CIDR
		sbInput.TunStack = net.TUN.Stack
		sbInput.TunIPv6 = chainctl.TunIPv6OrDefault(net.TUN.IPv6CIDR)
		sbInput.FakeIPv6Range = chainctl.FakeIPv6Range(net.IPv6Mode)
		sbInput.MTU = chainctl.ClampMTU(net.TUN.MTU)
	case chainctl.ModeSysProxy:
		sbInput.Mode = configgen.ModeSysProxy
	default:
		return nil, nil, fmt.Errorf("buildConfigs: unknown mode %q", mode)
	}

	sb, err := configgen.BuildSingbox(&sbInput)
	if err != nil {
		return nil, nil, fmt.Errorf("BuildSingbox: %w", err)
	}
	xr, err := configgen.BuildXray(&configgen.XrayInput{
		Server:    vc,
		ServerIP:  serverIP,
		SocksPort: b.XrayPort,
		Extra:     plan.xray,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("BuildXray: %w", err)
	}
	if len(result.ProbeTargets) > 0 {
		const requestReserve = 16 << 10
		targets, err := json.Marshal(result.ProbeTargets)
		if err != nil {
			return nil, nil, err
		}
		if len(sb)+len(xr)+len(targets)+requestReserve > protocol.MaxFrame {
			result.ProbeTargets, _ = probeTargets([]server.Server{*srv})
			sbInput.PeerDomains = transportDomains
			sb, err = configgen.BuildSingbox(&sbInput)
			if err != nil {
				return nil, nil, fmt.Errorf("BuildSingbox: %w", err)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if err := core.NewManager().DryValidate(ctx, sb, xr); err != nil {
		return nil, nil, fmt.Errorf("validate connection plan: %w", err)
	}
	b.Issues.Set(bindings)
	return sb, xr, nil
}
