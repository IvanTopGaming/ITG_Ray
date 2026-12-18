package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/helper/xrayapi"
)

type transportRoute struct {
	prefix netip.Prefix
	metric uint64
	name   string
}

func bestTransport(routes []transportRoute, ip netip.Addr, current string) string {
	var best transportRoute
	for _, r := range routes {
		if !r.prefix.Contains(ip) {
			continue
		}
		if r.prefix.Bits() > best.prefix.Bits() || r.prefix.Bits() == best.prefix.Bits() && (r.metric < best.metric || r.metric == best.metric && r.name == current) {
			best = r
		}
	}
	return best.name
}

type peerResolver struct {
	client   *http.Client
	secret   string
	strategy string
}

func (r peerResolver) lookup(ctx context.Context, host, kind string) ([]netip.Addr, error) {
	if r.secret == "" {
		return nil, errors.New("missing Clash credentials")
	}
	u := fmt.Sprintf("http://127.0.0.1:%d/dns/query?name=%s&type=%s", configgen.ClashAPIPort, url.QueryEscape(host), kind)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+r.secret)
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("peer DNS request failed")
	}
	var msg struct {
		Status int
		TC     bool
		Answer []struct {
			Type int
			Data string
		}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<10)).Decode(&msg); err != nil {
		return nil, err
	}
	if msg.Status != 0 || msg.TC {
		return nil, errors.New("incomplete peer DNS answer")
	}
	var ips []netip.Addr
	for _, rr := range msg.Answer {
		if (kind == "A" && rr.Type != 1) || (kind == "AAAA" && rr.Type != 28) {
			continue
		}
		ip, err := netip.ParseAddr(rr.Data)
		if err != nil || ip.Zone() != "" || ip.Is4In6() || ip.Is4() != (kind == "A") || !ip.IsGlobalUnicast() || ip.IsPrivate() || config.SyntheticIP(ip) {
			continue
		}
		ips = append(ips, ip)
	}
	return ips, nil
}

func (r peerResolver) resolve(ctx context.Context, domains map[string]string) map[string][]netip.Addr {
	var mu sync.Mutex
	answers := make(map[string][]netip.Addr)
	var wg sync.WaitGroup
	sem := make(chan struct{}, 6)
	seen := map[string]bool{}
	for _, name := range domains {
		if seen[name] {
			continue
		}
		seen[name] = true
		select {
		case <-ctx.Done():
			wg.Wait()
			return answers
		case sem <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-sem }()
			ips, err := r.lookup(ctx, name, "A")
			if err != nil {
				return
			}
			v6, err := r.lookup(ctx, name, "AAAA")
			if err != nil {
				return
			}
			mu.Lock()
			answers[name] = append(ips, v6...)
			mu.Unlock()
		})
	}
	wg.Wait()
	return answers
}

type peerActivity struct {
	xrayapi.PeerTraffic
	stalled int
}

type peerMonitor struct {
	domains  map[string]string
	pending  map[string]netip.Addr
	activity map[string]peerActivity
	routes   func() ([]transportRoute, error)
	routable func(netip.Addr) bool
}

func (p *peerMonitor) observe(traffic map[string]xrayapi.PeerTraffic) {
	next := make(map[string]peerActivity, len(traffic))
	for tag, sample := range traffic {
		current := peerActivity{PeerTraffic: sample}
		if prev, ok := p.activity[tag]; ok && sample.Inbound > prev.Inbound && sample.Sent == prev.Sent && sample.Received == prev.Received {
			current.stalled = prev.stalled + 1
		}
		next[tag] = current
	}
	p.activity = next
}

