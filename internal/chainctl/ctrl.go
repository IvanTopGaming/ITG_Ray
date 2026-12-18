// Package chainctl orchestrates Connect/Disconnect via the helper service.
// It owns the chain lifecycle on the GUI side: drives the helper RPC
// sequence, manages sysproxy registry, persists last-session.json for
// snapshot recovery, and runs the 1-Hz status poller.
//
// The HelperClient interface is intentionally narrow so unit tests can
// swap in a fake. The real helper-RPC client (internal/helper/client) is
// adapted by helper_adapter.go to satisfy this surface.
package chainctl

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/sysproxy"
)

// Mode is the connection mode requested by the user.
type Mode string

// Mode values surfaced to the rest of the GUI.
const (
	ModeTUN      Mode = "tun"
	ModeSysProxy Mode = "sysproxy"
)

// defaultTunName is the fixed TUN adapter name. Not user-configurable — the
// name is baked into the helper binary's wintun driver registration.
const defaultTunName = "ITGRay-TUN"

// HelperClient is the small surface chainctl needs from the helper-RPC
// client. The real helper-RPC client (per Plan B) bundles many of these
// steps inside a single OpStartChain — the per-op methods here exist so
// tests can verify ordering and rollback. helper_adapter.go translates
// this surface to whatever the real client offers.
type HelperClient interface {
	StartChain(ctx context.Context, singboxJSON, xrayJSON []byte, mode Mode, opts SessionOptions) error
	StopChain(ctx context.Context) error
	TunCreate(ctx context.Context, name, cidr string) error
	TunDestroy(ctx context.Context) error
	RouteSnapshot(ctx context.Context) error
	RouteAdd(ctx context.Context, dest string) error
	RouteRestore(ctx context.Context) error
	DnsSet(ctx context.Context, dns []string) error
	DnsRestore(ctx context.Context) error
	ServiceStatus(ctx context.Context) (ChainState, error)
}

// ChainState mirrors the helper's status response, expressed in the
// fields chainctl actually consumes (running flag for crash detection,
// byte counters for speed computation, last error message).
type ChainState struct {
	SessionID      string
	Revision       config.Revision
	ConnectedAt    int64
	ServerID       string
	Mode           Mode
	GuardActive    bool
	CleanupPending bool
	Running        bool
	UpBytes        uint64
	DownBytes      uint64
	LastError      string
}

// ServerStore is the narrow lookup contract chainctl needs. The runtime
// adapter (defined in main.go in a later task) reuses the existing
// bindings.ServerStore Load() shim; tests use a tiny in-memory map.
type ServerStore interface {
	Get(id string) (*server.Server, error)
}

type Plan struct {
	ProbeTargets  []string
	PeerDomains   map[string]string
	Network       config.Network
	KillSwitch    config.KillSwitch
	Revision      config.Revision
	Singbox, Xray []byte
}

type ConfigBuilder func(context.Context, *server.Server, Mode) (Plan, error)

type SessionInfo struct {
	ID                  string
	ServerID            string
	Revision            config.Revision
	ConnectedAt         int64
	LastConfirmedAt     int64
	LastProxyDownlinkAt int64
	CleanupPending      bool
	GuardActive         bool
	Unavailable         bool
}

// Deps is the constructor input.
type Deps struct {
	DataDir      string
	ServerStore  ServerStore
	Helper       HelperClient
	Sysproxy     sysproxy.Manager
	Hub          *hub.Hub
	BuildConfigs ConfigBuilder // optional; nil means "skip config generation" (tests + reconcile)
	// Network reads the user's persisted config.Network on every Connect
	// cycle. nil falls back to DefaultNetworkLoader (config.Defaults().Network),
	// which keeps existing tests / non-GUI consumers working.
	//
	// Concurrency contract: Network MUST be safe for concurrent calls.
	// bringUp invokes it from the worker goroutine launched in Start, while
	// a caller may concurrently mutate the underlying store via
	// SettingsService.Update / config.Save writes. The default loader
	// backed by config.Load(path) is safe by virtue of config.Save's
	// atomic tmp+rename semantics — readers always observe a complete
	// prior or complete next state, never a torn write. In-memory test
	// loaders should likewise avoid shared mutable state without a lock.
	Network func() (config.Network, error)
	// KillSwitch reads the user's persisted kill-switch config on demand.
	// nil falls back to DefaultKillSwitchLoader (Enabled:true) so a missing
	// loader fails CLOSED (protective).
	KillSwitch func() (config.KillSwitch, error)
}

