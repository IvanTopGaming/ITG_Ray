package subscription

import (
	"encoding/json"
	"strings"

	"github.com/itg-team/itg-ray/internal/vless"
)

func applyXrayStream(c *vless.Config, s xrayStream) (unsupported string, valid bool) {
	if s.Address != "" || s.Port != 0 {
		return "Xray stream address or port override", true
	}
	if hasJSONValue(s.FinalMask) {
		return "Xray finalmask", true
	}
	network := s.Network
	if s.Method != nil {
		network = *s.Method
	}
	network = strings.ToLower(network)
	switch network {
	case "raw":
		network = "tcp"
	case "splithttp":
		network = "xhttp"
	case "websocket":
		network = "ws"
	}
	transport, ok := vless.ParseTransport(network)
	if !ok {
		return "", false
	}
	security, ok := vless.ParseSecurity(strings.ToLower(s.Security))
	if !ok {
		return "", false
	}
	c.Transport = transport
	c.Security = security
	switch security {
	case vless.SecurityTLS:
		if hasJSONValue(s.TLS.Certificates) || s.TLS.ECHConfigList != "" {
			return "Xray TLS certificates or ECH", true
		}
		if s.TLS.DisableSystemRoot || s.TLS.UseSystemCA {
			return "Xray TLS trust store", true
		}
		if s.TLS.MinVersion != "" || s.TLS.MaxVersion != "" || s.TLS.CipherSuites != "" || len(s.TLS.CurvePreferences) > 0 || s.TLS.EnableSessionResumption {
			return "Xray TLS handshake options", true
		}
		c.PinnedPeerCertSHA256 = s.TLS.PinnedPeerCertSHA256
		c.VerifyPeerCertByName = s.TLS.VerifyPeerCertByName
		c.SNI = s.TLS.ServerName
		c.ALPN = s.TLS.ALPN
		c.Fingerprint = s.TLS.Fingerprint
		c.AllowInsecure = s.TLS.AllowInsecure
	case vless.SecurityReality:
		if s.Reality.Mldsa65Verify != "" {
			return "Xray REALITY mldsa65Verify", true
		}
		c.SNI = s.Reality.ServerName
		c.Fingerprint = s.Reality.Fingerprint
		c.RealityPublicKey = s.Reality.PublicKey
		if s.Reality.Password != "" {
			c.RealityPublicKey = s.Reality.Password
		}
		c.RealityShortID = s.Reality.ShortID
		c.RealitySpiderX = s.Reality.SpiderX
	}
	switch transport {
	case vless.TransportTCP:
		tcp := s.TCP
		if s.Raw != nil {
			tcp = s.Raw
		}
		if tcp == nil {
			break
		}
		if hasJSONValue(tcp.Header.Request) {
			return "Xray TCP header request", true
		}
		c.HeaderType = tcp.Header.Type
	case vless.TransportWS:
		return applyXrayHTTP(c, s.WS)
	case vless.TransportHTTPUpgrade:
		return applyXrayHTTP(c, s.HTTPUpgrade)
	case vless.TransportXHTTP:
		h := s.XHTTP
		if h == nil {
			h = s.SplitHTTP
		}
		if h == nil {
			break
		}
		if h.Extra != nil {
			var extra xrayHTTP
			if json.Unmarshal(h.Extra, &extra) != nil {
				return "", false
			}
			extra.Host, extra.Path, extra.Mode = h.Host, h.Path, h.Mode
			h = &extra
		}
		if reason := unsupportedXrayHTTP(h); reason != "" {
			return reason, true
		}
		c.XHTTPMode = h.Mode
		return applyXrayHTTP(c, *h)
	case vless.TransportGRPC:
		if s.GRPC.Authority != "" {
			return "Xray gRPC authority", true
		}
		c.GRPCServiceName = s.GRPC.ServiceName
		if s.GRPC.MultiMode {
			c.GRPCMode = "multi"
		}
	case vless.TransportMKCP:
		c.Seed = s.KCP.Seed
		c.HeaderType = s.KCP.Header.Type
	case vless.TransportQUIC:
		return "QUIC transport was removed from Xray", true
	}
	return "", true
}

func applyXrayHTTP(c *vless.Config, h xrayHTTP) (unsupported string, valid bool) {
	c.Path = h.Path
	c.WSHost = h.Host
	for key, value := range h.Headers {
		if !strings.EqualFold(key, "Host") || len(h.Headers) > 1 {
			return "Xray HTTP headers", true
		}
		if c.WSHost == "" {
			c.WSHost = value
		}
	}
	return "", true
}

func unsupportedXrayHTTP(h *xrayHTTP) string {
	switch {
	case hasJSONValue(h.DownloadSettings):
		return "XHTTP downloadSettings"
	case len(h.Headers) > 0:
		return "XHTTP headers"
	case hasJSONValue(h.Xmux) || hasJSONValue(h.H2Params):
		return "XHTTP xmux or h2Params"
	case h.SessionIDTable != "" || hasJSONValue(h.SessionIDLength):
		return "XHTTP sessionIDTable or sessionIDLength"
	case hasJSONValue(h.UplinkChunkSize) || hasJSONValue(h.ScMaxEachPostBytes) || hasJSONValue(h.ScMinPostsIntervalMs) || hasJSONValue(h.ScStreamUpServerSecs) || h.ScMaxBufferedPosts != 0 || h.ServerMaxHeaderBytes != 0:
		return "XHTTP transfer limits"
	case h.SessionPlacement != "" || h.SessionKey != "" || h.SessionIDPlacement != "" || h.SessionIDKey != "":
		return "XHTTP sessionIDPlacement or sessionIDKey"
	case hasJSONValue(h.XPaddingBytes) || h.XPaddingObfsMode || h.XPaddingKey != "" || h.XPaddingHeader != "" || h.XPaddingPlacement != "" || h.XPaddingMethod != "":
		return "XHTTP padding"
	case h.NoGRPCHeader || h.NoSSEHeader:
		return "XHTTP header options"
	case h.UplinkHTTPMethod != "" || h.SeqPlacement != "" || h.SeqKey != "" || h.UplinkDataPlacement != "" || h.UplinkDataKey != "":
		return "XHTTP uplink or sequence options"
	}
	return ""
}
