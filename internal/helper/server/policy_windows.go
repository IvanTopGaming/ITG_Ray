package server

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"inet.af/wf"
)

func transportRoutes(tun uint64) ([]transportRoute, error) {
	var out []transportRoute
	for _, family := range []winipcfg.AddressFamily{windows.AF_INET, windows.AF_INET6} {
		rows, err := winipcfg.GetIPForwardTable2(family)
		if err != nil {
			return nil, err
		}
		links := map[winipcfg.LUID]transportRoute{}
		for i := range rows {
			r := &rows[i]
			luid := r.InterfaceLUID
			if uint64(luid) == tun || r.Loopback || r.ValidLifetime == 0 {
				continue
			}
			route, known := links[luid]
			if !known {
				links[luid] = transportRoute{}
				link, err := luid.Interface()
				if err != nil || link.OperStatus != winipcfg.IfOperStatusUp || link.Type == winipcfg.IfTypeSoftwareLoopback {
					continue
				}
				ip, err := luid.IPInterface(family)
				if err != nil || !ip.Connected {
					continue
				}
				route = transportRoute{name: link.Alias(), metric: uint64(ip.Metric)}
				links[luid] = route
			}
			if route.name == "" {
				continue
			}
			route.prefix = r.DestinationPrefix.Prefix()
			route.metric += uint64(r.Metric)
			out = append(out, route)
		}
	}
	return out, nil
}

func transportInterface(ip netip.Addr) (string, any, error) {
	var index uint32
	var dst windows.Sockaddr
	if ip.Is4() {
		dst = &windows.SockaddrInet4{Addr: ip.As4()}
	} else {
		dst = &windows.SockaddrInet6{Addr: ip.As16()}
	}
	if err := windows.GetBestInterfaceEx(dst, &index); err != nil {
		return "", nil, fmt.Errorf("select transport interface: %w", err)
	}
	inf, err := net.InterfaceByIndex(int(index))
	if err != nil {
		return "", nil, err
	}
	if inf.Flags&net.FlagUp == 0 || inf.Flags&net.FlagLoopback != 0 {
		return "", nil, errors.New("no usable transport interface")
	}
	return "interface", inf.Name, nil
}

type windowsGuard struct {
	probeMu       sync.Mutex
	pendingProbes []wf.RuleID
	deleteRule    func(wf.RuleID) error
	session       *wf.Session
	sublayer      wf.SublayerID
	active        bool
	release       func() error
	verifyActive  func() error
	verifyRemoval func() error
}

func (g *windowsGuard) Close() error {
	g.active = false
	g.verifyActive = nil
	if err := g.release(); err != nil {
		if verifyErr := g.verifyRemoval(); verifyErr != nil {
			return errors.Join(err, verifyErr)
		}
	}
	return nil
}

func guardPresent(s *wf.Session, id wf.SublayerID) (bool, error) {
	layers, err := s.Sublayers()
	if err != nil {
		return false, err
	}
	for _, layer := range layers {
		if layer.ID == id {
			return true, nil
		}
	}
	return false, nil
}

func verifyGuardRemoval(id wf.SublayerID) error {
	probe, err := wf.New(&wf.Options{Name: "ITG Ray", Dynamic: true})
	if err != nil {
		return err
	}
	defer func() { _ = probe.Close() }()
	present, err := guardPresent(probe, id)
	if err != nil {
		return err
	}
	if present {
		return errors.New("TUN filter still present; restart the helper service to release it")
	}
	return nil
}

func openGuard(luid uint64, allowLAN bool, paths ...string) (*windowsGuard, error) {
	if luid == 0 {
		return nil, errors.New("missing Wintun LUID")
	}
	key, err := windows.GenerateGUID()
	if err != nil {
		return nil, err
	}
	s, err := wf.New(&wf.Options{Name: "ITG Ray", Dynamic: true})
	if err != nil {
		return nil, err
	}
	sublayer := wf.SublayerID(key)
	guard := &windowsGuard{
		deleteRule: s.DeleteRule,
		session:    s, sublayer: sublayer,
		release:       sync.OnceValue(s.Close),
		verifyRemoval: func() error { return verifyGuardRemoval(sublayer) },
	}
	if err := installGuard(s, sublayer, luid, allowLAN, paths); err != nil {
		return guard, err
	}
	guard.verifyActive = func() error {
		if err := guard.retryProbes(); err != nil {
			return err
		}
		present, err := guardPresent(s, sublayer)
		if err != nil {
			return err
		}
		if !present {
			return errors.New("TUN filter sublayer missing")
		}
		return nil
	}
	err = guard.verifyActive()
	guard.active = err == nil
	return guard, err
}

func installGuard(s *wf.Session, sublayer wf.SublayerID, luid uint64, allowLAN bool, paths []string) error {
	if err := s.AddSublayer(&wf.Sublayer{ID: sublayer, Name: "ITG Ray", Weight: 0xffff}); err != nil {
		return err
	}
	for _, layer := range []wf.LayerID{wf.LayerALEAuthConnectV4, wf.LayerALEAuthConnectV6} {
		add := func(action wf.Action, weight uint64, conditions ...*wf.Match) error {
			id, err := windows.GenerateGUID()
			if err != nil {
				return err
			}
			return s.AddRule(&wf.Rule{
				ID: wf.RuleID(id), Name: "ITG Ray", Layer: layer, Sublayer: sublayer,
				Action: action, Weight: weight, Conditions: conditions,
			})
		}
		eq := func(field wf.FieldID, value any) *wf.Match {
			return &wf.Match{Field: field, Op: wf.MatchTypeEqual, Value: value}
		}
		if err := add(wf.ActionPermit, 100, &wf.Match{Field: wf.FieldFlags, Op: wf.MatchTypeFlagsAllSet, Value: wf.ConditionFlagIsLoopback}); err != nil {
			return err
		}
		if err := add(wf.ActionPermit, 100, eq(wf.FieldIPLocalInterface, luid)); err != nil {
			return err
		}
		for _, path := range paths {
			id, err := wf.AppID(path)
			if err != nil {
				return err
			}
			if err := add(wf.ActionPermit, 100, eq(wf.FieldALEAppID, id)); err != nil {
				return err
			}
		}
		local, remote := uint16(68), uint16(67)
		if layer == wf.LayerALEAuthConnectV6 {
			local, remote = 546, 547
			for typ := uint16(133); typ <= 137; typ++ {
				if err := add(wf.ActionPermit, 90, eq(wf.FieldIPProtocol, wf.IPProtoICMPV6), eq(wf.FieldIPLocalPort, typ)); err != nil {
					return err
				}
			}
		}
		if err := add(wf.ActionPermit, 90, eq(wf.FieldIPProtocol, wf.IPProtoUDP), eq(wf.FieldIPLocalPort, local), eq(wf.FieldIPRemotePort, remote)); err != nil {
			return err
		}
		if allowLAN {
			if err := add(wf.ActionBlock, 80, eq(wf.FieldIPRemotePort, uint16(53))); err != nil {
				return err
			}
			for _, cidr := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "fc00::/7", "fe80::/10"} {
				if strings.Contains(cidr, ":") != (layer == wf.LayerALEAuthConnectV6) {
					continue
				}
				if err := add(wf.ActionPermit, 60, eq(wf.FieldIPRemoteAddress, netip.MustParsePrefix(cidr))); err != nil {
					return err
				}
			}
		}
		if err := add(wf.ActionBlock, 1); err != nil {
			return err
		}
	}
	return nil
}
