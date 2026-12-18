package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

type Revision struct {
	Network    string `json:"network"`
	TUNStack   string `json:"tunStack,omitempty"`
	Rules      string `json:"rules"`
	Servers    string `json:"servers"`
	KillSwitch string `json:"killswitch"`
	Debug      string `json:"debug"`
	Geo        string `json:"geo"`
}

func (n Network) RevisionDigest() string {
	n.TUN.Stack = ""
	return Digest(n)
}

func Digest(value any) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (r Revision) ID() string {
	if r == (Revision{}) {
		return ""
	}
	return Digest(r)
}

func (r Revision) Changes(saved Revision) []string {
	if r.ID() == "" || saved.ID() == "" {
		return []string{"unknown"}
	}
	var changes []string
	if r.Network != saved.Network || r.TUNStack != saved.TUNStack {
		changes = append(changes, "network")
	}
	for _, item := range []struct{ name, applied, saved string }{
		{"rules", r.Rules, saved.Rules},
		{"servers", r.Servers, saved.Servers},
		{"killswitch", r.KillSwitch, saved.KillSwitch},
		{"debug", r.Debug, saved.Debug},
		{"geo", r.Geo, saved.Geo},
	} {
		if item.applied != item.saved {
			changes = append(changes, item.name)
		}
	}
	return changes
}
