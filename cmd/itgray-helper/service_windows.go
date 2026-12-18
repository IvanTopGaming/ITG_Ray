//go:build windows

package main

import (
	"context"
	"fmt"
	"log/slog"
	goruntime "runtime"
	"time"
	"unsafe"

	"github.com/itg-team/itg-ray/internal/helper/dns"
	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/helper/runtime"
	"github.com/itg-team/itg-ray/internal/helper/server"
	"github.com/itg-team/itg-ray/internal/helper/undo"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

const serviceName = "ITGRayHelper"

type handler struct {
	dispatcher *server.Dispatcher
	startedAt  time.Time
}

func bindCoresToServiceLifetime() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	var pin goruntime.Pinner
	pin.Pin(&limits)
	defer pin.Unpin()
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err == nil {
		err = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	}
	if err != nil {
		_ = windows.CloseHandle(job)
	}
	return err
}

func runService() error {
	isService, err := svc.IsWindowsService()
	if err != nil {
		return fmt.Errorf("svc.IsWindowsService: %w", err)
	}
	if err := bindCoresToServiceLifetime(); err != nil {
		return fmt.Errorf("create helper process job: %w", err)
	}
	h := &handler{
		dispatcher: buildDispatcher(),
		startedAt:  time.Now(),
	}
	if !isService {
		// Interactive: spin up the dispatcher anyway so the developer can
		// `itgray-cli helper status` against a manually-launched binary.
		fmt.Println("itgray-helper " + Version + " (interactive run)")
		return runInteractive(h)
	}
	return svc.Run(serviceName, h)
}

// Execute satisfies svc.Handler. Loops on SCM control requests; the actual
// pipe listener runs in runListener (Phase B5 wires the listener; for B4 we
// only handle SCM control).
//
//nolint:gocritic // Return signature (bool, uint32) is dictated by svc.Handler; cannot be renamed.
func (h *handler) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	s <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Replay any leftover undo journal from a prior crashed session before
	// the listener begins accepting requests.
	if err := recoverFromUndo(); err != nil {
		slog.Error("network recovery incomplete", "err", err)
		return false, 1
	}

	listenerErr := make(chan error, 1)
	go func() { listenerErr <- runListener(ctx, h.dispatcher) }()

	s <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				s <- svc.Status{State: svc.StopPending}
				cancel()
				if err := server.StopActiveChain(); err != nil {
					slog.Warn("helper: chain teardown reported partial errors during SCM stop",
						slog.String("err", err.Error()))
				}
				if err := <-listenerErr; err != nil {
					slog.Error("helper: listener shutdown failed", "err", err)
					return false, 1
				}
				return false, 0
			default:
				slog.Warn("helper: unexpected SCM control", slog.Int("cmd", int(c.Cmd)))
			}
		case err := <-listenerErr:
			cancel()
			if stopErr := server.StopActiveChain(); stopErr != nil {
				slog.Error("network cleanup incomplete", "err", stopErr)
			}
			slog.Error("helper: listener exited", slog.String("err", fmt.Sprintf("%v", err)))
			return false, 1
		}
	}
}

func runInteractive(h *handler) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Same crash-recovery sweep as the SCM path so manual debug runs also
	// repair host state if a prior session left an undo journal behind.
	if err := recoverFromUndo(); err != nil {
		return fmt.Errorf("network recovery incomplete: %w", err)
	}
	err := runListener(ctx, h.dispatcher)
	cancel()
	if stopErr := server.StopActiveChain(); stopErr != nil {
		return fmt.Errorf("network cleanup incomplete: %w", stopErr)
	}
	return err
}

func buildDispatcher() *server.Dispatcher {
	d := server.NewDispatcher()
	d.Register(protocol.OpServiceStatus, server.NewServiceStatusHandler(Version, time.Now()))
	d.Register(protocol.OpTunCreate, server.NewTunCreateHandler())
	d.Register(protocol.OpTunDestroy, server.NewTunDestroyHandler())
	d.Register(protocol.OpDnsRestore, server.NewDnsRestoreHandler())
	d.Register(protocol.OpDnsSet, server.NewDnsSetHandler())
	d.Register(protocol.OpRouteAdd, server.NewRouteAddHandler())
	d.Register(protocol.OpRouteRemove, server.NewRouteRemoveHandler())
	d.Register(protocol.OpRouteSnapshot, server.NewRouteSnapshotHandler())
	d.Register(protocol.OpStartChain, server.NewStartChainHandler())
	d.Register(protocol.OpProbeLatency, server.ProbeLatency)
	d.Register(protocol.OpStopChain, server.NewStopChainHandler())
	d.Register(protocol.OpReadLogs, server.NewReadLogsHandler())
	return d
}

// runListener is the per-connection dispatcher loop.
func runListener(ctx context.Context, d *server.Dispatcher) error {
	return server.Listen(ctx, PipeName, d)
}

// recoverFromUndo replays the undo journal on Helper startup. Idempotent —
// safe to call when no journal exists. The path matches undoPath() in
// chain_windows.go (%ProgramData%\ITG Ray\Helper\undo.json).
func recoverFromUndo() error {
	return undo.Recover(runtime.ConfigPath("..\\undo.json"), dns.RemoveNrptRule, dns.Restore)
}
