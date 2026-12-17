package configgen

import (
	"encoding/json"
	"testing"

	"github.com/itg-team/itg-ray/internal/rules"
)

func tunInbound(t *testing.T, in *SingboxInput) map[string]any {
	t.Helper()
	raw, err := BuildSingbox(in)
	if err != nil {
		t.Fatalf("BuildSingbox: %v", err)
	}
	var doc struct {
		Inbounds []map[string]any `json:"inbounds"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, ib := range doc.Inbounds {
		if ib["type"] == "tun" {
			return ib
		}
	}
	t.Fatalf("no tun inbound found")
	return nil
}

func TestBuildSingbox_TUN_RejectsFakeIPOverlap(t *testing.T) {
	_, err := BuildSingbox(&SingboxInput{
		Mode: ModeTun, TunName: "ITGRay-TUN", TunIPv4: "198.19.1.1/30",
		FakeIP: true, XraySOCKSPort: 1081,
		Rules: rules.Model{DefaultAction: rules.ActionProxy},
	})
	if err == nil {
		t.Fatal("TUN subnet intersects FakeIP pool")
	}
}

func TestBuildSingbox_TUN_NoExcludeWhenUnset(t *testing.T) {
	ib := tunInbound(t, &SingboxInput{
		Mode: ModeTun, TunName: "ITGRay-TUN", TunIPv4: "198.18.0.1/15",
		Rules: rules.Model{DefaultAction: rules.ActionProxy}, XraySOCKSPort: 1081,
	})
	if _, ok := ib["route_exclude_address"]; ok {
		t.Fatal("route_exclude_address must be absent when RouteExcludeAddress is empty")
	}
}

func routeBlock(t *testing.T, in *SingboxInput) map[string]any {
	t.Helper()
	raw, err := BuildSingbox(in)
	if err != nil {
		t.Fatalf("BuildSingbox: %v", err)
	}
	var doc struct {
		Route map[string]any `json:"route"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return doc.Route
}

func TestBuildSingbox_TUN_AutoDetectInterface(t *testing.T) {
	r := routeBlock(t, &SingboxInput{
		Mode: ModeTun, TunName: "ITGRay-TUN", TunIPv4: "198.18.0.1/15",
		Rules: rules.Model{DefaultAction: rules.ActionProxy}, XraySOCKSPort: 1081,
	})
	if r["auto_detect_interface"] != true {
		t.Fatalf("TUN route must set auto_detect_interface=true, got %v", r["auto_detect_interface"])
	}
}

func TestBuildSingbox_SysProxy_NoAutoDetectInterface(t *testing.T) {
	r := routeBlock(t, &SingboxInput{
		Mode: ModeSysProxy, SocksInboundPort: 1080,
		Rules: rules.Model{DefaultAction: rules.ActionProxy}, XraySOCKSPort: 1081,
	})
	if _, ok := r["auto_detect_interface"]; ok {
		t.Fatal("sysproxy route must NOT set auto_detect_interface (no TUN to loop)")
	}
}
