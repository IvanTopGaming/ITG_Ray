package server

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/vishvananda/netlink"
	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

const policyProtocol = 211

type linuxPolicy struct {
	SessionID      string `json:"session_id"`
	Tun            string `json:"tun"`
	Table          int    `json:"table"`
	Guard          bool   `json:"guard"`
	Installed      int    `json:"installed"`
	dns            string
	guardConfirmed bool
	readRules      ruleReader
}

func policyPath() string { return filepath.Join(runtimeDir, "routing.json") }

type policyRule struct {
	family, priority, table int
	mark, mask              uint32
	protocol, action        uint8
	iif, oif                string
	extra                   bool
}

func decodePolicyRule(buf []byte) (policyRule, error) {
	if len(buf) < unix.SizeofRtMsg {
		return policyRule{}, errors.New("short routing rule")
	}
	msg := nl.DeserializeRtMsg(buf)
	r := policyRule{family: int(msg.Family), table: int(msg.Table), action: msg.Type, extra: msg.Tos != 0 || msg.Src_len != 0 || msg.Dst_len != 0 || msg.Flags&netlink.FibRuleInvert != 0}
	attrs, err := nl.ParseRouteAttr(buf[msg.Len():])
	if err != nil {
		return r, err
	}
	for _, a := range attrs {
		switch a.Attr.Type {
		case nl.FRA_PRIORITY, nl.FRA_TABLE, nl.FRA_FWMARK, nl.FRA_FWMASK, nl.FRA_SUPPRESS_PREFIXLEN, nl.FRA_SUPPRESS_IFGROUP:
			if len(a.Value) != 4 {
				return r, errors.New("invalid policy rule attribute")
			}
			v := binary.NativeEndian.Uint32(a.Value)
			switch a.Attr.Type {
			case nl.FRA_PRIORITY:
				r.priority = int(v)
			case nl.FRA_TABLE:
				r.table = int(v)
			case nl.FRA_FWMARK:
				r.mark = v
			case nl.FRA_FWMASK:
				r.mask = v
			default:
				r.extra = r.extra || v != ^uint32(0)
			}
		case nl.FRA_IIFNAME:
			r.iif = strings.TrimRight(string(a.Value), "\x00")
		case nl.FRA_OIFNAME:
			r.oif = strings.TrimRight(string(a.Value), "\x00")
		case nl.FRA_PROTOCOL:
			if len(a.Value) != 1 {
				return r, errors.New("invalid routing rule protocol")
			}
			r.protocol = a.Value[0]
		case nl.FRA_PAD:
		default:
			r.extra = true
		}
	}
	return r, nil
}

func policyRules(family int) ([]policyRule, error) {
	req := nl.NewNetlinkRequest(unix.RTM_GETRULE, unix.NLM_F_DUMP)
	req.AddData(nl.NewIfInfomsg(family))
	messages, err := req.Execute(unix.NETLINK_ROUTE, unix.RTM_NEWRULE)
	if err != nil {
		return nil, err
	}
	rules := make([]policyRule, 0, len(messages))
	for _, msg := range messages {
		r, err := decodePolicyRule(msg)
		if err != nil {
			return nil, err
		}
		rules = append(rules, r)
	}
	return rules, nil
}

func ownedRule(list []policyRule, expected *netlink.Rule) (bool, error) {
	var found bool
	for _, r := range list {
		if r.family != expected.Family || r.priority != expected.Priority {
			continue
		}
		if found || r.extra || r.table != expected.Table || r.action != expected.Type || r.protocol != expected.Protocol ||
			r.mark != expected.Mark || (r.mark != 0 && r.mask != ^uint32(0)) || (r.mark == 0 && r.mask != 0) ||
			r.iif != expected.IifName || r.oif != expected.OifName {
			return false, fmt.Errorf("routing rule at priority %d changed or is ambiguous", expected.Priority)
		}
		found = true
	}
	return found, nil
}

func (p *linuxPolicy) mark() uint32 {
	if p.Table < 1<<30 || p.Table > 1<<31-1 {
		return 0
	}
	return uint32(p.Table)
}

