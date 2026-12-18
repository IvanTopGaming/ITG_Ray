package server

import (
	"context"
	"net/netip"
	"time"

	"github.com/sagernet/sing/common/control"
)

func activeProbes(sid string) *probeSession {
	if s := activeSess; s != nil && !s.stopping && s.mode == "tun" && s.sessionID == sid {
		return s.probes
	}
	return nil
}

func (p *linuxPolicy) probe(ctx context.Context, dst netip.AddrPort) (time.Duration, error) {
	if p.mark() == 0 || !p.routable(dst.Addr()) {
		return 0, errProbeUnavailable
	}
	return measureTCP(ctx, dst, control.RoutingMark(p.mark()))
}
