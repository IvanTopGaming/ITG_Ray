package bindings

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/latency"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
	"github.com/itg-team/itg-ray/internal/vless"

	"github.com/stretchr/testify/require"
)

func TestLatencyUnavailableKeepsLastMeasurement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.json")
	prev := 58
	seedServers(t, path, []server.Server{{ID: "demo", Vless: vless.Config{Address: "vpn.example", Port: 443}, LatencyMS: &prev}})
	h := hub.New()
	defer h.Close()
	svc := NewServersService(ServersDeps{ServerStore: fileServerStore{path: path}, Hub: h})
	events := h.Subscribe(4)
	err := svc.testLatency(t.Context(), "demo", func(context.Context, string, time.Duration) (time.Duration, error) {
		return 0, fmt.Errorf("session changed: %w", latency.ErrUnavailable)
	})
	require.NoError(t, err)
	rows, err := server.Load(path)
	require.NoError(t, err)
	require.Equal(t, &prev, rows[0].LatencyMS)
	event := (<-events).Payload["results"].([]map[string]any)[0]
	require.NotEmpty(t, event["error"])
	require.Equal(t, true, event["unavailable"])
}

func TestLatencySweepBoundedAndAppliesOnlyCurrentEndpoints(t *testing.T) {
	for _, cancelSweep := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "servers.json")
		list := make([]server.Server, 48)
		prev := 15
		for i := range list {
			list[i] = server.Server{ID: fmt.Sprint(i), Vless: vless.Config{Address: "demo.example", Port: uint16(i + 1)}, LatencyMS: &prev}
		}
		seedServers(t, path, list)
		h := hub.New()
		t.Cleanup(h.Close)
		events := h.Subscribe(4)
		svc := NewServersService(ServersDeps{ServerStore: fileServerStore{path: path}, Hub: h})
		started := make(chan struct{}, len(list))
		release := make(chan struct{})
		var active, maxActive atomic.Int32
		probe := func(ctx context.Context, addr string, _ time.Duration) (time.Duration, error) {
			n := active.Add(1)
			defer active.Add(-1)
			for old := maxActive.Load(); old < n && !maxActive.CompareAndSwap(old, n); old = maxActive.Load() {
			}
			started <- struct{}{}
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-release:
			}
			if addr == "demo.example:2" {
				return 0, errors.New("unavailable")
			}
			return 25 * time.Millisecond, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { done <- svc.testLatency(ctx, "", probe) }()
		for range 16 {
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("probe batch did not start")
			}
		}
		list[0].Vless.Port = 443
		seedServers(t, path, list)
		if cancelSweep {
			cancel()
		} else {
			close(release)
		}
		err := <-done
		require.EqualValues(t, 16, maxActive.Load())
		current, loadErr := server.Load(path)
		require.NoError(t, loadErr)
		if cancelSweep {
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, list, current)
			require.Empty(t, events)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, list[0], current[0])
		require.Nil(t, current[1].LatencyMS)
		require.Equal(t, 25, *current[2].LatencyMS)
		results := (<-events).Payload["results"].([]map[string]any)
		require.Len(t, results, len(list)-1)
		require.Equal(t, "1", results[0]["id"])
	}
}

// seedServers writes a servers.json fixture via the package-level
// server.Save free function. The bindings package shares fileServerStore
// (defined in app_test.go) as the Load+Save adapter the services consume.
func seedServers(t *testing.T, path string, list []server.Server) {
	t.Helper()
	require.NoError(t, server.Save(path, list))
}

func TestServersService_List(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{
		{
			ID:     "a",
			Origin: server.OriginManual,
			Name:   "DE",
			Vless: vless.Config{
				Address:   "h",
				Port:      443,
				UUID:      "00000000-0000-0000-0000-000000000000",
				Transport: vless.TransportTCP,
				Security:  vless.SecurityNone,
			},
		},
		{
			ID:     "b",
			Origin: server.OriginManual,
			Name:   "NL",
			Vless: vless.Config{
				Address:   "h2",
				Port:      443,
				UUID:      "00000000-0000-0000-0000-000000000000",
				Transport: vless.TransportWS,
				Security:  vless.SecurityNone,
			},
		},
	})

	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})
	got, err := svc.List()
	require.NoError(t, err)
	require.Len(t, got, 2)
}

