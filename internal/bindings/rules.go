// Package bindings: RulesService exposes the on-disk rules.Model to
// the renderer through rules.* JSON-RPC methods. Every mutation
// serializes through s.mu and publishes hub.EventRulesChanged; the
// renderer re-fetches via List rather than diffing payloads.
package bindings

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/itg-team/itg-ray/internal/datastore"
	"github.com/itg-team/itg-ray/internal/hub"
	"github.com/itg-team/itg-ray/internal/routebind"
	"github.com/itg-team/itg-ray/internal/rules"
	"github.com/itg-team/itg-ray/internal/ruleshare"
	"github.com/itg-team/itg-ray/internal/server"
)

// RulesService implements the rules.* bindings. List is shipped in
// this task; Toggle / Create / Update / Delete / Reorder / SetDefault
// land in T6 / T7 and will use the s.mu mutex and s.hub publisher
// declared below.
type RulesService struct {
	mu          sync.Mutex
	store       *rules.Store
	hub         *hub.Hub
	issues      *routebind.Issues
	serversPath string
}

// RulesDeps groups dependencies passed in from main.go. Store owns
// rules.json; Hub is the in-process pub-sub used to publish
// EventRulesChanged on every mutation.
type RulesDeps struct {
	Store       *rules.Store
	Hub         *hub.Hub
	Issues      *routebind.Issues
	ServersPath string
}

// NewRulesService constructs a new RulesService. Panics when required
// deps are missing — every binding constructor in this package follows
// the same convention so a wiring mistake surfaces at startup rather
// than at first call from the renderer.
func NewRulesService(d RulesDeps) *RulesService {
	if d.Store == nil || d.Hub == nil {
		panic("bindings.NewRulesService: Store and Hub are required")
	}
	return &RulesService{store: d.Store, hub: d.Hub, issues: d.Issues, serversPath: d.ServersPath}
}

func (s *RulesService) acquire() (func(), error) {
	release, err := datastore.Acquire(context.Background(), filepath.Dir(s.store.Path()))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	return func() { s.mu.Unlock(); release() }, nil
}

func (s *RulesService) Rebind(servers []server.Server) (bool, error) {
	release, err := s.acquire()
	if err != nil {
		return false, err
	}
	defer release()
	if s.serversPath != "" {
		servers, err = server.Load(s.serversPath)
		if err != nil {
			return false, err
		}
	}
	return routebind.Apply(s.store, servers)
}

func (s *RulesService) List() (hub.RulesView, error) {
	// s.mu serializes List against in-flight mutations from T6/T7 so the
	// renderer always sees a complete post-mutation snapshot rather than
	// a Load racing a Save mid-flight. Store has its own mu for torn-read
	// safety; this one is about caller-visible consistency.
	release, err := s.acquire()
	if err != nil {
		return hub.RulesView{}, err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return hub.RulesView{}, err
	}
	view := toRulesView(m)
	s.annotateBindings(m, &view)
	return view, nil
}

func (s *RulesService) annotateBindings(m rules.Model, view *hub.RulesView) {
	var servers []server.Server
	if s.serversPath != "" {
		servers, _ = server.Load(s.serversPath)
	}
	_, bindings := routebind.Resolve(m, servers)
	for id, issue := range s.issues.Get() {
		if b, ok := bindings[id]; ok && issue.State == routebind.StateUnusable && issue.ServerID == b.ServerID && b.State != routebind.StateMissing {
			bindings[id] = issue
		}
	}
	for gi := range view.Groups {
		for ri := range view.Groups[gi].Rules {
			r := &view.Groups[gi].Rules[ri]
			if b, ok := bindings[r.ID]; ok {
				r.Binding = &hub.RuleBindingView{State: string(b.State), Reason: b.Reason}
			}
		}
	}
}

func toRulesView(m rules.Model) hub.RulesView {
	return hub.RulesView{DefaultAction: string(m.DefaultAction), Groups: groupsToViews(m.Groups)}
}

