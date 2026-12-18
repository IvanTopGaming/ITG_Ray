package bindings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/latency"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/vless"
)

const probeTimeout = 1500 * time.Millisecond

// ErrServerNotFound is returned by ToggleFavorite / TestLatency when the
// caller-supplied id has no entry in the on-disk servers list.
var ErrServerNotFound = errors.New("server not found")

// ActiveServerProbe is the narrow read used by Remove to block deletion
// of the currently-connected server. *chainctl.Controller satisfies it
// via its ActiveServerID method.
type ActiveServerProbe interface {
	ActiveServerID() string
}

// ServersDeps groups dependencies passed in from main.go. ServerStore is the
// shared Load+Save adapter (defined in app.go); Hub is the in-process
// pub-sub used to fan probe results out to the frontend.
type ServersDeps struct {
	HelperAddress string
	ServerStore   ServerStore
	Hub           *hub.Hub
	ActiveServer  ActiveServerProbe // used by Remove; may be nil in tests that don't exercise Remove
	SubStore      SubStore

	// StoreLock serializes read-modify-write cycles over the shared stores.
	// main.go passes the same instance to SubsService so a subscription sync
	// and a server edit can't overwrite each other; when nil, the constructor
	// creates a private one.
	StoreLock *StoreLock
}

// ServersService implements the Servers.* Wails bindings.
type ServersService struct{ d ServersDeps }

// NewServersService constructs a new ServersService. ServersDeps is taken by
// value because the struct is small (a few interface/pointer fields) and the
// constructor is invoked once at process start. A nil StoreLock is replaced
// by a private one so a service is never silently left unsynchronized.
func NewServersService(d ServersDeps) *ServersService {
	if d.StoreLock == nil {
		d.StoreLock = NewStoreLock()
	}
	return &ServersService{d: d}
}

func (s *ServersService) List() ([]hub.ServerView, error) {
	release, err := s.d.StoreLock.acquire(context.Background())
	if err != nil {
		return nil, err
	}
	defer release()
	servers, err := s.d.ServerStore.Load()
	if err != nil {
		return nil, fmt.Errorf("server.Load: %w", err)
	}
	var origins map[string]string
	if s.d.SubStore != nil {
		subs, err := s.d.SubStore.Load()
		if err != nil {
			return nil, fmt.Errorf("sub.Load: %w", err)
		}
		origins = subOriginByID(subs)
	}
	return toServerViews(servers, origins), nil
}

// ToggleFavorite flips the favorite flag for the given server id and
// persists the full list back through the store. The read-modify-write runs
// under the shared store lock, so two concurrent toggles (or a toggle racing
// a subscription sync) can't lose an update in the load → mutate window.
func (s *ServersService) ToggleFavorite(id string) error {
	if err := func() error {
		release, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer release()
		list, err := s.d.ServerStore.Load()
		if err != nil {
			return fmt.Errorf("server.Load: %w", err)
		}
		idx := -1
		for i := range list {
			if list[i].ID == id {
				idx = i
				break
			}
		}
		if idx < 0 {
			return ErrServerNotFound
		}
		list[idx].Favorite = !list[idx].Favorite
		if err := s.d.ServerStore.Save(list); err != nil {
			return fmt.Errorf("server.Save: %w", err)
		}
		return nil
	}(); err != nil {
		return err
	}
	// Publish servers:changed so the frontend's serversStore refetches
	// — favorite is a persisted, list-visible flag; without this the
	// Servers page sees stale state until the next Add/Edit/Remove.
	s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})
	return nil
}

func (s *ServersService) TestLatency(id string) error {
	return s.TestLatencyContext(context.Background(), id)
}

func (s *ServersService) TestLatencyContext(ctx context.Context, id string) error {
	return s.testLatency(ctx, id, latency.Manual(ctx, s.d.HelperAddress))
}

type latencyProbe func(context.Context, string, time.Duration) (time.Duration, error)

