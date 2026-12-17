package main

import (
	"bytes"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestGeneratedRPCsMatchBridge(t *testing.T) {
	var buf bytes.Buffer
	if err := generate("../protocol", &buf); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile("../../../cmd/itgray-bridge/main.go")
	if err != nil {
		t.Fatal(err)
	}
	methods := func(pattern string, raw []byte) []string {
		var names []string
		for _, m := range regexp.MustCompile(pattern).FindAllSubmatch(raw, -1) {
			names = append(names, string(m[1]))
		}
		slices.Sort(names)
		return names
	}
	want := methods(`"([^"]+)": \{ params:`, buf.Bytes())
	got := methods(`d\.Register\("([^"]+)"`, src)
	if len(want) == 0 || !slices.Equal(want, got) {
		t.Fatalf("generated methods: %v; registered: %v", want, got)
	}
}

func TestCodegenGoldenFile(t *testing.T) {
	want, err := os.ReadFile("testdata/expected_output.ts")
	if err != nil {
		t.Fatalf("read golden: %v", err)
	}

	var buf bytes.Buffer
	if err := generate("testdata", &buf); err != nil {
		t.Fatalf("generate: %v", err)
	}

	got := buf.String()
	wantStr := string(want)
	if strings.TrimSpace(got) != strings.TrimSpace(wantStr) {
		t.Fatalf("output mismatch.\nGOT:\n%s\nWANT:\n%s", got, wantStr)
	}
}
