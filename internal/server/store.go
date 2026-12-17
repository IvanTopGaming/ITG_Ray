package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/itg-team/itg-ray/internal/config"
)

const profileVersion = 1

type storedServer struct {
	Version int `json:"profile_version"`
	*Server
}

// Load reads a servers.json file. Returns an empty slice (not nil-or-error)
// when the file does not yet exist.
func Load(path string) ([]Server, error) {
	b, err := os.ReadFile(path) //nolint:gosec // path is application-controlled, not user input
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var records []storedServer
	if err := json.Unmarshal(b, &records); err != nil {
		return nil, err
	}
	out := make([]Server, len(records))
	for i, r := range records {
		if r.Version < 0 || r.Version > profileVersion {
			return nil, fmt.Errorf("server %d: unsupported profile version %d", i+1, r.Version)
		}
		if r.Server == nil {
			return nil, fmt.Errorf("server %d: empty profile", i+1)
		}
		out[i] = *r.Server
	}
	return out, nil
}

type FileStore struct {
	Path string
}

func (s *Server) SameEndpoint(other *Server) bool {
	return s.ID == other.ID && s.Vless.Address == other.Vless.Address && s.Vless.Port == other.Vless.Port
}

func (s FileStore) Load() ([]Server, error) { return Load(s.Path) }

func (s FileStore) Save(list []Server) error { return Save(s.Path, list) }

// Save writes servers atomically (tmp + rename) with 0600 permissions.
//
// config.WriteAtomic is used rather than a hand-rolled "<path>.tmp": that
// fixed temp name is shared by every concurrent writer, so two overlapping
// saves race on the same file and whichever renames second fails with
// ENOENT. WriteAtomic gives each writer its own temp file.
func Save(path string, servers []Server) error {
	records := make([]storedServer, len(servers))
	for i := range servers {
		records[i] = storedServer{Version: profileVersion, Server: &servers[i]}
	}
	b, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(path, b, 0o600)
}

// Merge reconciles an existing server list with a freshly-synced list for a given
// subscription source. Existing-server local fields (Tags, LatencyMS, Favorite, Disabled)
// are preserved across sync by matching on stable ID. Existing entries whose origin is
// OriginSubscription with matching sourceID but missing from the incoming list are dropped;
// entries from other sources are preserved untouched.
func Merge(existing, incoming []Server, sourceID string) []Server {
	incoming = reconcileIncomingIDs(existing, incoming, sourceID)
	existingByID := make(map[string]Server, len(existing))
	for i := range existing {
		existingByID[existing[i].ID] = existing[i]
	}

	var out []Server
	seen := make(map[string]bool)

	for i := range incoming {
		s := incoming[i]
		seen[s.ID] = true
		if old, ok := existingByID[s.ID]; ok {
			s.Tags = old.Tags
			if old.SameEndpoint(&s) {
				s.LatencyMS = old.LatencyMS
			}
			s.Favorite = old.Favorite
			s.Disabled = old.Disabled
		}
		out = append(out, s)
	}
	for i := range existing {
		old := existing[i]
		if seen[old.ID] {
			continue
		}
		if old.Origin == OriginSubscription && old.SourceID == sourceID {
			continue // this sync deleted it
		}
		out = append(out, old)
	}
	return out
}
