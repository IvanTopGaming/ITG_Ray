//go:build linux

package sysopen

import (
	"log/slog"
	"os/exec"
	"path/filepath"
)

// Dir opens path in the user's file manager via xdg-open.
func Dir(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	cmd := exec.Command("xdg-open")
	cmd.Args = append(cmd.Args, absolute)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			slog.Warn("xdg-open failed", "err", err)
		}
	}()
	return nil
}
