//go:build windows

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func helperOwnerSID(pid uint32) (string, error) {
	tok := windows.GetCurrentProcessToken()
	if pid != 0 {
		proc, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			return "", err
		}
		defer func() { _ = windows.CloseHandle(proc) }()
		var current, owner uint32
		if err := windows.ProcessIdToSessionId(windows.GetCurrentProcessId(), &current); err != nil {
			return "", err
		}
		if err := windows.ProcessIdToSessionId(pid, &owner); err != nil {
			return "", err
		}
		if current != owner {
			return "", fmt.Errorf("initiating bridge is in a different Windows session")
		}
		var buf [32768]uint16
		n := uint32(len(buf))
		if err := windows.QueryFullProcessImageName(proc, 0, &buf[0], &n); err != nil {
			return "", err
		}
		bridge, err := os.Stat(windows.UTF16ToString(buf[:n]))
		if err != nil {
			return "", err
		}
		exe, err := os.Executable()
		if err != nil {
			return "", err
		}
		dir := filepath.Dir(exe)
		match := false
		for _, p := range []string{filepath.Join(dir, "itgray-bridge.exe"), filepath.Join(dir, "..", "bridge", "itgray-bridge.exe")} {
			if info, err := os.Stat(p); err == nil && os.SameFile(info, bridge) {
				match = true
				break
			}
		}
		if !match {
			return "", fmt.Errorf("helper owner must be the bridge installed with this CLI")
		}
		if err := windows.OpenProcessToken(proc, windows.TOKEN_QUERY, &tok); err != nil {
			return "", err
		}
		defer func() { _ = tok.Close() }()
	}
	user, err := tok.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("token user: %w", err)
	}
	return user.User.Sid.String(), nil
}
