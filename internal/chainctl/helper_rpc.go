package chainctl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/client"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	helperserver "github.com/itg-team/itg-ray/internal/helper/server"
)

type SessionOptions = helperserver.SessionOptions

var errCleanupPending = errors.New("helper cleanup pending")

type HelperAdapter struct {
	mu        sync.Mutex
	c         *client.Client
	address   string
	tunName   string
	sessionID string
	legacy    bool
}

func NewHelperAdapter(c *client.Client, tunName string) *HelperAdapter {
	return &HelperAdapter{c: c, tunName: tunName}
}

func newSessionID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (a *HelperAdapter) connection(ctx context.Context) (*client.Client, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.c == nil {
		c, err := client.Dial(ctx, a.address)
		if err != nil {
			return nil, fmt.Errorf("dial helper: %w", err)
		}
		a.c = c
	}
	return a.c, nil
}

func (a *HelperAdapter) status(ctx context.Context) (helperserver.ServiceStatusResult, error) {
	var res helperserver.ServiceStatusResult
	c, err := a.connection(ctx)
	if err != nil {
		return res, err
	}
	raw, err := c.Call(ctx, protocol.OpServiceStatus, nil)
	if err != nil {
		return res, err
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return res, fmt.Errorf("decode ServiceStatus: %w", err)
	}
	return res, nil
}

func (a *HelperAdapter) StartChain(ctx context.Context, sb, xr []byte, mode Mode, opts SessionOptions) error {
	host, port, extras, err := xrayServerEndpoints(xr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	status, err := a.status(ctx)
	if err != nil {
		return err
	}
	if status.ChainActive || status.CleanupPending || status.SessionID != "" {
		return errors.New("helper already has a session; disconnect it first")
	}
	if status.StartToken == "" {
		return errors.New("helper needs an update before connecting")
	}
	sid := opts.AttemptID
	if sid == "" {
		sid = newSessionID()
	}
	args, err := json.Marshal(helperserver.StartChainArgs{
		SessionOptions: opts, SessionID: sid, StartToken: status.StartToken,
		SingboxConfig: sb, XrayConfig: xr, ServerHost: host, ServerPort: port,
		TunName: a.tunName, Mode: string(mode), ExtraServerHosts: extras,
	})
	if err != nil {
		return fmt.Errorf("marshal StartChain: %w", err)
	}
	body, err := json.Marshal(protocol.Request{ID: ^uint64(0), Op: protocol.OpStartChain, Args: args})
	if err != nil {
		return fmt.Errorf("marshal helper request: %w", err)
	}
	if len(body) > protocol.MaxFrame {
		return fmt.Errorf("StartChain configuration (%d bytes) exceeds helper limit of %d bytes", len(body), protocol.MaxFrame)
	}
	a.mu.Lock()
	a.sessionID, a.legacy = sid, false
	c := a.c
	a.mu.Unlock()
	raw, err := c.Call(ctx, protocol.OpStartChain, args)
	if err == nil {
		var res helperserver.StartChainResult
		if err = json.Unmarshal(raw, &res); err == nil && res.SessionID != sid {
			err = errors.New("unexpected StartChain session id")
		}
	}
	if err == nil {
		return nil
	}
	cleanup, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if stopErr := a.StopChain(cleanup); stopErr != nil {
		return errors.Join(err, errCleanupPending, stopErr)
	}
	return err
}

func (a *HelperAdapter) StopChain(ctx context.Context) error {
	a.mu.Lock()
	sid, legacy := a.sessionID, a.legacy
	a.mu.Unlock()
	if sid == "" && !legacy {
		return nil
	}
	c, err := a.connection(ctx)
	if err != nil {
		return err
	}
	args, err := json.Marshal(helperserver.StopChainArgs{SessionID: sid})
	if err != nil {
		return fmt.Errorf("marshal StopChain: %w", err)
	}
	raw, err := c.Call(ctx, protocol.OpStopChain, args)
	if err != nil {
		return err
	}
	if err := checkStopResult(raw); err != nil {
		return err
	}
	a.mu.Lock()
	if a.sessionID == sid {
		a.sessionID, a.legacy = "", false
	}
	a.mu.Unlock()
	return nil
}

func (a *HelperAdapter) ServiceStatus(ctx context.Context) (ChainState, error) {
	res, err := a.status(ctx)
	if err != nil {
		return ChainState{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if res.ChainActive || res.CleanupPending {
		if a.sessionID != "" && a.sessionID != res.SessionID {
			return ChainState{LastError: "helper session changed"}, nil
		}
		a.sessionID, a.legacy = res.SessionID, res.SessionID == ""
	}
	return ChainState{
		SessionID: res.SessionID, Revision: res.Revision, ConnectedAt: res.ConnectedAt,
		Running: res.ChainActive, CleanupPending: res.CleanupPending,
		ServerID: res.ServerID, Mode: Mode(res.Mode), GuardActive: res.GuardActive,
		UpBytes: res.UpBytes, DownBytes: res.DownBytes,
	}, nil
}

func (*HelperAdapter) TunCreate(context.Context, string, string) error { return nil }
func (*HelperAdapter) TunDestroy(context.Context) error                { return nil }
func (*HelperAdapter) RouteSnapshot(context.Context) error             { return nil }
func (*HelperAdapter) RouteAdd(context.Context, string) error          { return nil }
func (*HelperAdapter) RouteRestore(context.Context) error              { return nil }
func (*HelperAdapter) DnsSet(context.Context, []string) error          { return nil }
func (*HelperAdapter) DnsRestore(context.Context) error                { return nil }
