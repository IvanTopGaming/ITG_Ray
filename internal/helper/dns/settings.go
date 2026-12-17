package dns

import (
	"errors"
	"net/netip"
	"slices"
	"strings"
)

type Settings struct {
	InterfaceAlias string   `json:"interface_alias"`
	InterfaceGUID  string   `json:"interface_guid,omitempty"`
	Addresses      []string `json:"addresses"`
	DHCP           bool     `json:"dhcp,omitempty"`
	Applied        []string `json:"applied,omitempty"`
	Managed        bool     `json:"managed,omitempty"`
}

func (s Settings) nameservers() (string, error) {
	if s.DHCP || len(s.Addresses) == 0 {
		return "", nil
	}
	for _, text := range s.Addresses {
		ip, err := netip.ParseAddr(text)
		if err != nil || !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() {
			return "", errors.New("expected an IPv4 DNS server address")
		}
	}
	return strings.Join(s.Addresses, ","), nil
}

func (s Settings) WithTarget(next Settings) Settings {
	s.Managed = true
	s.Applied = nil
	if !next.DHCP {
		s.Applied = slices.Clone(next.Addresses)
	}
	return s
}

func (s Settings) matches(current Settings) bool {
	if !strings.EqualFold(current.InterfaceGUID, s.InterfaceGUID) {
		return false
	}
	if s.DHCP || len(s.Addresses) == 0 {
		return current.DHCP
	}
	return !current.DHCP && slices.Equal(s.Addresses, current.Addresses)
}

func (s Settings) shouldRestore(current Settings) (bool, error) {
	if s.InterfaceGUID != "" && !strings.EqualFold(current.InterfaceGUID, s.InterfaceGUID) {
		return false, errors.New("DNS interface was replaced")
	}
	if s.matches(current) {
		return false, nil
	}
	if !s.Managed || s.InterfaceGUID == "" {
		return false, errors.New("cannot establish ownership of legacy DNS settings")
	}
	if current.DHCP != (len(s.Applied) == 0) || !slices.Equal(current.Addresses, s.Applied) {
		return false, errors.New("DNS settings changed externally; refusing to overwrite them")
	}
	return true, nil
}