func (p *linuxPolicy) rules() []*netlink.Rule {
	var out []*netlink.Rule
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		newRule := func(priority, table int) *netlink.Rule {
			r := netlink.NewRule()
			r.Family, r.Table, r.Priority = family, table, priority
			r.Protocol, r.Type, r.IifName = policyProtocol, unix.FR_ACT_TO_TBL, "lo"
			out = append(out, r)
			return r
		}
		core := newRule(1, unix.RT_TABLE_MAIN)
		core.Mark = p.mark()
		noUplink := newRule(3, unix.RT_TABLE_UNSPEC)
		noUplink.Mark, noUplink.Type = core.Mark, unix.FR_ACT_UNREACHABLE
		newRule(4, p.Table)
		if p.Guard {
			block := newRule(5, unix.RT_TABLE_UNSPEC)
			block.Type = unix.FR_ACT_UNREACHABLE
		}
	}
	return out
}

func (p *linuxPolicy) routable(addr netip.Addr) bool {
	routes, err := netlink.RouteGetWithOptions(addr.AsSlice(), &netlink.RouteGetOptions{Mark: p.mark()})
	if err != nil {
		return false
	}
	for _, r := range routes {
		if r.Table == unix.RT_TABLE_MAIN && r.Type == unix.RTN_UNICAST && r.LinkIndex > 0 {
			return true
		}
	}
	return false
}

func (r policyRule) localLookup() bool {
	return r.priority == 0 && r.table == unix.RT_TABLE_LOCAL && r.action == unix.FR_ACT_TO_TBL && !r.extra
}

func (p *linuxPolicy) singTunRule(r policyRule) bool {
	return r.family == unix.AF_INET6 && r.priority == 2 && r.table == p.Table && r.oif == p.Tun &&
		!r.extra && r.iif == "" && r.mark == 0 && r.mask == 0 && r.action == unix.FR_ACT_TO_TBL &&
		(r.protocol == 0 || r.protocol == unix.RTPROT_BOOT)
}

func (p *linuxPolicy) prepare(a *StartChainArgs) error {
	if len(a.TunName) >= unix.IFNAMSIZ || strings.ContainsAny(a.TunName, " \t\n/:\x00") || strings.HasPrefix(a.TunName, "-") {
		return errors.New("invalid TUN interface name")
	}
	if _, err := os.Stat(policyPath()); !errors.Is(err, os.ErrNotExist) {
		return errors.New("previous routing journal requires recovery")
	}
	links, err := net.Interfaces()
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.Name == a.TunName {
			return fmt.Errorf("interface %q already exists", l.Name)
		}
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	p.Table = int(binary.BigEndian.Uint32(b[:])&0x3fffffff | 0x40000000)
	p.Tun, p.SessionID, p.Guard = a.TunName, a.SessionID, a.KillSwitch
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		rs, err := policyRules(family)
		if err != nil {
			return err
		}
		for _, r := range rs {
			if (r.priority <= 5 && !r.localLookup()) || r.table == p.Table || r.mark == p.mark() {
				return fmt.Errorf("routing conflict at priority %d, table %d", r.priority, r.table)
			}
		}
		routes, err := netlink.RouteListFiltered(family, &netlink.Route{Table: p.Table}, netlink.RT_FILTER_TABLE)
		if err != nil {
			return err
		}
		if len(routes) != 0 {
			return fmt.Errorf("routing table %d is in use", p.Table)
		}
	}
	return p.configure(a)
}

func (p *linuxPolicy) configure(a *StartChainArgs) error {
	var doc map[string]any
	if err := json.Unmarshal(a.SingboxConfig, &doc); err != nil {
		return err
	}
	inbounds, _ := doc["inbounds"].([]any)
	route, _ := doc["route"].(map[string]any)
	if len(inbounds) == 0 || route == nil {
		return errors.New("missing TUN inbound or route")
	}
	found := false
	for _, raw := range inbounds {
		in, _ := raw.(map[string]any)
		if in["type"] != "tun" {
			continue
		}
		if found || in["interface_name"] != p.Tun {
			return errors.New("unexpected TUN interface")
		}
		found = true
		addresses, _ := in["address"].([]any)
		for _, address := range addresses {
			text, _ := address.(string)
			if prefix, err := netip.ParsePrefix(text); err == nil && prefix.Addr().Is4() && prefix.Contains(prefix.Addr().Next()) {
				p.dns = prefix.Addr().Next().String()
			}
		}
		in["auto_route"] = false
		in["dns_mode"] = "disabled"
		in["iproute2_table_index"] = p.Table
		if p.Guard {
			in["route_address"] = []string{"::/0"}
		} else {
			in["route_address"] = []string{"0.0.0.0/0", "::/0"}
		}
		delete(in, "route_exclude_address")
	}
	if !found || p.dns == "" {
		return errors.New("missing TUN address for DNS")
	}
	route["default_mark"] = p.Table
	delete(route, "auto_detect_interface")
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	a.SingboxConfig = raw
	a.XrayConfig, err = bindTransports(a.XrayConfig, func(netip.Addr) (string, any, error) {
		return "mark", p.Table, nil
	})
	return err
}