// networkSettingsView projects a config.Network into the camelCase shape
// the frontend expects on the vpn:status connected payload. Mirrors
// bindings.ConfigStore.toView's Network projection — duplicated here to
// avoid a chainctl → bindings import cycle. Tier 2b: payload reflects
// what the runtime ACTUALLY used at this Connect (avoids edit-during-
// connect race in the frontend reconnect-required pill).
func networkSettingsView(n config.Network) map[string]any {
	return map[string]any{
		"defaultMode": n.EffectiveMode(),
		"tunCidr":     n.TUN.IPv4CIDR,
		"tunMtu":      n.TUN.MTU,
		"tunStack":    config.NormalizeTUNStack(n.TUN.Stack),
		"tunName":     defaultTunName,
		"socksPort":   n.SysProxy.SOCKSPort,
		"httpPort":    n.SysProxy.HTTPPort,
		"allowLan":    n.AllowLAN,
		"ipv6Mode":    n.IPv6Mode,
		"geoSource":   map[string]any{"preset": n.GeoSource.Preset, "customURL": n.GeoSource.CustomURL},
		"dns": map[string]any{
			"mode":    n.DNS.Mode,
			"servers": n.DNS.Servers,
		},
	}
}

// Controller is the public type owning the chain lifecycle.
type Controller struct {
	d              Deps
	mu             sync.Mutex
	operation      chan struct{}
	teardown       <-chan error
	cancel         context.CancelFunc
	cleanupPending bool
	cleanupMode    Mode
	proxyPending   bool
	connecting     bool
	disconnecting  bool
	workerDone     chan struct{}
	guardActive    bool
	session        SessionInfo
	current        *server.Server
	mode           Mode
	prevUp         uint64
	prevDown       uint64
	prevAt         time.Time
	// wg tracks the single in-flight goroutine that owns c.cancel's
	// context — Start's bringUp+runPoller, or Reconcile's adopted
	// runPoller. Stop() waits on it (after canceling that context) before
	// running its own tearDown, so a bringUp that's still mid-flight when
	// Stop() lands can never finish and leave a chain nothing tracks
	// (backend-review Finding 1: cancel used to only reach the poller's
	// context, never the one bringUp actually ran under).
	//
	wg sync.WaitGroup
}

// New constructs a Controller. Defaults: when Deps.Network is nil, it is
// replaced with DefaultNetworkLoader so chainctl works against the
// stock config out of the box (tests, CLI use cases). Deps is taken by
// pointer because it is heavy enough that gocritic flags pass-by-value,
// and chainctl mirrors the bindings package convention where Deps live
// for the process lifetime anyway.
func New(d *Deps) *Controller {
	if d.Network == nil {
		d.Network = DefaultNetworkLoader()
	}
	if d.KillSwitch == nil {
		d.KillSwitch = DefaultKillSwitchLoader()
	}
	return &Controller{d: *d, operation: make(chan struct{}, 1)}
}

func (c *Controller) begin(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case c.operation <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Controller) end() {
	<-c.operation
}

// Start launches a connect attempt asynchronously. State changes flow via
// hub events. Returns immediately after the helper accepts; further state
// arrives through events. Calling Start while already connected returns an
// error — caller should Stop first.
func (c *Controller) Start(ctx context.Context, serverID string, mode Mode) error {
	if err := c.begin(ctx); err != nil {
		return err
	}
	defer c.end()
	return c.start(ctx, serverID, mode)
}

func (c *Controller) Reconnect(ctx context.Context, serverID string, mode Mode) error {
	if err := c.begin(ctx); err != nil {
		return err
	}
	defer c.end()
	if err := ctx.Err(); err != nil {
		return err
	}
	if mode != ModeTUN && mode != ModeSysProxy {
		return fmt.Errorf("chainctl: invalid mode %q", mode)
	}
	if serverID == "" {
		st, srv, activeMode := c.Status()
		if st != hub.StatusConnected || srv == nil {
			return errors.New("chainctl: no active connection to switch")
		}
		if activeMode == mode {
			return nil
		}
		serverID = srv.ID
	}
	srv, err := c.d.ServerStore.Get(serverID)
	if err != nil {
		return err
	}
	if srv == nil || srv.Disabled {
		return errors.New("chainctl: missing or disabled server")
	}
	if err := c.stop(ctx); err != nil {
		return err
	}
	return c.start(ctx, serverID, mode)
}

