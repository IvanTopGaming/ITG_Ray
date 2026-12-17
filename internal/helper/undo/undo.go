// Package undo persists the Helper's pending state-changing operations so a
// crash leaves recoverable info under %ProgramData%/ITG Ray/Helper/undo.json.
package undo

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/itg-team/itg-ray/internal/config"
	"github.com/itg-team/itg-ray/internal/helper/dns"
	"github.com/itg-team/itg-ray/internal/helper/route"
)

// Journal is one snapshot of all currently-pending Helper-side mutations.
type Journal struct {
	TunName  string         `json:"tun_name,omitempty"`
	NRPTName string         `json:"nrpt_name,omitempty"`
	Routes   []route.Entry  `json:"routes,omitempty"`
	DNSPrior []dns.Settings `json:"dns_prior,omitempty"`
}

// Load reads the journal at path; absent file is not an error and returns
// the zero value.
func Load(path string) (Journal, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is supplied by Helper service code, not untrusted input
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Journal{}, nil
		}
		return Journal{}, err
	}
	var j Journal
	if err := json.Unmarshal(b, &j); err != nil {
		return Journal{}, err
	}
	return j, nil
}

// Save writes the journal atomically (tmp + rename).
func Save(path string, j Journal) error {
	b, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	return config.WriteAtomic(path, b, 0o600)
}

// Clear empties the journal — call after a clean shutdown.
func Clear(path string) error { return Save(path, Journal{}) }

func RequireClean(path string) error {
	j, err := Load(path)
	if err != nil {
		return err
	}
	if j.NRPTName != "" || j.TunName != "" || len(j.DNSPrior) > 0 || len(j.Routes) > 0 {
		return errors.New("network changes are awaiting recovery")
	}
	return nil
}

func ApplyDNS(path string, prior, target dns.Settings, set, restore func(dns.Settings) error) error {
	if err := RequireClean(path); err != nil {
		return err
	}
	if err := Save(path, Journal{DNSPrior: []dns.Settings{prior}}); err != nil {
		return err
	}
	if err := set(target); err != nil {
		if rollback := restore(prior); rollback != nil {
			return errors.Join(err, rollback)
		}
		return errors.Join(err, Clear(path))
	}
	return nil
}

func RestoreDNS(path, alias string, restore func(dns.Settings) error) error {
	j, err := Load(path)
	if err != nil {
		return err
	}
	if len(j.DNSPrior) == 0 {
		return nil
	}
	if j.TunName != "" || j.NRPTName != "" || len(j.DNSPrior) != 1 || j.DNSPrior[0].InterfaceAlias != alias {
		return errors.New("DNS restore does not match pending operation")
	}
	if err := restore(j.DNSPrior[0]); err != nil {
		return err
	}
	return Clear(path)
}

func Recover(path string, removeNRPT func(string) error, restoreDNS func(dns.Settings) error) error {
	j, err := Load(path)
	if err != nil {
		return err
	}
	if j.NRPTName == "" && len(j.DNSPrior) == 0 && len(j.Routes) == 0 && j.TunName == "" {
		return nil
	}
	pending := Journal{}
	if j.NRPTName != "" {
		if e := removeNRPT(j.NRPTName); e != nil {
			pending.NRPTName = j.NRPTName
			err = fmt.Errorf("remove NRPT: %w", e)
		}
	}
	for _, prior := range j.DNSPrior {
		if e := restoreDNS(prior); e != nil {
			pending.DNSPrior = append(pending.DNSPrior, prior)
			err = errors.Join(err, fmt.Errorf("restore DNS: %w", e))
		}
	}
	return errors.Join(err, Save(path, pending))
}
