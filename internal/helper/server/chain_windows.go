package server

import (
	"context"
	"crypto/rand"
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
	"github.com/itg-team/itg-ray/internal/helper/dns"
	"github.com/itg-team/itg-ray/internal/helper/runtime"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/helper/undo"
	"github.com/itg-team/itg-ray/internal/helper/xrayapi"
)

type coreStopper interface {
	Stop(time.Duration) error
}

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

func asStopper(c *supervisor.Child) coreStopper {
	if c == nil {
		return nil
	}
	return c
}

type chainState struct {
	probes               *probeSession
	sessionID            string
	serverID             string
	options              SessionOptions
	connectedAt          int64
	mode                 string
	stopping             bool
	singbox              *supervisor.Child
	xray                 *supervisor.Child
	tunName              string
	tunLUID              uint64
	dnsPrior             *dns.Settings
	nrptName             string
	guard                *windowsGuard
	journaled            bool
	xrayAPI              statsClient
	cachedUp, cachedDown uint64
}

type statsClient interface {
	Counters(context.Context) (uint64, uint64, error)
	Close() error
}

var (
	activeSess      *chainState
	stopChainCores  = stopBoth
	restoreChainDNS = dns.Restore
	removeChainNRPT = dns.RemoveNrptRule
	clearChainUndo  = undo.Clear
	saveChainUndo   = undo.Save
)

func sessionStatus(out *ServiceStatusResult, verify bool) {
	if s := activeSess; s != nil {
		out.SessionID, out.ServerID, out.Mode = s.sessionID, s.serverID, s.mode
		out.Revision, out.ConnectedAt = s.options.Revision, s.connectedAt
		out.setLiveness(s.stopping, s.singbox, s.xray)
		if g := s.guard; verify && g != nil && g.verifyActive != nil {
			err := g.verifyActive()
			if err != nil && g.active {
				slog.Warn("TUN protection can no longer be confirmed", "scope", "helper", "err", err)
			}
			g.active = err == nil
		}
		out.GuardActive = s.guard != nil && s.guard.active
	}
}

func IsCleanupPending() bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	return activeSess != nil && activeSess.stopping
}

func IsChainActive() bool {
	chainMu.Lock()
	defer chainMu.Unlock()
	return activeSess != nil && !activeSess.stopping
}

func binaryPath(name string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(exe)
	for _, path := range []string{filepath.Join(dir, name), filepath.Join(dir, "..", "cores", name)} {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path, nil
		}
	}
	return "", fmt.Errorf("missing core executable: %s", name)
}

func undoPath() string { return runtime.ConfigPath("..\\undo.json") }

func (s *chainState) saveUndo() error {
	j := undo.Journal{TunName: s.tunName, NRPTName: s.nrptName}
	if s.dnsPrior != nil {
		j.DNSPrior = []dns.Settings{*s.dnsPrior}
	}
	if err := saveChainUndo(undoPath(), j); err != nil {
		return fmt.Errorf("save recovery journal: %w", err)
	}
	s.journaled = true
	return nil
}