func (c *Controller) start(ctx context.Context, serverID string, mode Mode) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.teardown != nil {
		return errors.New("chainctl: finish disconnecting the previous session before reconnecting")
	}
	if mode != ModeTUN && mode != ModeSysProxy {
		return fmt.Errorf("chainctl: invalid mode %q", mode)
	}
	c.mu.Lock()
	if c.cancel != nil {
		c.mu.Unlock()
		return fmt.Errorf("chainctl: already connected")
	}
	if c.cleanupPending && c.cleanupMode != ModeSysProxy {
		c.mu.Unlock()
		return fmt.Errorf("chainctl: disconnect the previous session before reconnecting")
	}
	c.mu.Unlock()
	srv, err := c.d.ServerStore.Get(serverID)
	if err != nil {
		return err
	}
	if srv == nil {
		return fmt.Errorf("chainctl: server %q not found", serverID)
	}
	if srv.Disabled {
		return errors.New("chainctl: selected server disabled")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	if c.cleanupPending {
		if c.workerDone != nil {
			select {
			case <-c.workerDone:
			default:
				c.mu.Unlock()
				return errors.New("chainctl: previous session is stopping")
			}
		}
		c.mu.Unlock()
		c.wg.Wait()
		c.mu.Lock()
	}

	// connectCtx (not the caller's ctx) is what bringUp actually runs
	// under, and it's the same context runPoller consumes afterward —
	// cancel is stored in c.cancel so Stop() can reach both halves of
	// this attempt with a single cancel() call.
	connectCtx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	c.connecting = true
	c.proxyPending = c.cleanupPending && c.cleanupMode == ModeSysProxy && mode == ModeTUN
	c.guardActive = false
	attempt := newSessionID()
	c.session = SessionInfo{ID: attempt, ServerID: srv.ID}
	done := make(chan struct{})
	c.workerDone = done
	c.current = srv
	c.mode = mode
	c.prevAt = time.Now()
	c.prevUp = 0
	c.prevDown = 0
	c.wg.Add(1)
	c.mu.Unlock()

	c.d.Hub.Publish(hub.Event{
		Name:    hub.EventVPNStatus,
		Payload: map[string]any{"status": string(hub.StatusConnecting), "serverId": srv.ID, "mode": string(mode), "sessionId": attempt},
	})

	go func() {
		defer c.wg.Done()
		defer close(done)
		effectiveMode, net, err := c.bringUp(connectCtx, srv, mode, attempt)
		// Capture before this goroutine's own error path (below) calls
		// cancel() itself — at this point a non-nil Err() can only mean
		// Stop() canceled connectCtx out from under us while bringUp was
		// still running.
		stolen := connectCtx.Err() != nil
		if stolen {
			// Stop() already reclaimed ownership (cleared c.cancel/
			// c.current) and is waiting on c.wg before running its own
			// tearDown — that tearDown will unwind whatever bringUp did
			// or didn't manage to roll back itself. Don't publish a
			// transition or touch controller state here: a newer Start()
			// may already own it by the time we get the lock.
			if err != nil {
				slog.Warn("chain connect failed after Stop canceled it; Stop's teardown will finish unwinding",
					slog.String("scope", "chainctl"), slog.String("mode", string(mode)),
					slog.String("err", logging.RedactError(err)))
			} else {
				slog.Warn("chain connect succeeded after Stop canceled it; discarding, Stop's teardown will unwind it",
					slog.String("scope", "chainctl"), slog.String("mode", string(effectiveMode)))
			}
			return
		}
		if err != nil {
			slog.Error("chain connect failed", slog.String("scope", "chainctl"),
				slog.String("mode", string(mode)), slog.String("err", logging.RedactError(err)))
			c.mu.Lock()
			defer c.mu.Unlock()
			if connectCtx.Err() != nil || c.cancel == nil {
				return
			}
			c.d.Hub.Publish(hub.Event{
				Name: hub.EventChainError,
				Payload: map[string]any{
					"kind":    "bringup_failed",
					"message": logging.RedactError(err),
				},
			})
			cancel()
			c.cancel = nil
			c.connecting = false
			c.current = nil
			status := hub.StatusIdle
			if c.cleanupPending {
				status = hub.StatusError
			} else {
				c.session = SessionInfo{}
			}
			c.d.Hub.Publish(hub.Event{
				Name:    hub.EventVPNStatus,
				Payload: map[string]any{"status": string(status)},
			})
			return
		}
		c.mu.Lock()
		restoreProxy := c.proxyPending
		c.mu.Unlock()
		var cleanupErr error
		if restoreProxy {
			cleanupErr = c.clearSysproxyBestEffort("chainctl reconnect")
		}
		now := time.Now()
		if err := saveSession(c.d.DataDir, sessionRecord{
			ServerID: srv.ID,
			Mode:     string(effectiveMode),
			At:       now,
		}); err != nil {
			slog.Warn("chainctl session persist failed", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(err)))
		}
		c.mu.Lock()
		if connectCtx.Err() != nil || c.cancel == nil {
			c.mu.Unlock()
			return
		}
		c.connecting = false
		c.cleanupPending = cleanupErr != nil
		c.proxyPending = cleanupErr != nil
		c.session.LastConfirmedAt = now.UnixMilli()
		c.session.ConnectedAt = now.UnixMilli()
		if cleanupErr != nil {
			cancel()
			c.cancel = nil
			c.current = nil
			c.cleanupMode = effectiveMode
			c.publishProxyError(attempt, cleanupErr)
			c.publishCleanupPending(attempt, c.guardActive)
			c.mu.Unlock()
			return
		}
		c.d.Hub.Publish(hub.Event{
			Name: hub.EventVPNStatus,
			Payload: map[string]any{
				"status":          string(hub.StatusConnected),
				"serverId":        srv.ID,
				"mode":            string(effectiveMode),
				"network":         networkSettingsView(net),
				"appliedRevision": c.session.Revision.ID(),
				"sessionId":       attempt,
				"guardActive":     c.guardActive,
				"localReady":      true,
				"connectedAt":     now.UnixMilli(),
			},
		})
		c.mu.Unlock()
		c.runPoller(connectCtx)
	}()
	return nil
}

