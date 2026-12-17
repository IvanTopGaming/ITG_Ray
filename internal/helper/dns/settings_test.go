package dns

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNRPTRecoveryOnlyAcceptsOwnedWrites(t *testing.T) {
	const owner = "ITGRay-demo"
	values := map[string]any{}
	require.Error(t, verifyNRPT(owner, values))
	for _, step := range []struct {
		name    string
		applied any
		changed any
	}{
		{"ITGRayOwner", owner, "other"},
		{"Version", uint64(1), uint64(2)},
		{"Name", []string{"."}, []string{".", "example.org"}},
		{"GenericDNSServers", "1.1.1.1", "192.0.2.1"},
		{"ConfigOptions", uint64(8), uint64(0)},
	} {
		values[step.name] = step.applied
		require.NoError(t, verifyNRPT(owner, values))
		modified := maps.Clone(values)
		modified[step.name] = step.changed
		require.Error(t, verifyNRPT(owner, modified))
	}
	values["Extra"] = "policy"
	require.Error(t, verifyNRPT(owner, values))
	delete(values, "Extra")
	delete(values, "Version")
	require.Error(t, verifyNRPT(owner, values))
}

func TestDNSRestoreChecksModeAdapterAndOwnership(t *testing.T) {
	static := Settings{InterfaceGUID: "demo", Addresses: []string{"192.0.2.1", "192.0.2.2"}}
	dhcp := Settings{InterfaceGUID: "demo", DHCP: true}
	_, err := dhcp.shouldRestore(static)
	require.Error(t, err)
	require.False(t, static.matches(dhcp))
	require.False(t, dhcp.matches(static))
	for _, pair := range [][2]Settings{{dhcp, static}, {static, dhcp}} {
		saved := pair[0].WithTarget(pair[1])
		ok, err := saved.shouldRestore(pair[1])
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = saved.shouldRestore(pair[0])
		require.NoError(t, err)
		require.False(t, ok)
		_, err = saved.shouldRestore(Settings{InterfaceGUID: "other"})
		require.Error(t, err)
		_, err = saved.shouldRestore(Settings{InterfaceGUID: "demo", Addresses: []string{"192.0.2.3"}})
		require.Error(t, err)
	}
	static.Addresses[1] = "invalid"
	_, err = static.nameservers()
	require.Error(t, err)
	static.DHCP = true
	raw, err := static.nameservers()
	require.NoError(t, err)
	require.Empty(t, raw)
}
