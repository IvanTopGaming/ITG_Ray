package main

import (
	"fmt"

	"github.com/itg-team/itg-ray/internal/bindings"
	"github.com/itg-team/itg-ray/internal/hub"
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
		Use:   "test-latency",
		Short: "TCP-connect probe for every server",
		RunE: func(cmd *cobra.Command, _ []string) error {
			h := hub.New()
			defer h.Close()
			svc := bindings.NewServersService(bindings.ServersDeps{
				ServerStore: server.FileStore{Path: serversPath()}, StoreLock: bindings.NewDataLock(dataDir), Hub: h,
			})
			return svc.TestLatencyContext(commandContext(cmd), "")
		},
	})

	return srv
}