// Stop tears down the chain. Idempotent — safe to call when already idle.
func (c *Controller) Stop(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := c.begin(ctx); err != nil {
		return err
	}
	defer c.end()
	return c.stop(ctx)
}

func (c *Controller) stop(ctx context.Context) error {
	teardownCtx, teardownCancel := context.WithTimeout(ctx, 10*time.Second)
	defer teardownCancel()
	c.mu.Lock()
	if c.cancel == nil && !c.cleanupPending && c.session.Unavailable {
		c.mu.Unlock()
		if err := c.reconcile(teardownCtx, true); err != nil {
			return err
		}
		c.mu.Lock()
	}
	cancel := c.cancel
	done := c.workerDone
	pending := c.cleanupPending
	restoreProxy := c.proxyPending
	c.cleanupPending = false
	c.cancel = nil
	c.connecting = false
	c.disconnecting = cancel != nil || pending
	mode := c.mode
	c.current = nil
	if cancel != nil {
		cancel()
	}
	c.mu.Unlock()
	if cancel == nil && !pending {
		// Already idle. Don't emit transitions, don't touch session.
		return nil
	}
	c.d.Hub.Publish(hub.Event{
		Name:    hub.EventVPNStatus,
		Payload: map[string]any{"status": string(hub.StatusDisconnecting)},
	})
	// Wait for whatever goroutine owns this attempt (Start's bringUp +
	// runPoller, or Reconcile's adopted runPoller) to actually observe
	// the cancel and return. Without this, a bringUp that's still
	// mid-flight when we cancel it can keep running the helper-RPC
	// sequence concurrently with our tearDown below and finish
	// afterward — leaving a live chain that nothing tracks (backend-
	// review Finding 1). The goroutine detects it lost the race via
	// ctx.Err() and skips publishing/state changes, so our tearDown here
	// is the single authoritative cleanup pass for whatever it did or
	// didn't manage to roll back itself.
	var err error
	if done != nil {
		select {
		case <-done:
		case <-teardownCtx.Done():
			err = teardownCtx.Err()
		}
	}
	if err == nil {
		err = c.finishCleanup(teardownCtx, mode, restoreProxy)
	}
	if err != nil {
		c.mu.Lock()
		c.disconnecting = false
		c.cleanupPending = true
		c.cleanupMode = mode
		c.mu.Unlock()
		c.d.Hub.Publish(hub.Event{
			Name:    hub.EventVPNStatus,
			Payload: map[string]any{"status": string(hub.StatusError)},
		})
		return err
	}
	c.mu.Lock()
	c.disconnecting = false
	c.cleanupPending = false
	c.proxyPending = false
	c.guardActive = false
	c.session = SessionInfo{}
	c.workerDone = nil
	c.mu.Unlock()
	c.d.Hub.Publish(hub.Event{
		Name:    hub.EventVPNStatus,
		Payload: map[string]any{"status": string(hub.StatusIdle)},
	})
	return nil
}

func (c *Controller) finishCleanup(ctx context.Context, mode Mode, restoreProxy bool) error {
	if c.teardown != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-c.teardown:
			c.teardown = nil
			if err == nil {
				return nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan error, 1)
	c.teardown = done
	go func() {
		err := c.tearDown(ctx, mode)
		if restoreProxy {
			err = errors.Join(err, c.clearSysproxyBestEffort("chainctl teardown"))
		}
		if err == nil {
			if clearErr := clearSession(c.d.DataDir); clearErr != nil {
				slog.Warn("chainctl session clear failed", "scope", "chainctl", "err", logging.RedactError(clearErr))
			}
		}
		done <- err
	}()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		c.teardown = nil
		return err
	}
}

// Status returns the cached current state derived from the last poll.
func (c *Controller) Status() (hub.ChainStatus, *server.Server, Mode) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statusLocked()
}

