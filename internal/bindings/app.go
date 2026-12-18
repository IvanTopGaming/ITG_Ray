// Package bindings hosts the Wails JS bindings. Each service is a thin
// translator: validate input → call internal/* package → translate to DTO.
package bindings

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
)

// ServerStore is the read/write surface the binding services need from
// internal/server. The real internal/server package exposes free functions
// Load/Save rather than an interface; main.go adapts them via a tiny shim.
// The interface makes the bindings unit-testable without touching the
// on-disk file. Save is required by ServersService.ToggleFavorite (and
// future mutators); AppService only consumes Load.
type ServerStore interface {
	Load() ([]server.Server, error)
	Save([]server.Server) error
}

// SubStore is the read/write surface the binding services need from
// internal/subscription. AppService consumes only Load(); SubsService.Add /
// Remove / SyncOne use Save() (full-list rewrite, atomic) plus UpdateMeta()
// for post-sync timestamp/status writes. internal/subscription.FileStore
// implements all three; the interface keeps tests insulated from disk I/O.
//
// Concurrency note: FileStore.UpdateMeta acquires a per-path mutex around its
// load-mutate-save cycle, but FileStore.Save does NOT — it relies on the
// atomic tmp+rename only. Today the JS event loop serialises Add / Remove /
// SyncOne calls so the asymmetry is latent. Once tray writes (C.T13) land,
// FileStore.Save should take the same per-path lock or the binding-level
// mutators must hold their own.
type SubStore interface {
	Load() ([]subscription.Stored, error)
	Save([]subscription.Stored) error
	UpdateMeta(id, sourceURL string, at time.Time, status, message string, headers *subscription.Headers) error
}

// HelperProber returns the current helper-service state.
type HelperProber func() (state string)

// ChainStatuser is the surface AppService needs from chainctl.Controller.
// chainctl.Controller satisfies it directly via its Status() method.
type ChainStatuser interface {
	Status() (hub.ChainStatus, *server.Server, chainctl.Mode)
}

// ConfigViewer is the surface AppService needs from ConfigStore.
// bindings.ConfigStore satisfies it directly via its View() method.
type ConfigViewer interface {
	View() (hub.SettingsView, error)
}

// NetworkLoader is the closure AppService uses to read the persisted
// Network section. Reserved for future use (no current consumer).
type NetworkLoader func() (config.Network, error)

// AppDeps groups the dependencies passed in from main.go.
type AppDeps struct {
	SavedRevision func([]server.Server, string) (config.Revision, error)
	DataDir       string
	Hub           *hub.Hub
	Version       string
	ServerStore   ServerStore
	SubStore      SubStore
	HelperProber  HelperProber // closure that returns helper state ("running"|"stopped"|"missing")
	// Chain is the source of live status/server/mode for GetSnapshot. Nil
	// is tolerated (yields StatusIdle / Mode("tun")); production wiring
	// guarantees non-nil.
	Chain        ChainStatuser
	ConfigViewer ConfigViewer // source of SettingsView (replaces hardcoded collectSettings)
	// XraySOCKSPort is the port of xray's local SOCKS5 inbound. GetPublicIP
	// dials this regardless of mode so the request is resolved+egressed by
	// the proxy chain — bypassing Go runtime's pure-Go DNS resolver, which
	// hangs on the TUN adapter's broken hijack-dns endpoint (198.18.0.2).
	XraySOCKSPort int
}

// AppService implements the App.* bindings (GetSnapshot, GetVersion, Quit).
type AppService struct {
	d       *AppDeps
	ipCache publicIPCache
}

// NewAppService constructs a new AppService. AppDeps is taken by pointer so
// later tasks can grow it without re-introducing gocritic hugeParam
// suppressions on every binding constructor in internal/bindings/.
func NewAppService(d *AppDeps) *AppService {
	return &AppService{d: d}
}

// GetVersion returns the build version string.
func (a *AppService) GetVersion() string { return a.d.Version }