func (p *peerMonitor) update(raw json.RawMessage, answers map[string][]netip.Addr) (json.RawMessage, bool, error) {
	var routes []transportRoute
	if p.routes != nil {
		var err error
		routes, err = p.routes()
		if err != nil {
			return nil, false, err
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, false, err
	}
	if p.pending == nil {
		p.pending = make(map[string]netip.Addr)
	}
	outbounds, _ := doc["outbounds"].([]any)
	changed := false
	for _, entry := range outbounds {
		out, _ := entry.(map[string]any)
		tag, _ := out["tag"].(string)
		settings, _ := out["settings"].(map[string]any)
		endpoints, _ := settings["vnext"].([]any)
		if len(endpoints) != 1 {
			return nil, false, errors.New("invalid peer configuration")
		}
		endpoint, _ := endpoints[0].(map[string]any)
		host, _ := endpoint["address"].(string)
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return nil, false, err
		}
		stream, _ := out["streamSettings"].(map[string]any)
		opts, _ := stream["sockopt"].(map[string]any)
		if opts == nil {
			return nil, false, errors.New("missing transport binding")
		}
		current, _ := opts["interface"].(string)
		next := ip
		ips := answers[p.domains[tag]]
		usable := func(addr netip.Addr) bool {
			if p.routable != nil {
				return p.routable(addr)
			}
			return p.routes == nil || bestTransport(routes, addr, current) != ""
		}
		index := slices.Index(ips, ip)
		if len(ips) == 0 || index >= 0 && usable(ip) && p.activity[tag].stalled < 2 {
			delete(p.pending, tag)
		} else {
			candidate := p.pending[tag]
			delete(p.pending, tag)
			if candidate != ip && slices.Contains(ips, candidate) && usable(candidate) {
				next = candidate
			} else {
				for i := range ips {
					candidate := ips[(index+1+i)%len(ips)]
					if candidate != ip && usable(candidate) {
						p.pending[tag] = candidate
						break
					}
				}
			}
		}
		if p.routes != nil {
			name := bestTransport(routes, next, current)
			if name == "" {
				continue
			}
			if name != current {
				opts["interface"] = name
				changed = true
			}
		}
		if next != ip {
			endpoint["address"] = next.String()
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	p.activity = nil
	data, err := json.Marshal(doc)
	return data, true, err
}

func newPeerResolver(a *StartChainArgs) peerResolver {
	var sb struct {
		DNS struct {
			Strategy string `json:"strategy"`
		} `json:"dns"`
		Experimental struct {
			API struct {
				Secret string `json:"secret"`
			} `json:"clash_api"`
		} `json:"experimental"`
	}
	_ = json.Unmarshal(a.SingboxConfig, &sb)
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return peerResolver{client: client, secret: sb.Experimental.API.Secret, strategy: sb.DNS.Strategy}
}

func (p *peerMonitor) run(ctx context.Context, a *StartChainArgs, updates chan<- json.RawMessage) {
	resolver := newPeerResolver(a)
	defer resolver.client.CloseIdleConnections()
	stats := xrayapi.New(fmt.Sprintf("127.0.0.1:%d", configgen.XrayAPIPort))
	defer func() { _ = stats.Close() }()
	raw := a.XrayConfig
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		query, cancel := context.WithTimeout(ctx, 8*time.Second)
		answers := resolver.resolve(query, p.domains)
		var traffic map[string]xrayapi.PeerTraffic
		for _, ips := range answers {
			if len(ips) > 1 {
				check, stop := context.WithTimeout(query, time.Second)
				traffic, _ = stats.PeerCounters(check, p.domains)
				stop()
				break
			}
		}
		p.observe(traffic)
		cancel()
		if ctx.Err() != nil {
			return
		}
		next, changed, err := p.update(raw, answers)
		if err != nil || len(answers) < len(p.domains) {
			slog.Debug("transport refresh incomplete", "scope", "helper")
		}
		if err != nil || !changed {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case updates <- next:
			raw = next
		}
	}
}

type coreWatch struct {
	args     StartChainArgs
	sb       *supervisor.Child
	xr       **supervisor.Child
	exe, dir string
	active   func() bool
	onExit   func()
	routes   func() ([]transportRoute, error)
	routable func(netip.Addr) bool
}

func (w *coreWatch) run(parent context.Context) {
	chainMu.Lock()
	if !w.active() {
		chainMu.Unlock()
		return
	}
	child := *w.xr
	chainMu.Unlock()
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	updates := make(chan json.RawMessage)
	if w.args.Mode == "tun" && (len(w.args.PeerDomains) > 0 || w.routes != nil) {
		monitor := peerMonitor{domains: w.args.PeerDomains, routes: w.routes, routable: w.routable}
		go monitor.run(ctx, &w.args, updates)
	}
	w.watch(ctx, child, updates)
}

func (w *coreWatch) watch(ctx context.Context, child *supervisor.Child, updates <-chan json.RawMessage) {
	for {
		var raw json.RawMessage
		select {
		case <-ctx.Done():
			return
		case <-w.sb.Done():
		case <-child.Done():
		case raw = <-updates:
		}
		chainMu.Lock()
		if ctx.Err() != nil || !w.active() || *w.xr != child {
			chainMu.Unlock()
			return
		}
		if raw != nil {
			select {
			case <-w.sb.Done():
				raw = nil
			case <-child.Done():
				raw = nil
			default:
			}
		}
		if raw != nil {
			path := filepath.Join(w.dir, "xray.json")
			if err := config.WriteAtomic(path, sanitizeCoreConfig("xray", raw, w.dir), 0o600); err != nil {
				slog.Error("cannot write updated transport configuration", "scope", "helper")
			} else if err := child.Stop(time.Second); err == nil {
				replacement, err := supervisor.Spawn("xray", w.exe, []string{"-c", path}, filepath.Join(w.dir, "xray.log"))
				if err == nil {
					*w.xr, child = replacement, replacement
					check, stop := context.WithTimeout(ctx, 3*time.Second)
					err = awaitChain(check, w.sb, child, &w.args)
					stop()
					if err == nil {
						chainMu.Unlock()
						slog.Info("transport addresses or interfaces updated", "scope", "helper")
						continue
					}
				}
			}
		}
		slog.Warn("core exited or transport restart failed", "scope", "helper")
		w.onExit()
		chainMu.Unlock()
		return
	}
}
