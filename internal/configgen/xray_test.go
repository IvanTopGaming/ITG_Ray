package configgen

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/itg-team/itg-ray/internal/subscription"
	"github.com/itg-team/itg-ray/internal/vless"
	"github.com/stretchr/testify/require"
	"github.com/xtls/xray-core/infra/conf"
)

const demoRealityKey = "6_rb2oEmDjmMrOrPzozWY2DTl3_rgHG4kNRHAFYBSQ8"

func TestBuildXrayXHTTPHost(t *testing.T) {
	in := &XrayInput{
		Server: vless.Config{
			Address: "example.com", Port: 443, UUID: "u",
			Security: vless.SecurityTLS, SNI: "a.com",
			Transport: vless.TransportXHTTP, Path: "/x", XHTTPMode: "auto", WSHost: "front.example.com",
		},
		ServerIP: "1.2.3.4", SocksPort: 10800,
	}
	raw, err := BuildXray(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"host":"front.example.com"`) &&
		!strings.Contains(string(raw), `"host": "front.example.com"`) {
		t.Fatalf("xhttp host not in config: %s", raw)
	}
}

func TestXrayTLSVerificationRoundTrip(t *testing.T) {
	pin := strings.Repeat("12", 32)
	res, err := subscription.ParseXray(`{"outbounds":[{"protocol":"vless","settings":{"address":"2001:db8::1","port":443,"id":"00000000-0000-0000-0000-000000000001"},"streamSettings":{"method":"tcp","security":"tls","tlsSettings":{"alpn":"h2,http/1.1","pinnedPeerCertSha256":"` + pin + `","verifyPeerCertByName":"demo.example"}}}]}`)
	require.NoError(t, err)
	require.Len(t, res.Configs, 1)
	uri := res.Configs[0].URL()
	require.Contains(t, uri, "@[2001:db8::1]:443")
	srv, err := vless.ParseURL(uri)
	require.NoError(t, err)
	require.Equal(t, res.Configs[0], srv)
	raw, err := BuildXray(&XrayInput{Server: srv, SocksPort: 1081})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "allowInsecure")
	var cfg conf.Config
	require.NoError(t, json.Unmarshal(raw, &cfg))
	tls := cfg.OutboundConfigs[0].StreamSetting.TLSSettings
	require.Equal(t, pin, tls.PinnedPeerCertSha256)
	require.Equal(t, "demo.example", tls.VerifyPeerCertByName)
	require.Equal(t, []string{"h2", "http/1.1"}, []string(*tls.ALPN))
	_, err = cfg.Build()
	require.NoError(t, err)
}

func TestBuildXray_Reality_XHTTP(t *testing.T) {
	srv := vless.Config{
		Address: "example.com", Port: 443,
		UUID: "u", Encryption: "none",
		Security: vless.SecurityReality, SNI: "www.cloudflare.com",
		Fingerprint:      "chrome",
		RealityPublicKey: demoRealityKey, RealityShortID: "01", RealitySpiderX: "/",
		Transport: vless.TransportXHTTP, Path: "/abc", XHTTPMode: "packet-up",
	}
	b, err := BuildXray(&XrayInput{Server: srv, SocksPort: 1081})
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal(b, &doc))

	inbounds := doc["inbounds"].([]any)
	require.Len(t, inbounds, 2)
	in0 := inbounds[0].(map[string]any)
	require.Equal(t, "socks", in0["protocol"])
	require.Equal(t, float64(1081), in0["port"])

	outbounds := doc["outbounds"].([]any)
	out0 := outbounds[0].(map[string]any)
	require.Equal(t, "vless", out0["protocol"])
	stream := out0["streamSettings"].(map[string]any)
	require.Equal(t, "reality", stream["security"])
	reality := stream["realitySettings"].(map[string]any)
	require.Equal(t, demoRealityKey, reality["publicKey"])
	require.Equal(t, "xhttp", stream["network"])
	xh := stream["xhttpSettings"].(map[string]any)
	require.Equal(t, "/abc", xh["path"])
	require.Equal(t, "packet-up", xh["mode"])
}

func TestBuildXray_TLS_WebSocket(t *testing.T) {
	srv := vless.Config{
		Address: "h", Port: 443, UUID: "u",
		Security: vless.SecurityTLS, SNI: "h.example.com",
		Transport: vless.TransportWS, Path: "/ws", WSHost: "cdn.example.com",
		ALPN: []string{"h2", "http/1.1"},
	}
	b, err := BuildXray(&XrayInput{Server: srv, SocksPort: 1081})
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(b, &doc))
	stream := doc["outbounds"].([]any)[0].(map[string]any)["streamSettings"].(map[string]any)
	require.Equal(t, "tls", stream["security"])
	require.Equal(t, "ws", stream["network"])
	ws := stream["wsSettings"].(map[string]any)
	require.Equal(t, "/ws", ws["path"])
	require.Equal(t, "cdn.example.com", ws["host"])
	require.NotContains(t, ws, "headers", "headers.Host is deprecated in xray; host has its own field")
}

// TestBuildXray_ServerIPOverride verifies that when XrayInput.ServerIP is set,
// the vnext outbound uses the IP literal instead of the hostname while
// streamSettings.realitySettings.serverName (SNI) keeps the original hostname.
// This is the FakeIP-loop fix path: caller pre-resolves the proxy hostname
// outside the FakeIP-tainted DNS engine and passes the IP literal here.
func TestBuildXray_ServerIPOverride(t *testing.T) {
	srv := vless.Config{
		Address: "REDACTED", Port: 443,
		UUID: "u", Encryption: "none",
		Security: vless.SecurityReality, SNI: "REDACTED",
		Fingerprint:      "chrome",
		RealityPublicKey: demoRealityKey, RealityShortID: "01", RealitySpiderX: "/",
		Transport: vless.TransportXHTTP, Path: "/abc", XHTTPMode: "packet-up",
	}
	b, err := BuildXray(&XrayInput{
		Server:    srv,
		SocksPort: 1081,
		ServerIP:  "REDACTED",
	})
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal(b, &doc))

	out0 := doc["outbounds"].([]any)[0].(map[string]any)
	vnext0 := out0["settings"].(map[string]any)["vnext"].([]any)[0].(map[string]any)
	require.Equal(t, "REDACTED", vnext0["address"], "vnext address must use ServerIP override")
	require.Equal(t, float64(443), vnext0["port"])

	stream := out0["streamSettings"].(map[string]any)
	require.Equal(t, "reality", stream["security"])
	reality := stream["realitySettings"].(map[string]any)
	require.Equal(t, "REDACTED", reality["serverName"],
		"Reality SNI must remain the hostname even when address is an IP literal")
}

// TestBuildXray_ServerIPEmpty_FallsBackToAddress verifies the existing
// behavior is preserved: when ServerIP is unset, vnext.address == Server.Address.
func TestBuildXray_ServerIPEmpty_FallsBackToAddress(t *testing.T) {
	srv := vless.Config{
		Address: "example.com", Port: 443,
		UUID: "u", Encryption: "none",
		Security: vless.SecurityReality, SNI: "www.cloudflare.com",
		Fingerprint:      "chrome",
		RealityPublicKey: demoRealityKey, RealityShortID: "01", RealitySpiderX: "/",
		Transport: vless.TransportXHTTP, Path: "/abc", XHTTPMode: "packet-up",
	}
	b, err := BuildXray(&XrayInput{Server: srv, SocksPort: 1081})
	require.NoError(t, err)

	var doc map[string]any
	require.NoError(t, json.Unmarshal(b, &doc))

	out0 := doc["outbounds"].([]any)[0].(map[string]any)
	vnext0 := out0["settings"].(map[string]any)["vnext"].([]any)[0].(map[string]any)
	require.Equal(t, "example.com", vnext0["address"],
		"with ServerIP empty, vnext.address must fall back to Server.Address")
}

func TestBuildXray_IncludesStatsAPIBlocks(t *testing.T) {
	cfg, err := BuildXray(&XrayInput{
		Server:    vless.Config{Address: "x.example", Port: 443, UUID: "abc", Transport: vless.TransportTCP, Security: vless.SecurityTLS},
		SocksPort: 10808,
	})
	if err != nil {
		t.Fatalf("BuildXray: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(cfg, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	api, ok := doc["api"].(map[string]any)
	if !ok {
		t.Fatalf("api block missing")
	}
	if api["tag"] != "api" {
		t.Fatalf("api.tag=%v, want api", api["tag"])
	}
	services, _ := api["services"].([]any)
	if len(services) != 1 || services[0] != "StatsService" {
		t.Fatalf("api.services=%v, want [StatsService]", services)
	}

	inbounds, _ := doc["inbounds"].([]any)
	var foundAPIInbound bool
	for _, ib := range inbounds {
		m, _ := ib.(map[string]any)
		if m["tag"] == "api" {
			foundAPIInbound = true
			if int(m["port"].(float64)) != XrayAPIPort {
				t.Fatalf("api inbound port=%v, want %d", m["port"], XrayAPIPort)
			}
			if m["protocol"] != "dokodemo-door" {
				t.Fatalf("api inbound protocol=%v, want dokodemo-door", m["protocol"])
			}
		}
	}
	if !foundAPIInbound {
		t.Fatalf("api inbound missing")
	}

	routing, _ := doc["routing"].(map[string]any)
	rules, _ := routing["rules"].([]any)
	if len(rules) == 0 {
		t.Fatalf("routing.rules empty")
	}
}

func TestBuildXray_ImportedVisionUDP443(t *testing.T) {
	parsed, err := subscription.Parse(`{"outbounds":[{"protocol":"vless","settings":{"address":"node.example","port":443,"id":"00000000-0000-0000-0000-000000000001","flow":"xtls-rprx-vision-udp443"},"streamSettings":{"network":"tcp","security":"tls","tlsSettings":{"serverName":"cover.example"}}}]}`)
	require.NoError(t, err)
	require.Len(t, parsed.Configs, 1)
	raw, err := BuildXray(&XrayInput{Server: parsed.Configs[0], SocksPort: 1081})
	require.NoError(t, err)
	var doc struct {
		Outbounds []struct {
			Settings struct {
				VNext []struct{ Users []struct{ Flow string } }
			}
		}
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.Equal(t, "xtls-rprx-vision-udp443", doc.Outbounds[0].Settings.VNext[0].Users[0].Flow)
	var core conf.Config
	require.NoError(t, json.Unmarshal(raw, &core))
	_, err = core.Build()
	require.NoError(t, err)
}
