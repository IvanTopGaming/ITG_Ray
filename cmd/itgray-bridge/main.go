// Command itgray-bridge is the JSON-RPC backend for the Electron-based
// ITG Ray GUI. It reads requests from stdin, writes responses to stdout.
// Phase 0: app.ping. Phase 3.A: app.getSnapshot + onboarding.*.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/itg-team/itg-ray/cmd/itgray-bridge/bus"
	"github.com/itg-team/itg-ray/cmd/itgray-bridge/dispatcher"
	"github.com/itg-team/itg-ray/cmd/itgray-bridge/forwarder"
	"github.com/itg-team/itg-ray/cmd/itgray-bridge/handlers"
	"github.com/itg-team/itg-ray/internal/bindings"
	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/geo"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/logstream"
	"github.com/itg-team/itg-ray/internal/refresh"
	"github.com/itg-team/itg-ray/internal/routebind"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/stats"
	"github.com/itg-team/itg-ray/internal/subscription"
	"github.com/itg-team/itg-ray/internal/sysproxy"
)

// BuildDate is overridden at build time via -ldflags "-X main.BuildDate=...".
var BuildDate = ""

// lockedWriter serializes writes to an underlying io.Writer so dispatcher
// responses and bus notifications never interleave on stdout. Required
// because both subsystems use independent json.Encoder instances and
// Windows pipe writes are not atomic.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// serversFileStore adapts the package-level server.Load / server.Save
// to bindings.ServerStore. Mirrors the same struct in cmd/itgray-gui/main.go.
type serversFileStore struct{ path string }

func (s serversFileStore) Load() ([]server.Server, error)  { return server.Load(s.path) }
func (s serversFileStore) Save(list []server.Server) error { return server.Save(s.path, list) }

// serverStoreGetter adapts the bindings.ServerStore (Load/Save) shape to
// chainctl's per-id Get surface. Mirrors cmd/itgray-gui/main.go:246.
type serverStoreGetter struct{ ss serversFileStore }

// Get returns the server matching id, or (nil, nil) if not found. Errors
// from Load propagate. Mirrors cmd/itgray-gui/main.go:250.
func (g serverStoreGetter) Get(id string) (*server.Server, error) {
	unlock, err := datastore.Acquire(context.Background(), filepath.Dir(g.ss.path))
	if err != nil {
		return nil, err
	}
	defer unlock()
	list, err := g.ss.Load()
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i], nil
		}
	}
	return nil, nil
}

func defaultDataDir() string {
	if v := os.Getenv("ITGRAY_DATA_DIR"); v != "" {
		return v
	}
	cfg, err := os.UserConfigDir()
	if err != nil || cfg == "" {
		// Fallback: home-dir/.config-style path. Only triggered if both
		// XDG and HOME are unset; in that case the bridge will fail at
		// store load time and surface an error to the renderer.
		return filepath.Join(".", "ITG Ray")
	}
	return filepath.Join(cfg, "ITG Ray")
}

