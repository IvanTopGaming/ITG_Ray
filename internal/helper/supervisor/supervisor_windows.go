//go:build windows

package supervisor

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

var allocConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole")

func platformSysProcAttr() *syscall.SysProcAttr {
	allocConsole.Call()
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

func signalStop(p *os.Process) error {
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(p.Pid))
}
