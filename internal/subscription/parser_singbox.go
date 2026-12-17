package subscription

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/itg-team/itg-ray/internal/vless"
)

// ErrNotSingboxJSON is returned when the input cannot be parsed as a sing-box document.
var ErrNotSingboxJSON = errors.New("not a sing-box JSON document")

type sbDoc struct {
	Outbounds []json.RawMessage `json:"outbounds"`
}

type sbOutbound struct {
	Type       string   `json:"type"`
	Tag        string   `json:"tag"`
	Server     string   `json:"server"`
	ServerPort int      `json:"server_port"`
	UUID       string   `json:"uuid"`
	Flow       string   `json:"flow"`
	TLS        *sbTLS   `json:"tls"`
	Transport  *sbTrans `json:"transport"`
	Multiplex  struct {
		Enabled bool `json:"enabled"`
	} `json:"multiplex"`
	PacketEncoding *string `json:"packet_encoding"`
	Detour         string  `json:"detour"`
}

type sbTLS struct {
	Enabled               bool            `json:"enabled"`
	ServerName            string          `json:"server_name"`
	ALPN                  stringList      `json:"alpn"`
	Reality               *sbReality      `json:"reality"`
	UTLS                  *sbUTLS         `json:"utls"`
	Insecure              bool            `json:"insecure"`
	DisableSNI            bool            `json:"disable_sni"`
	Certificate           json.RawMessage `json:"certificate"`
	CertificatePath       string          `json:"certificate_path"`
	PublicKeyPin          json.RawMessage `json:"certificate_public_key_sha256"`
	ClientCertificate     json.RawMessage `json:"client_certificate"`
	ClientCertificatePath string          `json:"client_certificate_path"`
	ClientKey             json.RawMessage `json:"client_key"`
	ClientKeyPath         string          `json:"client_key_path"`
	Engine                string          `json:"engine"`
	MinVersion            string          `json:"min_version"`
	MaxVersion            string          `json:"max_version"`
	CipherSuites          stringList      `json:"cipher_suites"`
	CurvePreferences      stringList      `json:"curve_preferences"`
	Fragment              bool            `json:"fragment"`
	RecordFragment        bool            `json:"record_fragment"`
	Spoof                 string          `json:"spoof"`
	ECH                   struct {
		Enabled bool `json:"enabled"`
	} `json:"ech"`
}

type sbReality struct {
	Enabled   bool   `json:"enabled"`
	PublicKey string `json:"public_key"`
	ShortID   string `json:"short_id"`
}

type sbUTLS struct {
	Enabled     bool   `json:"enabled"`
	Fingerprint string `json:"fingerprint"`
}

type sbTrans struct {
	Type                string                `json:"type"`
	Path                string                `json:"path"`
	Host                string                `json:"host"`
	Headers             map[string]stringList `json:"headers"`
	ServiceName         string                `json:"service_name"`
	MaxEarlyData        uint32                `json:"max_early_data"`
	EarlyDataHeaderName string                `json:"early_data_header_name"`
}

func (o *sbOutbound) unsupported() string {
	switch {
	case o.Multiplex.Enabled:
		return "sing-box multiplex"
	case o.PacketEncoding != nil:
		return "sing-box packet_encoding"
	case o.Detour != "":
		return "sing-box detour"
	case o.Transport != nil && (o.Transport.MaxEarlyData != 0 || o.Transport.EarlyDataHeaderName != ""):
		return "sing-box transport early data"
	}
	if tls := o.TLS; tls != nil && tls.Enabled {
		switch {
		case tls.DisableSNI:
			return "sing-box TLS disable_sni"
		case tls.ECH.Enabled:
			return "sing-box TLS ECH"
		case hasJSONValue(tls.Certificate) || tls.CertificatePath != "" || hasJSONValue(tls.PublicKeyPin):
			return "sing-box TLS certificate or public key pin"
		case hasJSONValue(tls.ClientCertificate) || tls.ClientCertificatePath != "" || hasJSONValue(tls.ClientKey) || tls.ClientKeyPath != "":
			return "sing-box TLS client certificate or key"
		case tls.Engine != "" && tls.Engine != "go", tls.MinVersion != "", tls.MaxVersion != "", len(tls.CipherSuites) > 0, len(tls.CurvePreferences) > 0, tls.Fragment, tls.RecordFragment, tls.Spoof != "":
			return "sing-box TLS handshake options"
		}
	}
	return ""
}

