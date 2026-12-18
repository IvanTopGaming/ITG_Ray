package bindings

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"strings"
	"sync"

	"github.com/itg-team/itg-ray/internal/buildinfo"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/hub"
)

// ConfigStore is the on-disk settings backing for SettingsService. It owns
// a path-keyed mutex so concurrent Update calls serialise their
// load-mutate-save cycle; the underlying config.Save uses an atomic
// tmp+rename on top of that for crash safety.
//
// internal/config exposes Load/Save free functions and a typed Config
// shape; the View/UpdateSection projection lives here so internal/* can
// stay process-shape-agnostic. Lowercase JSON keys (snake_case) on the
// disk-side Config are translated to camelCase SettingsView keys here
// rather than tagging both — the frontend never sees the config.Config
// type.
type ConfigStore struct {
	path      string
	version   string
	buildDate string
	mu        sync.Mutex
}

// NewConfigStore returns a ConfigStore rooted at path. version/buildDate
// fill the read-only About section.
func NewConfigStore(path, version, buildDate string) *ConfigStore {
	return &ConfigStore{path: path, version: version, buildDate: buildDate}
}

// View loads the persisted config and projects it into a SettingsView.
// Missing config.json is fine — internal/config.Load returns defaults.
func (s *ConfigStore) View() (hub.SettingsView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewLocked()
}

func (s *ConfigStore) viewLocked() (hub.SettingsView, error) {
	c, err := config.Load(s.path)
	if err != nil {
		return hub.SettingsView{}, fmt.Errorf("config.Load: %w", err)
	}
	return s.toView(&c), nil
}

// UpdateSection merges patch into the named section, persists atomically,
// and returns the post-merge SettingsView.
func (s *ConfigStore) UpdateSection(section string, patch map[string]any) (hub.SettingsView, error) {
	unlock, err := datastore.Acquire(context.Background(), filepath.Dir(s.path))
	if err != nil {
		return hub.SettingsView{}, err
	}
	defer unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	c, err := config.Load(s.path)
	if err != nil {
		return hub.SettingsView{}, fmt.Errorf("config.Load: %w", err)
	}
	if err := applyPatch(&c, section, patch); err != nil {
		return hub.SettingsView{}, err
	}
	if err := config.Save(s.path, c); err != nil {
		return hub.SettingsView{}, fmt.Errorf("config.Save: %w", err)
	}
	return s.toView(&c), nil
}

func (s *ConfigStore) toView(c *config.Config) hub.SettingsView {
	// Normalize legacy on-disk "auto" mode (pre-Tier-2a) to "tun" so the
	// removed ModeAuto runtime branch is not silently exercised on
	// upgrade — chainctl.bringUp would not match Auto post-F2 and the
	// chain would fail to set up routing. Shared with chainctl's
	// vpn:status projection via config.Network.EffectiveMode.
	mode := c.Network.EffectiveMode()
	return hub.SettingsView{
		General: hub.GeneralSettings{
			Language:       c.General.Language,
			Autostart:      c.General.Autostart,
			StartMinimized: c.General.StartMinimized,
			AutoConnect:    c.General.AutoConnect,
		},
		Network: hub.NetworkSettings{
			DefaultMode: mode,
			TunCIDR:     c.Network.TUN.IPv4CIDR,
			TunMtu:      c.Network.TUN.MTU,
			TunStack:    c.Network.TUN.Stack,
			TunName:     "ITGRay-TUN",
			SocksPort:   c.Network.SysProxy.SOCKSPort,
			HttpPort:    c.Network.SysProxy.HTTPPort,
			AllowLAN:    c.Network.AllowLAN,
			IPv6Mode:    c.Network.IPv6Mode,
			GeoSource: hub.GeoSourceSettings{
				Preset:    c.Network.GeoSource.Preset,
				CustomURL: c.Network.GeoSource.CustomURL,
			},
			DNS: hub.DNSSettings{
				Mode:    c.Network.DNS.Mode,
				Servers: c.Network.DNS.Servers,
			},
		},
		KillSwitch: hub.KillSwitchSettings{
			Enabled:  c.KillSwitch.Enabled,
			AlwaysOn: c.KillSwitch.AlwaysOn,
		},
		Subscriptions: hub.SubscriptionSettings{
			IntervalExplicit:      c.Subscriptions.IntervalExplicit,
			DefaultUpdateInterval: c.Subscriptions.DefaultUpdateInterval,
			UserAgent:             firstNonEmpty(c.Subscriptions.UserAgent, "ITGRay/"+s.version),
			HWIDEnabled:           c.Subscriptions.HWIDEnabled,
			SendDeviceOS:          c.Subscriptions.SendDeviceOS,
			SendOSVersion:         c.Subscriptions.SendOSVersion,
			SendDeviceModel:       c.Subscriptions.SendDeviceModel,
		},
		Notifications: hub.NotificationSettings{
			OnConnected:    c.Notifications.Connected,
			OnDisconnected: c.Notifications.Disconnected,
			QuotaLow:       c.Notifications.QuotaLow,
			OnSubSynced:    c.Notifications.SubUpdated,
			Sound:          c.Notifications.Sound,
		},
		Debug: hub.DebugSettings{LogLevel: c.Debug.LogLevel},
		About: hub.AboutSettings{
			Version:   s.version,
			GitRev:    buildinfo.GitRev(),
			BuildDate: firstNonEmpty(s.buildDate, buildinfo.BuildDate()),
			Backend:   buildinfo.Engines(),
		},
		Security: hub.SecuritySettings{
			// internal/secret does not exist yet (v0.2 follow-up).
			Method:    "Unknown",
			Available: false,
			Warning:   "secret-protection method detection not yet implemented",
		},
	}
}

