package bindings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
)

// syncTimeout bounds a single subscription fetch. Mirrors the CLI's
// `subs sync` 30s budget so a slow provider does not block the GUI's
// SyncOne / SyncAll for longer than the user is likely to wait.
const syncTimeout = 30 * time.Second

// maxConcurrentSyncs caps how many subscriptions SyncAll refreshes at once,
// so a user with a long provider list doesn't open that many sockets in one
// burst. Each sync is mostly waiting on the network, so a modest fan-out
// already collapses the total time to roughly the slowest provider.
const maxConcurrentSyncs = 8

// defaultUpdateInterval is the polling cadence written to a freshly-added
// Stored when the user does not supply one in the AddSubDialog. Matches
// SubscriptionSettings.DefaultUpdateInterval (1 hour) returned by
// AppService.collectSettings.
const defaultUpdateInterval = time.Hour

// errInvalidURL is returned by Add when the URL string fails the
// http/https scheme check. Kept as a sentinel so the frontend can surface
// a translatable message instead of leaking the raw url.Parse error.
var errInvalidURL = errors.New("subscription URL must be http or https")

// errSubNotFound is returned by SyncOne / Remove when the supplied id has
// no entry in the on-disk subscriptions file. Mirrors ErrServerNotFound
// from servers.go.
var errSubNotFound = errors.New("subscription not found")

var ErrSyncCanceled = errors.New("subscription sync canceled")

// SubsDeps groups dependencies passed in from main.go. SubStore reads/writes
// the persisted subscriptions; ServerStore is reused so List can compute
// the per-sub server count without re-walking the on-disk servers.json,
// and Sync can persist merged servers atomically.
type SubsDeps struct {
	SubStore    SubStore
	ServerStore ServerStore
	Hub         *hub.Hub

	// StoreLock serializes read-modify-write cycles over the shared stores.
	// main.go passes the same instance to ServersService so both services
	// contend on one lock; when nil, the constructor creates a private one.
	StoreLock *StoreLock

	SettingsView func() hub.SettingsView
	ResolveInput subscription.InputResolver
	ApplyRouting func(subID, subName, link string) error
}

// SubsService implements the Subs.* Wails bindings. C.T7 ships List + Add
// + Remove + SyncOne + SyncAll. Edit / Export / per-sub UpdateInterval
// changes land in later tasks.
type SubsService struct {
	d       SubsDeps
	cancels syncCancels
}

type syncCancels struct {
	mu   sync.Mutex
	next uint64
	byID map[string]map[uint64]context.CancelFunc
	all  map[uint64]context.CancelFunc
}

func (c *syncCancels) track(id string, cancel context.CancelFunc) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = make(map[string]map[uint64]context.CancelFunc)
	}
	if c.byID[id] == nil {
		c.byID[id] = make(map[uint64]context.CancelFunc)
	}
	c.next++
	key := c.next
	c.byID[id][key] = cancel
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.byID[id], key)
		if len(c.byID[id]) == 0 {
			delete(c.byID, id)
		}
	}
}

func (c *syncCancels) trackAll(cancel context.CancelFunc) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.all == nil {
		c.all = make(map[uint64]context.CancelFunc)
	}
	c.next++
	key := c.next
	c.all[key] = cancel
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.all, key)
	}
}

func (c *syncCancels) cancel(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cancel := range c.byID[id] {
		cancel()
	}
}

func (c *syncCancels) cancelAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, cancel := range c.all {
		cancel()
	}
	for _, byKey := range c.byID {
		for _, cancel := range byKey {
			cancel()
		}
	}
}

// NewSubsService constructs a new SubsService. SubsDeps is passed by value
// because the struct is small (a handful of interface/pointer fields) and the
// constructor is invoked once at process start. A nil StoreLock is replaced
// by a private one so a service is never silently left unsynchronized.
func NewSubsService(d SubsDeps) *SubsService {
	if d.StoreLock == nil {
		d.StoreLock = NewStoreLock()
	}
	return &SubsService{d: d}
}

// List returns every persisted subscription as a SubView, with ServerCount
// computed from the matching servers.json entries (grouped by SourceID).
// The ServerView origin-resolution map is owned by AppService.GetSnapshot;
// here we only need the raw count.
func (s *SubsService) List() ([]hub.SubView, error) {
	release, err := s.d.StoreLock.acquire(context.Background())
	if err != nil {
		return nil, err
	}
	defer release()
	subs, err := s.d.SubStore.Load()
	if err != nil {
		return nil, fmt.Errorf("sub.Load: %w", err)
	}
	servers, err := s.d.ServerStore.Load()
	if err != nil {
		return nil, fmt.Errorf("server.Load: %w", err)
	}
	return toSubViews(subs, serverCountBySource(servers)), nil
}

