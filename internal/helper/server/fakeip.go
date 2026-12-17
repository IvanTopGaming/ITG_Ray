package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/configgen"
)

const poolBits = 3
const poolCount = 1 << poolBits
const poolDelay = 30 * time.Second

type poolHistory struct {
	Last    int              `json:"last"`
	Expires [poolCount]int64 `json:"expires"`
}

func (p *poolHistory) next(now time.Time) (int, error) {
	if p.Last < 0 || p.Last >= poolCount {
		return 0, errors.New("invalid FakeIP pool history")
	}
	if p.Expires == [poolCount]int64{} {
		p.Last = 0
		p.Expires[p.Last] = now.Add(poolDelay).UnixMilli()
		return p.Last, nil
	}
	p.Expires[p.Last] = now.Add(poolDelay).UnixMilli()
	for i := 1; i < poolCount; i++ {
		slot := (p.Last + i) % poolCount
		if p.Expires[slot] <= now.UnixMilli() {
			p.Last = slot
			return slot, nil
		}
	}
	return 0, fmt.Errorf("all FakeIP pools were used recently; retry in %s", poolDelay)
}

func poolPrefix(cidr string, slot int) string {
	p := netip.MustParsePrefix(cidr)
	bits := p.Bits() + poolBits
	raw := p.Addr().As16()
	offset := 128 - p.Addr().BitLen() + p.Bits()
	for i := range poolBits {
		if slot&(1<<(poolBits-i-1)) != 0 {
			raw[(offset+i)/8] |= 1 << (7 - (offset+i)%8)
		}
	}
	return netip.PrefixFrom(netip.AddrFrom16(raw).Unmap(), bits).String()
}

type poolReservation struct {
	path     string
	previous []byte
}

func (r *poolReservation) releaseUnused() error {
	if r.path == "" {
		return nil
	}
	if r.previous == nil {
		return os.Remove(r.path)
	}
	return config.WriteAtomic(r.path, r.previous, 0o600)
}

func (r *poolReservation) reserve(a *StartChainArgs, path string, now time.Time) error {
	var doc map[string]any
	if err := json.Unmarshal(a.SingboxConfig, &doc); err != nil {
		return err
	}
	dns, _ := doc["dns"].(map[string]any)
	servers, _ := dns["servers"].([]any)
	var pool map[string]any
	for _, s := range servers {
		server, _ := s.(map[string]any)
		if server["type"] == "fakeip" {
			if pool != nil || server["inet4_range"] != configgen.FakeIPv4Range || (server["inet6_range"] != nil && server["inet6_range"] != configgen.FakeIPv6Range) {
				return errors.New("unexpected FakeIP pool")
			}
			pool = server
		}
	}
	if pool == nil {
		return nil
	}
	route, _ := doc["route"].(map[string]any)
	rules, ok := route["rules"].([]any)
	if !ok {
		return errors.New("missing route rules for FakeIP")
	}
	var history poolHistory
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	b, err := root.ReadFile(filepath.Base(path))
	if err == nil {
		if err := json.Unmarshal(b, &history); err != nil {
			return fmt.Errorf("read FakeIP history: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	slot, err := history.next(now)
	if err != nil {
		return err
	}
	pool["inet4_range"] = poolPrefix(configgen.FakeIPv4Range, slot)
	if pool["inet6_range"] != nil {
		pool["inet6_range"] = poolPrefix(configgen.FakeIPv6Range, slot)
	}
	route["rules"] = append([]any{map[string]any{
		"ip_cidr": []string{configgen.FakeIPv4Range, configgen.FakeIPv6Range}, "action": "reject",
	}}, rules...)
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	next, err := json.Marshal(history)
	if err != nil {
		return err
	}
	if err := config.WriteAtomic(path, next, 0o600); err != nil {
		return fmt.Errorf("reserve FakeIP pool: %w", err)
	}
	r.path, r.previous = path, b
	a.SingboxConfig = raw
	return nil
}
