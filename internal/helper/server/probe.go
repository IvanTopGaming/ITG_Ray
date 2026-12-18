package server

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/sagernet/sing/common/control"
)

type probeSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	targets  map[string]bool
	resolver peerResolver
	dial     func(context.Context, netip.AddrPort) (time.Duration, error)
	slots    chan struct{}
	wg       sync.WaitGroup
}

func newProbeSession(a *StartChainArgs, dial func(context.Context, netip.AddrPort) (time.Duration, error)) *probeSession {
	ctx, cancel := context.WithCancel(context.Background())
	targets := make(map[string]bool, len(a.ProbeTargets))
	for _, addr := range a.ProbeTargets {
		targets[addr] = true
	}
	return &probeSession{ctx: ctx, cancel: cancel, targets: targets, resolver: newPeerResolver(a), dial: dial, slots: make(chan struct{}, 16)}
}

func (p *probeSession) stop() {
	if p != nil {
		p.cancel()
		p.wg.Wait()
		p.resolver.client.CloseIdleConnections()
	}
}

var errProbeUnavailable = errors.New("direct latency probe unavailable for this session")
var sharedIPv4 = netip.MustParsePrefix("100.64.0.0/10")

func ProbeLatency(ctx context.Context, raw json.RawMessage) (json.RawMessage, error) {
	var req protocol.ProbeRequest
	if json.Unmarshal(raw, &req) != nil || req.SessionID == "" || len(req.Address) > 261 {
		return nil, errProbeUnavailable
	}
	chainMu.Lock()
	p := activeProbes(req.SessionID)
	if p != nil {
		p.wg.Add(1)
	}
	chainMu.Unlock()
	if p == nil {
		return nil, errProbeUnavailable
	}
	defer p.wg.Done()
	if !p.targets[req.Address] {
		return nil, errProbeUnavailable
	}
	select {
	case p.slots <- struct{}{}:
		defer func() { <-p.slots }()
	default:
		return nil, errProbeUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	stop := context.AfterFunc(p.ctx, cancel)
	defer stop()
	host, text, err := net.SplitHostPort(req.Address)
	port, portErr := strconv.ParseUint(text, 10, 16)
	if err != nil || portErr != nil || port == 0 {
		return nil, errProbeUnavailable
	}
	ips := p.addresses(ctx, host)
	deadline, _ := ctx.Deadline()
	attempted := false
	for i, ip := range ips {
		if ctx.Err() != nil || p.ctx.Err() != nil {
			break
		}
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Is4In6() || ip.Zone() != "" || config.SyntheticIP(ip) || sharedIPv4.Contains(ip) {
			continue
		}
		remaining := time.Until(deadline)
		attempt, finish := context.WithTimeout(ctx, max(250*time.Millisecond, remaining/time.Duration(len(ips)-i)))
		elapsed, err := p.dial(attempt, netip.AddrPortFrom(ip, uint16(port)))
		finish()
		if p.ctx.Err() != nil {
			return nil, errProbeUnavailable
		}
		if err == nil {
			return json.Marshal(protocol.ProbeResult{ElapsedNS: max(1, elapsed.Nanoseconds())})
		}
		if !errors.Is(err, errProbeUnavailable) {
			attempted = true
		}
	}
	if !attempted {
		return nil, errProbeUnavailable
	}
	return json.Marshal(protocol.ProbeResult{ElapsedNS: -1})
}

func (p *probeSession) addresses(ctx context.Context, host string) []netip.Addr {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Is6() && p.resolver.strategy == "ipv4_only" {
			return nil
		}
		return []netip.Addr{ip}
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") {
		return nil
	}
	var v4, v6 []netip.Addr
	var wg sync.WaitGroup
	wg.Go(func() { v4, _ = p.resolver.lookup(ctx, host, "A") })
	if p.resolver.strategy != "ipv4_only" {
		wg.Go(func() { v6, _ = p.resolver.lookup(ctx, host, "AAAA") })
	}
	wg.Wait()
	if p.resolver.strategy == "prefer_ipv6" {
		return append(v6, v4...)
	}
	return append(v4, v6...)
}

func measureTCP(ctx context.Context, dst netip.AddrPort, bind control.Func) (time.Duration, error) {
	d := net.Dialer{Control: bind}
	start := time.Now()
	c, err := d.DialContext(ctx, "tcp", dst.String())
	if err != nil {
		return 0, err
	}
	elapsed := time.Since(start)
	_ = c.Close()
	return elapsed, nil
}