// Add validates the URL, generates a CLI-compatible "s<unix-seconds>" id,
// appends the entry to the on-disk file, and kicks off a one-shot SyncOne
// in the background so the new subscription's servers materialize without
// the user having to click "Sync now" first. The SyncOne goroutine uses a
// fresh context.Background() so the fetch survives the JS promise unwinding.
//
// Returns the SubView so the frontend can optimistically insert the new
// row before the next snapshot refresh arrives.
func (s *SubsService) Add(rawURL, userAgent string) (hub.SubView, error) {
	rawURL = strings.TrimSpace(rawURL)
	if err := validateSubURL(rawURL); err != nil {
		return hub.SubView{}, err
	}
	// Honor the user's configured default; fall back to the package
	// constant when settings are unavailable or unset (0).
	interval := defaultUpdateInterval
	explicit := false
	if s.d.SettingsView != nil {
		settings := s.d.SettingsView().Subscriptions
		if secs := settings.DefaultUpdateInterval; secs > 0 {
			interval = time.Duration(secs) * time.Second
			explicit = settings.IntervalExplicit || interval != defaultUpdateInterval
		}
	}
	stored := subscription.Stored{
		ID:              generateSubID(),
		Name:            subscription.NameFromURL(rawURL),
		URL:             rawURL,
		UserAgent:       strings.TrimSpace(userAgent),
		UpdateInterval:  subscription.Duration(interval),
		InheritInterval: !explicit,
	}
	if err := func() error {
		unlock, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer unlock()
		subs, err := s.d.SubStore.Load()
		if err != nil {
			return fmt.Errorf("sub.Load: %w", err)
		}
		if err := s.d.SubStore.Save(append(subs, stored)); err != nil {
			return fmt.Errorf("sub.Save: %w", err)
		}
		return nil
	}(); err != nil {
		return hub.SubView{}, err
	}
	view := toSubViews([]subscription.Stored{stored}, nil)[0]
	slog.Info("sub added", slog.String("scope", "subs"),
		slog.String("id", stored.ID), slog.String("name", stored.Name))
	go func(id string) {
		if err := s.SyncOne(id); err != nil {
			slog.Warn("sub add initial sync failed", slog.String("scope", "subs"),
				slog.String("id", id), slog.String("err", logging.RedactError(err)))
		}
	}(stored.ID)
	return view, nil
}

func (s *SubsService) Remove(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("subscription id required")
	}
	// The sub removal and its server cascade are one transaction: both stores
	// are rewritten from a single consistent read, so a concurrent sync can't
	// interleave between them and resurrect the servers being dropped.
	serversChanged := false
	if err := func() error {
		unlock, err := s.d.StoreLock.acquire(context.Background())
		if err != nil {
			return err
		}
		defer unlock()

		subs, err := s.d.SubStore.Load()
		if err != nil {
			return fmt.Errorf("sub.Load: %w", err)
		}
		out := make([]subscription.Stored, 0, len(subs))
		for _, sub := range subs {
			if sub.ID != id {
				out = append(out, sub)
			}
		}
		if len(out) == len(subs) {
			return errSubNotFound
		}
		servers, err := s.d.ServerStore.Load()
		if err != nil {
			return fmt.Errorf("server.Load: %w", err)
		}
		kept := make([]server.Server, 0, len(servers))
		for _, srv := range servers {
			if srv.Origin == server.OriginSubscription && srv.SourceID == id {
				continue
			}
			kept = append(kept, srv)
		}
		return datastore.Transaction(s.d.StoreLock.dir, func() error {
			if len(kept) != len(servers) {
				if err := s.d.ServerStore.Save(kept); err != nil {
					return fmt.Errorf("server.Save: %w", err)
				}
				serversChanged = true
			}
			if err := s.d.SubStore.Save(out); err != nil {
				if serversChanged {
					err = errors.Join(err, s.d.ServerStore.Save(servers))
				}
				return fmt.Errorf("sub.Save: %w", err)
			}
			if err := s.applyRouting(id, "", ""); err != nil {
				if s.d.StoreLock.dir == "" {
					err = errors.Join(err, s.d.SubStore.Save(subs), s.d.ServerStore.Save(servers))
				}
				return err
			}
			return nil
		})
	}(); err != nil {
		return err
	}

	// Published outside the lock so a subscriber can't re-enter the stores
	// while it is still held.
	if serversChanged {
		s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})
	}
	return nil
}

func (s *SubsService) applyRouting(id, name, link string) error {
	if s.d.ApplyRouting == nil {
		return nil
	}
	return s.d.ApplyRouting(id, name, link)
}