func (p *linuxPolicy) save() error {
	raw, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return config.WriteAtomic(policyPath(), raw, 0o600)
}

func (p *linuxPolicy) install() error {
	return p.installRules(netlink.RuleAdd)
}

func (p *linuxPolicy) installRules(add func(*netlink.Rule) error) error {
	for i, r := range p.rules() {
		p.Installed = i + 1
		if err := p.save(); err != nil {
			p.Installed = i
			return err
		}
		if err := add(r); err != nil {
			if errors.Is(err, unix.EEXIST) {
				p.Installed = i
				err = errors.Join(err, p.save())
			}
			return fmt.Errorf("install routing rule %d: %w", r.Priority, err)
		}
	}
	return nil
}

type ruleReader func(int) ([]policyRule, error)

func (p *linuxPolicy) verifyRules(list ruleReader) error {
	p.guardConfirmed = false
	expectedRules := p.rules()
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		current, err := list(family)
		if err != nil {
			return err
		}
		seenTun := false
		for _, r := range current {
			if r.priority > 5 || r.localLookup() {
				continue
			}
			if !seenTun && p.singTunRule(r) {
				seenTun = true
				continue
			}
			if !slices.ContainsFunc(expectedRules, func(rule *netlink.Rule) bool { return rule.Family == family && rule.Priority == r.priority }) {
				return fmt.Errorf("unexpected routing rule at priority %d", r.priority)
			}
		}
		for _, expected := range expectedRules {
			if expected.Family != family {
				continue
			}
			ok, err := ownedRule(current, expected)
			if err != nil {
				return err
			}
			if !ok {
				return fmt.Errorf("missing routing rule at priority %d", expected.Priority)
			}
		}
	}
	p.guardConfirmed = p.Guard
	return nil
}

func (p *linuxPolicy) check(ctx context.Context) error {
	link, err := net.InterfaceByName(p.Tun)
	if err != nil {
		return err
	}
	p.readRules = policyRules
	if err := p.verifyRules(p.readRules); err != nil {
		return err
	}
	if p.Guard {
		if err := netlink.RouteAdd(&netlink.Route{
			LinkIndex: link.Index,
			Table:     p.Table,
			Dst:       &net.IPNet{IP: net.IPv4zero, Mask: net.CIDRMask(0, 32)},
			Scope:     netlink.SCOPE_LINK,
			Protocol:  policyProtocol,
		}); err != nil {
			return fmt.Errorf("install direct IPv4 TUN route: %w", err)
		}
	}
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		rs, err := netlink.RouteListFiltered(family, &netlink.Route{Table: p.Table, LinkIndex: link.Index},
			netlink.RT_FILTER_TABLE|netlink.RT_FILTER_OIF)
		if err != nil {
			return err
		}
		defaultRoute := false
		for _, r := range rs {
			if r.Dst == nil || r.Dst.String() == "0.0.0.0/0" || r.Dst.String() == "::/0" {
				defaultRoute = true
			}
		}
		if !defaultRoute {
			return fmt.Errorf("missing TUN default route for family %d", family)
		}
	}
	if _, err := os.Stat("/run/systemd/resolve/io.systemd.Resolve"); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		raw, err := os.ReadFile("/etc/resolv.conf")
		if err != nil {
			return err
		}
		return checkResolver(string(raw), link.Index, netlink.RouteGet)
	}
	if err := checkResolver("nameserver "+p.dns, link.Index, netlink.RouteGet); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	cmdForLink := func(key string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "resolvectl")
		cmd.Args = append(cmd.Args, key, strconv.Itoa(link.Index))
		return cmd
	}
	settings := []struct{ key, value string }{{"dns", p.dns}, {"domain", "~."}, {"default-route", "yes"}}
	for _, setting := range settings {
		cmd := cmdForLink(setting.key)
		cmd.Args = append(cmd.Args, setting.value)
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("resolvectl %s: %w", setting.key, err)
		}
	}
	for _, check := range settings[:2] {
		output, err := cmdForLink(check.key).Output()
		if err != nil {
			return fmt.Errorf("verify resolvectl %s: %w", check.key, err)
		}
		if !slices.Contains(strings.Fields(string(output)), check.value) {
			return fmt.Errorf("systemd-resolved did not apply TUN %s", check.key)
		}
	}
	return nil
}

