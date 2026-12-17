//go:build windows

package bindings

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/client"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"golang.org/x/sys/windows"
)

// defaultCLIPath returns the itgray-cli.exe path resolved alongside the
// running GUI executable. Helper management goes through the CLI rather
// than direct svcmgr calls because:
//
//  1. The CLI has been the canonical Helper-install path since B.5 and
//     has been smoke-verified on the VM repeatedly.
//  2. Shell-out via PowerShell Start-Process -Verb RunAs gives us UAC
//     elevation for free — Wails v2 has no built-in elevation flow,
//     and embedding requireAdministrator in the manifest would force
//     UAC on every launch (wrong for a daily-use VPN client).
//  3. If the user is already admin (e.g., installer-run scenario), the
//     RunAs verb is a no-op — no double UAC prompt.
func defaultCLIPath() string {
	exe, err := os.Executable()
	if err != nil {
		return "itgray-cli.exe"
	}
	dir := filepath.Dir(exe)
	// Wails GUI layout: itgray-cli.exe is a sibling of ITGRay.exe in
	// %ProgramFiles%\ITG Ray\ (or %LOCALAPPDATA%\Programs\ITG Ray\ for
	// per-user installs). Try this first.
	if sibling := filepath.Join(dir, "itgray-cli.exe"); fileExists(sibling) {
		return sibling
	}
	// Electron NSIS layout: bridge runs from
	// %LOCALAPPDATA%\Programs\ITG Ray\resources\bridge\itgray-bridge.exe;
	// cli is bundled at ..\cli\itgray-cli.exe per BUNDLE_LAYOUT in
	// cmd/itgray-electron/src/main/paths.ts.
	if bundled := filepath.Join(dir, "..", "cli", "itgray-cli.exe"); fileExists(bundled) {
		return bundled
	}
	// Fall back to the Wails-style path so elevateCLI returns a clear
	// "not found at <path>" error rather than silently picking something
	// arbitrary from %PATH%.
	return filepath.Join(dir, "itgray-cli.exe")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// elevateCLI runs `itgray-cli.exe <args...>` via PowerShell with the RunAs
// verb. The current GUI process (running as the logged-in user) keeps
// running unprivileged; only the spawned CLI invocation gets the admin
// token. Returns an error if the user dismisses the UAC prompt or the CLI
// exits non-zero.
//
// The PowerShell -Wait flag blocks until the elevated child exits, so the
// frontend's "Working…" indicator stays correct without extra polling.
func elevateCLI(args ...string) error {
	if len(args) != 2 || args[0] != "helper" {
		return fmt.Errorf("invalid helper command")
	}
	install := args[1] == "install" || args[1] == "reinstall"
	if install {
		args = append(args, fmt.Sprintf("--owner-pid=%d", os.Getpid()))
	} else if args[1] != "start" && args[1] != "stop" && args[1] != "restart" {
		return fmt.Errorf("invalid helper operation")
	}
	cliPath := defaultCLIPath()
	if !filepath.IsAbs(cliPath) {
		return fmt.Errorf("cannot locate the installed CLI")
	}
	if _, err := os.Stat(cliPath); err != nil {
		return fmt.Errorf("itgray-cli.exe not found at %s: %w", cliPath, err)
	}

	// `-ErrorAction Stop` + try/catch is required so a UAC dismissal
	// becomes a terminating error and surfaces as a non-zero exit. Without
	// it, Start-Process emits a non-terminating error, $p stays $null, and
	// `exit $p.ExitCode` evaluates to `exit $null` → 0 — Go would see the
	// op as successful and the GUI would never show the inline-error block.
	//
	// The two `OutputEncoding` lines force stdout/stderr to UTF-8 so the
	// localized Windows error message (e.g. Russian under ru-RU locale)
	// reaches Go as valid UTF-8 instead of OEM/CP866 bytes that render as
	// mojibake in the React inline-error block.
	const psCmd = "[Console]::OutputEncoding = [System.Text.Encoding]::UTF8; " +
		"$OutputEncoding = [System.Text.Encoding]::UTF8; " +
		"try { $p = Start-Process -FilePath $env:ITGRAY_CLI -ArgumentList $env:ITGRAY_ARGS " +
		"-Verb RunAs -Wait -PassThru -WindowStyle Hidden -ErrorAction Stop; " +
		"exit $p.ExitCode } " +
		"catch { Write-Host $_.Exception.Message; exit 1 }"
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	psPath := filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
	cmd := &exec.Cmd{
		Path:        psPath,
		Args:        []string{psPath, "-NoProfile", "-NonInteractive", "-Command", psCmd},
		Env:         append(os.Environ(), "ITGRAY_CLI="+cliPath, "ITGRAY_ARGS="+windows.ComposeCommandLine(args)),
		SysProcAttr: &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW},
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("elevated cli %v failed: %w (output: %s)",
			args, err, strings.TrimSpace(string(out)))
	}
	if install {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		c, err := client.Dial(ctx, `\\.\pipe\ITGRay.Helper.v1`)
		if err != nil {
			return fmt.Errorf("installed helper unavailable: %w", err)
		}
		defer func() { _ = c.Close() }()
		if _, err := c.Call(ctx, protocol.OpServiceStatus, nil); err != nil {
			return fmt.Errorf("installed helper denied the initiating user or failed its status check: %w", err)
		}
	}
	return nil
}
