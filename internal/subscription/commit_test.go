package subscription

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/vless"
	"github.com/stretchr/testify/require"
)

type cancelAfterSave struct {
	server.FileStore
	cancel context.CancelFunc
}

func (s cancelAfterSave) Save(list []server.Server) error {
	err := s.FileStore.Save(list)
	s.cancel()
	return err
}

func TestCommitRestoresAllFilesOnFailure(t *testing.T) {
	for _, stage := range []string{"servers", "rules", "cancel-after-rules"} {
		t.Run(stage, func(t *testing.T) {
			dir := t.TempDir()
			subs := FileStore{Path: filepath.Join(dir, "subscriptions.json")}
			servers := server.FileStore{Path: filepath.Join(dir, "servers.json")}
			rulesPath := filepath.Join(dir, "rules.json")
			sub := Stored{ID: "demo", URL: "https://demo.example"}
			require.NoError(t, subs.Save([]Stored{sub}))
			require.NoError(t, servers.Save([]server.Server{{ID: "manual", Origin: server.OriginManual}}))
			require.NoError(t, os.WriteFile(rulesPath, []byte(`{"v":1}`), 0600))
			before := map[string][]byte{}
			for _, path := range []string{subs.Path, servers.Path, rulesPath} {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				before[path] = raw
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			routeErr := errors.New("cannot apply provider group")
			c := Committer{Dir: dir, Subs: subs, Servers: servers, ApplyRouting: func(id, name, link string) error {
				require.NotEqual(t, "servers", stage)
				require.NoError(t, os.WriteFile(rulesPath, []byte(`{"v":2}`), 0600))
				if stage == "rules" {
					return routeErr
				}
				cancel()
				return nil
			}}
			if stage == "servers" {
				c.Servers = cancelAfterSave{servers, cancel}
			}
			srv := server.New(vless.Config{Address: "192.0.2.1", Port: 443}, server.OriginSubscription, sub.ID)
			_, ok, err := c.Apply(ctx, sub, []server.Server{srv}, SyncMeta{Status: "ok"}, nil, time.Now())
			require.False(t, ok)
			if stage == "rules" {
				require.ErrorIs(t, err, routeErr)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			for path, want := range before {
				raw, err := os.ReadFile(path)
				require.NoError(t, err)
				require.Equal(t, want, raw, path)
			}
			require.NoFileExists(t, filepath.Join(dir, ".subscription-undo.json"))
		})
	}
}

func TestCommitRejectsStaleAndDeletedSource(t *testing.T) {
	dir := t.TempDir()
	subs := FileStore{Path: filepath.Join(dir, "subscriptions.json")}
	sub := Stored{ID: "demo", URL: "https://demo.example", UserAgent: "demo"}
	c := Committer{Dir: dir, Subs: subs, Servers: server.FileStore{Path: filepath.Join(dir, "servers.json")}}
	for _, change := range []func(*Stored){
		func(s *Stored) { s.UserAgent = "changed" },
		func(s *Stored) { s.URL += "/new" },
		func(s *Stored) { s.LastSyncAt = time.Now() },
		func(s *Stored) { s.ID = "another" },
	} {
		changed := sub
		change(&changed)
		require.NoError(t, subs.Save([]Stored{changed}))
		_, ok, err := c.Apply(t.Context(), sub, nil, SyncMeta{}, nil, time.Now())
		require.NoError(t, err)
		require.False(t, ok)
	}
	require.NoError(t, subs.Save(nil))
	_, ok, err := c.Apply(t.Context(), sub, nil, SyncMeta{}, nil, time.Now())
	require.NoError(t, err)
	require.False(t, ok)
	require.NoFileExists(t, filepath.Join(dir, "servers.json"))
}

func TestProviderIntervalPrecedence(t *testing.T) {
	subs := FileStore{Path: filepath.Join(t.TempDir(), "subscriptions.json")}
	sub := Stored{ID: "demo", URL: "https://demo.example", UpdateInterval: Duration(time.Hour), InheritInterval: true}
	require.NoError(t, subs.Save([]Stored{sub}))
	for _, tc := range []struct {
		hours int
		want  time.Duration
	}{{6, 6 * time.Hour}, {300, 168 * time.Hour}, {0, time.Hour}} {
		require.NoError(t, subs.UpdateMeta(sub.ID, sub.URL, time.Now(), "ok", "", &Headers{UpdateInterval: tc.hours}))
		list, err := subs.Load()
		require.NoError(t, err)
		require.Equal(t, tc.want, list[0].Interval(3*time.Hour))
		list[0].InheritInterval = false
		require.Equal(t, time.Hour, list[0].Interval(3*time.Hour))
	}
}
