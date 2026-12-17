// Package rules models routing rules and compiles them to sing-box config.
// The compiler treats Geo entries as prefixed rule_set tags: "geosite:NAME" emits
// "geosite-NAME" and "geoip:CC" emits "geoip-CC" into rule_set, expecting the sing-box
// config generator (A9.1) to declare matching route.rule_set[] entries.
package rules

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Compile turns the UI rules model into the JSON used by sing-box's route block.
// The result is suitable for embedding directly under the "route" key of a sing-box config.
func Compile(m Model) ([]byte, error) {
	return CompileWith(m, nil)
}

func CompileWith(m Model, outboundFor func(r *Rule) string) ([]byte, error) {
	return CompileOpts(m, CompileOptions{OutboundFor: outboundFor})
}

type CompileOptions struct {
	OutboundFor func(*Rule) string
	Mark        bool
}

func MarkerInbound(ruleID string) string { return "itg-rule-" + url.PathEscape(ruleID) }

func CompileOpts(m Model, o CompileOptions) ([]byte, error) {
	outboundFor := o.OutboundFor
	if err := m.Validate(); err != nil {
		return nil, err
	}
	doc := map[string]any{}
	out := []map[string]any{}
	for gi := range m.Groups {
		if !m.Groups[gi].Enabled {
			continue
		}
		for ri := range m.Groups[gi].Rules {
			if !m.Groups[gi].Rules[ri].Enabled {
				continue
			}
			r := &m.Groups[gi].Rules[ri]
			compiled := compileRule(r)
			if r.Action == ActionProxy && outboundFor != nil {
				if tag := outboundFor(r); tag != "" {
					compiled["outbound"] = tag
				}
			}
			if o.Mark {
				compiled = markRule(r, compiled)
			}
			out = append(out, compiled)
		}
	}
	if m.DefaultAction == ActionBlock {
		out = append(out, map[string]any{"action": "reject"})
	} else {
		doc["final"] = string(m.DefaultAction)
	}
	doc["rules"] = out
	return json.Marshal(doc)
}

func compileRule(r *Rule) map[string]any {
	rule := map[string]any{}

	if len(r.Conditions.Processes) > 0 {
		rule["process_name"] = toAny(r.Conditions.Processes)
	}
	var networks, protocols []string
	for _, p := range r.Conditions.Protocols {
		switch p {
		case "tcp", "udp", "icmp":
			networks = append(networks, p)
		default:
			protocols = append(protocols, p)
		}
	}

	var singles []any
	var ranges []any
	for _, p := range r.Conditions.Ports {
		if p.Single != 0 {
			singles = append(singles, int(p.Single))
		} else {
			ranges = append(ranges, fmt.Sprintf("%d:%d", p.From, p.To))
		}
	}
	if len(singles) > 0 {
		rule["port"] = singles
	}
	if len(ranges) > 0 {
		rule["port_range"] = ranges
	}

	var domain, suffix, keyword, regex, ruleset []any
	for _, d := range r.Conditions.Domains {
		switch d.Kind {
		case "exact":
			domain = append(domain, d.Value)
		case "suffix":
			suffix = append(suffix, d.Value)
		case "keyword":
			keyword = append(keyword, d.Value)
		case "regex":
			regex = append(regex, d.Value)
		}
	}
	for _, g := range r.Conditions.Geo {
		switch {
		case strings.HasPrefix(g, "geosite:"):
			ruleset = append(ruleset, "geosite-"+strings.TrimPrefix(g, "geosite:"))
		case strings.HasPrefix(g, "geoip:"):
			ruleset = append(ruleset, "geoip-"+strings.TrimPrefix(g, "geoip:"))
		}
	}
	set := func(k string, v []any) {
		if len(v) > 0 {
			rule[k] = v
		}
	}
	set("domain", domain)
	set("domain_suffix", suffix)
	set("domain_keyword", keyword)
	set("domain_regex", regex)
	var parts []map[string]any
	if len(rule) > 0 {
		parts = append(parts, rule)
	}
	if len(r.Conditions.IPCIDRs) > 0 {
		parts = append(parts, map[string]any{"ip_cidr": toAny(r.Conditions.IPCIDRs)})
	}
	if len(ruleset) > 0 {
		parts = append(parts, map[string]any{"rule_set": ruleset})
	}
	switch {
	case len(networks) > 0 && len(protocols) > 0:
		parts = append(parts, map[string]any{
			"type": "logical", "mode": "or",
			"rules": []any{map[string]any{"network": networks}, map[string]any{"protocol": protocols}},
		})
	case len(networks) > 0:
		parts = append(parts, map[string]any{"network": networks})
	case len(protocols) > 0:
		parts = append(parts, map[string]any{"protocol": protocols})
	}
	if len(parts) == 1 {
		rule = parts[0]
	} else {
		rule = map[string]any{"type": "logical", "mode": "and", "rules": parts}
	}
	if r.Action == ActionBlock {
		rule["action"] = "reject"
	} else {
		rule["outbound"] = string(r.Action)
	}
	return rule
}

func toAny[T any](in []T) []any {
	out := make([]any, len(in))
	for i := range in {
		out[i] = in[i]
	}
	return out
}

func markRule(r *Rule, compiled map[string]any) map[string]any {
	marked := map[string]any{
		"type":  "logical",
		"mode":  "or",
		"rules": []any{compiled, map[string]any{"inbound": []any{MarkerInbound(r.ID)}}},
	}
	for _, k := range []string{"action", "outbound"} {
		if v, ok := compiled[k]; ok {
			marked[k] = v
			delete(compiled, k)
		}
	}
	return marked
}
