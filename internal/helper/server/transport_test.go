package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/itg-team/itg-ray/internal/configgen"
	"github.com/itg-team/itg-ray/internal/helper/supervisor"
	"github.com/itg-team/itg-ray/internal/vless"
	"github.com/stretchr/testify/require"
	"github.com/xtls/xray-core/app/proxyman"
	"github.com/xtls/xray-core/infra/conf"
)

func TestChainListenerPreflightAndReadiness(t *testing.T) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	args := StartChainArgs{
		SingboxConfig: json.RawMessage(`{"inbounds":[{"type":"tun"}]}`),
		XrayConfig:    json.RawMessage(fmt.Sprintf(`{"inbounds":[{"protocol":"socks","port":%d,"settings":{"udp":true}}]}`, port)),
	}
	require.ErrorContains(t, checkListeners(t.Context(), &args), "Xray socks: TCP port")
	args.SingboxConfig = json.RawMessage(fmt.Sprintf(`{"experimental":{"clash_api":{"external_controller":"127.0.0.1:%d"}}}`, port))
	_, err = chainListeners(&args)
	require.ErrorContains(t, err, "used by both Xray socks and Clash API")
	args.SingboxConfig = json.RawMessage(`{}`)
	child := &supervisor.Child{}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	require.NoError(t, awaitChain(ctx, child, child, &args))
	require.ErrorContains(t, awaitChain(ctx, nil, child, &args), "sing-box exited")
	cancel()
	require.ErrorIs(t, awaitChain(ctx, child, child, &args), context.Canceled)
	require.ErrorIs(t, checkListeners(ctx, &args), context.Canceled)
}

func TestChainListenerPlanIncludesUDPAndAllProxies(t *testing.T) {
	args := StartChainArgs{
		SingboxConfig: json.RawMessage(`{"inbounds":[{"type":"mixed","listen_port":1080}],"experimental":{"clash_api":{"external_controller":"127.0.0.1:13356"}}}`),
		XrayConfig:    testXrayConfig(t),
	}
	ports, err := chainListeners(&args)
	require.NoError(t, err)
	require.Equal(t, []chainListener{{"Xray socks", 1081, true}, {"Xray dokodemo-door", 13355, false}, {"Xray socks", 1082, true}, {"sing-box mixed", 1080, true}, {"Clash API", 13356, false}}, ports)
}

func TestTransportIPv6AndAllEndpoints(t *testing.T) {
	doc := bytes.ReplaceAll(testXrayConfig(t), []byte("192.0.2.2"), []byte("2001:db8::1"))
	var seen []string
	_, err := bindTransports(doc, func(ip netip.Addr) (string, any, error) {
		seen = append(seen, ip.String())
		return "interface", "demo", nil
	})
	require.NoError(t, err)
	require.Equal(t, []string{"192.0.2.1", "2001:db8::1"}, seen)
}

func testXrayConfig(t *testing.T) []byte {
	t.Helper()
	srv := vless.Config{Address: "vpn.example", Port: 443, UUID: "00000000-0000-0000-0000-000000000001", Transport: vless.TransportTCP, Security: vless.SecurityTLS}
	raw, err := configgen.BuildXray(&configgen.XrayInput{Server: srv, ServerIP: "192.0.2.1", SocksPort: 1081, Extra: []configgen.XrayServer{
		{Tag: "proxy-extra", Server: srv, ServerIP: "192.0.2.2", SocksPort: 1082},
	}})
	require.NoError(t, err)
	return raw
}

func TestBoundTransportOptionsReachXray(t *testing.T) {
	for _, key := range []string{"interface", "mark"} {
		raw, err := bindTransports(testXrayConfig(t), func(ip netip.Addr) (string, any, error) {
			if key == "interface" {
				return key, "test-" + ip.String(), nil
			}
			return key, 0x40000001, nil
		})
		require.NoError(t, err)
		var cfg conf.Config
		require.NoError(t, json.Unmarshal(raw, &cfg))
		native, err := cfg.Build()
		require.NoError(t, err)
		require.Len(t, native.Outbound, 2)
		for i, out := range native.Outbound {
			settings, err := out.SenderSettings.GetInstance()
			require.NoError(t, err)
			sock := settings.(*proxyman.SenderConfig).StreamSettings.SocketSettings
			require.NotNil(t, sock)
			if key == "mark" {
				require.EqualValues(t, 0x40000001, sock.Mark)
			} else {
				require.Equal(t, []string{"test-192.0.2.1", "test-192.0.2.2"}[i], sock.Interface)
			}
		}
	}
}

func TestClaimStartRequiresFreshToken(t *testing.T) {
	chainMu.Lock()
	defer chainMu.Unlock()
	prev := startToken
	defer func() { startToken = prev }()
	require.Error(t, claimStart(&StartChainArgs{}))
	a := StartChainArgs{SessionID: "1234567890abcdef1234567890abcdef", StartToken: startToken}
	require.NoError(t, claimStart(&a))
	require.NotEqual(t, prev, startToken)
	require.Error(t, claimStart(&a))
}