func groupsToViews(groups []rules.Group) []hub.GroupView {
	out := make([]hub.GroupView, 0, len(groups))
	for _, g := range groups {
		rs := make([]hub.RuleView, 0, len(g.Rules))
		for _, r := range g.Rules {
			rs = append(rs, hub.RuleView{
				ID:         r.ID,
				Name:       r.Name,
				Enabled:    r.Enabled,
				Action:     string(r.Action),
				Conditions: r.Conditions,

				ServerID:       r.ServerID,
				ServerSourceID: r.ServerSourceID,
				ServerName:     r.ServerName,
			})
		}
		out = append(out, hub.GroupView{
			ID: g.ID, Name: g.Name, Locked: g.Locked, Enabled: g.Enabled, Rules: rs, SourceID: g.SourceID,
		})
	}
	return out
}

// newID returns a fresh ID of shape <prefix><unix-millis>-<hex4>.
// Used by T6/T7 mutations (Create rule, Create group) to mint
// collision-resistant IDs without dragging in a UUID dependency.
// Declared here so the helper lives next to its consumers.
func newID(prefix string) string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s%d-%s", prefix, time.Now().UnixMilli(), hex.EncodeToString(b[:]))
}

// errLockedGroup is the sentinel returned by mutations that target the
// safety group. Declared here so the upcoming T6/T7 handlers reach for
// the same error string and renderer code can match on it.
var errLockedGroup = errors.New("safety group is locked")

// GroupAdd appends a new enabled group with a freshly minted id and
// publishes EventRulesChanged. The id shape is g<unix-ms>-<hex4>; the
// renderer treats it as an opaque token.
func (s *RulesService) GroupAdd(name string) (string, error) {
	if strings.TrimSpace(name) == "" {
		return "", errors.New("group name cannot be empty")
	}
	release, err := s.acquire()
	if err != nil {
		return "", err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return "", err
	}
	id := newID("g")
	m.Groups = append(m.Groups, rules.Group{
		ID: id, Name: name, Enabled: true,
	})
	if err := s.store.Save(m); err != nil {
		return "", err
	}
	s.publishChanged()
	return id, nil
}

// GroupEdit renames a group and updates its enabled flag. The hardcoded
// "safety" id and any group with Locked=true are rejected before Load
// so we never half-mutate the model.
func (s *RulesService) GroupEdit(id, name string, enabled bool) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if id == "safety" {
		return errLockedGroup
	}
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	idx := indexOfGroup(m, id)
	if idx < 0 {
		return fmt.Errorf("group not found: %s", id)
	}
	switch {
	case m.Groups[idx].FromSource():
		m.Groups[idx].Enabled = enabled
	case m.Groups[idx].Locked:
		return errLockedGroup
	default:
		m.Groups[idx].Name = name
		m.Groups[idx].Enabled = enabled
	}
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// GroupRemove deletes a non-locked group by id. Same guard as
// GroupEdit: literal "safety" plus any Locked group are rejected.
func (s *RulesService) GroupRemove(id string) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if id == "safety" {
		return errLockedGroup
	}
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	idx := indexOfGroup(m, id)
	if idx < 0 {
		return fmt.Errorf("group not found: %s", id)
	}
	if m.Groups[idx].Locked {
		return errLockedGroup
	}
	m.Groups = append(m.Groups[:idx], m.Groups[idx+1:]...)
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// indexOfGroup returns the slice index of the group with the given id
// or -1 if no match. Linear scan is fine — groups are user-visible and
// expected to stay in the tens.
func indexOfGroup(m rules.Model, id string) int {
	for i := range m.Groups {
		if m.Groups[i].ID == id {
			return i
		}
	}
	return -1
}

// publishChanged fires hub.EventRulesChanged so subscribed renderers
// can refetch via List. Centralized so every mutation path uses the
// same event name.
func (s *RulesService) publishChanged() {
	s.hub.Publish(hub.Event{Name: hub.EventRulesChanged})
}

