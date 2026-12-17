package undo

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/itg-team/itg-ray/internal/helper/dns"
	"github.com/itg-team/itg-ray/internal/helper/route"
	"github.com/stretchr/testify/require"
)

func TestRecoverRetainsFailedOperationsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "undo.json")
	j := Journal{NRPTName: "ITGRay-owned", Routes: []route.Entry{{DestCIDR: "0.0.0.0/0"}},
		DNSPrior: []dns.Settings{{InterfaceAlias: "ok"}, {InterfaceAlias: "pending"}}}
	require.NoError(t, Save(path, j))
	fail := errors.New("unavailable")
	require.ErrorIs(t, Recover(path, func(string) error { return fail }, func(s dns.Settings) error {
		if s.InterfaceAlias == "pending" {
			return fail
		}
		return nil
	}), fail)
	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, Journal{NRPTName: j.NRPTName, DNSPrior: j.DNSPrior[1:]}, got)
	require.NoError(t, Recover(path, func(name string) error {
		require.Equal(t, j.NRPTName, name)
		return nil
	}, func(s dns.Settings) error {
		require.Equal(t, "pending", s.InterfaceAlias)
		return nil
	}))
	got, err = Load(path)
	require.NoError(t, err)
	require.Empty(t, got)
}

func TestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "undo.json")
	in := Journal{
		TunName: "ITGRay-TUN",
		Routes: []route.Entry{
			{DestCIDR: "0.0.0.0/0", NextHop: "198.18.0.2", InterfaceLUID: 99, Metric: 0},
		},
		DNSPrior: []dns.Settings{
			{InterfaceAlias: "Ethernet", Addresses: []string{"192.168.1.1"}},
		},
	}
	require.NoError(t, Save(path, in))
	got, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, in, got)
}

func TestLoadMissingReturnsZero(t *testing.T) {
	got, err := Load(filepath.Join(t.TempDir(), "absent.json"))
	require.NoError(t, err)
	require.Empty(t, got.TunName)
	require.Empty(t, got.Routes)
	require.Empty(t, got.DNSPrior)
}

func TestStandaloneDNSJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "undo.json")
	target := dns.Settings{InterfaceAlias: "demo", InterfaceGUID: "guid", Addresses: []string{"192.0.2.1"}}
	prior := dns.Settings{InterfaceAlias: "demo", InterfaceGUID: "guid", DHCP: true}.WithTarget(target)
	setErr, restoreErr := errors.New("set"), errors.New("restore")
	set := func(s dns.Settings) error {
		require.Equal(t, target, s)
		require.Error(t, RequireClean(path))
		return setErr
	}
	restore := func(s dns.Settings) error {
		require.Equal(t, prior, s)
		return restoreErr
	}
	err := ApplyDNS(path, prior, target, set, restore)
	require.ErrorIs(t, err, setErr)
	require.ErrorIs(t, err, restoreErr)
	require.Error(t, RequireClean(path))
	require.Error(t, RestoreDNS(path, "other", restore))
	restoreErr = nil
	require.NoError(t, RestoreDNS(path, "demo", restore))
	require.NoError(t, RequireClean(path))
	require.ErrorIs(t, ApplyDNS(path, prior, target, set, restore), setErr)
	require.NoError(t, RequireClean(path))
	setErr = nil
	require.NoError(t, ApplyDNS(path, prior, target, set, restore))
	require.Error(t, RequireClean(path))
	require.NoError(t, Recover(path, nil, restore))
	require.NoError(t, RequireClean(path))
}

func TestClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "undo.json")
	require.NoError(t, Save(path, Journal{TunName: "x"}))
	require.NoError(t, Clear(path))
	got, err := Load(path)
	require.NoError(t, err)
	require.Empty(t, got.TunName)
}