func (s *ServersService) testLatency(ctx context.Context, id string, probe latencyProbe) error {
	unlock, err := s.d.StoreLock.acquire(ctx)
	if err != nil {
		return err
	}
	list, err := s.d.ServerStore.Load()
	unlock()
	if err != nil {
		return fmt.Errorf("server.Load: %w", err)
	}
	targets := make([]int, 0, len(list))
	if id == "" {
		for i := range list {
			targets = append(targets, i)
		}
	} else {
		for i := range list {
			if list[i].ID == id {
				targets = append(targets, i)
				break
			}
		}
		if len(targets) == 0 {
			return ErrServerNotFound
		}
	}

	// Probing runs outside the store lock: a full sweep costs up to
	// probeTimeout per unreachable server, and holding the lock for that
	// would stall every subscription sync and server edit behind it.
	results := make([]map[string]any, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
queue:
	for j, i := range targets {
		select {
		case <-ctx.Done():
			break queue
		case sem <- struct{}{}:
		}
		wg.Go(func() {
			defer func() { <-sem }()
			results[j] = probeOne(ctx, &list[i], probe)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Persist updated latencies against a fresh read: the list loaded before
	// the sweep may be stale by now, and writing it back would revert
	// whatever a concurrent sync or edit persisted meanwhile. Latencies are
	// applied by id rather than by index for the same reason.
	if err := func() error {
		release, err := s.d.StoreLock.acquire(ctx)
		if err != nil {
			return err
		}
		defer release()
		current, lerr := s.d.ServerStore.Load()
		if lerr != nil {
			return fmt.Errorf("server.Load: %w", lerr)
		}
		index := make(map[string]int, len(current))
		for i := range current {
			index[current[i].ID] = i
		}
		valid := results[:0]
		changed := false
		for j, idx := range targets {
			prev := &list[idx]
			i, ok := index[prev.ID]
			if !ok || !current[i].SameEndpoint(prev) {
				continue
			}
			r := results[j]
			if r["unavailable"] != true {
				changed = true
				current[i].LatencyMS = nil
			}
			if ms, ok := r["latencyMs"].(int); ok && r["error"] == nil {
				current[i].LatencyMS = &ms
			}
			valid = append(valid, r)
		}
		results = valid
		if !changed {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if serr := s.d.ServerStore.Save(current); serr != nil {
			return fmt.Errorf("server.Save: %w", serr)
		}
		return nil
	}(); err != nil {
		return err
	}
	s.d.Hub.Publish(hub.Event{
		Name:    hub.EventProbeResult,
		Payload: map[string]any{"results": results},
	})
	// Publish servers:changed so the frontend's serversStore refetches
	// the list with new latencies. probe:result drives the dashStore's
	// in-place latency patch (for QuickSwitch sort), but the Servers
	// page's row list is sourced from useServers() and would otherwise
	// drift until the next Add/Edit/Remove.
	s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})
	return nil
}

// probeOne dials the server's address:port over TCP and reports either
// the round-trip latency in ms or an error string. Returned shape matches
// the frontend's applyProbeResult expectation:
//
//	{ "id": "...", "latencyMs": 42 }            // success
//	{ "id": "...", "latencyMs": 0,  "error": "…" } // failure
//
// Sub-millisecond RTTs (localhost / LAN) are floored at 1ms so the on-disk
// LatencyMS sentinel "0 = never probed" stays meaningful and the frontend's
// LatencyBadge does not render an em-dash for a healthy server.
func probeOne(ctx context.Context, t *server.Server, probe latencyProbe) map[string]any {
	addr := net.JoinHostPort(t.Vless.Address, strconv.Itoa(int(t.Vless.Port)))
	elapsed, err := probe(ctx, addr, probeTimeout)
	if err != nil {
		if errors.Is(err, latency.ErrUnavailable) {
			return map[string]any{"id": t.ID, "error": latency.ErrUnavailable.Error(), "unavailable": true}
		}
		return map[string]any{"id": t.ID, "latencyMs": 0, "error": err.Error()}
	}
	ms := max(int(elapsed.Milliseconds()), 1)
	return map[string]any{
		"id":        t.ID,
		"latencyMs": ms,
	}
}

// validateServerURI parses a VLESS URI and returns the Config. Non-empty
// rawURI is required; vless.ParseURL is the source of truth for what is
// considered well-formed.
func validateServerURI(rawURI string) (vless.Config, error) {
	if rawURI == "" {
		return vless.Config{}, errors.New("uri required")
	}
	cfg, err := vless.ParseURL(rawURI)
	if err != nil {
		return vless.Config{}, fmt.Errorf("invalid VLESS URI: %w", err)
	}
	if _, nerr := cfg.Normalize(); nerr != nil {
		return vless.Config{}, fmt.Errorf("invalid VLESS URI: %w", nerr)
	}
	return cfg, nil
}

// generateServerID returns a fresh manual-server ID of the shape
// m<unix-millis>-<hex4>. Mirrors generateSubID.
func generateServerID() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("m%d", time.Now().UnixMilli())
	}
	return fmt.Sprintf("m%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

// Add creates a manual server from the supplied VLESS URI. Name overrides
// the parsed remark when non-empty; otherwise falls back to remark or
// host:port. Returns the resulting view. NO duplicate-detection — user
// is responsible for list cleanliness (mirrors Subs.Add).
func (s *ServersService) Add(rawURI, name string) (hub.ServerView, error) {
	rawURI = strings.TrimSpace(rawURI)
	cfg, err := validateServerURI(rawURI)
	if err != nil {
		return hub.ServerView{}, err
	}
	name = strings.TrimSpace(name)

	displayName := name
	if displayName == "" {
		displayName = cfg.Remark
	}
	if displayName == "" {
		displayName = net.JoinHostPort(cfg.Address, strconv.Itoa(int(cfg.Port)))
	}

	srv := server.Server{
		ID:     generateServerID(),
		Origin: server.OriginManual,
		Name:   displayName,
		Remark: cfg.Remark,
		Vless:  cfg,
	}

	if err := func() error {
		release, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer release()
		list, lerr := s.d.ServerStore.Load()
		if lerr != nil {
			return fmt.Errorf("server.Load: %w", lerr)
		}
		if serr := s.d.ServerStore.Save(append(list, srv)); serr != nil {
			return fmt.Errorf("server.Save: %w", serr)
		}
		return nil
	}(); err != nil {
		return hub.ServerView{}, err
	}

	s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})

	return toServerViews([]server.Server{srv}, nil)[0], nil
}

// Remove deletes a manual server. Refuses when:
//   - Origin != OriginManual                  (read-only)
//   - id == active session id                 (disconnect first)
func (s *ServersService) Remove(id string) error {
	if err := func() error {
		release, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer release()

		list, err := s.d.ServerStore.Load()
		if err != nil {
			return fmt.Errorf("server.Load: %w", err)
		}
		idx := -1
		for i := range list {
			if list[i].ID == id {
				idx = i
				break
			}
		}
		if idx == -1 {
			return ErrServerNotFound
		}
		// Manual servers are always deletable. A subscription server is
		// normally read-only (managed by sync) — but once its parent
		// subscription is gone it becomes an orphan (the UI resolves its origin
		// to "manual"), and an orphan that can't be deleted is a dead end.
		if list[idx].Origin != server.OriginManual && !s.isOrphanSubServer(list[idx]) {
			return errors.New("only manual servers can be deleted")
		}
		if s.d.ActiveServer != nil && s.d.ActiveServer.ActiveServerID() == id {
			return errors.New("disconnect first to delete this server")
		}

		if err := s.d.ServerStore.Save(append(list[:idx], list[idx+1:]...)); err != nil {
			return fmt.Errorf("server.Save: %w", err)
		}
		return nil
	}(); err != nil {
		return err
	}

	s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})
	return nil
}

