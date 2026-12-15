//go:build windows

package chainctl

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/itg-team/itg-ray/internal/helper/client"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	helperserver "github.com/itg-team/itg-ray/internal/helper/server"
)

// HelperAdapter wraps an *internal/helper/client.Client so it satisfies
// the chainctl.HelperClient surface.
//
// IMPORTANT: the helper bundles route-snapshot, peer-route and
// sing-box/xray spawn inside OpStartChain (see
// internal/helper/server/chain_windows.go). TunCreate/TunDestroy are
// real ops: the helper creates the WinTUN adapter before StartChain and
// sing-box attaches to it by interface name. Route/DNS granular ops stay
// no-ops because OpStartChain/OpStopChain already own them.
//
// Server endpoint: OpStartChain requires ServerHost/ServerPort in its
// args (the helper resolves the host and adds a /32 peer-route via the
// current default gateway BEFORE sing-box spawns). The adapter extracts
// those from the xray-core config we hand to StartChain — the VLESS
// vnext outbound carries the real server address/port. This keeps the
// adapter a stable, server-agnostic singleton: each Connect call
// supplies its own xray config, and the adapter never needs to be
// rebuilt when the user switches servers.
type HelperAdapter struct {
	c       *client.Client
	tunName string

	mu        sync.Mutex
	sessionID string // populated on first successful StartChain
}

// NewHelperAdapter builds an adapter around an already-dialed helper
// client. Only the TUN adapter name is captured at construction (fixed
// per process); the per-Connect server endpoint travels through the
// xrayJSON passed to StartChain.
func NewHelperAdapter(c *client.Client, tunName string) *HelperAdapter {
	return &HelperAdapter{c: c, tunName: tunName}
}

// StartChain bundles the configs into OpStartChain. The session id
// returned by the helper is captured so StopChain can address the same
// session.
func (a *HelperAdapter) StartChain(ctx context.Context, singboxJSON, xrayJSON []byte, mode Mode) error {
	host, port, extraHosts, err := xrayServerEndpoints(xrayJSON)
	if err != nil {
		return err
	}
	args, err := json.Marshal(helperserver.StartChainArgs{
		SingboxConfig:    singboxJSON,
		XrayConfig:       xrayJSON,
		ServerHost:       host,
		ServerPort:       port,
		TunName:          a.tunName,
		Mode:             string(mode),
		ExtraServerHosts: extraHosts,
	})
	if err != nil {
		return fmt.Errorf("marshal StartChain: %w", err)
	}
	raw, err := a.c.Call(ctx, protocol.OpStartChain, args)
	if err != nil {
		return err
	}
	var res helperserver.StartChainResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return fmt.Errorf("decode StartChain result: %w", err)
	}
	a.mu.Lock()
	a.sessionID = res.SessionID
	a.mu.Unlock()
	return nil
}

// StopChain addresses the captured session id (if any) so a stale GUI
// can't tear down a chain it didn't start.
func (a *HelperAdapter) StopChain(ctx context.Context) error {
	a.mu.Lock()
	sid := a.sessionID
	a.mu.Unlock()
	args, err := json.Marshal(helperserver.StopChainArgs{SessionID: sid})
	if err != nil {
		return fmt.Errorf("marshal StopChain: %w", err)
	}
	raw, err := a.c.Call(ctx, protocol.OpStopChain, args)
	if err != nil {
		return err
	}
	if err := checkStopResult(raw); err != nil {
		return err
	}
	a.mu.Lock()
	a.sessionID = ""
	a.mu.Unlock()
	return err
}

// ServiceStatus calls OpServiceStatus and projects the helper's
// response onto the chainctl ChainState shape. Byte counters come from
// xray-core's StatsService via the helper; when no chain is active they
// are zero. Running mirrors the helper's ChainActive flag (true when a
// chain session is live in the helper) so the poller's crash-detection
// branch fires on explicit chain teardown and Reconcile can adopt an
// already-running chain on bridge startup.
func (a *HelperAdapter) ServiceStatus(ctx context.Context) (ChainState, error) {
	raw, err := a.c.Call(ctx, protocol.OpServiceStatus, nil)
	if err != nil {
		return ChainState{}, err
	}
	var res helperserver.ServiceStatusResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return ChainState{}, fmt.Errorf("decode ServiceStatus: %w", err)
	}
	return ChainState{
		Running:        res.ChainActive,
		CleanupPending: res.CleanupPending,
		UpBytes:        res.UpBytes,
		DownBytes:      res.DownBytes,
	}, nil
}

func (a *HelperAdapter) TunCreate(ctx context.Context, name, _ string) error {
	args, err := json.Marshal(helperserver.TunCreateArgs{Name: name})
	if err != nil {
		return fmt.Errorf("marshal TunCreate: %w", err)
	}
	if _, err := a.c.Call(ctx, protocol.OpTunCreate, args); err != nil {
		return err
	}
	return nil
}

func (a *HelperAdapter) TunDestroy(ctx context.Context) error {
	args, err := json.Marshal(helperserver.TunDestroyArgs{Name: a.tunName})
	if err != nil {
		return fmt.Errorf("marshal TunDestroy: %w", err)
	}
	if _, err := a.c.Call(ctx, protocol.OpTunDestroy, args); err != nil {
		return err
	}
	return nil
}

// The remaining ops are no-ops because OpStartChain/OpStopChain bundle them.

// RouteSnapshot is a no-op (handled inside OpStartChain).
func (a *HelperAdapter) RouteSnapshot(_ context.Context) error { return nil }

// RouteAdd is a no-op (the peer-route is added inside OpStartChain).
func (a *HelperAdapter) RouteAdd(_ context.Context, _ string) error { return nil }

// RouteRestore is a no-op (handled inside OpStopChain).
func (a *HelperAdapter) RouteRestore(_ context.Context) error { return nil }

// DnsSet is a no-op (sing-box's TUN inbound owns DNS hijack natively).
func (a *HelperAdapter) DnsSet(_ context.Context, _ []string) error { return nil }

// DnsRestore is a no-op (handled inside OpStopChain).
func (a *HelperAdapter) DnsRestore(_ context.Context) error { return nil }