// RuleAdd appends a new rule to a non-locked group. Returns the
// generated rule id. Validates rule shape before touching the store.
func (s *RulesService) RuleAdd(groupID string, r rules.Rule) (string, error) {
	return s.RuleInsert(groupID, r, "")
}

func (s *RulesService) RuleInsert(groupID string, r rules.Rule, beforeID string) (string, error) {
	release, err := s.acquire()
	if err != nil {
		return "", err
	}
	defer release()
	if groupID == "safety" {
		return "", errLockedGroup
	}
	r.ID = newID("r")
	if err := r.Validate(); err != nil {
		return "", err
	}
	s.fillServerIdentity(&r)
	m, err := s.store.Load()
	if err != nil {
		return "", err
	}
	idx := indexOfGroup(m, groupID)
	if idx < 0 {
		return "", fmt.Errorf("group not found: %s", groupID)
	}
	if m.Groups[idx].Locked {
		return "", errLockedGroup
	}
	pos := len(m.Groups[idx].Rules)
	for i, existing := range m.Groups[idx].Rules {
		if beforeID != "" && existing.ID == beforeID {
			pos = i
			break
		}
	}
	list := append([]rules.Rule(nil), m.Groups[idx].Rules[:pos]...)
	list = append(list, r)
	m.Groups[idx].Rules = append(list, m.Groups[idx].Rules[pos:]...)
	if err := s.store.Save(m); err != nil {
		return "", err
	}
	s.publishChanged()
	return r.ID, nil
}

// RuleEdit replaces an existing rule (matched by ID) across all
// non-locked groups. Returns an error if the rule lives in a locked
// group or the new shape fails Validate.
func (s *RulesService) RuleEdit(r rules.Rule) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if err := r.Validate(); err != nil {
		return err
	}
	s.fillServerIdentity(&r)
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	gi, ri := findRule(m, r.ID)
	if gi < 0 {
		return fmt.Errorf("rule not found: %s", r.ID)
	}
	if m.Groups[gi].Locked {
		return errLockedGroup
	}
	m.Groups[gi].Rules[ri] = r
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// RuleRemove deletes a non-locked rule by id.
func (s *RulesService) RuleRemove(id string) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	gi, ri := findRule(m, id)
	if gi < 0 {
		return fmt.Errorf("rule not found: %s", id)
	}
	if m.Groups[gi].Locked {
		return errLockedGroup
	}
	m.Groups[gi].Rules = append(m.Groups[gi].Rules[:ri], m.Groups[gi].Rules[ri+1:]...)
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// RuleToggle flips a non-locked rule's enabled flag.
func (s *RulesService) RuleToggle(id string) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	gi, ri := findRule(m, id)
	if gi < 0 {
		return fmt.Errorf("rule not found: %s", id)
	}
	if m.Groups[gi].Locked {
		return errLockedGroup
	}
	m.Groups[gi].Rules[ri].Enabled = !m.Groups[gi].Rules[ri].Enabled
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// RuleMove relocates a non-locked rule to another non-locked group,
// appending at the end of the destination.
func (s *RulesService) RuleMove(id, toGroupID string) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	if toGroupID == "safety" {
		return errLockedGroup
	}
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	gi, ri := findRule(m, id)
	if gi < 0 {
		return fmt.Errorf("rule not found: %s", id)
	}
	if m.Groups[gi].Locked {
		return errLockedGroup
	}
	to := indexOfGroup(m, toGroupID)
	if to < 0 {
		return fmt.Errorf("group not found: %s", toGroupID)
	}
	if m.Groups[to].Locked {
		return errLockedGroup
	}
	r := m.Groups[gi].Rules[ri]
	m.Groups[gi].Rules = append(m.Groups[gi].Rules[:ri], m.Groups[gi].Rules[ri+1:]...)
	m.Groups[to].Rules = append(m.Groups[to].Rules, r)
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

func findRule(m rules.Model, id string) (groupIdx, ruleIdx int) {
	for gi := range m.Groups {
		for ri := range m.Groups[gi].Rules {
			if m.Groups[gi].Rules[ri].ID == id {
				return gi, ri
			}
		}
	}
	return -1, -1
}

