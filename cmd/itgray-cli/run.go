package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/itg-team/itg-ray/internal/chainctl"
	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/connectplan"
	"github.com/itg-team/itg-ray/internal/core"
	"github.com/itg-team/itg-ray/internal/geo"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/refresh"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
	"github.com/spf13/cobra"
)

// startRefreshDriver spawns the refresh.Driver as a background goroutine
// using a child context derived from parent. The returned cleanup function
// cancels the child ctx and blocks until the driver returns. Caller must
// `defer cleanup()` so cancellation runs before parent ctx unwinds.
func startRefreshDriver(parent context.Context) func() {
	h := hub.New()
	d := refresh.NewDriver(refresh.Config{
		DataDir:      dataDir,
		ApplyRouting: cliRules(h).ApplyProviderRouting,
		ResolveInput: subscription.NewInputResolver(dataDir, Version),
		Subs:         &subscription.FileStore{Path: subsPath()},
		ServersPath:  serversPath(),
		Log:          slog.Default(),
	})
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Run(ctx)
	}()
	return func() {
		cancel()
		<-done
		h.Close()
	}
}

func newRunCmd() *cobra.Command {
	var serverID string
	var socksPort, xrayPort int
	var useHelper bool
	var tunName, tunIPv4 string
	cmd := &cobra.Command{
		Use:   "run",
		Short: "start sing-box + xray chain pointing at the given server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			path := filepath.Join(dataDir, "config.json")
			mode := chainctl.ModeSysProxy
			if useHelper {
				mode = chainctl.ModeTUN
			}
			builder := connectplan.Builder{
				DataDir: dataDir, ConfigPath: path, Geo: geo.NewManager(dataDir, nil),
				TunName: tunName, XrayPort: xrayPort, Clash: useHelper,
				Override: func(n *config.Network) {
					if cmd.Flags().Changed("socks-port") {
						n.SysProxy.SOCKSPort = socksPort
					}
					if cmd.Flags().Changed("tun-ipv4") {
						n.TUN.IPv4CIDR = tunIPv4
					}
				},
			}
			plan, err := builder.Prepare(ctx, &server.Server{ID: serverID}, mode)
			if err != nil {
				return err
			}
			if useHelper {
				return runHelper(ctx, plan.Singbox, plan.Xray, tunName, chainctl.SessionOptions{
					ProbeTargets: plan.ProbeTargets,
					ServerID:     serverID, AllowLAN: plan.Network.AllowLAN, KillSwitch: plan.KillSwitch.Enabled, Revision: plan.Revision, PeerDomains: plan.PeerDomains,
				})
			}
			mgr := core.NewManager()
			if err := mgr.Start(ctx, plan.Singbox, plan.Xray); err != nil {
				return err
			}
			stopRefresh := startRefreshDriver(ctx)
			defer stopRefresh()
			fmt.Fprintf(os.Stderr, "SOCKS5 inbound listening on 127.0.0.1:%d — Ctrl+C to stop\n", plan.Network.SysProxy.SOCKSPort)
			<-ctx.Done()
			return mgr.Stop()
		},
	}
	cmd.Flags().StringVar(&serverID, "server", "", "server id (from `server list`)")
	cmd.Flags().IntVar(&socksPort, "socks-port", 1080, "override the configured local SOCKS5 inbound port")
	cmd.Flags().IntVar(&xrayPort, "xray-port", connectplan.DefaultXrayPort, "internal xray SOCKS inbound port")
	cmd.Flags().BoolVar(&useHelper, "use-helper", false, "use the Helper service to attach a WinTUN adapter (TUN mode)")
	cmd.Flags().StringVar(&tunName, "tun-name", connectplan.DefaultTunName, "TUN adapter name (TUN mode)")
	cmd.Flags().StringVar(&tunIPv4, "tun-ipv4", config.Defaults().Network.TUN.IPv4CIDR, "TUN IPv4 CIDR (TUN mode)")
	_ = cmd.MarkFlagRequired("server")
	return cmd
}

func watchHelper(ctx context.Context, h chainctl.HelperClient, interval time.Duration, guardRequested bool) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var failed error
	disconnect := func() error {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return errors.Join(failed, h.StopChain(cleanup))
	}
	for {
		select {
		case <-ctx.Done():
			return disconnect()
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 4*time.Second)
			st, err := h.ServiceStatus(check)
			cancel()
			if ctx.Err() != nil {
				continue
			}
			if err != nil {
				if failed == nil {
					failed = fmt.Errorf("helper status unavailable: %w", err)
					fmt.Fprintln(os.Stderr, failed, "— Ctrl+C to disconnect.")
				}
				continue
			}
			if st.Running {
				if guardRequested && !st.GuardActive {
					if failed == nil {
						failed = errors.New("helper could not confirm network protection")
						fmt.Fprintln(os.Stderr, failed, "— Ctrl+C to disconnect.")
					}
					continue
				}
				failed = nil
				continue
			}
			failed = errors.New("helper chain stopped unexpectedly")
			if st.GuardActive {
				fmt.Fprintln(os.Stderr, failed, "— network protection remains active. Ctrl+C to disconnect.")
				ticker.Stop()
				continue
			}
			if st.CleanupPending {
				if guardRequested {
					fmt.Fprintln(os.Stderr, failed, "— network protection unconfirmed. Ctrl+C to disconnect.")
					ticker.Stop()
					continue
				}
				return disconnect()
			}
			return failed
		}
	}
}
