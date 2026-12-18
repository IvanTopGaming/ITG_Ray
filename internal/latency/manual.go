package latency

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"runtime"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/client"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
)

var ErrUnavailable = errors.New("direct latency probe unavailable; check the helper and reconnect TUN")

func HelperAddress() string {
	switch runtime.GOOS {
	case "linux":
		return "/run/itgray-helper.sock"
	case "windows":
		return `\\.\pipe\ITGRay.Helper.v1`
	}
	return ""
}

func Manual(ctx context.Context, helper string) func(context.Context, string, time.Duration) (time.Duration, error) {
	unavailable := func(context.Context, string, time.Duration) (time.Duration, error) { return 0, ErrUnavailable }
	if helper == "" {
		return TCPConnect
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	c, err := client.Dial(ctx, helper)
	if err != nil {
		links, err := net.Interfaces()
		if err != nil {
			return unavailable
		}
		for _, link := range links {
			if link.Name == "ITGRay-TUN" && link.Flags&net.FlagUp != 0 {
				return unavailable
			}
		}
		return TCPConnect
	}
	defer func() { _ = c.Close() }()
	raw, err := c.Call(ctx, protocol.OpServiceStatus, nil)
	var status struct {
		ChainActive    bool   `json:"chain_active"`
		CleanupPending bool   `json:"cleanup_pending"`
		Mode           string `json:"mode"`
		SessionID      string `json:"session_id"`
	}
	if err != nil || json.Unmarshal(raw, &status) != nil || status.CleanupPending {
		return unavailable
	}
	if !status.ChainActive && status.SessionID == "" || status.Mode == "sysproxy" {
		return TCPConnect
	}
	if status.Mode != "tun" || !status.ChainActive || status.SessionID == "" {
		return unavailable
	}
	return func(ctx context.Context, addr string, timeout time.Duration) (time.Duration, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout+500*time.Millisecond)
		defer cancel()
		c, err := client.Dial(ctx, helper)
		if err != nil {
			return 0, ErrUnavailable
		}
		defer func() { _ = c.Close() }()
		args, err := json.Marshal(protocol.ProbeRequest{SessionID: status.SessionID, Address: addr})
		if err != nil {
			return 0, ErrUnavailable
		}
		raw, err := c.Call(ctx, protocol.OpProbeLatency, args)
		var reply protocol.ProbeResult
		if err != nil || json.Unmarshal(raw, &reply) != nil || reply.ElapsedNS == 0 {
			return 0, ErrUnavailable
		}
		if reply.ElapsedNS < 0 {
			return 0, errors.New("server unreachable")
		}
		return time.Duration(reply.ElapsedNS), nil
	}
}