func TestServersService_TestLatency_OneServer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "a",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address:   "127.0.0.1",
			Port:      1, // closed port → fast TCP RST or timeout
			UUID:      "00000000-0000-0000-0000-000000000000",
			Transport: vless.TransportTCP,
		},
	}})

	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()

	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         h,
	})
	require.NoError(t, svc.TestLatency("a"))

	select {
	case e := <-rcv:
		require.Equal(t, hub.EventProbeResult, e.Name)
		results, ok := e.Payload["results"].([]map[string]any)
		require.True(t, ok, "results payload should be []map[string]any")
		require.Len(t, results, 1)
		require.Equal(t, "a", results[0]["id"])
	case <-eventDeadline():
		t.Fatal("no probe:result event")
	}

	// TestLatency persists new latencies to the store, so it must also
	// publish servers:changed for the frontend's serversStore to refetch.
	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event after probe")
	}
}

func TestServersService_ToggleFavorite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "a",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address: "h",
			Port:    443,
			UUID:    "00000000-0000-0000-0000-000000000000",
		},
	}})

	store := fileServerStore{path: path}
	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()
	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	require.NoError(t, svc.ToggleFavorite("a"))
	loaded, err := store.Load()
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.True(t, loaded[0].Favorite)

	// ToggleFavorite mutates persisted state and must publish
	// servers:changed so the frontend list refetches.
	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event after first toggle")
	}

	require.NoError(t, svc.ToggleFavorite("a")) // toggle twice → off
	loaded, err = store.Load()
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.False(t, loaded[0].Favorite)

	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event after second toggle")
	}
}

func eventDeadline() <-chan time.Time { return time.After(testWait) }

func TestServersService_Add_GeneratesIDAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}

	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()

	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none#remark"
	view, err := svc.Add(uri, "Frankfurt")
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(view.ID, "m"), "ID = %q, want m-prefix", view.ID)
	require.Equal(t, "Frankfurt", view.Name)
	require.Equal(t, "manual", view.Origin)

	loaded, err := store.Load()
	require.NoError(t, err)
	require.Len(t, loaded, 1)
	require.Equal(t, view.ID, loaded[0].ID)

	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event")
	}
}

func TestServersService_Add_RejectsEmptyURI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	_, err := svc.Add("", "Name")
	require.Error(t, err)
	require.Contains(t, err.Error(), "uri required")
}

func TestServersService_Add_RejectsInvalidURI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	_, err := svc.Add("not-a-vless-uri", "Name")
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid VLESS URI")
}

func TestServersService_Add_AllowsDuplicateURIs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	svc := NewServersService(ServersDeps{ServerStore: store, Hub: hub.New()})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none"
	_, err := svc.Add(uri, "First")
	require.NoError(t, err)
	_, err = svc.Add(uri, "Second")
	require.NoError(t, err, "duplicate URI must succeed (no dedup)")

	loaded, _ := store.Load()
	require.Len(t, loaded, 2)
	require.NotEqual(t, loaded[0].ID, loaded[1].ID, "duplicate adds must yield distinct IDs")
}

func TestServersService_Add_NameFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	view, err := svc.Add("vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none#FromRemark", "")
	require.NoError(t, err)
	require.Equal(t, "FromRemark", view.Name, "empty name should fall back to remark")
}

func TestValidateServerURIRejectsIncompatible(t *testing.T) {
	uri := "vless://u@example.com:443?type=ws&security=reality&pbk=k&sni=a.com"
	if _, err := validateServerURI(uri); err == nil {
		t.Fatal("expected rejection of reality+ws")
	}
}

func TestValidateServerURIRejectsWrongFlow(t *testing.T) {
	uri := "vless://u@example.com:443?type=ws&security=tls&sni=a.com&flow=xtls-rprx-vision"
	_, err := validateServerURI(uri)
	require.ErrorContains(t, err, "flow")
}

// fakeActiveProbe is a minimal ActiveServerProbe used in Remove tests.
type fakeActiveProbe struct{ id string }

func (p fakeActiveProbe) ActiveServerID() string { return p.id }

func TestServersService_Remove_ManualWhileIdle(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless:  vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()

	svc := NewServersService(ServersDeps{
		ServerStore:  store,
		Hub:          h,
		ActiveServer: fakeActiveProbe{}, // idle
	})

	require.NoError(t, svc.Remove("m1"))

	loaded, _ := store.Load()
	require.Len(t, loaded, 0)

	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event")
	}
}

func TestServersService_Remove_NotFound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	svc := NewServersService(ServersDeps{
		ServerStore:  fileServerStore{path: path},
		Hub:          hub.New(),
		ActiveServer: fakeActiveProbe{},
	})

	err := svc.Remove("nope")
	require.ErrorIs(t, err, ErrServerNotFound)
}

