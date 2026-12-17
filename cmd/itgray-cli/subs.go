package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/itg-team/itg-ray/internal/bindings"
	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/logging"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/itg-team/itg-ray/internal/server"
	"github.com/itg-team/itg-ray/internal/subscription"
	"github.com/spf13/cobra"
)

func subsPath() string    { return filepath.Join(dataDir, "subscriptions.json") }
func serversPath() string { return filepath.Join(dataDir, "servers.json") }

func subsStore() *subscription.FileStore {
	return &subscription.FileStore{Path: subsPath()}
}

func cliRules(h *hub.Hub) *bindings.RulesService {
	return bindings.NewRulesService(bindings.RulesDeps{Store: rules.NewStore(dataDir), Hub: h, ServersPath: serversPath()})
}

func cliSubs(h *hub.Hub) *bindings.SubsService {
	return bindings.NewSubsService(bindings.SubsDeps{
		SubStore: subsStore(), ServerStore: server.FileStore{Path: serversPath()}, StoreLock: bindings.NewDataLock(dataDir),
		Hub: h, ApplyRouting: cliRules(h).ApplyProviderRouting, ResolveInput: subscription.NewInputResolver(dataDir, Version),
	})
}

func commandContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

func newSubCmd() *cobra.Command {
	sub := &cobra.Command{Use: "sub", Short: "manage subscriptions"}

	addCmd := &cobra.Command{
		Use:   "add [url]",
		Short: "add a subscription URL",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ua, _ := cmd.Flags().GetString("ua")
			release, err := datastore.Acquire(commandContext(cmd), dataDir)
			if err != nil {
				return err
			}
			defer release()
			st := subsStore()
			subs, err := st.Load()
			if err != nil {
				return err
			}
			id := "s" + rand.Text()
			subs = append(subs, subscription.Stored{
				ID: id, Name: subscription.NameFromURL(args[0]), URL: args[0], UserAgent: ua,
			})
			if err := st.Save(subs); err != nil {
				return err
			}
			fmt.Println(id)
			return nil
		},
	}
	addCmd.Flags().String("ua", "", "User-Agent override")

	listCmd := &cobra.Command{
		Use:   "list",
		Short: "list subscriptions (id, name, last sync, status, url)",
		RunE: func(*cobra.Command, []string) error {
			subs, err := subsStore().Load()
			if err != nil {
				return err
			}
			now := time.Now()
			for _, s := range subs {
				lastSync := "-"
				if !s.LastSyncAt.IsZero() {
					lastSync = humanRelative(now.Sub(s.LastSyncAt))
				}
				status := s.LastStatus
				if status == "" {
					status = "-"
				}
				fmt.Printf("%s\t%s\t%s\t%s\t%s\n", s.ID, s.DisplayName(), lastSync, status, s.URL)
			}
			return nil
		},
	}

	removeCmd := &cobra.Command{
		Use:   "remove [id]",
		Short: "remove a subscription by id",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			h := hub.New()
			defer h.Close()
			return cliSubs(h).Remove(args[0])
		},
	}

	syncCmd := &cobra.Command{
		Use:   "sync",
		Short: "fetch and merge all subscriptions now",
		RunE: func(cmd *cobra.Command, _ []string) error {
			h := hub.New()
			defer h.Close()
			svc := cliSubs(h)
			st := subsStore()
			subs, err := st.Load()
			if err != nil {
				return err
			}
			var failed []error
			for _, s := range subs {
				if err := svc.SyncOneContext(commandContext(cmd), s.ID); err != nil {
					fmt.Printf("%s\tERROR: %s\n", s.ID, logging.RedactError(err))
					failed = append(failed, fmt.Errorf("subscription %s failed", s.ID))
					continue
				}
				fmt.Printf("%s\tok\n", s.ID)
			}
			return errors.Join(failed...)
		},
	}

	sub.AddCommand(addCmd, listCmd, removeCmd, syncCmd)
	return sub
}

// humanRelative renders a duration like "12s ago", "5m ago", "3h ago", "2d ago".
// Negative durations are treated as 0.
func humanRelative(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
