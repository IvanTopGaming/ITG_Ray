//go:build linux

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/helper/xrayapi"
	"github.com/itg-team/itg-ray/internal/logging"
)

var runtimeDir = "/run/itgray-helper"

// spawnCore is the process spawner, overridable in tests.
var spawnCore = supervisor.Spawn

// coreStopper is the narrow surface stopBoth needs from a supervised
// child process. *supervisor.Child satisfies it.
type coreStopper interface {
	Stop(grace time.Duration) error
}

// stopBoth runs Stop(grace) on both cores concurrently. nil arguments
// are skipped. Returns (xrayErr, sbErr) — either may be nil. Worst-case
// wall time is grace, not 2*grace.
func stopBoth(grace time.Duration, xray, singbox coreStopper) (xrayErr, sbErr error) {
	var wg sync.WaitGroup
	if xray != nil {
		wg.Go(func() { xrayErr = xray.Stop(grace) })
	}
	if singbox != nil {
		wg.Go(func() { sbErr = singbox.Stop(grace) })
	}
	wg.Wait()
	return
}

// asStopper returns a coreStopper for the given child, or nil if the
// child itself is nil. Direct conversion `coreStopper(child)` would wrap
// a nil pointer in a non-nil interface — stopBoth's nil-check would miss.
func asStopper(c *supervisor.Child) coreStopper {
	if c == nil {
		return nil
	}
	return c
}

// stopChildBestEffort runs c.Stop(grace), overridable in tests. It backs
// the StartChain rollback path's core teardown so a Stop failure can be
// observed without a real spawned process.
var stopChildBestEffort = func(c *supervisor.Child, grace time.Duration) error {
	if c == nil {
		return nil
	}
	return c.Stop(grace)
}

type chainState struct {
	probes      *probeSession
	sessionID   string
	serverID    string
	options     SessionOptions
	connectedAt int64
	mode        string
	policy      *linuxPolicy
	stopping    bool
	singbox     *supervisor.Child
	xray        *supervisor.Child

	// xrayAPI is the gRPC client to xray-core's StatsService. Created in
	// NewStartChainHandler after xray spawns successfully; closed in
	// stopActiveChainLocked. nil before first StartChain. Typed as the
	// narrow statsClient interface (rather than *xrayapi.Client directly)
	// so tests can substitute a fake that blocks, simulating a wedged
	// xray-core without a real gRPC server.
	xrayAPI statsClient
	// cachedUp/cachedDown are the last successful counter readings; used
	// by OpServiceStatus when a transient gRPC error happens.
	cachedUp   uint64
	cachedDown uint64
}

// statsClient is the narrow surface readChainCounters/stopActiveChainLocked
// need from xray-core's StatsService client. *xrayapi.Client satisfies it.
type statsClient interface {
	Counters(ctx context.Context) (up, down uint64, err error)
	Close() error
}

var (
	activeSess     *chainState
	stopChainCores = stopBoth
)

func sessionStatus(out *ServiceStatusResult, verify bool) {
	if s := activeSess; s != nil {
		out.SessionID, out.ServerID, out.Mode = s.sessionID, s.serverID, s.mode
		out.Revision, out.ConnectedAt = s.options.Revision, s.connectedAt
		out.setLiveness(s.stopping, s.singbox, s.xray)
		if p := s.policy; verify && p != nil && p.Guard && p.readRules != nil && p.Installed == len(p.rules()) {
			confirmed := p.guardConfirmed
			if err := p.verifyRules(p.readRules); err != nil && confirmed {
				slog.Warn("TUN protection can no longer be confirmed", "scope", "helper", "err", err)
			}
		}
		out.GuardActive = s.policy != nil && s.policy.guardConfirmed
	}
}

func IsCleanupPending() bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	return activeSess != nil && activeSess.stopping
}

// IsChainActive reports whether the daemon has a running chain session.
// Safe for concurrent callers — used by OpServiceStatus to surface chain
// liveness to the user-level bridge for Reconcile-time adoption.
func IsChainActive() bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	return activeSess != nil && !activeSess.stopping
}