// ParseSingbox parses a sing-box JSON config, extracting vless outbounds.
// Non-vless outbounds are counted in ParseResult.Skipped by their "type" field.
func ParseSingbox(s string) (ParseResult, error) {
	var d sbDoc
	if err := json.Unmarshal([]byte(s), &d); err != nil {
		return ParseResult{}, ErrNotSingboxJSON
	}
	r := ParseResult{Skipped: map[string]int{}}
	for _, raw := range d.Outbounds {
		var o sbOutbound
		if json.Unmarshal(raw, &o) != nil {
			r.reason("invalid sing-box outbound fields")
			r.Invalid++
			continue
		}
		if o.Type != "vless" {
			if o.Type != "" {
				r.Skipped[safeProtocol(o.Type)]++
			}
			continue
		}
		if reason := o.unsupported(); reason != "" {
			r.reason(reason)
			r.Skipped["singbox-complex"]++
			continue
		}
		port := o.ServerPort
		if port < 1 || port > 65535 {
			r.reason("invalid sing-box server port")
			r.Invalid++
			continue
		}
		c := vless.Config{
			Address:    o.Server,
			Port:       uint16(port),
			UUID:       o.UUID,
			Flow:       o.Flow,
			Encryption: "none",
			Remark:     o.Tag,
			Security:   vless.SecurityNone,
			Transport:  vless.TransportTCP,
		}
		if o.TLS != nil && o.TLS.Enabled {
			c.Security = vless.SecurityTLS
			c.SNI = o.TLS.ServerName
			c.ALPN = o.TLS.ALPN
			c.AllowInsecure = o.TLS.Insecure
			if o.TLS.UTLS != nil && o.TLS.UTLS.Enabled {
				c.Fingerprint = o.TLS.UTLS.Fingerprint
			}
			if o.TLS.Reality != nil && o.TLS.Reality.Enabled {
				c.Security = vless.SecurityReality
				c.RealityPublicKey = o.TLS.Reality.PublicKey
				c.RealityShortID = o.TLS.Reality.ShortID
			}
		}
		if o.Transport != nil && o.Transport.Type != "" {
			tr, ok := vless.ParseTransport(o.Transport.Type)
			if !ok {
				r.reason("unsupported sing-box transport")
				r.Invalid++
				continue
			}
			c.Transport = tr
			host := o.Transport.Host
			unsupported := false
			for key, values := range o.Transport.Headers {
				if !strings.EqualFold(key, "Host") || len(values) != 1 || len(o.Transport.Headers) > 1 {
					unsupported = true
					break
				}
				if host == "" {
					host = values[0]
				}
			}
			if unsupported {
				r.reason("unsupported sing-box transport headers")
				r.Skipped["singbox-complex"]++
				continue
			}
			switch tr {
			case vless.TransportWS, vless.TransportHTTPUpgrade, vless.TransportXHTTP:
				c.Path = o.Transport.Path
				c.WSHost = host
			case vless.TransportGRPC:
				c.GRPCServiceName = o.Transport.ServiceName
			}
		}
		if c.Address == "" || c.UUID == "" {
			r.reason("missing sing-box server or UUID")
			r.Invalid++
			continue
		}
		if !r.compatible(&c) {
			r.Invalid++
			continue
		}
		r.Configs = append(r.Configs, c)
	}
	return r, nil
}
