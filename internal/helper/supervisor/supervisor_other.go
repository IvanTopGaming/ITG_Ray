//go:build !windows

package supervisor

import (
	"os"
	"syscall"
)

func platformSysProcAttr() *syscall.SysProcAttr { return nil }

func signalStop(p *os.Process) error { return p.Signal(os.Interrupt) }
