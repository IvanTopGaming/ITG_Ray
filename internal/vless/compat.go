package vless

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

var ErrIncompatible = errors.New("incompatible vless config")

func (c *Config) Normalize() ([]string, error) {
	var msgs []string
	if c.Transport.String() == "" || c.Security.String() == "" {
		return nil, fmt.Errorf("%w: unknown transport or security", ErrIncompatible)
	}
	if c.Transport == TransportQUIC {
		return nil, fmt.Errorf("%w: QUIC transport was removed from Xray; request a new profile", ErrIncompatible)
	}
	if c.Transport == TransportXHTTP {
		switch c.XHTTPMode {
		case "", "auto", "packet-up", "stream-up", "stream-one":
		default:
			return nil, fmt.Errorf("%w: unsupported XHTTP mode", ErrIncompatible)
		}
	}
	if c.Transport == TransportMKCP && (c.Seed != "" || c.HeaderType != "" && c.HeaderType != "none") {
		return nil, fmt.Errorf("%w: legacy mKCP seed/header requires a provider-confirmed finalmask", ErrIncompatible)
	}
	if c.Transport == TransportTCP && c.HeaderType != "" && c.HeaderType != "none" && c.HeaderType != "http" {
		return nil, fmt.Errorf("%w: unsupported TCP header", ErrIncompatible)
	}
	if c.AllowInsecure {
		return nil, fmt.Errorf("%w: Xray removed allowInsecure; use a trusted certificate or certificate pin", ErrIncompatible)
	}
	if c.PinnedPeerCertSHA256 != "" || c.VerifyPeerCertByName != "" {
		if c.Security != SecurityTLS {
			return nil, fmt.Errorf("%w: certificate verification requires TLS", ErrIncompatible)
		}
		for _, pin := range splitCSV(c.PinnedPeerCertSHA256) {
			raw, err := hex.DecodeString(strings.ReplaceAll(pin, ":", ""))
			if err != nil || len(raw) != 32 {
				return nil, fmt.Errorf("%w: invalid TLS certificate SHA-256 pin", ErrIncompatible)
			}
		}
		if c.PinnedPeerCertSHA256 != "" && len(splitCSV(c.PinnedPeerCertSHA256)) == 0 || c.VerifyPeerCertByName != "" && len(splitCSV(c.VerifyPeerCertByName)) == 0 {
			return nil, fmt.Errorf("%w: empty TLS verification setting", ErrIncompatible)
		}
	}
	if c.Security != SecurityNone {
		fp := strings.ToLower(c.Fingerprint)
		if xtls.GetFingerprint(fp) == nil || c.Security == SecurityReality && fp == "hellogolang" {
			return nil, fmt.Errorf("%w: unsupported TLS fingerprint", ErrIncompatible)
		}
	}
	if c.Encryption != "" && c.Encryption != "none" && !validEncryption(c.Encryption) {
		return nil, fmt.Errorf("%w: unsupported VLESS encryption", ErrIncompatible)
	}
	if err := c.ValidatePeer(c.Address); err != nil {
		return nil, err
	}
	if c.Security == SecurityReality {
		switch c.Transport {
		case TransportTCP, TransportGRPC, TransportXHTTP:
		default:
			return msgs, fmt.Errorf("%w: reality is not supported with %s transport", ErrIncompatible, c.Transport)
		}
		if key, err := base64.RawURLEncoding.DecodeString(c.RealityPublicKey); err != nil || len(key) != 32 {
			return msgs, fmt.Errorf("%w: reality requires a 32-byte public key (pbk)", ErrIncompatible)
		}
		if _, err := hex.DecodeString(c.RealityShortID); err != nil || len(c.RealityShortID) > 16 {
			return msgs, fmt.Errorf("%w: invalid reality short ID", ErrIncompatible)
		}
		if _, err := url.Parse(c.RealitySpiderX); err != nil || c.RealitySpiderX != "" && !strings.HasPrefix(c.RealitySpiderX, "/") {
			return msgs, fmt.Errorf("%w: invalid reality spiderX", ErrIncompatible)
		}
		if c.SNI == "" {
			return msgs, fmt.Errorf("%w: reality requires an SNI (sni)", ErrIncompatible)
		}
	}

	if c.Flow != "" {
		ok := c.Transport == TransportTCP &&
			(c.Security == SecurityTLS || c.Security == SecurityReality || c.Encryption != "" && c.Encryption != "none") &&
			(c.Flow == "xtls-rprx-vision" || c.Flow == "xtls-rprx-vision-udp443")
		if !ok {
			return nil, fmt.Errorf("%w: unsupported flow or incompatible transport and security", ErrIncompatible)
		}
	}

	if c.Security == SecurityTLS && c.SNI == "" {
		msgs = append(msgs, "no SNI set; xray will use the server address")
	}
	return msgs, nil
}

func (c *Config) ValidatePeer(address string) error {
	if c.Security != SecurityNone || c.Encryption != "" && c.Encryption != "none" {
		return nil
	}
	if ip, err := netip.ParseAddr(address); err == nil {
		ip = ip.Unmap()
		if !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
			return fmt.Errorf("%w: public VLESS peer requires TLS, REALITY or VLESS encryption", ErrIncompatible)
		}
	}
	return nil
}

func validEncryption(value string) bool {
	fields := strings.Split(value, ".")
	if len(fields) < 4 || fields[0] != "mlkem768x25519plus" ||
		(fields[1] != "native" && fields[1] != "xorpub" && fields[1] != "random") ||
		(fields[2] != "1rtt" && fields[2] != "0rtt") {
		return false
	}
	keys := 0
	for _, field := range fields[3:] {
		if len(field) < 20 && keys == 0 && field != "" {
			continue
		}
		key, err := base64.RawURLEncoding.DecodeString(field)
		if err != nil || len(key) != 32 && len(key) != 1184 {
			return false
		}
		keys++
	}
	return keys > 0
}
