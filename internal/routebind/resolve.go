package routebind

import (
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/itg-team/itg-ray/internal/server"
)

type State string

const (
	StateOK       State = "ok"
	StateRebound  State = "rebound"
	StateMissing  State = "missing"
	StateUnusable State = "unusable"
)

type Binding struct {
	RuleID     string
	ServerID   string
	ServerName string
	State      State
	Reason     string
}

func Resolve(m rules.Model, servers []server.Server) (rules.Model, map[string]Binding) {
	byID := make(map[string]*server.Server, len(servers))
	type key struct{ source, name string }
	byName := make(map[key]*server.Server, len(servers)*2)
	index := func(k key, s *server.Server) {
		if _, exists := byName[k]; exists {
			byName[k] = nil
		} else {
			byName[k] = s
		}
	}
	for i := range servers {
		s := &servers[i]
		byID[s.ID] = s
		if s.Name != "" {
			index(key{"", s.Name}, s)
			if s.SourceID != "" {
				index(key{s.SourceID, s.Name}, s)
			}
		}
	}
	out := rules.Model{DefaultAction: m.DefaultAction, Groups: make([]rules.Group, len(m.Groups))}
	count := 0
	for _, g := range m.Groups {
		for i := range g.Rules {
			r := &g.Rules[i]
			if r.Action == rules.ActionProxy && (r.ServerID != "" || r.ServerName != "") {
				count++
			}
		}
	}
	bindings := make(map[string]Binding, count)
	for gi, g := range m.Groups {
		g.Rules = append([]rules.Rule(nil), g.Rules...)
		for ri := range g.Rules {
			r := &g.Rules[ri]
			if r.Action != rules.ActionProxy || (r.ServerID == "" && r.ServerName == "") {
				continue
			}
			b := Binding{RuleID: r.ID, ServerID: r.ServerID, ServerName: r.ServerName}
			b.State = StateMissing
			var s *server.Server
			if r.ServerID != "" {
				if found, ok := byID[r.ServerID]; ok {
					s, b.State = found, StateOK
				}
			}
			if s == nil && (r.ServerID == "" || r.ServerSourceID != "") {
				s = byName[key{r.ServerSourceID, r.ServerName}]
				if s != nil {
					b.State = StateRebound
				}
			}
			if s != nil {
				r.ServerID = s.ID
				r.ServerName = s.Name
				r.ServerSourceID = s.SourceID
				b.ServerID = s.ID
				b.ServerName = s.Name
				if s.Disabled {
					b.State = StateUnusable
					b.Reason = "disabled"
				}
			}
			bindings[r.ID] = b
		}
		out.Groups[gi] = g
	}
	return out, bindings
}