// ReplaceAll atomically swaps the on-disk model. Validates every rule
// before writing. Refuses to mutate the safety group's identity (name,
// enabled, rules); the caller may pass the existing safety group
// verbatim but cannot change it. Use this for drag-reorder events
// that touch many positions at once.
func (s *RulesService) ReplaceAll(next rules.Model) error {
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	for gi := range next.Groups {
		for ri := range next.Groups[gi].Rules {
			if err := next.Groups[gi].Rules[ri].Validate(); err != nil {
				return err
			}
		}
	}
	cur, err := s.store.Load()
	if err != nil {
		return err
	}
	next = keepStoredSourceGroups(cur, next)
	if err := guardSafetyUnchanged(cur, next); err != nil {
		return err
	}
	if err := s.store.Save(next); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

// guardSafetyUnchanged rejects ReplaceAll calls that try to rename
// the safety group, change its rules, or drop it entirely. The
// rendering layer never edits Safety, so any divergence here is a
// bug or a malicious client.
func guardSafetyUnchanged(cur, next rules.Model) error {
	current, proposed := indexOfGroup(cur, "safety"), indexOfGroup(next, "safety")
	if current != proposed {
		return errLockedGroup
	}
	if current >= 0 && !reflect.DeepEqual(cur.Groups[current], next.Groups[current]) {
		return errLockedGroup
	}
	return nil
}

func (s *RulesService) ImportPreview(link string) (hub.ImportPreview, error) {
	p, err := ruleshare.Decode(link)
	if err != nil {
		return hub.ImportPreview{}, err
	}
	var proxy, direct, block int
	for _, g := range p.Groups {
		for _, r := range g.Rules {
			switch r.Action {
			case rules.ActionProxy:
				proxy++
			case rules.ActionDirect:
				direct++
			case rules.ActionBlock:
				block++
			}
		}
	}
	return hub.ImportPreview{
		Name:        p.Name,
		Groups:      groupsToViews(p.Groups),
		ProxyCount:  proxy,
		DirectCount: direct,
		BlockCount:  block,
	}, nil
}

func (s *RulesService) ImportApply(link string) error {
	p, err := ruleshare.Decode(link)
	if err != nil {
		return err
	}
	release, err := s.acquire()
	if err != nil {
		return err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return err
	}
	for _, g := range p.Groups {
		ng := rules.Group{ID: newID("g"), Name: g.Name, Enabled: g.Enabled}
		for _, r := range g.Rules {
			r.ID = newID("r")
			if err := r.Validate(); err != nil {
				return err
			}
			ng.Rules = append(ng.Rules, r)
		}
		m.Groups = append(m.Groups, ng)
	}
	if err := s.store.Save(m); err != nil {
		return err
	}
	s.publishChanged()
	return nil
}

func (s *RulesService) ExportGroup(groupID string) (string, error) {
	if groupID == "safety" {
		return "", errLockedGroup
	}
	release, err := s.acquire()
	if err != nil {
		return "", err
	}
	defer release()
	m, err := s.store.Load()
	if err != nil {
		return "", err
	}
	idx := indexOfGroup(m, groupID)
	if idx < 0 {
		return "", fmt.Errorf("group not found: %s", groupID)
	}
	if m.Groups[idx].Locked {
		return "", errLockedGroup
	}
	return ruleshare.Encode(m.Groups[idx].Name, []rules.Group{m.Groups[idx]})
}

func (s *RulesService) fillServerIdentity(r *rules.Rule) {
	if r.Action != rules.ActionProxy || r.ServerID == "" {
		r.ClearServerBinding()
		return
	}
	if s.serversPath == "" {
		return
	}
	servers, err := server.Load(s.serversPath)
	if err != nil {
		return
	}
	for i := range servers {
		if servers[i].ID == r.ServerID {
			r.ServerName = servers[i].Name
			r.ServerSourceID = servers[i].SourceID
			return
		}
	}
}
