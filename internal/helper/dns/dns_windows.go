//go:build windows

package dns

import (
	"errors"
	"fmt"
	"math"
	"net"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
)

func adapterGUID(alias string) (*windows.GUID, error) {
	inf, err := net.InterfaceByName(alias)
	if err != nil {
		return nil, err
	}
	if inf.Index <= 0 || inf.Index > math.MaxUint32 {
		return nil, errors.New("invalid DNS interface index")
	}
	luid, err := winipcfg.LUIDFromIndex(uint32(inf.Index))
	if err != nil {
		return nil, err
	}
	return luid.GUID()
}

func Snapshot(alias string) (Settings, error) {
	guid, err := adapterGUID(alias)
	if err != nil {
		return Settings{}, err
	}
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces\`+guid.String(), registry.QUERY_VALUE)
	if err != nil {
		return Settings{}, err
	}
	defer func() { _ = k.Close() }()
	raw, _, err := k.GetStringValue("NameServer")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return Settings{}, err
	}
	addresses := strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ';' || r == ' ' || r == '\t' })
	prior := Settings{InterfaceAlias: alias, InterfaceGUID: guid.String(), Addresses: addresses, DHCP: len(addresses) == 0}
	_, err = prior.nameservers()
	return prior, err
}

func Set(s Settings) error {
	raw, err := s.nameservers()
	if err != nil {
		return err
	}
	guid, err := adapterGUID(s.InterfaceAlias)
	if err != nil {
		return err
	}
	if s.InterfaceGUID != "" && !strings.EqualFold(guid.String(), s.InterfaceGUID) {
		return errors.New("DNS interface was replaced")
	}
	servers, err := windows.UTF16PtrFromString(raw)
	if err != nil {
		return err
	}
	if err := winipcfg.SetInterfaceDnsSettings(*guid, &winipcfg.DnsInterfaceSettings{
		Version: winipcfg.DnsInterfaceSettingsVersion1, Flags: winipcfg.DnsInterfaceSettingsFlagNameserver, NameServer: servers,
	}); err != nil {
		return err
	}
	s.InterfaceGUID = guid.String()
	actual, err := Snapshot(s.InterfaceAlias)
	if err != nil {
		return err
	}
	if !s.matches(actual) {
		return errors.New("DNS configuration was not applied to the expected interface")
	}
	return nil
}

func Restore(s Settings) error {
	current, err := Snapshot(s.InterfaceAlias)
	if err != nil {
		return err
	}
	apply, err := s.shouldRestore(current)
	if err != nil || !apply {
		return err
	}
	return Set(s)
}

// nrptKeyPath is the local (non-GPO) NRPT store the DNS Client service
// reads; each direct child key is one rule and its name is arbitrary.
const nrptKeyPath = `SYSTEM\CurrentControlSet\Services\Dnscache\Parameters\DnsPolicyConfig`

var ErrNRPTExists = errors.New("NRPT rule already exists")

// AddNrptRule installs a Name Resolution Policy Table rule that forces
// every DNS query matching the namespace to the given nameServers,
// bypassing per-adapter resolver bindings.
//
// We need this because sing-box's auto_route sets the TUN adapter's DNS
// to its own gateway IP (e.g. 198.18.0.2), but DNS packets destined for
// the TUN gateway IP itself are terminated by gVisor's stack rather
// than passing through the route engine — so the route-rule
// `{protocol:dns, action:hijack-dns}` never fires and FakeIP is silent.
// Pointing NRPT at a transit IP (1.1.1.1) makes Windows send DNS via
// TUN to that destination; the packet now traverses the route engine,
// hijack-dns fires, FakeIP responds. Without NRPT the parallel-resolver
// race against ISP DNS is non-deterministic and leaks domain queries
// to the ISP whenever it answers first.
//
// displayName doubles as the rule's registry key name (the key name is
// arbitrary), so removal is a direct key delete. namespace="." matches
// every FQDN. Written directly to the registry instead of via
// Add-DnsClientNrptRule: the PowerShell cmdlet costs ~1s to spawn and it
// sits on the synchronous Connect path.
func AddNrptRule(displayName string) error {
	if !strings.HasPrefix(displayName, "ITGRay-") || strings.ContainsAny(displayName, `/\`) {
		return errors.New("invalid NRPT rule name")
	}
	k, exists, err := registry.CreateKey(registry.LOCAL_MACHINE, nrptKeyPath+`\`+displayName, registry.WRITE|registry.QUERY_VALUE)
	if err != nil {
		return fmt.Errorf("create NRPT rule %q: %w", displayName, err)
	}
	defer func() { _ = k.Close() }()
	if exists {
		return ErrNRPTExists
	}
	if err := k.SetStringValue("ITGRayOwner", displayName); err != nil {
		return errors.Join(err, registry.DeleteKey(registry.LOCAL_MACHINE, nrptKeyPath+`\`+displayName))
	}
	if err := k.SetDWordValue("Version", 1); err != nil {
		return fmt.Errorf("set Version: %w", err)
	}
	if err := k.SetStringsValue("Name", []string{nrptNamespace}); err != nil {
		return fmt.Errorf("set Name: %w", err)
	}
	if err := k.SetStringValue("GenericDNSServers", nrptServer); err != nil {
		return fmt.Errorf("set GenericDNSServers: %w", err)
	}
	if err := k.SetDWordValue("ConfigOptions", nrptOverrideDNS); err != nil {
		return fmt.Errorf("set ConfigOptions: %w", err)
	}
	if err := checkNRPTKey(k, displayName, true); err != nil {
		return err
	}
	return notifyDNSClient()
}

func checkNRPTKey(k registry.Key, owner string, complete bool) error {
	names, err := k.ReadValueNames(-1)
	if err != nil {
		return err
	}
	values := make(map[string]any, len(names))
	for _, name := range names {
		var typ uint32
		switch name {
		case "ITGRayOwner", "GenericDNSServers":
			values[name], typ, err = k.GetStringValue(name)
			if err == nil && typ != registry.SZ {
				return fmt.Errorf("unexpected NRPT value type for %s", name)
			}
		case "Version", "ConfigOptions":
			values[name], typ, err = k.GetIntegerValue(name)
			if err == nil && typ != registry.DWORD {
				return fmt.Errorf("unexpected NRPT value type for %s", name)
			}
		case "Name":
			values[name], _, err = k.GetStringsValue(name)
		default:
			return errors.New("NRPT rule contains an unrecognized value")
		}
		if err != nil {
			return err
		}
	}
	if complete && len(values) != 5 {
		return errors.New("incomplete NRPT rule")
	}
	return verifyNRPT(owner, values)
}

// RemoveNrptRule deletes the NRPT rule key of the given name. Idempotent:
// a missing key (rule never landed or already cleared) is not an error,
// so callers can use this on a rollback path.
func RemoveNrptRule(displayName string) error {
	if !strings.HasPrefix(displayName, "ITGRay-") || strings.ContainsAny(displayName, `/\`) {
		return errors.New("invalid NRPT rule name")
	}
	path := nrptKeyPath + `\` + displayName
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return notifyDNSClient()
	}
	if err != nil {
		return err
	}
	if err := errors.Join(checkNRPTKey(k, displayName, false), k.Close()); err != nil {
		return err
	}
	err = registry.DeleteKey(registry.LOCAL_MACHINE, path)
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("delete NRPT rule %q: %w", displayName, err)
	}
	probe, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
	if err == nil {
		_ = probe.Close()
		return errors.New("NRPT rule still present after deletion")
	}
	if !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("verify NRPT deletion: %w", err)
	}
	return notifyDNSClient()
}

// notifyDNSClient forces the DNS Client (Dnscache) service to reload the
// NRPT from the registry. Raw registry writes are otherwise ignored — the
// policy is cached in the service's memory — so a SERVICE_CONTROL_PARAMCHANGE
// (the API equivalent of `sc control DnsCache paramchange`) is required.
func notifyDNSClient() error {
	m, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("SCM connect: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(m) }()
	name, err := windows.UTF16PtrFromString("Dnscache")
	if err != nil {
		return err
	}
	s, err := windows.OpenService(m, name, windows.SERVICE_PAUSE_CONTINUE)
	if err != nil {
		return fmt.Errorf("open Dnscache: %w", err)
	}
	defer func() { _ = windows.CloseServiceHandle(s) }()
	var status windows.SERVICE_STATUS
	if err := windows.ControlService(s, windows.SERVICE_CONTROL_PARAMCHANGE, &status); err != nil {
		return fmt.Errorf("Dnscache paramchange: %w", err)
	}
	return nil
}