// isOrphanSubServer reports whether a subscription-origin server's parent
// subscription no longer exists. Fails CLOSED — a nil SubStore or a load
// error returns false (treat as still-managed) so a transient read failure
// can never let a genuinely-managed server be deleted.
func (s *ServersService) isOrphanSubServer(srv server.Server) bool {
	if srv.Origin != server.OriginSubscription || s.d.SubStore == nil {
		return false
	}
	subs, err := s.d.SubStore.Load()
	if err != nil {
		return false
	}
	for i := range subs {
		if subs[i].ID == srv.SourceID {
			return false // parent still exists → managed, not an orphan
		}
	}
	return true
}

// Edit updates name and/or VLESS config for an existing server. Refuses
// when the target's Origin != OriginManual (sub-origin is read-only —
// managed by sync). When the URI changes the underlying vless.Config is
// re-parsed; the server's ID stays stable so dashStore.currentServer
// references survive the edit.
//
// vlessChanged reports whether the parsed vless.Config differs from the
// pre-edit one (reflect.DeepEqual on vless.Config). Frontend uses this
// flag to decide whether to show the "Reconnect to apply" banner —
// name-only edits get vlessChanged=false and stay silent.
func (s *ServersService) Edit(id, rawURI, name string) (hub.ServerView, bool, error) {
	rawURI = strings.TrimSpace(rawURI)
	cfg, err := validateServerURI(rawURI)
	if err != nil {
		return hub.ServerView{}, false, err
	}
	name = strings.TrimSpace(name)

	var (
		view         hub.ServerView
		vlessChanged bool
	)
	if err := func() error {
		release, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer release()

		list, err := s.d.ServerStore.Load()
		if err != nil {
			return fmt.Errorf("server.Load: %w", err)
		}
		idx := -1
		for i := range list {
			if list[i].ID == id {
				idx = i
				break
			}
		}
		if idx == -1 {
			return ErrServerNotFound
		}
		if list[idx].Origin != server.OriginManual {
			return errors.New("only manual servers can be edited")
		}

		oldVless := list[idx].Vless
		vlessChanged = !reflect.DeepEqual(oldVless, cfg)
		if oldVless.Address != cfg.Address || oldVless.Port != cfg.Port {
			list[idx].LatencyMS = nil
		}

		displayName := name
		if displayName == "" {
			displayName = cfg.Remark
		}
		if displayName == "" {
			displayName = net.JoinHostPort(cfg.Address, strconv.Itoa(int(cfg.Port)))
		}

		list[idx].Name = displayName
		list[idx].Remark = cfg.Remark
		list[idx].Vless = cfg
		// Favorite, Disabled, Tags, LatencyMS preserved by skipping them.

		if err := s.d.ServerStore.Save(list); err != nil {
			return fmt.Errorf("server.Save: %w", err)
		}
		view = toServerViews([]server.Server{list[idx]}, nil)[0]
		return nil
	}(); err != nil {
		return hub.ServerView{}, false, err
	}

	s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})

	return view, vlessChanged, nil
}
