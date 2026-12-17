package rules

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStore_LoadMissingFile_ReturnsDefault(t *testing.T) {
	s := NewStore(t.TempDir())
	m, err := s.Load()
	require.NoError(t, err)
	require.Equal(t, ActionProxy, m.DefaultAction)
	require.Len(t, m.Groups, 2)
	require.Equal(t, "safety", m.Groups[0].ID)
	require.True(t, m.Groups[0].Locked)
	require.Equal(t, "user", m.Groups[1].ID)
	require.False(t, m.Groups[1].Locked)
}

func TestStore_LoadCorruptFile_Fails(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rules.json"), []byte("not json"), 0o600))
	s := NewStore(dir)
	m, err := s.Load()
	require.ErrorContains(t, err, "rules.json")
	require.Empty(t, m)
}

func TestStore_LoadEmptyDefaultAction_Fails(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "rules.json"),
		[]byte(`{"groups":[],"default_action":""}`), 0o600))
	s := NewStore(dir)
	m, err := s.Load()
	require.ErrorContains(t, err, "default_action")
	require.Empty(t, m)
}

func TestStore_SaveRoundTrips(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	want := Model{
		DefaultAction: ActionProxy,
		Groups: []Group{{
			ID: "g1", Name: "Custom", Enabled: true, Rules: []Rule{{
				ID: "r1", Name: "Block ads", Enabled: true, Action: ActionBlock,
				Conditions: Conditions{IPCIDRs: []string{"1.2.3.4/32"}},
			}},
		}},
	}
	require.NoError(t, s.Save(want))
	got, err := s.Load()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestStore_SaveIsAtomic_NoPartialFileVisible(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	for i := 0; i < 5; i++ {
		m := Model{DefaultAction: ActionProxy, Groups: []Group{{ID: "g", Enabled: true}}}
		require.NoError(t, s.Save(m))
		raw, err := os.ReadFile(filepath.Join(dir, "rules.json"))
		require.NoError(t, err)
		var probe Model
		require.NoError(t, json.Unmarshal(raw, &probe), "every visible state must be a complete JSON document")
	}
}

func TestStoreRejectsUnusableGeoTagsBeforeSaving(t *testing.T) {
	s := NewStore(t.TempDir())
	require.NoError(t, s.Save(DefaultModel()))
	for _, bad := range []string{"geoip:../../file", "geosite:bad name", "geosite:" + strings.Repeat("x", 191), "geoip:ru:extra", "geoip-ru:extra"} {
		m := DefaultModel()
		m.Groups[1].Rules = []Rule{{ID: "r", Action: ActionProxy, Enabled: true, Conditions: Conditions{Geo: []string{bad}}}}
		require.ErrorContains(t, s.Save(m), "geo")
		current, err := s.Load()
		require.NoError(t, err)
		require.Equal(t, DefaultModel(), current)
	}
}

func TestStore_SaveKeepsSourceGroupsBelowUserGroups(t *testing.T) {
	s := NewStore(t.TempDir())
	m := DefaultModel()
	m.Groups = append(m.Groups[:1], append([]Group{{ID: "src-a", Name: "Provider", SourceID: "a", Locked: true, Enabled: true}}, m.Groups[1:]...)...)
	m.Groups = append(m.Groups, Group{ID: "g-new", Name: "Later user group", Enabled: true})
	if err := s.Save(m); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var ids []string
	for _, g := range got.Groups {
		ids = append(ids, g.ID)
	}
	want := []string{"safety", "user", "g-new", "src-a"}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", ids, want)
	}
	if got.Groups[3].SourceID != "a" {
		t.Fatalf("source id not persisted: %+v", got.Groups[3])
	}
}