var patchFields = map[string]map[string]string{
	"general":       {"language": "string", "autostart": "bool", "startMinimized": "bool", "autoConnect": "bool"},
	"network":       {"defaultMode": "string", "tunCidr": "string", "tunMtu": "mtu", "tunStack": "string", "socksPort": "port", "httpPort": "port", "allowLan": "bool", "ipv6Mode": "string", "geoPreset": "string", "geoCustomURL": "string", "dnsMode": "string", "dnsServers": "servers"},
	"killswitch":    {"enabled": "bool", "alwaysOn": "bool"},
	"subscriptions": {"defaultUpdateInterval": "seconds", "userAgent": "string", "hwidEnabled": "bool", "sendDeviceOS": "bool", "sendOSVersion": "bool", "sendDeviceModel": "bool"},
	"notifications": {"onConnected": "bool", "onDisconnected": "bool", "quotaLow": "bool", "onSubSynced": "bool", "sound": "bool"},
	"debug":         {"logLevel": "string"},
}

func checkedPatch(section string, p map[string]any) (map[string]any, error) {
	fields, ok := patchFields[section]
	if !ok {
		return nil, fmt.Errorf("settings.Update: unknown section %s", section)
	}
	if len(p) == 0 {
		return nil, errors.New("empty settings patch")
	}
	out := make(map[string]any, len(p))
	for key, value := range p {
		if section == "network" && (key == "dns" || key == "geoSource") {
			nested, ok := value.(map[string]any)
			if !ok || len(nested) == 0 {
				return nil, fmt.Errorf("invalid %s", key)
			}
			keys := map[string]string{"mode": "dnsMode", "servers": "dnsServers"}
			if key == "geoSource" {
				keys = map[string]string{"preset": "geoPreset", "customURL": "geoCustomURL"}
			}
			for name, v := range nested {
				target, ok := keys[name]
				if !ok {
					return nil, fmt.Errorf("unknown setting %s.%s", key, name)
				}
				if _, exists := p[target]; exists {
					return nil, fmt.Errorf("duplicate setting %s", target)
				}
				out[target] = v
			}
			continue
		}
		out[key] = value
	}
	for k, v := range out {
		valid := false
		switch fields[k] {
		case "bool":
			_, valid = v.(bool)
		case "string":
			_, valid = v.(string)
		case "servers":
			list, ok := v.([]any)
			if !ok || len(list) > 1 {
				return nil, errors.New("dnsServers expects at most one DNS-over-TLS IP")
			}
			valid = true
			for _, entry := range list {
				ip, ok := entry.(string)
				if !ok || (config.DNS{Mode: "custom", Servers: []string{ip}}).Validate() != nil {
					valid = false
				}
			}
		case "port", "mtu", "seconds":
			number, ok := v.(float64)
			minimum, maximum := 1, 65535
			if fields[k] == "mtu" {
				minimum, maximum = 576, 9000
			}
			if fields[k] == "seconds" {
				minimum, maximum = 0, 365*86400
			}
			valid = ok && number >= float64(minimum) && number <= float64(maximum) && float64(int(number)) == number
		default:
			return nil, fmt.Errorf("unknown %s setting %q", section, k)
		}
		if !valid {
			return nil, fmt.Errorf("invalid value for %s.%s", section, k)
		}
	}
	return out, nil
}

