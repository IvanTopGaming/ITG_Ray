package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/vless"
)

func prepareTestPlan(t *testing.T, srv server.Server, mode chainctl.Mode, network config.Network) ([]byte, error) {
	t.Helper()
	dir := t.TempDir()
	if err := server.Save(filepath.Join(dir, "servers.json"), []server.Server{srv}); err != nil {
		t.Fatal(err)
	}
	builder := connectionBuilder(dir, filepath.Join(dir, "config.json"), nil, nil, nil)
	builder.Override = func(n *config.Network) { *n = network }
	plan, err := builder.Prepare(t.Context(), &srv, mode)
	return plan.Singbox, err
}

// tunExcludeAddress builds the sing-box JSON for the given mode via
// buildConfigs and returns the tun inbound's route_exclude_address (or nil
// when absent). Uses an IP-literal server address so resolveServerIPv4 is
// deterministic (LookupIP returns the literal as-is, no DNS).
func tunExcludeAddress(t *testing.T, mode chainctl.Mode) (any, bool) {
	t.Helper()
	srv := server.New(vless.Config{
		Address:   "203.0.113.7",
		Port:      443,
		UUID:      "00000000-0000-0000-0000-000000000000",
		Transport: vless.TransportTCP, Security: vless.SecurityTLS,
	}, server.OriginManual, "")
	net := config.Network{
		Mode:     string(mode),
		TUN:      config.TUN{IPv4CIDR: "198.18.0.1/15", MTU: 1500},
		SysProxy: config.SysProxy{HTTPPort: 8888, SOCKSPort: 1080},
		IPv6Mode: "prefer-v4",
	}
	sbJSON, err := prepareTestPlan(t, srv, mode, net)
	if err != nil {
		t.Fatalf("buildConfigs(%s): %v", mode, err)
	}
	var doc struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(sbJSON, &doc); err != nil {
		t.Fatalf("unmarshal singbox JSON: %v", err)
	}
	for _, ib := range doc.Inbounds {
		if ib["type"] == "tun" {
			v, ok := ib["route_exclude_address"]
			return v, ok
		}
	}
	// No tun inbound (e.g. SysProxy mode) → no exclude.
	return nil, false
}

func TestBuildConfigs_TUN_NoServerExclude(t *testing.T) {
	v, ok := tunExcludeAddress(t, chainctl.ModeTUN)
	if ok {
		t.Fatalf("unexpected global exclusions: %v", v)
	}
}

func TestBuildConfigs_SysProxy_NoExclude(t *testing.T) {
	if _, ok := tunExcludeAddress(t, chainctl.ModeSysProxy); ok {
		t.Fatal("route_exclude_address must be absent for ModeSysProxy (no tun inbound)")
	}
}

func TestBuildConfigs_TUN_DualStackAddress(t *testing.T) {
	srv := server.New(vless.Config{
		Address:   "203.0.113.7",
		Port:      443,
		UUID:      "00000000-0000-0000-0000-000000000000",
		Transport: vless.TransportTCP, Security: vless.SecurityTLS,
	}, server.OriginManual, "")
	net := config.Network{
		Mode:     string(chainctl.ModeTUN),
		TUN:      config.TUN{IPv4CIDR: "198.18.0.1/15", IPv6CIDR: "fdfe:dcba:9876::1/126", MTU: 1500},
		SysProxy: config.SysProxy{HTTPPort: 8888, SOCKSPort: 1080},
		IPv6Mode: "prefer-v4",
	}
	sbJSON, err := prepareTestPlan(t, srv, chainctl.ModeTUN, net)
	if err != nil {
		t.Fatalf("buildConfigs: %v", err)
	}
	var doc struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(sbJSON, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, ib := range doc.Inbounds {
		if ib["type"] == "tun" {
			addr, _ := json.Marshal(ib["address"])
			if string(addr) != `["198.18.0.1/30","fdfe:dcba:9876::1/126"]` {
				t.Fatalf("tun address = %s, want dual-stack", addr)
			}
			return
		}
	}
	t.Fatal("no tun inbound found")
}
