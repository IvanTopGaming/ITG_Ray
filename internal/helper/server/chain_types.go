package server

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	"github.com/itg-team/itg-ray/internal/config"
)

var chainMu sync.Mutex
var startToken = rand.Text()

func newStartToken() string { return rand.Text() }

type SessionOptions struct {
	ProbeTargets []string          `json:"probe_targets,omitempty"`
	PeerDomains  map[string]string `json:"peer_domains,omitempty"`
	Revision     config.Revision   `json:"revision"`
	AttemptID    string            `json:"-"`
	ServerID     string            `json:"server_id,omitempty"`
	KillSwitch   bool              `json:"kill_switch,omitempty"`
	AllowLAN     bool              `json:"allow_lan,omitempty"`
}

// StartChainArgs is the JSON payload of OpStartChain. Shared across
// platforms so both the Windows and Linux helpers and their bridge-side
// adapters marshal an identical wire contract.
type StartChainArgs struct {
	SessionOptions
	SessionID     string          `json:"session_id,omitempty"`
	StartToken    string          `json:"start_token,omitempty"`
	SingboxConfig json.RawMessage `json:"singbox_config"`
	XrayConfig    json.RawMessage `json:"xray_config"`
	ServerHost    string          `json:"server_host"`
	ServerPort    int             `json:"server_port"`
	TunName       string          `json:"tun_name"`
	Mode          string          `json:"mode,omitempty"`
	DnsAlias      string          `json:"dns_alias,omitempty"`
	DnsServers    []string        `json:"dns_servers,omitempty"`

	ExtraServerHosts []string `json:"extra_server_hosts,omitempty"`
}

// StartChainResult is what OpStartChain returns on success.
type StartChainResult struct {
	SessionID  string `json:"session_id"`
	TunLUID    uint64 `json:"tun_luid"`
	SingboxPid int    `json:"singbox_pid"`
	XrayPid    int    `json:"xray_pid"`
}

// StopChainArgs is the JSON payload of OpStopChain.
type StopChainArgs struct {
	SessionID string `json:"session_id"`
}

func claimStart(a *StartChainArgs) error {
	id, err := hex.DecodeString(a.SessionID)
	if err != nil || len(id) != 16 || a.StartToken != startToken {
		return errors.New("expired or invalid start request; update the client and retry")
	}
	startToken = newStartToken()
	if a.Mode == "" {
		a.Mode = "tun"
	}
	return nil
}
