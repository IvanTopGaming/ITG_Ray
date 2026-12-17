package chainctl

import (
	"log/slog"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/configgen"
)

// ClampMTU returns mtu when 576 <= mtu <= 9000, otherwise 0 ("use OS
// default"). Tier 2b's defense in depth — the frontend and the
// configstore.applyNetwork patch already validate, but a hand-edited
// config.json can still land out-of-range values that wintun would
// reject mid-Connect.
func ClampMTU(mtu int) int {
	if mtu < 576 || mtu > 9000 {
		if mtu != 0 {
			slog.Info("chainctl: MTU out of [576,9000] range, falling back to OS default",
				slog.String("scope", "chainctl.network"), slog.Int("mtu", mtu))
		}
		return 0
	}
	return mtu
}

func ResolveDNS(d config.DNS) []string {
	if d.Validate() != nil {
		return nil
	}
	if d.Mode == "custom" {
		return []string{d.Servers[0]}
	}
	return []string{"1.1.1.1"}
}

// MapIPv6Strategy translates the user-facing config.Network.IPv6Mode value
// (one of "prefer-v4", "prefer-v6", "disabled") into the sing-box
// dns.strategy enum ("prefer_ipv4", "prefer_ipv6", "ipv4_only"). Empty or
// unknown input maps to "prefer_ipv4" so the runtime never wedges on a
// hand-edited config.json.
func MapIPv6Strategy(mode string) string {
	switch mode {
	case "prefer-v6":
		return "prefer_ipv6"
	case "disabled":
		return "ipv4_only"
	default:
		return "prefer_ipv4"
	}
}

// FakeIPv6Range returns the sing-box fakeip "inet6_range" for the given
// IPv6Mode: a synthetic ULA range for the tunnelling modes ("prefer-v4",
// "prefer-v6", or any unknown value), or "" for "disabled" — where v6 is
// captured by the TUN and dropped rather than assigned a synthetic address.
func FakeIPv6Range(mode string) string {
	if mode == "disabled" {
		return ""
	}
	return configgen.FakeIPv6Range
}

// TunIPv6OrDefault returns cidr when non-empty, else the built-in default
// (config.Defaults().Network.TUN.IPv6CIDR). A pre-IPv6 config.json has no
// "ipv6_cidr" key, so this substitution gives existing installs v6 capture
// without a config migration.
func TunIPv6OrDefault(cidr string) string {
	if cidr != "" {
		return cidr
	}
	return config.Defaults().Network.TUN.IPv6CIDR
}

// DefaultNetworkLoader returns a Network accessor that always returns
// config.Defaults().Network with no error. Used by chainctl.New when
// Deps.Network is nil so existing tests / code paths that don't supply
// a real loader keep their pre-Tier-2b behaviour.
func DefaultNetworkLoader() func() (config.Network, error) {
	return func() (config.Network, error) {
		return config.Defaults().Network, nil
	}
}

// DefaultKillSwitchLoader returns the built-in kill-switch defaults
// (Enabled:true), used when Deps.KillSwitch is nil so the failure handler
// defaults to the protective (blocking) behavior.
func DefaultKillSwitchLoader() func() (config.KillSwitch, error) {
	return func() (config.KillSwitch, error) { return config.Defaults().KillSwitch, nil }
}
