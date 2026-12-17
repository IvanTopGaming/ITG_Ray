package bindings

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/clashapi"
	"github.com/itg-team/itg-ray/internal/hub"
)

// RunDeps groups the dependencies for RunService. Hub is captured so
// future event-emitting helpers (e.g. preflight warnings) have a place
// to land without changing the public surface.
type RunDeps struct {
	Chain *chainctl.Controller
	Hub   *hub.Hub

	Routing   RoutingAPI
	Connected func() bool
}

type RoutingAPI interface {
	Mode(ctx context.Context) (string, error)
	SetMode(ctx context.Context, mode string) error
	CloseConnections(ctx context.Context) error
}

// RunService implements the Run.* bindings (Connect / Disconnect /
// GetStatus). It is a thin translator between the JS surface and the
// chainctl.Controller orchestrator: status transitions and errors flow
// to the frontend via hub events that chainctl already publishes.
type RunService struct {
	d         RunDeps
	routingMu sync.Mutex
}

// NewRunService constructs a new RunService.
func NewRunService(d RunDeps) *RunService { return &RunService{d: d} }

// Connect kicks off a connect attempt for the given server in the given
// mode ("tun" | "sysproxy"). The call is non-blocking — the
// frontend tracks progress via vpn:status / chain:error events.
//
// Wails v2.11 does not auto-inject ctx for service methods, so a fresh
// context.Background() is passed down to chainctl. The accepted tradeoff
// is no cancellation from the JS side; chainctl owns its own internal
// timeouts on each chain step.
func (r *RunService) Connect(serverID, mode string) error {
	return r.d.Chain.Start(context.Background(), serverID, chainctl.Mode(mode))
}

// Disconnect tears down the active chain. Idempotent: calling on an
// already-idle controller is a no-op and returns nil.
func (r *RunService) Disconnect() error {
	return r.d.Chain.Stop(context.Background())
}

func (r *RunService) Reconnect(ctx context.Context, serverID, mode string) error {
	return r.d.Chain.Reconnect(ctx, serverID, chainctl.Mode(mode))
}

// GetStatus returns the cached chain state as a JSON-serialisable map.
// Reads from the Controller's in-memory snapshot — does not touch the
// helper synchronously.
func (r *RunService) GetStatus() map[string]any {
	st, srv, mode, session := r.d.Chain.SessionStatus()
	out := map[string]any{
		"status":              string(st),
		"mode":                string(mode),
		"sessionId":           session.ID,
		"guardActive":         session.GuardActive,
		"cleanupPending":      session.CleanupPending,
		"statusUnavailable":   session.Unavailable,
		"lastConfirmedAt":     session.LastConfirmedAt,
		"localReady":          st == hub.StatusConnected && !session.Unavailable,
		"lastProxyDownlinkAt": session.LastProxyDownlinkAt,
		"connectedAt":         session.ConnectedAt,
		"appliedRevision":     session.Revision.ID(),
	}
	if session.ServerID != "" {
		out["serverId"] = session.ServerID
	}
	if srv != nil {
		out["serverId"] = srv.ID
		out["serverName"] = srv.Name
	}
	return out
}

var errNotConnected = errors.New("routing mode: not connected")
var errSessionChanged = errors.New("routing mode: session changed")

func (r *RunService) routingSession() (string, bool) {
	if r.d.Connected != nil {
		return "", r.d.Connected()
	}
	if r.d.Chain == nil {
		return "", false
	}
	st, _, _, session := r.d.Chain.SessionStatus()
	return session.ID, st == hub.StatusConnected && !session.Unavailable
}

func (r *RunService) sameSession(id string) bool {
	current, ok := r.routingSession()
	return ok && current == id
}

func (r *RunService) SetRoutingMode(mode string) error {
	if !clashapi.ValidMode(mode) {
		return fmt.Errorf("routing mode: unknown mode %q", mode)
	}
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	id, ok := r.routingSession()
	if !ok || r.d.Routing == nil {
		return errNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.d.Routing.SetMode(ctx, mode); err != nil {
		return err
	}
	if !r.sameSession(id) {
		return errSessionChanged
	}
	err := r.d.Routing.CloseConnections(ctx)
	if !r.sameSession(id) {
		return errSessionChanged
	}
	r.d.Hub.Publish(hub.Event{Name: hub.EventRoutingMode, Payload: map[string]any{"mode": mode, "connectionsClosed": err == nil, "sessionId": id}})
	if err != nil {
		return fmt.Errorf("routing mode %s applied; closing existing connections failed: %w", mode, err)
	}
	return nil
}

func (r *RunService) GetRoutingMode() (string, error) {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	id, ok := r.routingSession()
	if !ok {
		if r.d.Chain != nil {
			_, _, _, info := r.d.Chain.SessionStatus()
			if info.Unavailable {
				return "", errNotConnected
			}
		}
		return "rule", nil
	}
	return r.readRoutingMode(id)
}

func (r *RunService) PublishRoutingMode(id string) error {
	r.routingMu.Lock()
	defer r.routingMu.Unlock()
	if !r.sameSession(id) {
		return nil
	}
	mode, err := r.readRoutingMode(id)
	if err != nil {
		return err
	}
	r.d.Hub.Publish(hub.Event{Name: hub.EventRoutingMode, Payload: map[string]any{"sessionId": id, "mode": mode}})
	return nil
}

func (r *RunService) readRoutingMode(id string) (string, error) {
	if r.d.Routing == nil {
		return "", errNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m, err := r.d.Routing.Mode(ctx)
	if err != nil {
		return "", fmt.Errorf("read routing mode: %w", err)
	}
	if !clashapi.ValidMode(m) {
		return "", errors.New("invalid routing mode returned by Clash API")
	}
	if !r.sameSession(id) {
		return "", errSessionChanged
	}
	return m, nil
}