// Quit is a no-op in the Electron build. The Electron main process
// owns app shutdown via the "app.quit" ipcMain handler — see
// cmd/itgray-electron/src/main/ipc.ts.
func (a *AppService) Quit() {}

// idleModeFromSettings resolves the idle/default connect mode from the
// persisted Network.DefaultMode setting, falling back to the platform
// default for "auto"/unset values. This makes the Dashboard mode toggle's
// persisted choice survive restarts.
func idleModeFromSettings(m string) chainctl.Mode {
	switch chainctl.Mode(m) {
	case chainctl.ModeTUN, chainctl.ModeSysProxy:
		return chainctl.Mode(m)
	default:
		return defaultIdleMode()
	}
}

// GetSnapshot collects the current app state into a Snapshot DTO.
func (a *AppService) GetSnapshot() (hub.Snapshot, error) {
	unlock, err := datastore.Acquire(context.Background(), a.d.DataDir)
	if err != nil {
		return hub.Snapshot{}, err
	}
	servers, err := a.d.ServerStore.Load()
	if err != nil {
		unlock()
		return hub.Snapshot{}, fmt.Errorf("server.Load: %w", err)
	}
	subs, err := a.d.SubStore.Load()
	if err != nil {
		unlock()
		return hub.Snapshot{}, fmt.Errorf("sub.Load: %w", err)
	}
	settings, err := a.d.ConfigViewer.View()
	if err != nil {
		unlock()
		return hub.Snapshot{}, fmt.Errorf("settings.View: %w", err)
	}

	st := hub.StatusIdle
	mode := idleModeFromSettings(settings.Network.DefaultMode)
	var current *hub.ServerView
	var session *hub.SessionView
	if a.d.Chain != nil {
		var srv *server.Server
		if controller, ok := a.d.Chain.(interface {
			SessionStatus() (hub.ChainStatus, *server.Server, chainctl.Mode, chainctl.SessionInfo)
		}); ok {
			var info chainctl.SessionInfo
			st, srv, mode, info = controller.SessionStatus()
			if st != hub.StatusIdle || info.Unavailable {
				session = &hub.SessionView{
					ID: info.ID, ServerID: info.ServerID, LastConfirmedAt: info.LastConfirmedAt, ConnectedAt: info.ConnectedAt,
					StatusUnavailable: info.Unavailable, CleanupPending: info.CleanupPending,
					LocalReady: st == hub.StatusConnected && !info.Unavailable, LastProxyDownlinkAt: info.LastProxyDownlinkAt,
					GuardActive: info.GuardActive, AppliedRevision: info.Revision.ID(),
					TunStack: info.Revision.TUNStack,
				}
				if st == hub.StatusConnected && a.d.SavedRevision != nil {
					saved, err := a.d.SavedRevision(servers, info.ServerID)
					if err != nil {
						session.PendingChanges = []string{"unreadable"}
					} else {
						if mode != chainctl.ModeTUN {
							saved.TUNStack = ""
						}
						session.SavedRevision = saved.ID()
						session.PendingChanges = info.Revision.Changes(saved)
					}
					session.ReconnectRequired = len(session.PendingChanges) > 0
				}
			}
		} else {
			st, srv, mode = a.d.Chain.Status()
		}
		if mode == "" {
			mode = idleModeFromSettings(settings.Network.DefaultMode)
		}
		if srv != nil {
			views := toServerViews([]server.Server{*srv}, subOriginByID(subs))
			view := views[0]
			current = &view
		}
	}
	unlock()
	return hub.Snapshot{
		Session:       session,
		Status:        st,
		CurrentServer: current,
		Mode:          string(mode),
		Speeds:        hub.SpeedSample{At: time.Now()},
		HelperState:   a.probeHelper(),
		Servers:       toServerViews(servers, subOriginByID(subs)),
		Subs:          toSubViews(subs, serverCountBySource(servers)),
		Settings:      settings,
		Onboarded:     a.isOnboarded(),
		Version:       a.d.Version,
	}, nil
}