func checkResolver(raw string, tunIndex int, lookup func(net.IP) ([]netlink.Route, error)) error {
	found := false
	for line := range strings.SplitSeq(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil || !addr.IsGlobalUnicast() || addr.Zone() != "" || addr.Is4In6() {
			return errors.New("cannot verify capture of local DNS resolver")
		}
		routes, err := lookup(addr.AsSlice())
		if err != nil {
			return fmt.Errorf("check DNS route: %w", err)
		}
		if len(routes) == 0 || slices.ContainsFunc(routes, func(r netlink.Route) bool {
			return r.LinkIndex != tunIndex || r.Type != unix.RTN_UNICAST
		}) {
			return errors.New("system DNS route does not use the TUN interface")
		}
		found = true
	}
	if !found {
		return errors.New("no DNS nameserver to capture")
	}
	return nil
}

func (p *linuxPolicy) close() error {
	return p.removeRules(policyRules, netlink.RuleDel)
}

func (p *linuxPolicy) validateJournal() error {
	rs := p.rules()
	if p.mark() == 0 || p.Installed < 0 || p.Installed > len(rs) || p.SessionID == "" || p.Tun == "" {
		return errors.New("invalid routing journal")
	}
	return nil
}

func (p *linuxPolicy) removeRules(read ruleReader, remove func(*netlink.Rule) error) error {
	if err := p.validateJournal(); err != nil {
		return err
	}
	rs := p.rules()
	p.guardConfirmed = false
	for p.Installed > 0 {
		r := rs[p.Installed-1]
		list, err := read(r.Family)
		if err != nil {
			return err
		}
		ok, err := ownedRule(list, r)
		if err != nil {
			return err
		}
		if ok {
			if err := remove(r); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
				return fmt.Errorf("remove routing rule %d: %w", r.Priority, err)
			}
			list, err = read(r.Family)
			if err != nil {
				return err
			}
			if present, err := ownedRule(list, r); err != nil {
				return err
			} else if present {
				return fmt.Errorf("routing rule at priority %d was not removed", r.Priority)
			}
		}
		p.Installed--
		if err := p.save(); err != nil {
			return err
		}
	}
	remaining, err := read(unix.AF_INET6)
	if err != nil {
		return err
	}
	var residual *netlink.Rule
	for _, r := range remaining {
		if r.table == p.Table && r.oif == p.Tun {
			if residual != nil || !p.singTunRule(r) {
				return errors.New("unexpected IPv6 rule using the TUN table")
			}
			residual = netlink.NewRule()
			residual.Family, residual.Priority, residual.Table, residual.OifName, residual.Protocol, residual.Type = unix.AF_INET6, r.priority, p.Table, p.Tun, r.protocol, r.action
		}
	}
	if residual != nil {
		if err := remove(residual); err != nil && !errors.Is(err, unix.ENOENT) && !errors.Is(err, unix.ESRCH) {
			return err
		}
		after, err := read(unix.AF_INET6)
		if err != nil {
			return err
		}
		for _, current := range after {
			if current.table == p.Table && current.oif == p.Tun {
				return errors.New("IPv6 TUN rule remains after cleanup")
			}
		}
	}
	if err := os.Remove(policyPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func RecoverLinuxPolicy() error {
	return recoverLinuxPolicy(policyRules, netlink.RuleDel)
}

func recoverLinuxPolicy(read ruleReader, remove func(*netlink.Rule) error) error {
	chainMu.Lock()
	defer chainMu.Unlock()
	raw, err := os.ReadFile(policyPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var p linuxPolicy
	if err := json.Unmarshal(raw, &p); err != nil {
		return err
	}
	if err := p.validateJournal(); err != nil {
		return err
	}
	if p.Guard && p.Installed == len(p.rules()) {
		p.readRules = read
		if err := p.verifyRules(read); err != nil {
			slog.Warn("cannot confirm recovered TUN protection", "scope", "helper", "err", err)
		}
		activeSess = &chainState{sessionID: p.SessionID, mode: "tun", stopping: true, policy: &p}
		return nil
	}
	return p.removeRules(read, remove)
}
