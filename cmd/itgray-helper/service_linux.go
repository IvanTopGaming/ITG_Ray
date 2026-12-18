//go:build linux

package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/itg-team/itg-ray/internal/helper/protocol"
	"github.com/itg-team/itg-ray/internal/helper/server"
)

const (
	socketPath = "/run/itgray-helper.sock"
	installDir = "/usr/local/lib/itgray"
	unitDir    = "/etc/systemd/system"
)

func runService() error {
	uid, err := strconv.ParseUint(os.Getenv("ITGRAY_ALLOW_UID"), 10, 32)
	if err != nil {
		return fmt.Errorf("ITGRAY_ALLOW_UID must be set to the owning uid: %w", err)
	}
	d := buildDispatcher()
	if err := server.RecoverLinuxPolicy(); err != nil {
		return fmt.Errorf("recover TUN policy: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sig
		cancel()
	}()

	err = server.Listen(ctx, socketPath, d, uint32(uid))
	cancel()
	if stopErr := server.StopActiveChain(); stopErr != nil {
		return fmt.Errorf("stop chain: %w", stopErr)
	}
	return err
}

func buildDispatcher() *server.Dispatcher {
	d := server.NewDispatcher()
	d.Register(protocol.OpServiceStatus, server.NewServiceStatusHandler(Version, time.Now()))
	d.Register(protocol.OpStartChain, server.NewStartChainHandler())
	d.Register(protocol.OpProbeLatency, server.ProbeLatency)
	d.Register(protocol.OpStopChain, server.NewStopChainHandler())
	d.Register(protocol.OpReadLogs, server.NewReadLogsHandler())
	return d
}
