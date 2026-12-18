package geo

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type geoTransport func(*http.Request) (*http.Response, error)

func (fn geoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestRunetfreedomIncompleteRelease(t *testing.T) {
	const latest = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/latest/download/sing-box.zip"
	const previous = "https://github.com/runetfreedom/russia-v2ray-rules-dat/releases/download/202612180054/sing-box.zip"
	const metadata = `[
		{"tag_name":"202612180957","assets":[]},
		{"tag_name":"draft","draft":true,"assets":[{"name":"sing-box.zip","state":"uploaded"}]},
		{"tag_name":"beta","prerelease":true,"assets":[{"name":"sing-box.zip","state":"uploaded"}]},
		{"tag_name":"partial","assets":[{"name":"sing-box.zip","state":"starter"}]},
		{"tag_name":"202612180054","assets":[{"name":"sing-box.zip","state":"uploaded","browser_download_url":"https://other.example/file"}]}
	]`
	archive := buildFixtureZip(t)
	for _, tc := range []struct {
		name     string
		status   int
		releases string
		wantErr  string
	}{
		{"latest missing", 404, metadata, ""},
		{"no archive available", 404, "[]", "sing-box.zip"},
		{"server error", 503, metadata, "http 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewManager(t.TempDir(), nil)
			m.Client.Transport = geoTransport(func(req *http.Request) (*http.Response, error) {
				resp := &http.Response{StatusCode: 200, Body: http.NoBody}
				switch {
				case req.URL.String() == latest:
					resp.StatusCode = tc.status
				case req.URL.Host == "api.github.com" && req.URL.Path == "/repos/runetfreedom/russia-v2ray-rules-dat/releases":
					require.Equal(t, http.StatusNotFound, tc.status)
					resp.Body = io.NopCloser(strings.NewReader(tc.releases))
				case req.URL.String() == previous:
					resp.Body = io.NopCloser(bytes.NewReader(archive))
				default:
					t.Fatalf("unexpected URL: %s", req.URL)
				}
				return resp, nil
			})
			src := Source{Preset: PresetRunetfreedom}
			tags := []string{"geoip-ru"}
			paths, err := m.Resolve(t.Context(), src, tags)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Nil(t, paths)
				return
			}
			require.NoError(t, err)
			data, err := os.ReadFile(paths["geoip-ru"])
			require.NoError(t, err)
			require.Equal(t, sampleSRS("GEOIP-RU"), data)
			require.NoError(t, m.Refresh(t.Context(), src, []string{"geoip-ru", "geosite-ru"}))
			require.ErrorContains(t, m.Refresh(t.Context(), src, []string{"geosite-missing"}), "geosite-missing")
			m.Client.Transport = geoTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("expected cached rule set")
				return nil, nil
			})
			cached, err := m.Resolve(t.Context(), src, tags)
			require.NoError(t, err)
			require.Equal(t, paths, cached)
			_, err = m.Resolve(t.Context(), src, []string{"geosite-ru"})
			require.NoError(t, err)
		})
	}
}

func buildFixtureZip(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"rule-set-geosite/geosite-category-ru.srs": "GEOSITE-RU",
		"rule-set-geoip/geoip-ru.srs":              "GEOIP-RU",
	}
	for name, body := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(sampleSRS(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestResolve_Runetfreedom_ExtractsReferencedTags(t *testing.T) {
	zipBytes := buildFixtureZip(t)
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL

	got, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom},
		[]string{"geosite-category-ru", "geoip-ru"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if b, _ := os.ReadFile(got["geosite-category-ru"]); !bytes.Equal(b, sampleSRS("GEOSITE-RU")) {
		t.Fatalf("geosite bytes = %q", b)
	}
	if b, _ := os.ReadFile(got["geoip-ru"]); !bytes.Equal(b, sampleSRS("GEOIP-RU")) {
		t.Fatalf("geoip bytes = %q", b)
	}

	if _, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom},
		[]string{"geosite-category-ru", "geoip-ru"}); err != nil {
		t.Fatalf("second Resolve: %v", err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 zip download (cache reuse), got %d", hits)
	}
}

func TestResolve_Runetfreedom_AbsentTagErrors(t *testing.T) {
	zipBytes := buildFixtureZip(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()
	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL
	_, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom}, []string{"geosite-ghost"})
	if err == nil || !strings.Contains(err.Error(), "geosite-ghost") {
		t.Fatalf("want error naming absent tag, got %v", err)
	}
}

func TestResolve_Runetfreedom_CategoryFallback(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create("rule-set-geosite/geosite-category-ru.srs")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(sampleSRS("CAT-RU")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL
	got, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom}, []string{"geosite-ru"})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if b, _ := os.ReadFile(got["geosite-ru"]); !bytes.Equal(b, sampleSRS("CAT-RU")) {
		t.Fatalf("fallback bytes = %q", b)
	}
}

func TestResolve_Runetfreedom_PartialBatchRejected(t *testing.T) {
	zipBytes := buildFixtureZip(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL
	got, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom},
		[]string{"geoip-ru", "geosite-category-does-not-exist"})
	if err == nil || got != nil {
		t.Fatal("incomplete archive accepted")
	}
}

func TestResolve_Runetfreedom_AllBaseTagsResolve(t *testing.T) {
	// Filenames exactly as they appear in the runetfreedom sing-box.zip.
	// Every entry in geo.BaseTags must map to one of these (directly or via
	// sourceNames), otherwise it is a phantom tag that always skips with a warning.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := []string{
		"rule-set-geosite/geosite-category-ru.srs",
		"rule-set-geoip/geoip-ru.srs",
		"rule-set-geosite/geosite-ru-blocked.srs",
		"rule-set-geosite/geosite-category-ads-all.srs",
	}
	for _, n := range entries {
		w, err := zw.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(sampleSRS("X")); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(buf.Bytes())
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL
	got, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom}, BaseTags)
	if err != nil {
		t.Fatalf("Resolve(BaseTags): %v", err)
	}
	for _, tag := range BaseTags {
		if got[tag] == "" {
			t.Errorf("BaseTag %q did not resolve against runetfreedom naming (phantom tag?)", tag)
		}
	}
}

func TestResolve_Runetfreedom_BestEffort_AllMissingErrors(t *testing.T) {
	zipBytes := buildFixtureZip(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(zipBytes)
	}))
	defer srv.Close()

	m := NewManager(t.TempDir(), nil)
	m.zipURLOverride = srv.URL
	if _, err := m.Resolve(context.Background(), Source{Preset: PresetRunetfreedom},
		[]string{"geosite-absent-one", "geosite-absent-two"}); err == nil {
		t.Fatal("expected error when no tag is in the zip")
	}
}
