package main

import (
	"fmt"

	"github.com/itg-team/itg-ray/internal/bindings"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/latency"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/spf13/cobra"
)

func newServerCmd() *cobra.Command {
	srv := &cobra.Command{Use: "server", Short: "manage servers"}

	srv.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "list all known servers (sorted by name)",
		RunE: func(*cobra.Command, []string) error {
			all, err := server.Load(serversPath())
			if err != nil {
				return err
			}
			for i := range all {
				lat := "-"
				if all[i].LatencyMS != nil {
					lat = fmt.Sprintf("%dms", *all[i].LatencyMS)
				}
				fmt.Printf("%s\t%s\t%s:%d\t%s\n", all[i].ID, all[i].Name, all[i].Vless.Address, all[i].Vless.Port, lat)
			}
			return nil
		},
	})

	srv.AddCommand(&cobra.Command{
		Use:   "test-latency [id]",
		Short: "Probe one server or all directly, exposing your real IP even with TUN enabled",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] == "" {
				return fmt.Errorf("server ID cannot be empty")
			}
			return cobra.MaximumNArgs(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var id string
			if len(args) > 0 {
				id = args[0]
			}
			h := hub.New()
			defer h.Close()
			events := h.Subscribe(2)
			svc := bindings.NewServersService(bindings.ServersDeps{
				HelperAddress: latency.HelperAddress(),
				ServerStore:   server.FileStore{Path: serversPath()}, StoreLock: bindings.NewDataLock(dataDir), Hub: h,
			})
			if err := svc.TestLatencyContext(commandContext(cmd), id); err != nil {
				return err
			}
			select {
			case event := <-events:
				results, _ := event.Payload["results"].([]map[string]any)
				for _, r := range results {
					if r["unavailable"] == true {
						return latency.ErrUnavailable
					}
				}
			default:
			}
			return nil
		},
	})

	return srv
}