func (c *Controller) SessionStatus() (hub.ChainStatus, *server.Server, Mode, SessionInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	status, srv, mode := c.statusLocked()
	info := c.session
	info.GuardActive = c.guardActive
	info.CleanupPending = c.cleanupPending
	return status, srv, mode, info
}

func (c *Controller) statusLocked() (hub.ChainStatus, *server.Server, Mode) {
	if c.disconnecting {
		return hub.StatusDisconnecting, nil, c.mode
	}
	if c.cleanupPending && c.cancel == nil {
		return hub.StatusError, nil, c.mode
	}
	if c.cancel == nil {
		return hub.StatusIdle, nil, ""
	}
	if c.connecting {
		return hub.StatusConnecting, c.current, c.mode
	}
	return hub.StatusConnected, c.current, c.mode
}

// ActiveServerID returns the currently-connected server's id, or "" when
// the controller is idle. Used by bindings.ServersService.Remove to
// block deletion of the active session.
func (c *Controller) ActiveServerID() string {
	_, srv, _ := c.Status()
	if srv == nil {
		return ""
	}
	return srv.ID
}

// LastSession returns the last persisted (serverID, mode) pair if any.
// Used by tray "Connect (last server)" actions in C.T13.
func (c *Controller) LastSession() (serverID, mode string) {
	rec, err := loadSession(c.d.DataDir)
	if err != nil {
		return "", ""
	}
	return rec.ServerID, rec.Mode
}