func main() {
	out := &lockedWriter{w: os.Stdout}

	dataDir := defaultDataDir()
	configPath := filepath.Join(dataDir, "config.json")
	serverStore := serversFileStore{path: filepath.Join(dataDir, "servers.json")}
	bindingIssues := &routebind.Issues{}
	subStore := subscription.FileStore{Path: filepath.Join(dataDir, "subscriptions.json")}

	configStore := bindings.NewConfigStore(configPath, handlers.Version, BuildDate)
	onboardingSvc := bindings.NewOnboardingService(bindings.OnboardingDeps{DataDir: dataDir})

	settingsSvc := bindings.NewSettingsService(bindings.SettingsDeps{
		Store: configStore,
		// Hub is nil — Phase 4 wires hub.EventSettings forwarding through
		// bus.Emit. Without a Hub, Update succeeds but no bridge → main
		// notification is published. The renderer either uses the returned
		// SettingsView or calls Get to refresh.
		Hub: nil,
	})
	helperSvc := bindings.NewHelperService()

	// Bridge owns its own hub. ServersService and SubsService publish
	// servers.changed / sub.synced events into it; Phase 4 will subscribe
	// a forwarder that emits them as JSON-RPC notifications over stdout.
	h := hub.New()

	logLevelString := "info"
	if cfg, cerr := config.Load(configPath); cerr == nil && cfg.Debug.LogLevel != "" {
		logLevelString = cfg.Debug.LogLevel
	}
	logPath := filepath.Join(dataDir, "logs", "app.log")
	logWriter := io.MultiWriter(os.Stderr, logging.NewRotatingWriter(logPath, 5*1024*1024, 3))
	logLevel := logging.LevelFromString(logLevelString)
	logBuf := logstream.New(h, 2000)
	slog.SetDefault(slog.New(logstream.NewTapHandler(
		logging.NewHandler(logWriter, logLevel), logBuf)))

	resolveInput := subscription.NewInputResolver(dataDir, handlers.Version)

	// One lock shared by both services that rewrite servers.json /
	// subscriptions.json. The dispatcher runs handlers concurrently, so a
	// subscription sync and a server edit can otherwise each load the list,
	// modify their own copy and save, silently dropping the other's change.
	storeLock := bindings.NewDataLock(dataDir)

	var rulesSvc *bindings.RulesService
	subsSvc := bindings.NewSubsService(bindings.SubsDeps{
		SubStore:    subStore,
		ServerStore: serverStore,
		Hub:         h,
		StoreLock:   storeLock,
		ApplyRouting: func(subID, subName, link string) error {
			if rulesSvc == nil {
				return errors.New("rules service not ready")
			}
			return rulesSvc.ApplyProviderRouting(subID, subName, link)
		},
		SettingsView: func() hub.SettingsView {
			view, verr := configStore.View()
			if verr != nil {
				return hub.SettingsView{}
			}
			return view
		},
		ResolveInput: resolveInput,
	})

	// helperProber wraps HelperService.Status: bindings.AppService uses
	// it to populate Snapshot.HelperState. SCM error or non-Windows stub
	// collapses to "missing" so the renderer wizard fires on a fresh box.
	helperProber := func() string {
		state, err := helperSvc.Status()
		if err != nil {
			return "missing"
		}
		return state
	}

	// chainctl needs a Get-by-id surface; wrap the existing serverStore
	// via serverStoreGetter (defined in main.go above). helperBootCtx is
	// a short-lived context used only by the Windows named-pipe dial
	// inside newHelperClient; the helper client itself does not capture
	// it, so we cancel inline. Mirrors cmd/itgray-gui/main.go:104-110.
	helperBootCtx, cancelHelperBoot := context.WithCancel(context.Background())
	helperClient := newHelperClient(helperBootCtx)
	cancelHelperBoot()

	// networkLoader reads the user's persisted config.json on every
	// Connect cycle — same closure as cmd/itgray-gui/main.go:121-126
	// so chainctl reads exactly what SettingsService.Update writes.
	networkLoader := func() (config.Network, error) {
		c, err := config.Load(configPath)
		if err != nil {
			return config.Network{}, err
		}
		return c.Network, nil
	}

	// killSwitchLoader mirrors networkLoader: reads the persisted
	// config.json so the poller's chain-drop handler branches on exactly
	// what SettingsService.Update wrote.
	killSwitchLoader := func() (config.KillSwitch, error) {
		c, err := config.Load(configPath)
		if err != nil {
			return config.KillSwitch{}, err
		}
		return c.KillSwitch, nil
	}

	ruleStore := rules.NewStore(dataDir)
	rulesSvc = bindings.NewRulesService(bindings.RulesDeps{
		Store:       ruleStore,
		Hub:         h,
		Issues:      bindingIssues,
		ServersPath: filepath.Join(dataDir, "servers.json"),
	})
	watchBindings(h, rulesSvc.Rebind, filepath.Join(dataDir, "servers.json"), bindingIssues)

	geoMgr := geo.NewManager(dataDir, func(done, total int64) {
		h.Publish(hub.Event{
			Name:    hub.EventGeoProgress,
			Payload: map[string]any{"done": done, "total": total},
		})
	})

	builder := connectionBuilder(dataDir, configPath, ruleStore, geoMgr, bindingIssues)
	chainCtrl := chainctl.New(&chainctl.Deps{
		DataDir:      dataDir,
		ServerStore:  serverStoreGetter{ss: serverStore},
		Helper:       helperClient,
		Sysproxy:     sysproxy.New(),
		Hub:          h,
		BuildConfigs: builder.Prepare,
		Network:      networkLoader,
		KillSwitch:   killSwitchLoader,
	})

	// AppService now wired with live Chain, HelperProber, and the SOCKS
	// port GetPublicIP uses to route the HTTP request via xray. Quit is
	// a no-op on the bridge — the Electron main process owns shutdown via
	// its "app.quit" ipcMain handler.
	appSvc := bindings.NewAppService(&bindings.AppDeps{
		SavedRevision: builder.SavedRevision,
		DataDir:       dataDir,
		Version:       handlers.Version,
		ServerStore:   serverStore,
		SubStore:      subStore,
		ConfigViewer:  configStore,
		HelperProber:  helperProber,
		Chain:         chainCtrl,
		XraySOCKSPort: defaultXrayPort,
	})

	routingClient, err := newRoutingClient(dataDir)
	if err != nil {
		slog.Error("bridge: clash secret unavailable", slog.String("scope", "bridge"), slog.String("err", err.Error()))
	}
	runDeps := bindings.RunDeps{Chain: chainCtrl, Hub: h}
	if routingClient != nil {
		runDeps.Routing = routingClient
	}
	runSvc := bindings.NewRunService(runDeps)
	if routingClient != nil {
		watchRouting(h, runSvc.PublishRoutingMode)
	}

	statsSessionID := func() string {
		st, _, _, session := chainCtrl.SessionStatus()
		if st != hub.StatusConnected {
			return ""
		}
		if session.ID == "" {
			return "legacy"
		}
		return session.ID
	}
	var statsSvc *bindings.StatsService
	var statsCollector *stats.Collector
	var statsStore *stats.Store
	if routingClient != nil {
		statsStore, err = stats.OpenStore(filepath.Join(dataDir, "stats.db"))
		if err != nil {
			slog.Error("bridge: stats store unavailable", slog.String("scope", "stats"), slog.String("err", err.Error()))
			statsStore = nil
		}
	}
	if statsStore != nil {
		statsCollector = stats.NewCollector(routingClient, statsStore, func() string {
			_, srv, _ := chainCtrl.Status()
			if srv == nil {
				return ""
			}
			return srv.ID
		}, time.Now)
		logBuf.OnLine(statsCollector.OnLogLine)
		statsSvc = bindings.NewStatsService(bindings.StatsDeps{
			Store:       statsStore,
			Collector:   statsCollector,
			Rules:       ruleStore,
			ServersPath: filepath.Join(dataDir, "servers.json"),
		})
	}

	serversSvc := bindings.NewServersService(bindings.ServersDeps{
		HelperAddress: logHelperAddr,
		ServerStore:   serverStore,
		Hub:           h,
		ActiveServer:  chainCtrl,
		SubStore:      subStore,
		StoreLock:     storeLock,
	})

	logPoller := logstream.NewPoller(logBuf, newLogReader(logHelperAddr))
	logSvc := bindings.NewLogService(bindings.LogDeps{
		Buffer: logBuf,
		LogDir: bridgeLogDir(dataDir),
	})

	d := dispatcher.New()

	quietMethods := map[string]bool{
		"app.getPublicIP": true,
		"app.getSnapshot": true,
		"helper.status":   true,
	}
	d.Observer = func(method string, params json.RawMessage, err error, dur time.Duration) {
		st, srv, mode := chainCtrl.Status()
		serverID := ""
		if srv != nil {
			serverID = srv.ID
		}
		args := logging.Redact(string(params))
		if len(args) > 200 {
			args = args[:200] + "…"
		}
		attrs := []any{
			slog.String("scope", "rpc"),
			slog.String("method", method),
			slog.String("state", string(st)),
			slog.String("server", serverID),
			slog.String("mode", string(mode)),
			slog.String("args", args),
			slog.Duration("dur", dur),
		}
		switch {
		case err != nil:
			slog.Error("rpc call failed", append(attrs, slog.String("err", err.Error()))...)
		case quietMethods[method]:
			slog.Debug("rpc call", attrs...)
		default:
			slog.Info("rpc call", attrs...)
		}
	}

	app := handlers.AppHandlers{Snap: appSvc}
	d.Register("app.ping", app.Ping)
	d.Register("app.getSnapshot", app.GetSnapshot)
	d.Register("app.getPublicIP", app.GetPublicIP)

	onboarding := handlers.OnboardingHandlers{Svc: onboardingSvc}
	d.Register("onboarding.getState", onboarding.GetState)
	d.Register("onboarding.complete", onboarding.Complete)
	d.Register("onboarding.skip", onboarding.Skip)

	settings := handlers.SettingsHandlers{Svc: settingsSvc}
	d.Register("settings.get", settings.Get)
	d.Register("settings.update", settings.Update)

	helper := handlers.HelperHandlers{Svc: helperSvc, HelperVersion: helperVersionProbe(newLogReader(logHelperAddr))}
	d.Register("helper.status", helper.Status)
	d.Register("helper.install", helper.Install)
	d.Register("helper.start", helper.Start)
	d.Register("helper.stop", helper.Stop)
	d.Register("helper.restart", helper.Restart)
	d.Register("helper.reinstall", helper.Reinstall)
	d.Register("helper.installLinux", helper.InstallLinux)
	d.Register("helper.uninstallLinux", helper.UninstallLinux)
	d.Register("helper.startLinux", helper.StartLinux)
	d.Register("helper.stopLinux", helper.StopLinux)
	d.Register("helper.restartLinux", helper.RestartLinux)

	servers := handlers.ServersHandlers{Svc: serversSvc}
	d.Register("servers.list", servers.List)
	d.Register("servers.add", servers.Add)
	d.Register("servers.edit", servers.Edit)
	d.Register("servers.remove", servers.Remove)
	d.Register("servers.toggleFavorite", servers.ToggleFavorite)
	d.Register("servers.testLatency", servers.TestLatency)

	subs := handlers.SubsHandlers{Svc: subsSvc}
	d.Register("subs.list", subs.List)
	d.Register("subs.add", subs.Add)
	d.Register("subs.edit", subs.Edit)
	d.Register("subs.remove", subs.Remove)
	d.Register("subs.syncOne", subs.SyncOne)
	d.Register("subs.syncAll", subs.SyncAll)
	d.Register("subs.cancelSync", subs.CancelSync)
	d.Register("subs.cancelAll", subs.CancelAll)

	rulesH := handlers.RulesHandlers{Svc: rulesSvc}
	d.Register("rules.list", rulesH.List)
	d.Register("rules.replaceAll", rulesH.ReplaceAll)
	d.Register("rules.groupAdd", rulesH.GroupAdd)
	d.Register("rules.groupEdit", rulesH.GroupEdit)
	d.Register("rules.groupRemove", rulesH.GroupRemove)
	d.Register("rules.ruleAdd", rulesH.RuleAdd)
	d.Register("rules.ruleEdit", rulesH.RuleEdit)
	d.Register("rules.ruleRemove", rulesH.RuleRemove)
	d.Register("rules.ruleToggle", rulesH.RuleToggle)
	d.Register("rules.ruleMove", rulesH.RuleMove)
	d.Register("rules.importPreview", rulesH.ImportPreview)
	d.Register("rules.importApply", rulesH.ImportApply)
	d.Register("rules.exportGroup", rulesH.ExportGroup)

	run := handlers.RunHandlers{Svc: runSvc}
	d.Register("run.connect", run.Connect)
	d.Register("run.disconnect", run.Disconnect)
	d.Register("run.reconnect", run.Reconnect)
	d.Register("run.switchMode", run.SwitchMode)
	d.Register("run.setRoutingMode", run.SetRoutingMode)

	statsH := handlers.StatsHandlers{}
	if statsSvc != nil {
		statsH.Svc = statsSvc
	}
	d.Register("stats.overview", statsH.Overview)
	d.Register("stats.connections", statsH.Connections)
	d.Register("stats.clear", statsH.Clear)
	d.Register("run.getRoutingMode", run.GetRoutingMode)

	geoH := handlers.GeoHandlers{Svc: &geoService{
		mgr:        geoMgr,
		configPath: configPath,
		dataDir:    dataDir,
		ruleStore:  ruleStore,
	}}
	d.Register("geo.refresh", geoH.Refresh)

	logsH := handlers.LogsHandlers{Svc: logSvc}
	d.Register("logs.start", logsH.Start)
	d.Register("logs.stop", logsH.Stop)
	d.Register("logs.openFolder", logsH.OpenFolder)
	d.Register("logs.dirInfo", logsH.DirInfo)
	d.Register("logs.export", func(_ context.Context, _ json.RawMessage) (any, error) {
		return map[string]string{"text": combinedExport(logPath, 3, logBuf.Snapshot())}, nil
	})

	// Bus serializes outbound JSON-RPC notifications onto stdout.
	b := bus.New(out)

	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)

	// Start the hub→bus forwarder. Subscribes synchronously (so no
	// events are lost if the dispatcher delivers a request immediately),
	// then drains in a goroutine until ctx is cancelled. waitFwd blocks
	// until the goroutine has flushed any buffered events — call it after
	// d.Serve so in-flight notifications reach stdout before main exits.
	waitFwd := forwarder.Forwarder{Hub: h, Bus: b}.Start(ctx)

	// Start the background subscription auto-refresh loop (per-sub interval
	// from config, first tick within 30s of launch). OnSync republishes hub
	// events so the renderer's subs/servers stores refresh live. This was
	// previously wired only in itgray-cli, so the Electron app never
	// auto-updated subscriptions.
	refreshDriver := refresh.NewDriver(refresh.Config{
		DataDir:      dataDir,
		ApplyRouting: rulesSvc.ApplyProviderRouting,
		ResolveInput: resolveInput,
		Subs:         &subStore,
		ServersPath:  serverStore.path,
		ServersLock:  storeLock,
		Log:          slog.Default(),
		OnSync: func(subID string) {
			h.Publish(hub.Event{Name: hub.EventSubSynced, Payload: map[string]any{"id": subID}})
			h.Publish(hub.Event{Name: hub.EventServersChanged, Payload: map[string]any{}})
		},
	})
	go func() { _ = refreshDriver.Run(ctx) }()

	// Tail the engine logs for the whole bridge lifetime, not only while the
	// Logs tab is open. Starting the poller on tab open meant every first
	// visit began with an empty buffer and a catch-up read of the session
	// logs; keeping it running means the tab opens straight onto the newest
	// lines and only has to pick up what arrives afterwards.
	logPoller.Start(ctx)

	stopStats := func() {}
	if statsCollector != nil {
		stopStats = runStats(ctx, h, statsCollector, statsStore, statsSessionID, routingClient)
	}

	// Announce bridge readiness. Renderer gates mutation buttons on
	// this state; "restarting"/"failed" are emitted by Electron main
	// (it owns the spawn lifecycle), not by the bridge itself.
	b.Emit("bridge.state", map[string]string{"state": "running"})

	// Adopt a chain that the helper kept alive across our restart so
	// the renderer's first GetSnapshot/vpn:status reflects connected
	// state instead of forcing the user to reconnect. Safe no-op when
	// the helper reports idle.
	chainCtrl.ReconcileOnStartup(ctx)

	serveErr := d.Serve(ctx, os.Stdin, out)

	// Cancel context so the forwarder goroutine exits its drain loop,
	// then wait for it to flush any buffered hub events before main
	// returns (avoids silent drop of notifications queued mid-request).
	cancel()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		stopStats()
		waitFwd()
	}()
	select {
	case <-drained:
	case <-time.After(5 * time.Second):
		serveErr = errors.Join(serveErr, errors.New("bridge shutdown timed out draining statistics and events"))
	}
	if serveErr != nil {
		fmt.Fprintln(os.Stderr, "bridge: serve:", serveErr)
		os.Exit(1)
	}
}
