package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/spf13/cobra"
)

func loadRules() (rules.Model, error) {
	return rules.NewStore(dataDir).Load()
}

func saveRules(m rules.Model) error {
	return rules.NewStore(dataDir).Save(m)
}

func newRuleCmd() *cobra.Command {
	r := &cobra.Command{Use: "rule", Short: "manage routing rules"}

	add := &cobra.Command{
		Use:   "add",
		Short: "add a rule to the 'user' group",
		RunE: func(cmd *cobra.Command, _ []string) error {
			name, _ := cmd.Flags().GetString("name")
			action, _ := cmd.Flags().GetString("action")
			procs, _ := cmd.Flags().GetStringSlice("process")
			doms, _ := cmd.Flags().GetStringSlice("domain-suffix")
			cidrs, _ := cmd.Flags().GetStringSlice("ip-cidr")

			nr := rules.Rule{
				ID:      fmt.Sprintf("r%d", time.Now().UnixNano()),
				Name:    name,
				Enabled: true,
				Action:  rules.Action(action),
				Conditions: rules.Conditions{
					Processes: procs,
					IPCIDRs:   cidrs,
				},
			}
			for _, d := range doms {
				nr.Conditions.Domains = append(nr.Conditions.Domains, rules.DomainMatcher{Kind: "suffix", Value: d})
			}
			if err := nr.Validate(); err != nil {
				return err
			}

			release, err := datastore.Acquire(commandContext(cmd), dataDir)
			if err != nil {
				return err
			}
			defer release()
			m, err := loadRules()
			if err != nil {
				return err
			}
			for i := range m.Groups {
				if m.Groups[i].ID == "user" && !m.Groups[i].Locked && !m.Groups[i].FromSource() {
					m.Groups[i].Rules = append(m.Groups[i].Rules, nr)
					if err := saveRules(m); err != nil {
						return err
					}
					fmt.Println("added:", nr.ID)
					return nil
				}
			}
			return fmt.Errorf("editable group 'user' not found")
		},
	}
	add.Flags().String("name", "", "rule name")
	add.Flags().String("action", "proxy", "proxy|direct|block")
	add.Flags().StringSlice("process", nil, "process name (repeatable)")
	add.Flags().StringSlice("domain-suffix", nil, "domain suffix (repeatable)")
	add.Flags().StringSlice("ip-cidr", nil, "CIDR (repeatable)")
	r.AddCommand(add)

	r.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "list all rules grouped by folder",
		RunE: func(*cobra.Command, []string) error {
			m, err := loadRules()
			if err != nil {
				return err
			}
			for i := range m.Groups {
				g := &m.Groups[i]
				fmt.Printf("[%s] %s (locked=%v enabled=%v)\n", g.ID, g.Name, g.Locked, g.Enabled)
				for j := range g.Rules {
					rl := &g.Rules[j]
					cond := []string{}
					if len(rl.Conditions.Processes) > 0 {
						cond = append(cond, "proc="+strings.Join(rl.Conditions.Processes, ","))
					}
					if len(rl.Conditions.IPCIDRs) > 0 {
						cond = append(cond, "cidr="+strings.Join(rl.Conditions.IPCIDRs, ","))
					}
					fmt.Printf("  %s  %s  %s  %s\n", rl.ID, rl.Action, rl.Name, strings.Join(cond, " "))
				}
			}
			return nil
		},
	})
	return r
}
