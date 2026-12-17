package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
)

// ServiceStatusResult is the typed payload returned by OpServiceStatus.
type ServiceStatusResult struct {
	Version    string `json:"version"`
	UptimeSecs int    `json:"uptime_secs"`
	UpBytes    uint64 `json:"up_bytes"`
	DownBytes  uint64 `json:"down_bytes"`
	// ChainActive reports whether the helper has a running chain session.
	// Used by chainctl.Reconcile on GUI/bridge startup to adopt an
	// already-running chain (the helper is a long-lived Windows service
	// while the GUI/bridge are short-lived; without this flag a GUI
	// restart loses connected-state and forces a re-Connect).
	ChainActive    bool            `json:"chain_active"`
	CleanupPending bool            `json:"cleanup_pending,omitempty"`
	StartToken     string          `json:"start_token,omitempty"`
	SessionID      string          `json:"session_id,omitempty"`
	Revision       config.Revision `json:"revision"`
	ConnectedAt    int64           `json:"connected_at,omitempty"`
	ServerID       string          `json:"server_id,omitempty"`
	Mode           string          `json:"mode,omitempty"`
	GuardActive    bool            `json:"guard_active,omitempty"`
}

func (s *ServiceStatusResult) setLiveness(stopping bool, children ...*supervisor.Child) {
	for _, child := range children {
		if child != nil {
			select {
			case <-child.Done():
				stopping = true
			default:
			}
		}
	}
	s.ChainActive, s.CleanupPending = !stopping, stopping
}

func NewServiceStatusHandler(version string, startedAt time.Time) Handler {
	return func(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
		var before ServiceStatusResult
		chainMu.Lock()
		sessionStatus(&before, false)
		chainMu.Unlock()
		var up, down uint64
		var ok bool
		if before.ChainActive {
			up, down, ok = readChainCounters(ctx)
		}
		chainMu.Lock()
		out := ServiceStatusResult{Version: version, UptimeSecs: int(time.Since(startedAt).Seconds())}
		sessionStatus(&out, true)
		if out.SessionID == "" && !out.ChainActive && !out.CleanupPending {
			out.StartToken = startToken
		}
		chainMu.Unlock()
		if ok && out.ChainActive && before.SessionID == out.SessionID {
			out.UpBytes = up
			out.DownBytes = down
		}
		return json.Marshal(out)
	}
}
