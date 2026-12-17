package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/supervisor"
)

func bindTransports(raw json.RawMessage, bind func(netip.Addr) (string, any, error)) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	outbounds, _ := doc["outbounds"].([]any)
	if len(outbounds) == 0 {
		return nil, errors.New("missing Xray outbounds")
	}
	for _, entry := range outbounds {
		out, _ := entry.(map[string]any)
		settings, _ := out["settings"].(map[string]any)
		servers, _ := settings["vnext"].([]any)
		if out["protocol"] != "vless" || len(servers) != 1 {
			return nil, errors.New("expected one VLESS endpoint per outbound")
		}
		server, _ := servers[0].(map[string]any)
		host, _ := server["address"].(string)
		ip, err := netip.ParseAddr(host)
		if err != nil || ip.Zone() != "" {
			return nil, errors.New("TUN requires a resolved transport address")
		}
		key, value, err := bind(ip.Unmap())
		if err != nil {
			return nil, err
		}
		stream, _ := out["streamSettings"].(map[string]any)
		if stream == nil {
			stream = make(map[string]any)
			out["streamSettings"] = stream
		}
		options, _ := stream["sockopt"].(map[string]any)
		if options == nil {
			options = make(map[string]any)
			stream["sockopt"] = options
		}
		options[key] = value
	}
	return json.Marshal(doc)
}

type chainListener struct {
	name string
	port int
	udp  bool
}

func chainListeners(args *StartChainArgs) ([]chainListener, error) {
	var s struct {
		Experimental struct {
			ClashAPI struct {
				Listen string `json:"external_controller"`
			} `json:"clash_api"`
		} `json:"experimental"`
		Inbounds []struct {
			Type string `json:"type"`
			Port int    `json:"listen_port"`
		} `json:"inbounds"`
	}
	var x struct {
		Inbounds []struct {
			Protocol string `json:"protocol"`
			Port     int    `json:"port"`
			Settings struct {
				UDP bool `json:"udp"`
			} `json:"settings"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(args.SingboxConfig, &s); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(args.XrayConfig, &x); err != nil {
		return nil, err
	}
	var ports []chainListener
	for _, inbound := range x.Inbounds {
		ports = append(ports, chainListener{"Xray " + inbound.Protocol, inbound.Port, inbound.Settings.UDP})
	}
	for _, inbound := range s.Inbounds {
		if inbound.Type != "tun" {
			ports = append(ports, chainListener{"sing-box " + inbound.Type, inbound.Port, inbound.Type == "mixed" || inbound.Type == "socks"})
		}
	}
	if listen := s.Experimental.ClashAPI.Listen; listen != "" {
		_, port, err := net.SplitHostPort(listen)
		if err != nil {
			return nil, err
		}
		n, err := strconv.Atoi(port)
		if err != nil {
			return nil, err
		}
		ports = append(ports, chainListener{"Clash API", n, false})
	}
	seen := map[int]string{}
	for _, l := range ports {
		if l.port < 1 || l.port > 65535 {
			return nil, fmt.Errorf("%s: invalid port %d", l.name, l.port)
		}
		if other, ok := seen[l.port]; ok {
			return nil, fmt.Errorf("port %d used by both %s and %s", l.port, other, l.name)
		}
		seen[l.port] = l.name
	}
	return ports, nil
}

func checkListeners(ctx context.Context, args *StartChainArgs) error {
	ports, err := chainListeners(args)
	if err != nil {
		return err
	}
	var lc net.ListenConfig
	for _, l := range ports {
		if err := ctx.Err(); err != nil {
			return err
		}
		address := "127.0.0.1:" + strconv.Itoa(l.port)
		tcp, err := lc.Listen(ctx, "tcp4", address)
		if err != nil {
			return fmt.Errorf("%s: TCP port %d unavailable: %w", l.name, l.port, err)
		}
		if err := tcp.Close(); err != nil {
			return err
		}
		if l.udp {
			udp, err := lc.ListenPacket(ctx, "udp4", address)
			if err != nil {
				return fmt.Errorf("%s: UDP port %d unavailable: %w", l.name, l.port, err)
			}
			if err := udp.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

func awaitChain(ctx context.Context, sb, xr *supervisor.Child, args *StartChainArgs) error {
	ports, err := chainListeners(args)
	if err != nil {
		return err
	}
	if len(ports) == 0 {
		return errors.New("missing local chain listeners")
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	d := net.Dialer{Timeout: 150 * time.Millisecond}
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("local chain readiness: %w", ctx.Err())
		case <-sb.Done():
			return errors.New("sing-box exited during startup")
		case <-xr.Done():
			return errors.New("Xray exited during startup")
		case <-ticker.C:
		}
		if args.Mode == "tun" {
			link, err := net.InterfaceByName(args.TunName)
			if err != nil || link.Flags&net.FlagUp == 0 {
				continue
			}
		}
		for len(ports) > 0 {
			c, err := d.DialContext(ctx, "tcp4", "127.0.0.1:"+strconv.Itoa(ports[0].port))
			if err != nil {
				break
			}
			_ = c.Close()
			ports = ports[1:]
		}
		if len(ports) == 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-sb.Done():
				return errors.New("sing-box exited during readiness check")
			case <-xr.Done():
				return errors.New("Xray exited during readiness check")
			case <-ticker.C:
				return nil
			}
		}
	}
}