func TestServersService_Remove_RejectsSubOrigin(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:       "sub1",
		Origin:   server.OriginSubscription,
		SourceID: "src",
		Name:     "DE",
		Vless:    vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	// Parent subscription "src" still exists → server is managed (read-only).
	subStore := subscription.FileStore{Path: filepath.Join(dir, "subscriptions.json")}
	require.NoError(t, subStore.Save([]subscription.Stored{{ID: "src", URL: "https://e/sub"}}))

	svc := NewServersService(ServersDeps{
		ServerStore:  fileServerStore{path: path},
		Hub:          hub.New(),
		ActiveServer: fakeActiveProbe{},
		SubStore:     subStore,
	})

	err := svc.Remove("sub1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "only manual servers can be deleted")
}

// TestServersService_Remove_AllowsOrphanedSubServer covers the reported bug:
// a subscription server whose parent subscription was deleted is shown as
// "manual" in the UI but was undeletable because its stored Origin is still
// "subscription". It must be deletable once the parent is gone.
func TestServersService_Remove_AllowsOrphanedSubServer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	seedServers(t, path, []server.Server{{
		ID:       "orphan1",
		Origin:   server.OriginSubscription,
		SourceID: "deleted-sub",
		Name:     "DE_master",
		Vless:    vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	// SubStore has NO subscription matching "deleted-sub" → server is orphaned.
	subStore := subscription.FileStore{Path: filepath.Join(dir, "subscriptions.json")}
	require.NoError(t, subStore.Save([]subscription.Stored{{ID: "other-sub", URL: "https://e/sub"}}))

	svc := NewServersService(ServersDeps{
		ServerStore:  store,
		Hub:          hub.New(),
		ActiveServer: fakeActiveProbe{},
		SubStore:     subStore,
	})

	require.NoError(t, svc.Remove("orphan1"))
	loaded, _ := store.Load()
	require.Len(t, loaded, 0)
}

func TestServersService_Remove_BlocksActive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless:  vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	svc := NewServersService(ServersDeps{
		ServerStore:  fileServerStore{path: path},
		Hub:          hub.New(),
		ActiveServer: fakeActiveProbe{id: "m1"},
	})

	err := svc.Remove("m1")
	require.Error(t, err)
	require.Contains(t, err.Error(), "disconnect first to delete this server")
}

func TestServersService_Edit_NameOnly_PreservesVlessAndID(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "Old",
		Vless:  vless.Config{Address: "h.example", Port: 443, UUID: "00000000-0000-0000-0000-000000000000", Transport: vless.TransportTCP, Security: vless.SecurityNone, Encryption: "none"},
	}})

	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()

	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none"
	view, vlessChanged, err := svc.Edit("m1", uri, "New")
	require.NoError(t, err)
	require.False(t, vlessChanged, "name-only edit must report vlessChanged=false")
	require.Equal(t, "m1", view.ID, "ID must stay stable across edit")
	require.Equal(t, "New", view.Name)

	loaded, _ := store.Load()
	require.Len(t, loaded, 1)
	require.Equal(t, "New", loaded[0].Name)

	select {
	case e := <-rcv:
		require.Equal(t, hub.EventServersChanged, e.Name)
	case <-eventDeadline():
		t.Fatal("no servers:changed event")
	}
}

func TestServersService_Edit_URIChange_FlagsVlessChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless:  vless.Config{Address: "old.example", Port: 443, UUID: "00000000-0000-0000-0000-000000000000", Transport: vless.TransportTCP, Security: vless.SecurityNone},
	}})

	svc := NewServersService(ServersDeps{ServerStore: store, Hub: hub.New()})

	uri := "vless://00000000-0000-0000-0000-000000000000@new.example:443?type=tcp&security=none"
	_, vlessChanged, err := svc.Edit("m1", uri, "DE")
	require.NoError(t, err)
	require.True(t, vlessChanged, "URI change must report vlessChanged=true")

	loaded, _ := store.Load()
	require.Equal(t, "new.example", loaded[0].Vless.Address)
}

func TestServersService_Edit_PreservesUserFlags(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := fileServerStore{path: path}
	latency := 42
	seedServers(t, path, []server.Server{{
		ID:        "m1",
		Origin:    server.OriginManual,
		Name:      "DE",
		Favorite:  true,
		Disabled:  false,
		Tags:      []string{"home"},
		LatencyMS: &latency,
		Vless:     vless.Config{Address: "h.example", Port: 443, UUID: "00000000-0000-0000-0000-000000000000", Transport: vless.TransportTCP, Security: vless.SecurityNone},
	}})

	svc := NewServersService(ServersDeps{ServerStore: store, Hub: hub.New()})

	uri := "vless://00000000-0000-0000-0000-000000000000@new.example:443?type=tcp&security=none"
	_, _, err := svc.Edit("m1", uri, "DE-renamed")
	require.NoError(t, err)

	loaded, _ := store.Load()
	require.True(t, loaded[0].Favorite)
	require.Equal(t, []string{"home"}, loaded[0].Tags)
	require.Nil(t, loaded[0].LatencyMS)
}

