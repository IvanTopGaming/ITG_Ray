package geo

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sagernet/sing-box/common/srs"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/require"
)

func sampleSRS(name string) []byte {
	var out bytes.Buffer
	set := option.PlainRuleSet{Rules: []option.HeadlessRule{{
		Type: C.RuleTypeDefault, DefaultOptions: option.DefaultHeadlessRule{DomainKeyword: []string{name}},
	}}}
	if err := srs.Write(&out, set, C.RuleSetVersionCurrent); err != nil {
		panic(err)
	}
	return out.Bytes()
}

func TestDirectURL(t *testing.T) {
	cases := map[string]string{
		"geosite-category-ru": "https://x/sing-geosite/rule-set/geosite-category-ru.srs",
		"geoip-ru":            "https://x/sing-geoip/rule-set/geoip-ru.srs",
	}
	for tag, want := range cases {
		if got := directURL(tag, "https://x"); got != want {
			t.Fatalf("directURL(%q) = %q, want %q", tag, got, want)
		}
	}
	if got := directURL("geoip-ru", "https://x/"); got != "https://x/sing-geoip/rule-set/geoip-ru.srs" {
		t.Fatalf("trailing slash not trimmed: %q", got)
	}
}

func TestResolve_Direct_DownloadsAndCaches(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if !strings.HasSuffix(r.URL.Path, "/geosite-category-ru.srs") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(sampleSRS("SRS-BYTES"))
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	src := Source{Preset: PresetCustom, CustomURL: srv.URL}

	got, err := m.Resolve(context.Background(), src, []string{"geosite-category-ru"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	p := got["geosite-category-ru"]
	if p == "" {
		t.Fatal("no path returned")
	}
	if b, _ := os.ReadFile(p); !bytes.Equal(b, sampleSRS("SRS-BYTES")) {
		t.Fatalf("cached bytes = %q", b)
	}
	require.Equal(t, filepath.Join(m.DataDir, "geo", "custom"), filepath.Dir(filepath.Dir(p)))

	if _, err := m.Resolve(context.Background(), src, []string{"geosite-category-ru"}); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP hit (cache reuse), got %d", hits)
	}
}

func TestResolve_RejectsPathTraversalTag(t *testing.T) {
	m := NewManager(t.TempDir(), nil)
	for _, bad := range []string{"geosite-../../etc", "geosite-a/b", `geosite-a\b`} {
		if _, err := m.Resolve(context.Background(), Source{Preset: PresetSagerNet}, []string{bad}); err == nil {
			t.Fatalf("expected error for tag %q", bad)
		}
	}
}

func TestResolve_Direct_MissingTagErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()
	m := NewManager(t.TempDir(), nil)
	_, err := m.Resolve(context.Background(), Source{Preset: PresetCustom, CustomURL: srv.URL}, []string{"geosite-nope"})
	if err == nil || !strings.Contains(err.Error(), "geosite-nope") {
		t.Fatalf("want error naming tag, got %v", err)
	}
}

func TestResolve_Direct_CategoryFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/geosite-category-ru.srs") {
			_, _ = w.Write(sampleSRS("CAT-RU"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	got, err := m.Resolve(context.Background(), Source{Preset: PresetCustom, CustomURL: srv.URL}, []string{"geosite-ru"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if b, _ := os.ReadFile(got["geosite-ru"]); !bytes.Equal(b, sampleSRS("CAT-RU")) {
		t.Fatalf("fallback bytes = %q", b)
	}
}

func TestResolve_Direct_PartialBatchRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/geoip-ru.srs") {
			_, _ = w.Write(sampleSRS("GEOIP"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	src := Source{Preset: PresetCustom, CustomURL: srv.URL}
	got, err := m.Resolve(context.Background(), src, []string{"geoip-ru", "geosite-nope"})
	require.ErrorContains(t, err, "geosite-nope")
	require.Nil(t, got)
}

func TestCustomSourcesAndFailedRefresh(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/geoip-ru.srs") {
			_, _ = w.Write([]byte("invalid rule set"))
			return
		}
		_, _ = w.Write(sampleSRS(r.URL.Path))
	}))
	defer srv.Close()
	m := NewManager(t.TempDir(), nil)
	a, b := Source{PresetCustom, srv.URL + "/a"}, Source{PresetCustom, srv.URL + "/b"}
	tags := []string{"geoip-ru"}
	first, err := m.Resolve(t.Context(), a, tags)
	require.NoError(t, err)
	second, err := m.Resolve(t.Context(), b, tags)
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.NoError(t, m.Refresh(t.Context(), b, tags))
	current, err := m.CurrentPaths(b, tags)
	require.NoError(t, err)
	require.Equal(t, second, current)
	require.Error(t, m.Refresh(t.Context(), b, []string{"geoip-ru", "geosite-broken"}))
	srv.Close()
	still, err := m.Resolve(t.Context(), b, tags)
	require.NoError(t, err)
	require.Equal(t, second, still)
}

func TestLimitedStream(t *testing.T) {
	for _, n := range []int{9, 10, 11} {
		_, err := copyLimited(t.Context(), io.Discard, strings.NewReader(strings.Repeat("x", n)), 10, nil)
		require.Equal(t, n > 10, err != nil)
	}
}

func TestResolve_Direct_BestEffort_AllMissingErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	src := Source{Preset: PresetCustom, CustomURL: srv.URL}
	if _, err := m.Resolve(context.Background(), src, []string{"geosite-a", "geosite-b"}); err == nil {
		t.Fatal("expected error when every tag is unavailable")
	}
}