// bringUp performs the helper-RPC sequence. Returns the effective mode
// (preserved as a return for symmetry with future fall-back logic; today
// the effective mode always equals the requested mode) and the
// config.Network the runtime actually used — Start propagates the
// latter into the vpn:status connected payload so the frontend can
// snapshot exactly what landed (avoids edit-during-connect race).
//
//nolint:gocyclo,gocognit // orchestration sequence requires linear control flow so the rollback chain stays obvious
func (c *Controller) bringUp(ctx context.Context, srv *server.Server, mode Mode, attempt string) (Mode, config.Network, error) {
	bringUpStart := time.Now()
	var plan Plan
	var err error
	if c.d.BuildConfigs != nil {
		plan, err = c.d.BuildConfigs(ctx, srv, mode)
		if err != nil {
			return mode, config.Network{}, fmt.Errorf("configgen: %w", err)
		}
	} else {
		plan.Network, err = c.d.Network()
		if err != nil {
			return mode, config.Network{}, fmt.Errorf("config.Load: %w", err)
		}
		plan.KillSwitch, err = c.d.KillSwitch()
		if err != nil {
			plan.KillSwitch.Enabled = true
		}
	}
	net := plan.Network
	if err := net.DNS.Validate(); err != nil {
		return mode, config.Network{}, err
	}
	tunName := defaultTunName // package-level constant; not user-configurable
	tunCIDR := net.TUN.IPv4CIDR
	socksAddr := fmt.Sprintf("127.0.0.1:%d", net.SysProxy.SOCKSPort)
	httpAddr := fmt.Sprintf("127.0.0.1:%d", net.SysProxy.HTTPPort)
	dnsServers := ResolveDNS(net.DNS)
	opts := SessionOptions{ServerID: srv.ID, AttemptID: attempt, Revision: plan.Revision, PeerDomains: plan.PeerDomains, AllowLAN: net.AllowLAN, KillSwitch: mode == ModeTUN && plan.KillSwitch.Enabled}
	opts.ProbeTargets = plan.ProbeTargets

	if err := ctx.Err(); err != nil {
		return mode, config.Network{}, err
	}
	if mode == ModeTUN {
		tTun := time.Now()
		if err := c.d.Helper.RouteSnapshot(ctx); err != nil {
			return mode, config.Network{}, fmt.Errorf("RouteSnapshot: %w", err)
		}
		if err := c.d.Helper.TunCreate(ctx, tunName, tunCIDR); err != nil {
			if rerr := c.d.Helper.RouteRestore(ctx); rerr != nil {
				slog.Warn("chainctl rollback: route restore failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(rerr)))
			}
			return mode, config.Network{}, fmt.Errorf("TunCreate: %w", err)
		}
		slog.Info("chain timing", "step", "routeSnapshot+tunCreate", "ms", time.Since(tTun).Milliseconds(), "scope", "chainctl")
	}

	tStart := time.Now()
	if err := c.d.Helper.StartChain(ctx, plan.Singbox, plan.Xray, mode, opts); err != nil {
		if errors.Is(err, errCleanupPending) {
			c.mu.Lock()
			c.cleanupPending, c.cleanupMode = true, mode
			c.mu.Unlock()
		}
		if mode == ModeTUN {
			if terr := c.d.Helper.TunDestroy(ctx); terr != nil {
				slog.Warn("chainctl rollback: tun destroy failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(terr)))
			}
			if rerr := c.d.Helper.RouteRestore(ctx); rerr != nil {
				slog.Warn("chainctl rollback: route restore failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(rerr)))
			}
		}
		return mode, config.Network{}, fmt.Errorf("StartChain: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return mode, config.Network{}, err
	}
	slog.Info("chain timing", "step", "startChain", "ms", time.Since(tStart).Milliseconds(), "scope", "chainctl")

	tPost := time.Now()
	if mode == ModeTUN {
		if err := c.d.Helper.RouteAdd(ctx, srv.Vless.Address); err != nil {
			if serr := c.d.Helper.StopChain(ctx); serr != nil {
				slog.Warn("chainctl rollback: stop chain failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(serr)))
			}
			if terr := c.d.Helper.TunDestroy(ctx); terr != nil {
				slog.Warn("chainctl rollback: tun destroy failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(terr)))
			}
			if rerr := c.d.Helper.RouteRestore(ctx); rerr != nil {
				slog.Warn("chainctl rollback: route restore failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(rerr)))
			}
			return mode, config.Network{}, fmt.Errorf("RouteAdd: %w", err)
		}
		if err := c.d.Helper.DnsSet(ctx, dnsServers); err != nil {
			if serr := c.d.Helper.StopChain(ctx); serr != nil {
				slog.Warn("chainctl rollback: stop chain failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(serr)))
			}
			if rerr := c.d.Helper.RouteRestore(ctx); rerr != nil {
				slog.Warn("chainctl rollback: route restore failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(rerr)))
			}
			if terr := c.d.Helper.TunDestroy(ctx); terr != nil {
				slog.Warn("chainctl rollback: tun destroy failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(terr)))
			}
			return mode, config.Network{}, fmt.Errorf("DnsSet: %w", err)
		}
	} else {
		if err := c.d.Sysproxy.Set(sysproxy.Settings{Socks: socksAddr, HTTP: httpAddr}); errors.Is(err, sysproxy.ErrNotifyOnly) {
			// The registry was written correctly; only the WinINet "settings
			// changed" broadcast failed. The OS proxy IS pointed at our live
			// port, so tearing the chain down here would blackhole the user for
			// a purely cosmetic notification failure. Log and proceed — apps
			// pick up the new proxy on their next settings refresh regardless.
			slog.Warn("sysproxy set: notify failed, proxy is set", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(err)))
		} else if err != nil {
			serr := c.d.Helper.StopChain(ctx)
			if serr != nil {
				slog.Warn("chainctl rollback: stop chain failed", slog.String("scope", "chainctl"),
					slog.String("err", logging.RedactError(serr)))
			}
			// sysproxy.Set can fail after partially writing the registry
			// (ProxyEnable=1 with a stale/dead ProxyServer value) — without
			// this, StopChain above just killed the port the OS proxy now
			// points at, blackholing the user's traffic. Best-effort: an
			// already-failed Set is exactly the case where Clear() might
			// also fail, so this only ever improves on the pre-fix no-op.
			c.mu.Lock()
			pending := c.cleanupPending
			c.mu.Unlock()
			if !pending {
				serr = errors.Join(serr, c.clearSysproxyBestEffort("chainctl rollback"))
			}
			if serr != nil {
				c.mu.Lock()
				c.cleanupPending, c.cleanupMode = true, mode
				c.mu.Unlock()
			}
			return mode, config.Network{}, errors.Join(fmt.Errorf("sysproxy.Set: %w", err), serr)
		}
	}
	slog.Info("chain timing", "step", "routeAdd+dnsSet/sysproxy", "ms", time.Since(tPost).Milliseconds(), "scope", "chainctl")
	c.mu.Lock()
	c.mode = mode
	c.guardActive = opts.KillSwitch
	c.session.Revision = plan.Revision
	c.mu.Unlock()
	slog.Info("chain timing", "step", "bringUp TOTAL", "ms", time.Since(bringUpStart).Milliseconds(), "mode", string(mode), "scope", "chainctl")
	return mode, net, nil
}

func (c *Controller) publishProxyError(id string, err error) {
	c.d.Hub.Publish(hub.Event{Name: hub.EventChainError, Payload: map[string]any{
		"kind": "sysproxy_unconfirmed", "sessionId": id, "message": logging.RedactError(err),
	}})
}

func (c *Controller) publishCleanupPending(id string, guard bool) {
	c.d.Hub.Publish(hub.Event{
		Name:    hub.EventVPNStatus,
		Payload: map[string]any{"status": string(hub.StatusError), "sessionId": id, "guardActive": guard, "cleanupPending": true},
	})
}

func (c *Controller) clearSysproxyBestEffort(step string) error {
	var result error
	if err := c.d.Sysproxy.Clear(); err != nil {
		result = err
		slog.Warn(step+": sysproxy clear failed", slog.String("scope", "chainctl"),
			slog.String("err", logging.RedactError(err)))
	}
	check := c.d.Sysproxy.IsSet
	if owner, ok := c.d.Sysproxy.(interface{ RestorePending() (bool, error) }); ok {
		check = owner.RestorePending
	}
	if on, err := check(); err != nil {
		result = errors.Join(result, err)
	} else if on {
		slog.Warn(step+": sysproxy restore still pending", slog.String("scope", "chainctl"))
		result = errors.Join(result, errors.New("sysproxy restore still pending"))
	}
	return result
}

func (c *Controller) tearDown(ctx context.Context, mode Mode) error {
	var result error
	tearStart := time.Now()
	if mode == ModeSysProxy {
		result = errors.Join(result, c.clearSysproxyBestEffort("chainctl teardown"))
	}
	if mode == ModeTUN {
		tDns := time.Now()
		if err := c.d.Helper.DnsRestore(ctx); err != nil {
			result = errors.Join(result, fmt.Errorf("DnsRestore: %w", err))
			slog.Warn("chainctl teardown: dns restore failed", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(err)))
		}
		if err := c.d.Helper.RouteRestore(ctx); err != nil {
			result = errors.Join(result, fmt.Errorf("RouteRestore: %w", err))
			slog.Warn("chainctl teardown: route restore failed", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(err)))
		}
		slog.Info("chain timing", "step", "dnsRestore+routeRestore", "ms", time.Since(tDns).Milliseconds(), "scope", "chainctl")
	}
	tStop := time.Now()
	if err := c.d.Helper.StopChain(ctx); err != nil {
		result = errors.Join(result, fmt.Errorf("StopChain: %w", err))
		slog.Warn("chainctl teardown: stop chain failed", slog.String("scope", "chainctl"),
			slog.String("err", logging.RedactError(err)))
	} else {
		c.mu.Lock()
		c.guardActive = false
		c.mu.Unlock()
	}
	slog.Info("chain timing", "step", "stopChain", "ms", time.Since(tStop).Milliseconds(), "scope", "chainctl")
	if mode == ModeTUN {
		tDestroy := time.Now()
		if err := c.d.Helper.TunDestroy(ctx); err != nil {
			result = errors.Join(result, fmt.Errorf("TunDestroy: %w", err))
			slog.Warn("chainctl teardown: tun destroy failed", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(err)))
		}
		slog.Info("chain timing", "step", "tunDestroy", "ms", time.Since(tDestroy).Milliseconds(), "scope", "chainctl")
	}
	slog.Info("chain timing", "step", "tearDown TOTAL", "ms", time.Since(tearStart).Milliseconds(), "mode", string(mode), "scope", "chainctl")
	return result
}

func (c *Controller) ReconcileOnStartup(ctx context.Context) {
	if err := c.Reconcile(ctx); err == nil || ctx.Err() != nil {
		return
	}
	go func() {
		for _, delay := range []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second} {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			if err := c.Reconcile(ctx); err == nil {
				return
			}
		}
		slog.Warn("helper status still unavailable after startup", "scope", "chainctl")
	}()
}

func (c *Controller) Reconcile(ctx context.Context) error {
	if err := c.begin(ctx); err != nil {
		return err
	}
	defer c.end()
	return c.reconcile(ctx, false)
}

func (c *Controller) reconcile(ctx context.Context, forStop bool) error {
	c.mu.Lock()
	busy := c.cancel != nil || c.cleanupPending
	c.mu.Unlock()
	if busy {
		return nil
	}
	slog.Info("chainctl reconcile start", slog.String("scope", "chainctl"))

	rec, err := loadSession(c.d.DataDir)
	if err != nil {
		slog.Warn("chainctl reconcile: cannot read last session", "scope", "chainctl", "err", logging.RedactError(err))
		rec = sessionRecord{}
	}
	ctx, cancelStatus := context.WithTimeout(ctx, 5*time.Second)
	defer cancelStatus()
	state, statusErr := c.d.Helper.ServiceStatus(ctx)
	c.mu.Lock()
	c.session.Unavailable = statusErr != nil
	c.mu.Unlock()
	if statusErr != nil {
		return fmt.Errorf("reconcile helper status: %w", statusErr)
	}
	if state.Mode == ModeTUN || state.Mode == ModeSysProxy {
		if rec.Mode != string(state.Mode) || rec.ServerID != state.ServerID {
			rec.At = time.Now()
		}
		rec.ServerID, rec.Mode = state.ServerID, string(state.Mode)
	}
	if state.ConnectedAt > 0 {
		rec.At = time.UnixMilli(state.ConnectedAt)
	}
	info := SessionInfo{ID: state.SessionID, ServerID: rec.ServerID, Revision: state.Revision, LastConfirmedAt: time.Now().UnixMilli(), ConnectedAt: state.ConnectedAt}
	if info.ConnectedAt == 0 && !rec.At.IsZero() {
		info.ConnectedAt = rec.At.UnixMilli()
	}
	var restoreProxy bool
	if rec.Mode != string(ModeSysProxy) {
		if owner, ok := c.d.Sysproxy.(interface{ RestorePending() (bool, error) }); ok {
			hasJournal, checkErr := owner.RestorePending()
			restoreProxy = hasJournal || checkErr != nil
		}
	}
	if restoreProxy && !state.Running && !state.CleanupPending {
		rec.Mode, restoreProxy = string(ModeSysProxy), false
	}
	pending := func() {
		c.mu.Lock()
		c.current = nil
		c.mode = Mode(rec.Mode)
		c.cleanupMode = Mode(rec.Mode)
		c.cleanupPending = true
		c.proxyPending = restoreProxy
		c.guardActive = state.GuardActive
		c.session = info
		c.mu.Unlock()
		if !forStop {
			c.publishCleanupPending(info.ID, state.GuardActive)
		}
	}
	if forStop {
		if state.Running || state.CleanupPending || restoreProxy || rec.Mode == string(ModeSysProxy) {
			pending()
		}
		return nil
	}
	if state.CleanupPending || state.Running && restoreProxy && state.Mode != ModeTUN {
		pending()
		return nil
	}
	if state.Running && rec.Mode == string(ModeSysProxy) {
		if owner, ok := c.d.Sysproxy.(interface{ CheckApplied() error }); ok {
			if err := owner.CheckApplied(); err != nil {
				c.publishProxyError(info.ID, err)
				pending()
				return nil
			}
		}
	}
	if restoreProxy || !state.Running && rec.Mode == string(ModeSysProxy) {
		if err := c.clearSysproxyBestEffort("chainctl reconcile"); err != nil {
			c.publishProxyError(info.ID, err)
			pending()
			return nil
		}
		restoreProxy = false
	}
	if rec.ServerID == "" {
		if state.Running {
			pending()
		}
		return nil
	}

	srv, err := c.d.ServerStore.Get(rec.ServerID)
	if err != nil || srv == nil {
		if !state.Running && err != nil {
			return err
		}
		if err == nil {
			err = fmt.Errorf("chainctl: server %q not found", rec.ServerID)
		}
		slog.Error("chainctl reconcile failed",
			slog.String("scope", "chainctl"), slog.String("err", err.Error()))
		if state.Running {
			pending()
			return nil
		}
		if cerr := clearSession(c.d.DataDir); cerr != nil {
			slog.Warn("chainctl session clear failed", slog.String("scope", "chainctl"),
				slog.String("err", logging.RedactError(cerr)))
		}
		return nil
	}
	if !state.Running {
		slog.Info("chainctl reconcile: nothing to recover", slog.String("scope", "chainctl"))
		c.mu.Lock()
		c.current = srv
		c.mode = Mode(rec.Mode)
		c.mu.Unlock()
		return nil
	}

	pollCtx, cancel := context.WithCancel(context.Background())
	mode := Mode(rec.Mode)
	c.mu.Lock()
	c.cancel = cancel
	c.current = srv
	c.mode = mode
	done := make(chan struct{})
	c.workerDone = done
	c.cleanupPending = false
	c.guardActive = state.GuardActive
	c.session = info
	c.prevAt = time.Now()
	c.prevUp = state.UpBytes
	c.prevDown = state.DownBytes
	c.wg.Add(1)
	c.mu.Unlock()

	payload := map[string]any{
		"status":          string(hub.StatusConnected),
		"serverId":        srv.ID,
		"mode":            string(mode),
		"connectedAt":     info.ConnectedAt,
		"sessionId":       state.SessionID,
		"appliedRevision": state.Revision.ID(),
		"guardActive":     state.GuardActive,
		"localReady":      true,
	}
	if net, nerr := c.d.Network(); nerr == nil && state.Revision.Network == net.RevisionDigest() {
		if state.Revision.TUNStack != "" {
			net.TUN.Stack = state.Revision.TUNStack
		}
		payload["network"] = networkSettingsView(net)
	}
	c.d.Hub.Publish(hub.Event{
		Name:    hub.EventVPNStatus,
		Payload: payload,
	})

	slog.Info("chainctl reconcile: adopted running chain", slog.String("scope", "chainctl"),
		slog.String("server", srv.ID), slog.String("mode", string(mode)))

	go func() {
		defer c.wg.Done()
		defer close(done)
		c.runPoller(pollCtx)
	}()
	return nil
}
