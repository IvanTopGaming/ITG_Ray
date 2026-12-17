package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/itg-team/itg-ray/internal/bridge/protocol"
)

type Run interface {
	Connect(serverID, mode string) error
	Reconnect(ctx context.Context, serverID, mode string) error
	Disconnect() error
	SetRoutingMode(mode string) error
	GetRoutingMode() (string, error)
}

// RunHandlers groups methods under the "run." namespace.
type RunHandlers struct {
	Svc Run
}

type runConnectParams struct {
	ServerID string `json:"serverId"`
	Mode     string `json:"mode"`
}

func (r RunHandlers) Reconnect(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.RunReconnectParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if strings.TrimSpace(p.ServerID) == "" {
		return nil, errors.New("serverId required")
	}
	if p.Mode != "tun" && p.Mode != "sysproxy" {
		return nil, errors.New("invalid connection mode")
	}
	if r.Svc == nil {
		return nil, errors.New("run service unavailable")
	}
	return struct{}{}, r.Svc.Reconnect(ctx, p.ServerID, p.Mode)
}

func (r RunHandlers) SwitchMode(ctx context.Context, params json.RawMessage) (any, error) {
	var p protocol.RunSwitchModeParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if p.Mode != "tun" && p.Mode != "sysproxy" {
		return nil, errors.New("invalid connection mode")
	}
	if r.Svc == nil {
		return nil, errors.New("run service unavailable")
	}
	return struct{}{}, r.Svc.Reconnect(ctx, "", p.Mode)
}

// Connect kicks off a connect attempt for the given server in the given
// mode ("tun" | "sysproxy"). Non-blocking on the chain side: progress is
// observed via vpn:status / chain:error hub events (Phase 4 forwarder).
// Nil-safe: returns {} (no error) when Svc is unset.
func (r RunHandlers) Connect(_ context.Context, params json.RawMessage) (any, error) {
	if r.Svc == nil {
		return struct{}{}, nil
	}
	var p runConnectParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	return struct{}{}, r.Svc.Connect(p.ServerID, p.Mode)
}

// Disconnect tears down the active chain. Idempotent at the binding
// layer: calling on an already-idle controller is a no-op.
func (r RunHandlers) Disconnect(_ context.Context, _ json.RawMessage) (any, error) {
	if r.Svc == nil {
		return struct{}{}, nil
	}
	return struct{}{}, r.Svc.Disconnect()
}

type runRoutingModeParams struct {
	Mode string `json:"mode"`
}

func (r RunHandlers) SetRoutingMode(_ context.Context, params json.RawMessage) (any, error) {
	var p runRoutingModeParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, err
	}
	if r.Svc == nil {
		return struct{}{}, nil
	}
	return struct{}{}, r.Svc.SetRoutingMode(p.Mode)
}

func (r RunHandlers) GetRoutingMode(_ context.Context, _ json.RawMessage) (any, error) {
	if r.Svc == nil {
		return runRoutingModeParams{Mode: "rule"}, nil
	}
	m, err := r.Svc.GetRoutingMode()
	if err != nil {
		return nil, err
	}
	return runRoutingModeParams{Mode: m}, nil
}