func applyPatch(c *config.Config, section string, patch map[string]any) error {
	patch, err := checkedPatch(section, patch)
	if err != nil {
		return err
	}
	switch section {
	case "general":
		applyGeneral(&c.General, patch)
		switch c.General.Language {
		case "en", "ru", "auto":
		default:
			return errors.New("unknown language")
		}
	case "network":
		applyNetwork(&c.Network, patch)
		if err := validateNetwork(&c.Network); err != nil {
			return err
		}
	case "killswitch":
		if patch["alwaysOn"] == true {
			return errors.New("always-on protection is unavailable; kill switch covers active TUN sessions")
		}
		applyKillSwitch(&c.KillSwitch, patch)
	case "subscriptions":
		applySubscriptions(&c.Subscriptions, patch)
		if strings.ContainsAny(c.Subscriptions.UserAgent, "\r\n\x00") {
			return errors.New("invalid user agent")
		}
	case "notifications":
		applyNotifications(&c.Notifications, patch)
	case "debug":
		applyDebug(&c.Debug, patch)
		switch c.Debug.LogLevel {
		case "error", "warn", "info", "debug", "trace":
		default:
			return errors.New("unknown log level")
		}
	default:
		return errors.New("settings.Update: unknown section " + section)
	}
	return nil
}

// validateNetwork enforces cross-field invariants that the per-key
// applyNetwork branches can't see in isolation. Runs after the patch
// is merged into c.Network so the check sees the post-merge state.
//
// The configgen layer (internal/configgen/singbox.go) has a runtime
// fallback that collapses to a single mixed inbound when ports collide,
// but persisting a collision to disk gives the user a confusing config
// where Settings shows two distinct ports yet only one binds. Reject
// at save time instead.
func validateNetwork(n *config.Network) error {
	if n.EffectiveMode() != "tun" && n.Mode != "sysproxy" {
		return errors.New("unknown network mode")
	}
	if n.TUN.Stack != config.NormalizeTUNStack(n.TUN.Stack) {
		return errors.New("unknown TUN stack")
	}
	switch n.IPv6Mode {
	case "prefer-v4", "prefer-v6", "disabled":
	default:
		return errors.New("unknown IPv6 mode")
	}
	switch n.GeoSource.Preset {
	case "runetfreedom", "sagernet":
	case "custom":
		u, err := url.Parse(n.GeoSource.CustomURL)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return errors.New("invalid custom Geo URL")
		}
	default:
		return errors.New("unknown Geo preset")
	}
	if err := n.DNS.Validate(); err != nil {
		return err
	}
	p, err := netip.ParsePrefix(n.TUN.IPv4CIDR)
	if err != nil || !p.Addr().Is4() || !p.Addr().IsGlobalUnicast() || !p.Contains(p.Addr().Next()) || p.Overlaps(netip.MustParsePrefix("198.19.0.0/16")) {
		return errors.New("invalid TUN subnet or overlap with FakeIP")
	}
	if n.SysProxy.SOCKSPort == n.SysProxy.HTTPPort {
		return fmt.Errorf("socksPort (%d) must differ from httpPort (%d)",
			n.SysProxy.SOCKSPort, n.SysProxy.HTTPPort)
	}
	return nil
}

