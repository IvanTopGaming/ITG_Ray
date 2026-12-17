package vless

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
)

const demoPublicKey = "6_rb2oEmDjmMrOrPzozWY2DTl3_rgHG4kNRHAFYBSQ8"

func TestNormalizeRejectsBadReality(t *testing.T) {
	cases := []struct {
		name string
		c    Config
	}{
		{"reality on ws", Config{Security: SecurityReality, Transport: TransportWS, RealityPublicKey: "k", SNI: "s"}},
		{"reality no pbk", Config{Security: SecurityReality, Transport: TransportTCP, SNI: "s"}},
		{"reality no sni", Config{Security: SecurityReality, Transport: TransportTCP, RealityPublicKey: "k"}},
	}
	for _, tc := range cases {
		c := tc.c
		if _, err := c.Normalize(); !errors.Is(err, ErrIncompatible) {
			t.Errorf("%s: want ErrIncompatible, got %v", tc.name, err)
		}
	}
}

func TestNormalizeRejectsIncompatibleFlowWithoutModification(t *testing.T) {
	c := Config{Security: SecurityTLS, Transport: TransportWS, Flow: "xtls-rprx-vision"}
	_, err := c.Normalize()
	require.ErrorIs(t, err, ErrIncompatible)
	require.Equal(t, "xtls-rprx-vision", c.Flow)
}

func TestNormalizeKeepsValidVisionAndAcceptsRealityTransports(t *testing.T) {
	valid := Config{Security: SecurityReality, Transport: TransportTCP, Flow: "xtls-rprx-vision", RealityPublicKey: demoPublicKey, SNI: "s"}
	if _, err := valid.Normalize(); err != nil {
		t.Fatalf("valid vision rejected: %v", err)
	}
	if valid.Flow != "xtls-rprx-vision" {
		t.Fatalf("valid flow dropped")
	}
	for _, tr := range []Transport{TransportTCP, TransportGRPC, TransportXHTTP} {
		c := Config{Security: SecurityReality, Transport: tr, RealityPublicKey: demoPublicKey, SNI: "s"}
		if _, err := c.Normalize(); err != nil {
			t.Errorf("reality+%s rejected: %v", tr, err)
		}
	}
}

func TestNormalizeSoftWarnings(t *testing.T) {
	tls := Config{Security: SecurityTLS, Transport: TransportWS}
	msgs, err := tls.Normalize()
	if err != nil || len(msgs) == 0 {
		t.Fatalf("tls no-sni: want warning no error, got msgs=%v err=%v", msgs, err)
	}
}

func TestRejectIncompatibleProfiles(t *testing.T) {
	for _, query := range []string{
		"type=quic&security=tls", "type=kcp&seed=demo", "type=mkcp&headerType=srtp",
		"security=tls&allowInsecure=true", "security=tls&pcs=xx", "security=tls&fp=unknown",
		"security=reality&sni=test&pbk=x", "security=reality&sni=test&pbk=" + demoPublicKey + "&sid=01a",
		"security=reality&sni=test&pbk=" + demoPublicKey + "&spx=bad", "security=reality&sni=test&pbk=" + demoPublicKey + "&fp=unsafe",
		"encryption=invalid&flow=xtls-rprx-vision", "encryption=mlkem768x25519plus.native.1rtt.invalid",
	} {
		c, err := ParseURL("vless://u@demo.example:443?" + query)
		require.NoError(t, err)
		_, err = c.Normalize()
		require.ErrorIs(t, err, ErrIncompatible, query)
	}
}

func TestVisionEncryptionAndPeer(t *testing.T) {
	c := Config{Security: SecurityNone, Transport: TransportTCP, Address: "192.0.2.1", Flow: "xtls-rprx-vision", Encryption: "mlkem768x25519plus.native.1rtt." + demoPublicKey}
	_, err := c.Normalize()
	require.NoError(t, err)
	require.Equal(t, "xtls-rprx-vision", c.Flow)
	c.Encryption = "none"
	require.ErrorIs(t, c.ValidatePeer("192.0.2.1"), ErrIncompatible)
	require.NoError(t, c.ValidatePeer("192.168.1.1"))
	require.NoError(t, c.ValidatePeer("::1"))
}
