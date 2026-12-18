package server

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"time"

	"github.com/sagernet/sing/common/control"
	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"inet.af/wf"
)

func activeProbes(sid string) *probeSession {
	if s := activeSess; s != nil && !s.stopping && s.mode == "tun" && s.sessionID == sid {
		return s.probes
	}
	return nil
}

func windowsProbe(tun uint64, guard *windowsGuard) func(context.Context, netip.AddrPort) (time.Duration, error) {
	return func(ctx context.Context, dst netip.AddrPort) (time.Duration, error) {
		routes, err := transportRoutes(tun)
		if err != nil || tun == 0 {
			return 0, errProbeUnavailable
		}
		link, err := net.InterfaceByName(bestTransport(routes, dst.Addr(), ""))
		if err != nil || link.Index <= 0 || link.Index > math.MaxInt32 {
			return 0, errProbeUnavailable
		}
		luid, err := winipcfg.LUIDFromIndex(uint32(link.Index))
		if err != nil || uint64(luid) == tun {
			return 0, errProbeUnavailable
		}
		var id wf.RuleID
		if guard != nil {
			if err := guard.retryProbes(); err != nil {
				return 0, errProbeUnavailable
			}
			id, err = guard.permitProbe(dst, uint64(luid))
			if err != nil {
				return 0, errProbeUnavailable
			}
		}
		elapsed, err := measureTCP(ctx, dst, control.BindToInterface(nil, link.Name, link.Index))
		if guard != nil && guard.removeProbe(id) != nil {
			slog.Warn("temporary latency rule cleanup pending", "scope", "helper")
			return 0, errProbeUnavailable
		}
		return elapsed, err
	}
}

func (g *windowsGuard) removeProbe(id wf.RuleID) error {
	g.probeMu.Lock()
	defer g.probeMu.Unlock()
	if err := g.deleteRule(id); err != nil {
		g.pendingProbes = append(g.pendingProbes, id)
		return err
	}
	return nil
}

func (g *windowsGuard) retryProbes() error {
	g.probeMu.Lock()
	defer g.probeMu.Unlock()
	pending := g.pendingProbes[:0]
	for _, id := range g.pendingProbes {
		if g.deleteRule(id) != nil {
			pending = append(pending, id)
		}
	}
	g.pendingProbes = pending
	if len(pending) > 0 {
		return errors.New("temporary latency rule remains installed")
	}
	return nil
}

func (g *windowsGuard) permitProbe(dst netip.AddrPort, luid uint64) (wf.RuleID, error) {
	key, err := windows.GenerateGUID()
	id := wf.RuleID(key)
	if err != nil {
		return id, err
	}
	path, err := os.Executable()
	if err != nil {
		return id, err
	}
	app, err := wf.AppID(path)
	if err != nil {
		return id, err
	}
	layer := wf.LayerALEAuthConnectV4
	if dst.Addr().Is6() {
		layer = wf.LayerALEAuthConnectV6
	}
	return id, g.session.AddRule(&wf.Rule{
		ID: id, Name: "ITG Ray latency", Layer: layer, Sublayer: g.sublayer, Weight: 100, Action: wf.ActionPermit,
		Conditions: []*wf.Match{
			{Field: wf.FieldALEAppID, Op: wf.MatchTypeEqual, Value: app},
			{Field: wf.FieldIPLocalInterface, Op: wf.MatchTypeEqual, Value: luid},
			{Field: wf.FieldIPProtocol, Op: wf.MatchTypeEqual, Value: wf.IPProtoTCP},
			{Field: wf.FieldIPRemoteAddress, Op: wf.MatchTypeEqual, Value: dst.Addr()},
			{Field: wf.FieldIPRemotePort, Op: wf.MatchTypeEqual, Value: dst.Port()},
		},
	})
}
