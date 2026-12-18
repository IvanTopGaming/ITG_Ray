// Package latency measures reachability to VLESS servers.
package latency

import (
	"context"
	"net"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
)

// TCPConnect dials addr (host:port) and returns the time-to-establish.
// The dial is bounded by both the parent context and the timeout.
func TCPConnect(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	d := net.Dialer{}
	start := time.Now()
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, err
	}
	elapsed := time.Since(start)
	_ = c.Close()
	local := c.LocalAddr().(*net.TCPAddr).AddrPort().Addr()
	remote := c.RemoteAddr().(*net.TCPAddr).AddrPort().Addr()
	if config.SyntheticIP(local) || config.SyntheticIP(remote) || isTunnelSource(local.String()) {
		return 0, ErrUnavailable
	}
	return elapsed, nil
}

func isTunnelSource(src string) bool {
	links, err := net.Interfaces()
	if err != nil {
		return true
	}
	for _, link := range links {
		if link.Flags&net.FlagPointToPoint == 0 && link.Name != "ITGRay-TUN" {
			continue
		}
		addrs, err := link.Addrs()
		if err != nil {
			return true
		}
		for _, addr := range addrs {
			ip, _, err := net.ParseCIDR(addr.String())
			if err == nil && ip.String() == src {
				return true
			}
		}
	}
	return false
}