// binaryPath looks up an adjacent binary by name. The install copies
// sing-box + xray alongside the daemon into /usr/local/lib/itgray/, so the
// sibling-of-executable layout is enough on Linux (no Wails/Electron split
// or ../cores fallback like Windows). Falls back to the sibling path so a
// spawn error surfaces a recognisable location instead of a $PATH lookup.
func binaryPath(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), name), nil
}

func NewStartChainHandler() Handler {
	return func(ctx context.Context, args json.RawMessage) (result json.RawMessage, startErr error) {
		var a StartChainArgs
		if err := json.Unmarshal(args, &a); err != nil {
			return nil, fmt.Errorf("decode args: %w", err)
		}
		if a.ServerHost == "" || a.ServerPort == 0 {
			return nil, errors.New("server_host, server_port required")
		}
		switch a.Mode {
		case "", "tun":
			if a.TunName == "" {
				return nil, errors.New("tun_name required for tun mode")
			}
		case "sysproxy":
			// no TUN required
		default:
			return nil, errors.New("invalid mode")
		}

		chainMu.Lock()
		defer chainMu.Unlock()
		if activeSess != nil {
			return nil, fmt.Errorf("chain already running (session=%s)", activeSess.sessionID)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := claimStart(&a); err != nil {
			return nil, err
		}
		if err := checkListeners(ctx, &a); err != nil {
			return nil, err
		}

		slog.Info("chain start", slog.String("scope", "helper"), slog.String("mode", a.Mode))

		state := &chainState{sessionID: a.SessionID, serverID: a.ServerID, mode: a.Mode, options: a.SessionOptions}

		// rollback runs in reverse order of operations performed; only the
		// operations whose `done` flag is set actually reverse.
		var doneSingbox, doneXray bool
		rollback := func() {
			failed := false
			if doneXray && state.xray != nil {
				if err := stopChildBestEffort(state.xray, 2*time.Second); err != nil {
					failed = true
					slog.Warn("chain teardown: xray stop failed", slog.String("scope", "helper"),
						slog.String("session", state.sessionID), slog.String("err", logging.RedactError(err)))
				}
			}
			if doneSingbox && state.singbox != nil {
				if err := stopChildBestEffort(state.singbox, 2*time.Second); err != nil {
					failed = true
					slog.Warn("chain teardown: singbox stop failed", slog.String("scope", "helper"),
						slog.String("session", state.sessionID), slog.String("err", logging.RedactError(err)))
				}
			}
			if !failed && state.policy != nil {
				if err := state.policy.close(); err != nil {
					failed = true
					slog.Error("routing rollback failed", "err", err)
				}
			}
			if failed {
				state.stopping = true
				activeSess = state
			}
		}

		// Step 1: prepare runtime dir.
		if err := os.MkdirAll(runtimeDir, 0o750); err != nil {
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "mkdir-runtime-dir"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("mkdir runtime dir: %w", err)
		}

		if a.Mode == "tun" {
			state.policy = &linuxPolicy{}
			if err := state.policy.prepare(&a); err != nil {
				return nil, fmt.Errorf("TUN policy: %w", err)
			}
			var pool poolReservation
			if err := pool.reserve(&a, filepath.Join(runtimeDir, "fakeip-pools.json"), time.Now()); err != nil {
				return nil, err
			}
			defer func() {
				if !doneSingbox {
					startErr = errors.Join(startErr, pool.releaseUnused())
				}
			}()
		}
		sbPath := filepath.Join(runtimeDir, "sing-box.json")
		sbCfg := sanitizeCoreConfig("sing-box", a.SingboxConfig, runtimeDir)
		if err := os.WriteFile(sbPath, sbCfg, 0o640); err != nil { //nolint:gosec // /run/itgray-helper, root-only
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "write-sing-box-config"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("write sing-box config: %w", err)
		}
		xrPath := filepath.Join(runtimeDir, "xray.json")
		xrCfg := sanitizeCoreConfig("xray", a.XrayConfig, runtimeDir)
		if err := os.WriteFile(xrPath, xrCfg, 0o640); err != nil { //nolint:gosec // /run/itgray-helper, root-only
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "write-xray-config"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("write xray config: %w", err)
		}

		sbExe, err := binaryPath("sing-box")
		if err != nil {
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "binary-path-sing-box"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("binary path: %w", err)
		}
		sbLog := filepath.Join(runtimeDir, "sing-box.log")
		if state.policy != nil {
			if err := state.policy.install(); err != nil {
				rollback()
				return nil, fmt.Errorf("TUN policy: %w", err)
			}
		}
		state.singbox, err = spawnCore("sing-box", sbExe,
			[]string{"run", "-c", sbPath},
			sbLog)
		if err != nil {
			rollback()
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "spawn-sing-box"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("spawn sing-box: %w", err)
		}
		doneSingbox = true

		// Step 4: spawn xray.
		xrExe, err := binaryPath("xray")
		if err != nil {
			rollback()
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "binary-path-xray"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("binary path xray: %w", err)
		}
		xrLog := filepath.Join(runtimeDir, "xray.log")
		state.xray, err = spawnCore("xray", xrExe,
			[]string{"-c", xrPath},
			xrLog)
		if err != nil {
			rollback()
			slog.Error("chain start failed", slog.String("scope", "helper"),
				slog.String("stage", "spawn-xray"), slog.String("err", logging.RedactError(err)))
			return nil, fmt.Errorf("spawn xray: %w", err)
		}
		doneXray = true
		if err := awaitChain(ctx, state.singbox, state.xray, &a); err != nil {
			rollback()
			return nil, err
		}
		if state.policy != nil {
			if err := state.policy.check(ctx); err != nil {
				rollback()
				return nil, err
			}
			state.probes = newProbeSession(&a, state.policy.probe)
		}

		// xray is up; create a lazy gRPC client to its StatsService. No dial
		// yet — the first OpServiceStatus call dials, and a failure there is
		// non-fatal (last-cached values are returned).
		state.xrayAPI = xrayapi.New(fmt.Sprintf("127.0.0.1:%d", configgen.XrayAPIPort))

		state.connectedAt = time.Now().UnixMilli()
		activeSess = state

		watcher := coreWatch{args: a, sb: state.singbox, xr: &state.xray, exe: xrExe, dir: runtimeDir,
			active: func() bool { return activeSess == state && !state.stopping },
			onExit: func() { _ = stopChainLocked(state.policy != nil && state.policy.Guard) },
		}
		if state.policy != nil {
			watcher.routable = state.policy.routable
		}
		go watcher.run(ctx)

		slog.Debug("chain start ok", slog.String("scope", "helper"),
			slog.String("session", state.sessionID), slog.String("mode", a.Mode))

		// TunLUID is a Windows-only concept; sing-box owns the TUN on Linux.
		return json.Marshal(StartChainResult{
			SessionID:  state.sessionID,
			TunLUID:    0,
			SingboxPid: state.singbox.Pid(),
			XrayPid:    state.xray.Pid(),
		})
	}
}

// NewStopChainHandler is the OpStopChain handler. It tears the chain
// down (kills both cores) and clears the session. Best-effort: errors are
// accumulated and returned in the response but no individual op aborts.
func NewStopChainHandler() Handler {
	return func(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
		var a StopChainArgs
		if len(args) > 0 {
			if err := json.Unmarshal(args, &a); err != nil {
				return nil, fmt.Errorf("decode args: %w", err)
			}
		}

		chainMu.Lock()
		defer chainMu.Unlock()
		if activeSess == nil {
			startToken = newStartToken()
			return json.RawMessage(`{"status":"no-active-chain"}`), nil
		}
		if a.SessionID == "" || a.SessionID != activeSess.sessionID {
			return nil, errors.New("session id mismatch")
		}

		slog.Info("chain stop", slog.String("scope", "helper"), slog.String("session", activeSess.sessionID))

		errs := stopActiveChainLocked()

		resp := map[string]any{
			"status": "stopped",
		}
		if len(errs) > 0 {
			resp["partial_errors"] = errs
		}
		return json.Marshal(resp)
	}
}

// StopActiveChain tears down the active chain synchronously, with no JSON
// layer. It is intended for in-process callers — chiefly the daemon's
// shutdown branch — that need to kill the supervised cores before the
// daemon process exits, so we don't leak orphan sing-box / xray children.
//
// Safe to call when no chain is active (returns nil). Holds chainMu for
// the duration so it serializes correctly against any in-flight
// OpStopChain handler arriving on the unix socket.
func StopActiveChain() error {
	chainMu.Lock()
	defer chainMu.Unlock()
	if activeSess == nil {
		return nil
	}
	errs := stopActiveChainLocked()
	if len(errs) > 0 {
		return fmt.Errorf("partial: %v", errs)
	}
	return nil
}

// stopActiveChainLocked runs the teardown sequence. The caller MUST hold
// chainMu and MUST have verified activeSess != nil. Returns the list of
// best-effort errors accumulated during teardown (empty slice on full
// success).
func stopActiveChainLocked() []string {
	return stopChainLocked(false)
}

func stopChainLocked(keepGuard bool) []string {
	s := activeSess
	s.stopping = true
	s.probes.stop()
	var errs []string

	xrayErr, sbErr := stopChainCores(2*time.Second, asStopper(s.xray), asStopper(s.singbox))
	if xrayErr != nil {
		errs = append(errs, "xray.Stop: "+xrayErr.Error())
	} else {
		s.xray = nil
	}
	if sbErr != nil {
		errs = append(errs, "singbox.Stop: "+sbErr.Error())
	} else {
		s.singbox = nil
	}

	// Close xray API client (best-effort; the conn may already be unusable
	// because xray itself just exited).
	if s.xrayAPI != nil {
		if err := s.xrayAPI.Close(); err != nil {
			errs = append(errs, "xrayAPI.Close: "+err.Error())
		}
		s.xrayAPI = nil
	}

	if !keepGuard && s.policy != nil && s.singbox == nil && s.xray == nil {
		if err := s.policy.close(); err != nil {
			errs = append(errs, "TUN policy: "+err.Error())
		} else {
			s.policy = nil
		}
	}
	if len(errs) == 0 && !keepGuard {
		activeSess = nil
	}

	if len(errs) > 0 {
		slog.Error("chain stop failed", slog.String("scope", "helper"),
			slog.String("session", s.sessionID), slog.Int("count", len(errs)),
			slog.String("err", strings.Join(errs, "; ")))
	} else {
		slog.Debug("chain stop ok", slog.String("scope", "helper"), slog.String("session", s.sessionID))
	}
	return errs
}

// readChainCounters returns the latest outbound proxy uplink/downlink
// counters from xray-core, falling back to the last cached values if a
// gRPC call fails. Returns (0, 0, false) when no chain is active.
//
// chainMu is held only long enough to snapshot the active session's stats
// client and cached counters, and again afterwards to update the cache —
// the gRPC round-trip itself runs UNLOCKED, under its own bounded deadline
// independent of ctx's lifetime (status.go's caller chain threads the
// daemon's top-level context here, which is otherwise never cancelled
// until process shutdown). This is backend-review finding H4: without it,
// a wedged/slow xray-core StatsService blocks this function forever while
// holding chainMu, which in turn blocks OpStopChain (which also needs
// chainMu) — the user loses the ability to Disconnect.
func readChainCounters(ctx context.Context) (up, down uint64, ok bool) {
	chainMu.Lock()
	sess := activeSess
	if sess == nil || sess.stopping || sess.xrayAPI == nil {
		chainMu.Unlock()
		return 0, 0, false
	}
	client := sess.xrayAPI
	cachedUp, cachedDown := sess.cachedUp, sess.cachedDown
	chainMu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, 1*time.Second)
	defer cancel()
	u, d, err := client.Counters(rctx)
	if err != nil {
		// Transient failure (xray API not yet up, conn blip, or the
		// bounded deadline above expired against a wedged core). Return
		// cached values without raising; they'll refresh next tick.
		return cachedUp, cachedDown, true
	}

	chainMu.Lock()
	// Identity guard: only cache into the session this reading belongs to.
	// If StopChain or a newer StartChain already swapped activeSess while
	// this call was in flight unlocked, don't resurrect stale counters
	// into whatever is active now.
	if activeSess == sess {
		sess.cachedUp = u
		sess.cachedDown = d
	}
	chainMu.Unlock()
	return u, d, true
}