func (s *chainState) prepareTun(a *StartChainArgs, sbExe, xrExe string) error {
	ad, err := ensureTunAdapter(a.TunName)
	if err != nil {
		return fmt.Errorf("create TUN: %w", err)
	}
	s.tunName, s.tunLUID = a.TunName, ad.LUID()
	if a.KillSwitch {
		guard, err := openGuard(s.tunLUID, a.AllowLAN, sbExe, xrExe)
		s.guard = guard
		if err != nil {
			return fmt.Errorf("install TUN filter: %w", err)
		}
	}
	if a.DnsAlias != "" && len(a.DnsServers) != 0 {
		prior, err := dns.Snapshot(a.DnsAlias)
		if err != nil {
			return fmt.Errorf("snapshot DNS: %w", err)
		}
		target := dns.Settings{InterfaceAlias: a.DnsAlias, InterfaceGUID: prior.InterfaceGUID, Addresses: a.DnsServers}
		prior = prior.WithTarget(target)
		s.dnsPrior = &prior
		if err := s.saveUndo(); err != nil {
			s.dnsPrior = nil
			return err
		}
		if err := dns.Set(target); err != nil {
			return fmt.Errorf("apply DNS: %w", err)
		}
	}
	return nil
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
		default:
			return nil, errors.New("invalid mode")
		}
		chainMu.Lock()
		defer chainMu.Unlock()
		if activeSess != nil {
			return nil, errors.New("chain already running or awaiting cleanup")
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
		if err := undo.RequireClean(undoPath()); err != nil {
			return nil, err
		}
		sbExe, err := binaryPath("sing-box.exe")
		if err != nil {
			return nil, err
		}
		xrExe, err := binaryPath("xray.exe")
		if err != nil {
			return nil, err
		}
		if a.Mode == "tun" {
			a.XrayConfig, err = bindTransports(a.XrayConfig, transportInterface)
			if err != nil {
				return nil, fmt.Errorf("select transport interfaces: %w", err)
			}
		}
		if err := runtime.EnsureClean(); err != nil {
			return nil, err
		}
		var doneSingbox bool
		if a.Mode == "tun" {
			var pool poolReservation
			if err := pool.reserve(&a, filepath.Join(filepath.Dir(runtime.BasePath()), "fakeip-pools.json"), time.Now()); err != nil {
				return nil, err
			}
			defer func() {
				if !doneSingbox {
					startErr = errors.Join(startErr, pool.releaseUnused())
				}
			}()
		}
		for _, core := range []struct {
			name string
			raw  json.RawMessage
		}{{"sing-box", a.SingboxConfig}, {"xray", a.XrayConfig}} {
			if err := runtime.RotateLog(runtime.LogPath(core.name + ".log")); err != nil {
				return nil, err
			}
			cfg := sanitizeCoreConfig(core.name, core.raw, runtime.BasePath())
			if err := os.WriteFile(runtime.ConfigPath(core.name+".json"), cfg, 0o600); err != nil {
				return nil, fmt.Errorf("write %s config: %w", core.name, err)
			}
		}
		s := &chainState{sessionID: a.SessionID, serverID: a.ServerID, mode: a.Mode, options: a.SessionOptions}
		activeSess = s
		defer func() {
			if startErr != nil {
				if errs := stopActiveChainLocked(); len(errs) != 0 {
					startErr = fmt.Errorf("%w; rollback: %s", startErr, strings.Join(errs, "; "))
				}
			}
		}()
		if a.Mode == "tun" {
			if err := s.prepareTun(&a, sbExe, xrExe); err != nil {
				return nil, err
			}
		}
		s.singbox, err = supervisor.Spawn("sing-box", sbExe,
			[]string{"run", "-c", runtime.ConfigPath("sing-box.json")}, runtime.LogPath("sing-box.log"))
		if err != nil {
			return nil, fmt.Errorf("spawn sing-box: %w", err)
		}
		doneSingbox = true
		s.xray, err = supervisor.Spawn("xray", xrExe,
			[]string{"-c", runtime.ConfigPath("xray.json")}, runtime.LogPath("xray.log"))
		if err != nil {
			return nil, fmt.Errorf("spawn xray: %w", err)
		}
		if err := awaitChain(ctx, s.singbox, s.xray, &a); err != nil {
			return nil, err
		}
		if a.Mode == "tun" {
			s.nrptName = "ITGRay-" + rand.Text()
			if err := s.saveUndo(); err != nil {
				s.nrptName = ""
				return nil, err
			}
			if err := dns.AddNrptRule(s.nrptName); err != nil {
				if errors.Is(err, dns.ErrNRPTExists) {
					s.nrptName = ""
				}
				return nil, fmt.Errorf("install NRPT policy: %w", err)
			}
		}
		s.xrayAPI = xrayapi.New(fmt.Sprintf("127.0.0.1:%d", configgen.XrayAPIPort))
		s.connectedAt = time.Now().UnixMilli()
		if a.Mode == "tun" {
			s.probes = newProbeSession(&a, windowsProbe(s.tunLUID, s.guard))
		}
		tunLUID := s.tunLUID
		watcher := coreWatch{args: a, sb: s.singbox, xr: &s.xray, exe: xrExe, dir: runtime.BasePath(),
			active: func() bool { return activeSess == s && !s.stopping },
			onExit: func() { _ = stopChainLocked(s.guard != nil) },
			routes: func() ([]transportRoute, error) { return transportRoutes(tunLUID) },
		}
		go watcher.run(ctx)
		return json.Marshal(StartChainResult{
			SessionID: s.sessionID, TunLUID: s.tunLUID, SingboxPid: s.singbox.Pid(), XrayPid: s.xray.Pid(),
		})
	}
}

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
		resp := map[string]any{"status": "stopped"}
		if errs := stopActiveChainLocked(); len(errs) > 0 {
			resp["partial_errors"] = errs
		}
		return json.Marshal(resp)
	}
}

