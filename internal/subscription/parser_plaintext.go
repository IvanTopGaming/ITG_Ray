// Package subscription parses subscription responses and syncs servers.
package subscription

import (
	"bufio"
	"errors"
	"strings"

	"github.com/itg-team/itg-ray/internal/ruleshare"
	"github.com/itg-team/itg-ray/internal/vless"
)

// ParseResult is returned by every format-specific parser.
// Configs holds the vless entries extracted; Skipped counts other URI schemes
// by name (e.g. "vmess", "trojan"); Invalid counts vless URIs that failed to parse.
type ParseResult struct {
	Configs     []vless.Config
	Skipped     map[string]int
	Invalid     int
	Reasons     map[string]int
	RoutingLink string
}

func (r *ParseResult) reason(reason string) {
	if r.Reasons == nil {
		r.Reasons = make(map[string]int)
	}
	r.Reasons[reason]++
}

func (r *ParseResult) compatible(c *vless.Config) bool {
	if _, err := c.Normalize(); err != nil {
		r.reason(strings.TrimPrefix(err.Error(), vless.ErrIncompatible.Error()+": "))
		return false
	}
	return true
}

// ParsePlaintext parses a newline-separated list of URIs and keeps only valid vless:// entries.
func ParsePlaintext(s string) (ParseResult, error) {
	r := ParseResult{Skipped: map[string]int{}}
	sc := bufio.NewScanner(strings.NewReader(s))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, ruleshare.ImportPrefix) {
			if r.RoutingLink == "" {
				r.RoutingLink = line
			}
			continue
		}
		scheme := schemeOf(line)
		if scheme != "vless" {
			if scheme != "" {
				r.Skipped[safeProtocol(scheme)]++
			}
			continue
		}
		c, err := vless.ParseURL(line)
		if err != nil {
			if errors.Is(err, vless.ErrIncompatible) {
				r.reason(strings.TrimPrefix(err.Error(), vless.ErrIncompatible.Error()+": "))
			} else {
				r.reason("invalid VLESS URI")
			}
			r.Invalid++
			continue
		}
		if !r.compatible(&c) {
			r.Invalid++
			continue
		}
		r.Configs = append(r.Configs, c)
	}
	if err := sc.Err(); err != nil {
		return ParseResult{}, err
	}
	return r, nil
}

func schemeOf(line string) string {
	i := strings.Index(line, "://")
	if i < 0 || !validScheme(line[:i]) {
		return ""
	}
	return strings.ToLower(line[:i])
}

func validScheme(s string) bool {
	if len(s) == 0 || len(s) > 32 {
		return false
	}
	for i, c := range s {
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}
