package subscription

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
)

// updateMetaLocks serializes UpdateMeta load-mutate-save sequences across all
// FileStore instances that share the same Path. Keyed by the cleaned absolute
// path so two FileStore values addressing the same file cannot interleave.
var (
	updateMetaLocksMu sync.Mutex
	updateMetaLocks   = map[string]*sync.Mutex{}
)

func lockForPath(path string) *sync.Mutex {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	abs = filepath.Clean(abs)
	updateMetaLocksMu.Lock()
	defer updateMetaLocksMu.Unlock()
	m, ok := updateMetaLocks[abs]
	if !ok {
		m = &sync.Mutex{}
		updateMetaLocks[abs] = m
	}
	return m
}

// Stored is the on-disk shape of one subscription entry. It includes the
// metadata fields populated by refresh.Driver: LastSyncAt and LastStatus
// are written after every sync attempt (success or failure).
//
// Note: omitempty has no effect on time.Time (it's a struct), so a fresh
// subscription that has never been synced will round-trip with
// LastSyncAt = "0001-01-01T00:00:00Z" in JSON. Use LastSyncAt.IsZero() to
// distinguish "never synced" from a real timestamp.
type Stored struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	URL              string     `json:"url"`
	UserAgent        string     `json:"user_agent,omitempty"`
	UpdateInterval   Duration   `json:"update_interval,omitempty"`
	ProviderInterval Duration   `json:"provider_interval,omitempty"`
	InheritInterval  bool       `json:"inherit_interval,omitempty"`
	LastSyncAt       time.Time  `json:"last_sync_at,omitempty"`
	LastStatus       string     `json:"last_status,omitempty"`
	LastMessage      string     `json:"last_message,omitempty"`
	Upload           int64      `json:"upload,omitempty"`
	Download         int64      `json:"download,omitempty"`
	Total            int64      `json:"total,omitempty"`
	Expire           *time.Time `json:"expire,omitempty"`
}

func (s Stored) Interval(fallback time.Duration) time.Duration {
	if s.ProviderInterval > 0 && (s.InheritInterval || s.UpdateInterval <= 0) {
		return min(7*24*time.Hour, max(time.Hour, time.Duration(s.ProviderInterval)))
	}
	if s.UpdateInterval > 0 {
		return time.Duration(s.UpdateInterval)
	}
	return fallback
}

func NameFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func (s Stored) DisplayName() string {
	if name := strings.TrimSpace(s.Name); name != "" {
		return name
	}
	return NameFromURL(s.URL)
}

// ToSyncInput converts a Stored entry into the in-memory Subscription type
// consumed by Sync(). Auth defaults to AuthNone() because Sync calls
// sub.Auth(req) unconditionally.
func (s Stored) ToSyncInput() Subscription {
	return Subscription{
		ID:             s.ID,
		Name:           s.Name,
		URL:            s.URL,
		UserAgent:      s.UserAgent,
		Auth:           AuthNone(),
		UpdateInterval: time.Duration(s.UpdateInterval),
	}
}

// Store is the persistence interface consumed by refresh.Driver and the CLI.
type Store interface {
	Load() ([]Stored, error)
	Save(subs []Stored) error
	UpdateMeta(id, sourceURL string, at time.Time, status, message string, headers *Headers) error
}

// FileStore persists Stored entries as JSON at Path, using atomic file replace.
type FileStore struct {
	Path string
}

type subsFileEnvelope struct {
	Subs []Stored `json:"subs"`
}

// Load reads the file and returns the subs. A missing file is treated as
// "no subscriptions" (empty slice, nil error).
func (s FileStore) Load() ([]Stored, error) {
	b, err := os.ReadFile(s.Path) //nolint:gosec // path is application-controlled
	if errors.Is(err, fs.ErrNotExist) {
		slog.Debug("sub store empty", slog.String("scope", "sub"), slog.String("path", s.Path))
		return nil, nil
	}
	if err != nil {
		slog.Error("sub store read failed", slog.String("scope", "sub"), slog.String("path", s.Path), slog.String("err", err.Error()))
		return nil, fmt.Errorf("read %s: %w", s.Path, err)
	}
	var env subsFileEnvelope
	if err := json.Unmarshal(b, &env); err != nil {
		slog.Error("sub store parse failed", slog.String("scope", "sub"), slog.String("path", s.Path), slog.String("err", err.Error()))
		return nil, fmt.Errorf("unmarshal %s: %w", s.Path, err)
	}
	if err := validateIDs(env.Subs); err != nil {
		return nil, err
	}
	return env.Subs, nil
}

func validateIDs(subs []Stored) error {
	seen := make(map[string]bool, len(subs))
	for _, s := range subs {
		if strings.TrimSpace(s.ID) == "" || seen[s.ID] {
			return errors.New("empty or duplicate subscription id")
		}
		seen[s.ID] = true
	}
	return nil
}

// Save replaces the file atomically. Empty slice is allowed (file becomes {"subs":[]}).
func (s FileStore) Save(subs []Stored) error {
	if err := validateIDs(subs); err != nil {
		return err
	}
	if subs == nil {
		subs = []Stored{}
	}
	b, err := json.MarshalIndent(subsFileEnvelope{Subs: subs}, "", "  ")
	if err != nil {
		slog.Error("sub store save failed", slog.String("scope", "sub"), slog.String("path", s.Path), slog.String("err", err.Error()))
		return fmt.Errorf("marshal: %w", err)
	}
	if err := config.WriteAtomic(s.Path, b, 0o600); err != nil {
		slog.Error("sub store save failed", slog.String("scope", "sub"), slog.String("path", s.Path), slog.String("err", err.Error()))
		return err
	}
	return nil
}

func (s FileStore) UpdateMeta(id, sourceURL string, at time.Time, status, message string, headers *Headers) error {
	mu := lockForPath(s.Path)
	mu.Lock()
	defer mu.Unlock()
	subs, err := s.Load()
	if err != nil {
		return err
	}
	for i := range subs {
		if subs[i].ID != id || subs[i].URL != sourceURL {
			continue
		}
		subs[i].LastSyncAt = at
		subs[i].LastStatus = status
		subs[i].LastMessage = message
		var ui *Userinfo
		if headers != nil {
			subs[i].ProviderInterval = 0
			if hours := headers.UpdateInterval; hours > 0 {
				subs[i].ProviderInterval = Duration(time.Duration(min(hours, 168)) * time.Hour)
			}
			if title := cleanProfileTitle(headers.ProfileTitle); title != "" {
				subs[i].Name = title
			}
			ui = headers.Userinfo
		}
		if ui != nil {
			// Field-by-field: only overwrite values the header actually
			// supplied. A malformed or partial Subscription-Userinfo must
			// not blank prior good quota figures.
			if ui.HasUpload {
				subs[i].Upload = ui.Upload
			}
			if ui.HasDownload {
				subs[i].Download = ui.Download
			}
			if ui.HasTotal {
				subs[i].Total = ui.Total
			}
			if ui.HasExpire {
				// ui.Expire may be nil when the header signaled expire=0
				// ("no expiry"): assigning nil clears any prior timestamp,
				// which is the lifetime-upgrade path we want to support.
				subs[i].Expire = ui.Expire
			}
		}
		return s.Save(subs)
	}
	return nil
}
