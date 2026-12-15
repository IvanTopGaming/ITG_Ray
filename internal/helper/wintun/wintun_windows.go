//go:build windows

// Package wintun is a thin wrapper around the wintun.dll driver. The DLL is
// loaded from the same directory as the running executable; the build script
// (scripts/build-windows.sh) places third_party/wintun/wintun.dll there.
package wintun

import (
	"crypto/md5" //nolint:gosec // deterministic GUID, not a security hash
	"encoding/binary"
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
	"golang.zx2c4.com/wintun"
)

const tunnelType = "sing-tun"

// Adapter is one WinTUN adapter — created by Helper, used by sing-box via
// interface name attach.
type Adapter struct {
	a *wintun.Adapter
}

func adapterGUID(name string) *windows.GUID {
	sum := md5.Sum([]byte("wintun" + name))
	return &windows.GUID{
		Data1: binary.LittleEndian.Uint32(sum[0:4]),
		Data2: binary.LittleEndian.Uint16(sum[4:6]),
		Data3: binary.LittleEndian.Uint16(sum[6:8]),
		Data4: [8]byte{sum[8], sum[9], sum[10], sum[11], sum[12], sum[13], sum[14], sum[15]},
	}
}

// Create allocates (or adopts) the WinTUN adapter sing-box attaches to by
// interface name. The GUID matches sing-tun's device-name derivation so
// sing-box opens this adapter instead of creating a second one.
func Create(name string) (*Adapter, error) {
	a, err := wintun.CreateAdapter(name, tunnelType, adapterGUID(name))
	if err != nil {
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, windows.ERROR_OBJECT_ALREADY_EXISTS) {
			return nil, fmt.Errorf("wintun.CreateAdapter: %w", err)
		}
		a, err = wintun.OpenAdapter(name)
		if err != nil {
			return nil, fmt.Errorf("wintun.OpenAdapter: %w", err)
		}
	}
	return &Adapter{a: a}, nil
}

// Close removes the adapter from the system. Idempotent.
func (a *Adapter) Close() error {
	if a == nil || a.a == nil {
		return nil
	}
	err := a.a.Close()
	a.a = nil
	return err
}

// LUID returns the adapter's locally-unique identifier; route APIs consume
// this to scope additions to the right adapter.
func (a *Adapter) LUID() uint64 {
	if a == nil || a.a == nil {
		return 0
	}
	return a.a.LUID()
}
