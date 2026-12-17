package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/helper/client"
)

const helperPipe = `\\.\pipe\ITGRay.Helper.v1`

func runHelper(ctx context.Context, sb, xr []byte, tunName string, opts chainctl.SessionOptions) error {
	dial, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, err := client.Dial(dial, helperPipe)
	cancel()
	if err != nil {
		return fmt.Errorf("dial helper pipe: %w", err)
	}
	defer func() { _ = c.Close() }()
	adapter := chainctl.NewHelperAdapter(c, tunName)
	if err := adapter.StartChain(ctx, sb, xr, chainctl.ModeTUN, opts); err != nil {
		return fmt.Errorf("helper session: %w", err)
	}
	stopRefresh := startRefreshDriver(ctx)
	defer stopRefresh()
	fmt.Fprintln(os.Stderr, "TUN-mode VPN is up via helper. Ctrl+C to stop.")
	return watchHelper(ctx, adapter, time.Second, opts.KillSwitch)
}