func TestServersService_Edit_NotFound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none"
	_, _, err := svc.Edit("nope", uri, "X")
	require.ErrorIs(t, err, ErrServerNotFound)
}

func TestServersService_Edit_RejectsSubOrigin(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:       "sub1",
		Origin:   server.OriginSubscription,
		SourceID: "src",
		Name:     "DE",
		Vless:    vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none"
	_, _, err := svc.Edit("sub1", uri, "DE")
	require.Error(t, err)
	require.Contains(t, err.Error(), "only manual servers can be edited")
}

func TestServersService_Edit_RejectsInvalidURI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless:  vless.Config{Address: "h", Port: 443, UUID: "00000000-0000-0000-0000-000000000000"},
	}})

	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})

	_, _, err := svc.Edit("m1", "garbage", "DE")
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid VLESS URI")
}

func TestServersService_List_PopulatesURI(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "m1",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address:    "h.example",
			Port:       443,
			UUID:       "00000000-0000-0000-0000-000000000000",
			Transport:  vless.TransportTCP,
			Security:   vless.SecurityNone,
			Encryption: "none",
		},
	}})

	svc := NewServersService(ServersDeps{
		ServerStore: fileServerStore{path: path},
		Hub:         hub.New(),
	})
	got, err := svc.List()
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.NotEmpty(t, got[0].URI, "URI must be populated for the projection")
	require.Contains(t, got[0].URI, "vless://", "URI must start with vless://")
	require.Contains(t, got[0].URI, "h.example", "URI must contain the host")

	// Round-trip: parsed URI must equal the original config.
	parsed, err := vless.ParseURL(got[0].URI)
	require.NoError(t, err)
	require.Equal(t, "h.example", parsed.Address)
	require.Equal(t, uint16(443), parsed.Port)
	require.Equal(t, "00000000-0000-0000-0000-000000000000", parsed.UUID)
}

// failingSaveStore wraps fileServerStore but always returns an error from
// Save, used by Save-fail wrapping tests below.
type failingSaveStore struct {
	inner fileServerStore
}

func (s failingSaveStore) Load() ([]server.Server, error) { return s.inner.Load() }
func (s failingSaveStore) Save([]server.Server) error     { return errors.New("disk full") }

func TestServersService_Add_WrapsSaveError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	store := failingSaveStore{inner: fileServerStore{path: path}}

	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()
	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	uri := "vless://00000000-0000-0000-0000-000000000000@h.example:443?type=tcp&security=none#x"
	_, err := svc.Add(uri, "Frankfurt")
	require.Error(t, err)
	require.Contains(t, err.Error(), "server.Save:", "Add should wrap Save error")

	select {
	case e := <-rcv:
		t.Fatalf("unexpected event after save fail: %s", e.Name)
	case <-time.After(50 * time.Millisecond):
		// good — no event published
	}
}

func TestServersService_Edit_WrapsSaveError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "a",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address:   "h",
			Port:      443,
			UUID:      "00000000-0000-0000-0000-000000000000",
			Transport: vless.TransportTCP,
		},
	}})

	store := failingSaveStore{inner: fileServerStore{path: path}}
	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()
	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	newURI := "vless://00000000-0000-0000-0000-000000000000@h2:443?type=tcp&security=none#x"
	_, _, err := svc.Edit("a", newURI, "NL")
	require.Error(t, err)
	require.Contains(t, err.Error(), "server.Save:", "Edit should wrap Save error")

	select {
	case e := <-rcv:
		t.Fatalf("unexpected event after save fail: %s", e.Name)
	case <-time.After(50 * time.Millisecond):
		// good
	}
}

func TestServersService_Remove_WrapsSaveError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "servers.json")
	seedServers(t, path, []server.Server{{
		ID:     "a",
		Origin: server.OriginManual,
		Name:   "DE",
		Vless: vless.Config{
			Address:   "h",
			Port:      443,
			UUID:      "00000000-0000-0000-0000-000000000000",
			Transport: vless.TransportTCP,
		},
	}})

	store := failingSaveStore{inner: fileServerStore{path: path}}
	h := hub.New()
	rcv := h.Subscribe(4)
	defer h.Close()
	svc := NewServersService(ServersDeps{ServerStore: store, Hub: h})

	err := svc.Remove("a")
	require.Error(t, err)
	require.Contains(t, err.Error(), "server.Save:", "Remove should wrap Save error")

	select {
	case e := <-rcv:
		t.Fatalf("unexpected event after save fail: %s", e.Name)
	case <-time.After(50 * time.Millisecond):
		// good
	}
}
