//go:build windows

package supervisor

import (
	"math"
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

var allocConsole = windows.NewLazySystemDLL("kernel32.dll").NewProc("AllocConsole")

func platformSysProcAttr() *syscall.SysProcAttr {
	_, _, _ = allocConsole.Call()
	return &syscall.SysProcAttr{CreationFlags: windows.CREATE_NEW_PROCESS_GROUP}
}

func signalStop(p *os.Process) error {
	if p.Pid <= 0 || p.Pid > math.MaxUint32 {
		return os.ErrProcessDone
	}
	return windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(p.Pid))
}