func StopActiveChain() error {
	chainMu.Lock()
	defer chainMu.Unlock()
	if activeSess == nil {
		return undo.Recover(undoPath(), removeChainNRPT, restoreChainDNS)
	}
	if errs := stopActiveChainLocked(); len(errs) > 0 {
		return fmt.Errorf("partial: %v", errs)
	}
	return nil
}

func stopActiveChainLocked() []string { return stopChainLocked(false) }

func stopChainLocked(keepGuard bool) []string {
	s := activeSess
	s.stopping = true
	s.probes.stop()
	var errs []string
	if keepGuard && s.guard != nil {
		if err := s.guard.retryProbes(); err != nil {
			s.guard.active = false
			errs = append(errs, err.Error())
		}
	}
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
	if s.xrayAPI != nil {
		if err := s.xrayAPI.Close(); err != nil {
			errs = append(errs, "xrayAPI.Close: "+err.Error())
		}
		s.xrayAPI = nil
	}
	if s.nrptName != "" {
		if err := removeChainNRPT(s.nrptName); err != nil {
			errs = append(errs, "dns.RemoveNrptRule: "+err.Error())
		} else {
			s.nrptName = ""
		}
	}
	if s.dnsPrior != nil {
		if err := restoreChainDNS(*s.dnsPrior); err != nil {
			errs = append(errs, "dns.Restore: "+err.Error())
		} else {
			s.dnsPrior = nil
		}
	}
	if s.tunName != "" && s.singbox == nil {
		if err := closeTunAdapter(s.tunName); err != nil {
			errs = append(errs, "close TUN: "+err.Error())
		} else {
			s.tunName = ""
		}
	}
	if !keepGuard && s.guard != nil && s.singbox == nil && s.xray == nil {
		if err := s.guard.Close(); err != nil {
			errs = append(errs, "remove TUN filter: "+err.Error())
		} else {
			s.guard = nil
		}
	}
	if s.journaled {
		if len(errs) != 0 {
			if err := s.saveUndo(); err != nil {
				errs = append(errs, err.Error())
			}
		} else if err := clearChainUndo(undoPath()); err != nil {
			errs = append(errs, "undo.Clear: "+err.Error())
		} else {
			s.journaled = false
		}
	}
	if len(errs) > 0 {
		slog.Error("chain stop failed", "scope", "helper", "err", strings.Join(errs, "; "))
	} else if !keepGuard {
		activeSess = nil
	}
	return errs
}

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
	rctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	u, d, err := client.Counters(rctx)
	if err != nil {
		return cachedUp, cachedDown, true
	}
	chainMu.Lock()
	if activeSess == sess && !sess.stopping {
		sess.cachedUp = u
		sess.cachedDown = d
	}
	chainMu.Unlock()
	return u, d, true
}