func (s *SubsService) Edit(id, rawURL, userAgent string) (hub.SubView, error) {
	rawURL = strings.TrimSpace(rawURL)
	if err := validateSubURL(rawURL); err != nil {
		return hub.SubView{}, err
	}

	// Held for the whole edit: on a URL change this rewrites servers.json and
	// subscriptions.json together, and a concurrent sync must not land between
	// the two halves.
	unlock, err := s.d.StoreLock.acquire(context.Background())
	if err != nil {
		return hub.SubView{}, err
	}
	defer unlock()

	subs, err := s.d.SubStore.Load()
	if err != nil {
		return hub.SubView{}, fmt.Errorf("sub.Load: %w", err)
	}
	idx := -1
	for i := range subs {
		if subs[i].ID == id {
			idx = i
			break
		}
	}
	if idx == -1 {
		return hub.SubView{}, errSubNotFound
	}

	urlChanged := subs[idx].URL != rawURL
	before := append([]subscription.Stored(nil), subs...)
	servers, err := s.d.ServerStore.Load()
	if err != nil {
		return hub.SubView{}, fmt.Errorf("server.Load: %w", err)
	}
	existing := servers
	if urlChanged {
		filtered := make([]server.Server, 0, len(existing))
		for i := range existing {
			if existing[i].Origin != server.OriginSubscription || existing[i].SourceID != id {
				filtered = append(filtered, existing[i])
			}
		}
		servers = filtered
		// Reset sync metadata + quota (these belong to the old URL).
		subs[idx].LastSyncAt = time.Time{}
		subs[idx].LastStatus = ""
		subs[idx].LastMessage = ""
		subs[idx].Upload = 0
		subs[idx].Download = 0
		subs[idx].Total = 0
		subs[idx].Expire = nil
		subs[idx].ProviderInterval = 0
		subs[idx].URL = rawURL
		subs[idx].Name = subscription.NameFromURL(rawURL)
	}

	subs[idx].UserAgent = strings.TrimSpace(userAgent)
	if urlChanged {
		err = datastore.Transaction(s.d.StoreLock.dir, func() error {
			if err := s.d.ServerStore.Save(servers); err != nil {
				return err
			}
			if err := s.d.SubStore.Save(subs); err != nil {
				return errors.Join(err, s.d.ServerStore.Save(existing))
			}
			if err := s.applyRouting(id, "", ""); err != nil {
				if s.d.StoreLock.dir == "" {
					return errors.Join(err, s.d.SubStore.Save(before), s.d.ServerStore.Save(existing))
				}
				return err
			}
			return nil
		})
	} else {
		err = s.d.SubStore.Save(subs)
	}
	if err != nil {
		return hub.SubView{}, err
	}
	if urlChanged {
		s.d.Hub.Publish(hub.Event{Name: hub.EventServersChanged})
	}
	slog.Info("sub edited", slog.String("scope", "subs"), slog.String("id", id))
	return toSubViews([]subscription.Stored{subs[idx]}, serverCountBySource(servers))[0], nil
}

// SyncOne fetches one subscription, merges its servers into servers.json,
// updates the sub's LastSyncAt/LastStatus, and publishes a sub:synced
// event so subscribers (the frontend store reducer, the tray) can refresh
// without re-fetching the full snapshot.
//
// The hub event always fires — both on success and on failure — because
// the frontend's applySubSync reducer treats an ERROR status as a UI
// signal (red badge) just as much as OK is (green badge with new count).
//
// The fetch is bounded by syncTimeout (30s) and can be aborted early via
// CancelSync / CancelAll; a canceled sync returns ErrSyncCanceled and leaves
// servers.json and the sub's meta untouched.
func (s *SubsService) SyncOne(id string) error {
	return s.SyncOneContext(context.Background(), id)
}

func (s *SubsService) CancelSync(id string) {
	s.cancels.cancel(id)
}

func (s *SubsService) CancelAll() {
	s.cancels.cancelAll()
}

