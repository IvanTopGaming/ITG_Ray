package subscription

import (
	"os"
	"testing"

	"github.com/itg-team/itg-ray/internal/vless"
	"github.com/stretchr/testify/require"
)

func TestParseSingboxJSON_Basic(t *testing.T) {
	b, err := os.ReadFile("../../testdata/subscriptions/vless-singbox.json")
	require.NoError(t, err)

	r, err := ParseSingbox(string(b))
	require.NoError(t, err)
	require.Len(t, r.Configs, 1)
	require.Equal(t, 1, r.Skipped["shadowsocks"])

	c := r.Configs[0]
	require.Equal(t, "example.com", c.Address)
	require.Equal(t, uint16(443), c.Port)
	require.Equal(t, "550e8400-e29b-41d4-a716-446655440000", c.UUID)
	require.Equal(t, "xtls-rprx-vision", c.Flow)
	require.Equal(t, vless.SecurityReality, c.Security)
	require.Equal(t, "www.cloudflare.com", c.SNI)
	require.Equal(t, "6_rb2oEmDjmMrOrPzozWY2DTl3_rgHG4kNRHAFYBSQ8", c.RealityPublicKey)
	require.Equal(t, "0011", c.RealityShortID)
	require.Equal(t, "chrome", c.Fingerprint)
	require.Equal(t, vless.TransportTCP, c.Transport)
	require.Equal(t, "NL-AMS-1", c.Remark)
}

func TestParseSingboxJSON_NotJSON(t *testing.T) {
	_, err := ParseSingbox("not json")
	require.Error(t, err)
}

func TestSingboxTransportHostAndSkippedOptions(t *testing.T) {
	res, err := ParseSingbox(`{"outbounds":[
	{"type":"vless","server":"demo.example","server_port":443,"uuid":"u","transport":{"type":"httpupgrade","host":"front.example","headers":{"Host":["ignored.example"]}}},
	{"type":"vless","server":"demo.example","server_port":443,"uuid":"u","transport":{"type":"ws","headers":{"host":["ws.example"]}}},
	{"type":"vless","server":"demo.example","server_port":443,"uuid":"u","multiplex":{"enabled":true}},
	{"type":"vless","server":"demo.example","server_port":443,"uuid":"u","packet_encoding":"xudp"},
	{"type":"vless","server":"demo.example","server_port":443,"uuid":"u","transport":{"type":"ws","headers":{"Host":[1]}}}
	]}`)
	require.NoError(t, err)
	require.Len(t, res.Configs, 2)
	require.Equal(t, "front.example", res.Configs[0].WSHost)
	require.Equal(t, "ws.example", res.Configs[1].WSHost)
	require.Equal(t, 2, res.Skipped["singbox-complex"])
	require.Equal(t, 1, res.Reasons["sing-box multiplex"])
	require.Equal(t, 1, res.Reasons["sing-box packet_encoding"])
	require.Equal(t, 1, res.Invalid)
}

func TestSubscriptionDiagnosticsOmitProfileValues(t *testing.T) {
	for _, tc := range []struct{ body, reason string }{
		{`{"outbounds":[{"type":"vless","uuid":"private-token","server":"demo.example","server_port":443,"tls":{"enabled":true,"insecure":true}}]}`, "allowInsecure"},
		{`{"outbounds":[{"protocol":"vless","settings":{"address":"demo.example","port":443,"id":"private-token"},"streamSettings":{"method":"xhttp","xhttpSettings":{"extra":{"sessionIDKey":"private-token"}}}}]}`, "sessionIDKey"},
		{`vless://private-token@demo.example:443?security=tls&type=quic`, "QUIC"},
		{`vless://private-token@demo.example:443?security=tls&type=kcp&seed=private-token`, "mKCP"},
		{`vless://private-token@demo.example:443?security=tls&flow=private-token`, "flow"},
		{`vless://private-token@demo.example:443?security=private-token`, "invalid VLESS URI"},
		{`private-token://demo.example`, "unknown"},
		{`{"outbounds":[{"type":"demo.example"}]}`, "unknown"},
		{`{"outbounds":[{"protocol":"private-token"}]}`, "unknown"},
		{`vless://u@demo.example:443?security=tls&type=xhttp&extra=%7B%22sessionIDKey%22%3A%22private-token%22%7D`, "XHTTP"},
		{`{"outbounds":[{"type":"vless","uuid":"u","server":"demo.example","server_port":443,"tls":{"enabled":true,"client_key":"private-token"}}]}`, "client certificate"},
		{`{"outbounds":[{"type":"vless","uuid":"u","server":"demo.example","server_port":443,"tls":{"enabled":true,"min_version":"1.3"}}]}`, "TLS"},
		{`{"outbounds":[{"protocol":"vless","settings":{"address":"demo.example","port":443,"id":"u"},"streamSettings":{"security":"tls","tlsSettings":{"disableSystemRoot":true}}}]}`, "TLS"},
		{`{"outbounds":[{"protocol":"vless","settings":{"address":"demo.example","port":443,"id":"u"},"streamSettings":{"method":"xhttp","xhttpSettings":{"extra":{"sessionIDTable":"private-token"}}}}]}`, "XHTTP"},
	} {
		res, err := Parse(tc.body)
		require.NoError(t, err)
		require.Empty(t, res.Configs)
		message := noServersError(res).Error()
		require.Contains(t, message, tc.reason)
		require.NotContains(t, message, "private-token")
		require.NotContains(t, message, "demo.example")
	}
}

func TestParseSingboxJSON_UnknownTransportIsInvalid(t *testing.T) {
	// An outbound with a transport type we don't support should count as Invalid,
	// not silently decay to a TCP config carrying the foreign transport's metadata.
	in := `{
      "outbounds": [{
        "type": "vless",
        "server": "h",
        "server_port": 443,
        "uuid": "u",
        "transport": {"type": "h2", "path": "/bad"}
      }]
    }`
	r, err := ParseSingbox(in)
	require.NoError(t, err)
	require.Empty(t, r.Configs)
	require.Equal(t, 1, r.Invalid)
}

func TestParseSingboxJSON_TLSWithoutReality(t *testing.T) {
	in := `{
      "outbounds": [{
        "type": "vless",
        "server": "h",
        "server_port": 443,
        "uuid": "u",
        "tls": {"enabled": true, "server_name": "h.example.com"}
      }]
    }`
	r, err := ParseSingbox(in)
	require.NoError(t, err)
	require.Len(t, r.Configs, 1)
	require.Equal(t, vless.SecurityTLS, r.Configs[0].Security)
	require.Equal(t, "h.example.com", r.Configs[0].SNI)
}

func TestParseSingboxJSON_PortOutOfRange(t *testing.T) {
	in := `{
      "outbounds": [{
        "type": "vless",
        "server": "h",
        "server_port": 70000,
        "uuid": "u"
      }]
    }`
	r, err := ParseSingbox(in)
	require.NoError(t, err)
	require.Empty(t, r.Configs)
	require.Equal(t, 1, r.Invalid)
}
