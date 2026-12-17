//go:build windows

package sysproxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	regPath              = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	journalPath          = `Software\ITG Ray`
	journalName          = "WinInetRestore"
	wininetSettingChange = 39 // INTERNET_OPTION_SETTINGS_CHANGED
	wininetRefresh       = 37 // INTERNET_OPTION_REFRESH
)

// winManager is the Windows Manager backed by HKCU registry values + WinINet.
type winManager struct{}

var proxyMu sync.Mutex

func newManager() Manager { return winManager{} }

type registryStore struct {
	key    registry.Key
	backup registry.Key
}

func (s registryStore) read(name string) (proxyValue, error) {
	_, typ, err := s.key.GetValue(name, nil)
	if errors.Is(err, registry.ErrNotExist) {
		return proxyValue{}, nil
	}
	if err != nil {
		return proxyValue{}, err
	}
	switch typ {
	case registry.DWORD:
		v, actual, err := s.key.GetIntegerValue(name)
		if err != nil {
			return proxyValue{}, err
		}
		if actual != typ || v > math.MaxUint32 {
			return proxyValue{}, fmt.Errorf("registry type changed for %s", name)
		}
		return proxyValue{Type: typ, Number: uint32(v)}, nil
	case registry.SZ, registry.EXPAND_SZ:
		v, actual, err := s.key.GetStringValue(name)
		if err != nil {
			return proxyValue{}, err
		}
		if actual != typ {
			return proxyValue{}, fmt.Errorf("registry type changed for %s", name)
		}
		return proxyValue{Type: typ, Text: v}, nil
	default:
		return proxyValue{}, fmt.Errorf("unsupported registry type %d for %s", typ, name)
	}
}

func (s registryStore) write(name string, v proxyValue) error {
	switch v.Type {
	case 0:
		err := s.key.DeleteValue(name)
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	case registry.DWORD:
		return s.key.SetDWordValue(name, v.Number)
	case registry.SZ:
		return s.key.SetStringValue(name, v.Text)
	case registry.EXPAND_SZ:
		return s.key.SetExpandStringValue(name, v.Text)
	default:
		return fmt.Errorf("unknown restore type for %s", name)
	}
}

func (s registryStore) save(j *proxyJournal) error {
	if j == nil {
		if err := notifyWinInet(); err != nil {
			return fmt.Errorf("notify WinINet after restoring proxy: %w", err)
		}
		err := s.backup.DeleteValue(journalName)
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	b, err := json.Marshal(j)
	if err != nil {
		return err
	}
	return s.backup.SetBinaryValue(journalName, b)
}

func loadProxyJournal(backup registry.Key) (*proxyJournal, error) {
	b, _, err := backup.GetBinaryValue(journalName)
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var j proxyJournal
	if err := json.Unmarshal(b, &j); err != nil {
		return nil, fmt.Errorf("sysproxy restore journal: %w", err)
	}
	return &j, nil
}

func (winManager) CheckApplied() error {
	proxyMu.Lock()
	defer proxyMu.Unlock()
	backup, err := registry.OpenKey(registry.CURRENT_USER, journalPath, registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = backup.Close() }()
	j, err := loadProxyJournal(backup)
	if err != nil {
		return err
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, regPath, registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	return verifyProxy(registryStore{k, backup}, j)
}

func updateProxy(target *[3]proxyValue) error {
	proxyMu.Lock()
	defer proxyMu.Unlock()
	backup, _, err := registry.CreateKey(registry.CURRENT_USER, journalPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = backup.Close() }()
	j, err := loadProxyJournal(backup)
	if err != nil {
		return err
	}
	if j == nil && target == nil {
		return nil
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, regPath, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer func() { _ = k.Close() }()
	store := registryStore{k, backup}
	if target == nil {
		return restoreProxy(store, j)
	}
	if err := setOrResumeProxy(store, j, *target); err != nil {
		return err
	}
	if err := notifyWinInet(); err != nil {
		return fmt.Errorf("%w: %w", ErrNotifyOnly, err)
	}
	return nil
}

func (winManager) Set(s Settings) error {
	if s.Socks == "" && s.HTTP == "" {
		return winManager{}.Clear()
	}
	parts := make([]string, 0, 3)
	if s.Socks != "" {
		parts = append(parts, "socks="+s.Socks)
	}
	if s.HTTP != "" {
		// Windows convention: HTTPS reuses the HTTP entry.
		parts = append(parts, "http="+s.HTTP, "https="+s.HTTP)
	}
	return updateProxy(&[3]proxyValue{
		{Type: registry.SZ, Text: strings.Join(parts, ";")},
		{Type: registry.SZ, Text: "<local>"},
		{Type: registry.DWORD, Number: 1},
	})
}

func (winManager) Clear() error {
	return updateProxy(nil)
}

func (winManager) RestorePending() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, journalPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = k.Close() }()
	_, _, err = k.GetValue(journalName, nil)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// IsSet returns true when ProxyEnable=1 under the standard HKCU Internet
// Settings key. A missing key or value yields (false, nil).
func (winManager) IsSet() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, regPath, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = k.Close() }()
	v, _, err := k.GetIntegerValue("ProxyEnable")
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	return v == 1, err
}

func notifyWinInet() error {
	proc := windows.NewLazySystemDLL("wininet.dll").NewProc("InternetSetOptionW")
	if err := proc.Find(); err != nil {
		return err
	}
	for _, opt := range []uintptr{wininetSettingChange, wininetRefresh} {
		if ok, _, err := proc.Call(0, opt, 0, 0); ok == 0 {
			return fmt.Errorf("InternetSetOptionW(%d): %w", opt, err)
		}
	}
	return nil
}