func applyGeneral(g *config.General, p map[string]any) {
	if v, ok := p["language"].(string); ok {
		g.Language = v
	}
	if v, ok := p["autostart"].(bool); ok {
		g.Autostart = v
	}
	if v, ok := p["startMinimized"].(bool); ok {
		g.StartMinimized = v
	}
	if v, ok := p["autoConnect"].(bool); ok {
		g.AutoConnect = v
	}
}

func applyNetwork(n *config.Network, p map[string]any) {
	if v, ok := p["defaultMode"].(string); ok {
		n.Mode = v
	}
	if v, ok := p["tunCidr"].(string); ok {
		n.TUN.IPv4CIDR = v
	}
	if v, ok := p["tunStack"].(string); ok {
		n.TUN.Stack = v
	}
	if v, ok := p["tunMtu"].(float64); ok {
		if mtu := int(v); mtu >= 576 && mtu <= 9000 {
			n.TUN.MTU = mtu
		}
		// Out-of-range silently dropped — frontend should clamp before sending.
	}
	if v, ok := p["socksPort"].(float64); ok {
		if port := int(v); port >= 1 && port <= 65535 {
			n.SysProxy.SOCKSPort = port
		}
		// Out-of-range silently dropped (mirrors tunMtu) — frontend
		// flags invalid via isPortValid; clearing the input must not
		// persist port=0 to disk.
	}
	if v, ok := p["httpPort"].(float64); ok {
		if port := int(v); port >= 1 && port <= 65535 {
			n.SysProxy.HTTPPort = port
		}
	}
	if v, ok := p["allowLan"].(bool); ok {
		n.AllowLAN = v
	}
	if v, ok := p["ipv6Mode"].(string); ok {
		n.IPv6Mode = v
	}
	if v, ok := p["geoPreset"].(string); ok {
		n.GeoSource.Preset = v
	}
	if v, ok := p["geoCustomURL"].(string); ok {
		n.GeoSource.CustomURL = v
	}
	if v, ok := p["dnsMode"].(string); ok {
		n.DNS.Mode = v
	}
	if servers, ok := p["dnsServers"].([]any); ok {
		out := make([]string, 0, len(servers))
		for _, s := range servers {
			if str, ok := s.(string); ok {
				str = strings.TrimSpace(str)
				if str != "" {
					out = append(out, str)
				}
			}
		}
		n.DNS.Servers = out
	}
}

func applyKillSwitch(k *config.KillSwitch, p map[string]any) {
	if v, ok := p["enabled"].(bool); ok {
		k.Enabled = v
	}
	if v, ok := p["alwaysOn"].(bool); ok {
		k.AlwaysOn = v
	}
}

func applySubscriptions(s *config.Subscriptions, p map[string]any) {
	if v, ok := p["defaultUpdateInterval"].(float64); ok {
		s.DefaultUpdateInterval = int(v)
		s.IntervalExplicit = v > 0
	}
	if v, ok := p["userAgent"].(string); ok {
		s.UserAgent = v
	}
	if v, ok := p["hwidEnabled"].(bool); ok {
		s.HWIDEnabled = v
	}
	if v, ok := p["sendDeviceOS"].(bool); ok {
		s.SendDeviceOS = v
	}
	if v, ok := p["sendOSVersion"].(bool); ok {
		s.SendOSVersion = v
	}
	if v, ok := p["sendDeviceModel"].(bool); ok {
		s.SendDeviceModel = v
	}
}

func applyNotifications(n *config.Notifications, p map[string]any) {
	if v, ok := p["onConnected"].(bool); ok {
		n.Connected = v
	}
	if v, ok := p["onDisconnected"].(bool); ok {
		n.Disconnected = v
	}
	if v, ok := p["quotaLow"].(bool); ok {
		n.QuotaLow = v
	}
	if v, ok := p["onSubSynced"].(bool); ok {
		n.SubUpdated = v
	}
	if v, ok := p["sound"].(bool); ok {
		n.Sound = v
	}
}

func applyDebug(d *config.Debug, p map[string]any) {
	if v, ok := p["logLevel"].(string); ok {
		d.LogLevel = v
	}
}

// firstNonEmpty returns a if non-empty, else b. Used for UserAgent fallback
// where the version-injected default lives in the bindings layer.
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