func (a *AppService) probeHelper() string {
	if a.d.HelperProber == nil {
		return "missing"
	}
	return a.d.HelperProber()
}

func (a *AppService) isOnboarded() bool {
	_, err := os.Stat(filepath.Join(a.d.DataDir, ".onboarded"))
	return err == nil
}

func toServerViews(in []server.Server, originByID map[string]string) []hub.ServerView {
	out := make([]hub.ServerView, 0, len(in))
	for i := range in {
		s := in[i]
		latency := 0
		if s.LatencyMS != nil {
			latency = *s.LatencyMS
		}
		originType := s.Origin
		if originType == "" {
			originType = server.OriginManual
			if s.SourceID != "" {
				originType = server.OriginSubscription
			}
		}
		origin := string(originType)
		if originType == server.OriginSubscription {
			if label := originByID[s.SourceID]; label != "" {
				origin = label
			} else if s.SourceID != "" {
				origin = s.SourceID
			}
		}
		country, displayName := extractLeadingFlagEmoji(s.Name)
		out = append(out, hub.ServerView{
			ID:         s.ID,
			Name:       displayName,
			Country:    country, // From flag-emoji prefix in name; geo-IP enrichment (plan-c-geoip) can override later.
			Address:    hostPort(s.Vless.Address, s.Vless.Port),
			Transport:  s.Vless.Transport.String(),
			Security:   s.Vless.Security.String(),
			LatencyMs:  latency,
			Origin:     origin,
			OriginType: string(originType),
			Favorite:   s.Favorite,
			Tags:       append([]string(nil), s.Tags...),
			URI:        s.Vless.URL(),
			SourceID:   s.SourceID,
		})
	}
	return out
}

func toSubViews(in []subscription.Stored, serverCount map[string]int) []hub.SubView {
	out := make([]hub.SubView, 0, len(in))
	for i := range in {
		s := in[i]
		out = append(out, hub.SubView{
			ID:              s.ID,
			Name:            s.DisplayName(),
			URL:             s.URL,
			UpdateInterval:  int(s.Interval(0) / time.Second),
			LastSyncAt:      s.LastSyncAt,
			LastSyncStatus:  s.LastStatus,
			LastSyncMessage: s.LastMessage,
			ServerCount:     serverCount[s.ID],
			Upload:          s.Upload,
			Download:        s.Download,
			Total:           s.Total,
			Expire:          s.Expire,
			UserAgent:       s.UserAgent,
		})
	}
	return out
}

// subOriginByID maps a subscription's ID to its display name (for ServerView.Origin).
// The empty-key entry is reserved for manual servers, which carry no SourceID;
// stored entries with empty IDs (corrupt files) are skipped so they cannot
// shadow the sentinel.
func subOriginByID(subs []subscription.Stored) map[string]string {
	m := make(map[string]string, len(subs)+1)
	for i := range subs {
		s := subs[i]
		if s.ID == "" {
			continue
		}
		name := s.DisplayName()
		if name == "" {
			name = s.ID
		}
		m[s.ID] = name
	}
	m[""] = "manual"
	return m
}

// serverCountBySource counts servers grouped by their SourceID (subscription).
func serverCountBySource(servers []server.Server) map[string]int {
	m := make(map[string]int)
	for i := range servers {
		m[servers[i].SourceID]++
	}
	return m
}

// hostPort formats address:port, bracketing IPv6 addresses per RFC 3986.
//
// TODO: drop in favour of an exported server.Server.Address() once internal/server
// promotes its private hostPort helper.
func hostPort(addr string, port uint16) string {
	if addr == "" && port == 0 {
		return ""
	}
	if strings.Contains(addr, ":") {
		return fmt.Sprintf("[%s]:%d", addr, port)
	}
	return fmt.Sprintf("%s:%d", addr, port)
}