func (s *SubsService) SyncOneContext(parent context.Context, id string) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer s.cancels.track(id, cancel)()
	release, err := datastore.LockSource(ctx, s.d.StoreLock.dir, id)
	if err != nil {
		if ctx.Err() != nil {
			return ErrSyncCanceled
		}
		return err
	}
	defer release()
	unlock, err := s.d.StoreLock.acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ErrSyncCanceled
		}
		return err
	}
	subs, err := s.d.SubStore.Load()
	unlock()
	if err != nil {
		return fmt.Errorf("sub.Load: %w", err)
	}
	var found *subscription.Stored
	for i := range subs {
		if subs[i].ID == id {
			found = &subs[i]
			break
		}
	}
	if found == nil {
		return errSubNotFound
	}

	input := found.ToSyncInput()
	var incoming []server.Server
	var meta subscription.SyncMeta
	var syncErr error
	if s.d.ResolveInput != nil {
		resolved, resolveErr := s.d.ResolveInput(*found)
		syncErr = resolveErr
		if resolveErr == nil {
			input = resolved
		}
	}
	if syncErr == nil {
		incoming, meta, syncErr = subscription.FetchParse(ctx, input, syncTimeout)
	} else {
		meta = subscription.SyncMeta{LastUpdate: time.Now(), Status: "error", Message: logging.RedactError(syncErr)}
	}

	if ctx.Err() != nil {
		slog.Info("sub sync canceled", slog.String("scope", "subs"), slog.String("id", id))
		return ErrSyncCanceled
	}

	s.d.StoreLock.Lock()
	commit := subscription.Committer{Dir: s.d.StoreLock.dir, Subs: s.d.SubStore, Servers: s.d.ServerStore, ApplyRouting: s.d.ApplyRouting}
	imported, applied, err := commit.Apply(ctx, *found, incoming, meta, syncErr, time.Now())
	s.d.StoreLock.Unlock()
	if !applied && ctx.Err() != nil {
		return ErrSyncCanceled
	}
	if !applied && err == nil {
		return nil
	}
	status := meta.Status
	msg := meta.Message
	if err != nil {
		status, msg = "error", logging.RedactError(err)
		syncErr = errors.Join(syncErr, err)
	}

	s.d.Hub.Publish(hub.Event{
		Name: hub.EventSubSynced,
		Payload: map[string]any{
			"id":            id,
			"status":        status,
			"at":            time.Now().UTC().Format(time.RFC3339),
			"importedCount": imported,
			"message":       msg,
		},
	})
	return syncErr
}

func (s *SubsService) SyncAll() error {
	return s.SyncAllContext(context.Background())
}

func (s *SubsService) SyncAllContext(parent context.Context) error {
	release, err := s.d.StoreLock.acquire(parent)
	if err != nil {
		return err
	}
	subs, err := s.d.SubStore.Load()
	release()
	if err != nil {
		return fmt.Errorf("sub.Load: %w", err)
	}

	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	defer s.cancels.trackAll(cancel)()

	var (
		mu                   sync.Mutex
		ok, failed, canceled int
		wg                   sync.WaitGroup
		failures             []error
	)
	sem := make(chan struct{}, maxConcurrentSyncs)
queue:
	for _, sub := range subs {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break queue
		}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			err := s.SyncOneContext(ctx, sub.ID)
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, ErrSyncCanceled) {
				canceled++
				return
			}
			if err != nil {
				failed++
				failures = append(failures, fmt.Errorf("subscription %s: %s", sub.ID, logging.RedactError(err)))
				slog.Warn("sub sync skipped", slog.String("scope", "subs"),
					slog.String("id", sub.ID), slog.String("err", logging.RedactError(err)))
				return
			}
			ok++
		})
	}
	wg.Wait()

	slog.Info("subs sync complete", slog.String("scope", "subs"),
		slog.Int("ok", ok), slog.Int("failed", failed), slog.Int("canceled", canceled))
	return errors.Join(failures...)
}

// validateSubURL accepts a non-empty http(s) URL with a host. We resist
// pulling in a heavier validator: the actual fetch happens inside
// subscription.Sync, which surfaces network errors with full context;
// this check exists only to reject obvious typos before any disk I/O.
func validateSubURL(s string) error {
	if s == "" {
		return errInvalidURL
	}
	u, err := url.Parse(s)
	if err != nil {
		// Wrap both: errInvalidURL is the sentinel callers match on, the
		// parse error gives developers the actual reason in logs.
		return fmt.Errorf("%w: %w", errInvalidURL, err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errInvalidURL
	}
	if u.Host == "" {
		return errInvalidURL
	}
	return nil
}

// generateSubID returns a fresh subscription ID of the shape s<unix-millis>-<hex4>.
// Millisecond resolution + a 16-bit random suffix prevents collisions when the
// user clicks "+ Add subscription" twice within the same wall-clock second
// (the prior unix-second IDs from cmd/itgray-cli/subs.go could clobber each
// other under rapid Add/Remove). Existing on-disk IDs from the CLI keep the
// `s<digits>` shape and remain valid.
func generateSubID() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand failure is essentially impossible on supported platforms;
		// degrade to a millisecond-only ID rather than panicking the binding.
		return fmt.Sprintf("s%d", time.Now().UnixMilli())
	}
	return fmt.Sprintf("s%d-%s", time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}
