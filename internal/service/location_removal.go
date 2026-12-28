package service

import (
	"cmp"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
)

// LocationRemoval pins the local inventory and affected history before the
// caller asks for confirmation. It cannot relay an edit to a peer.
type LocationRemoval struct {
	signature string
	live      []closeTarget
	history   map[string]mux.LocationRecord
	unused    bool
}

type closeTarget struct {
	loc     mux.Location
	windows map[string]mux.Location
	panes   map[string]closePane
}

type closePane struct {
	target string
	pid    int
}

func (p LocationRemoval) LiveCount() int         { return len(p.live) }
func (p LocationRemoval) Keys() iter.Seq[string] { return maps.Keys(p.history) }

func unusedLocations(records, windows map[string]mux.LocationRecord) map[string]mux.LocationRecord {
	remove := make(map[string]mux.LocationRecord)
	for k, rec := range records {
		if _, live := windows[k]; !live && rec.SessionID != "" && len(rec.Agents) == 0 && len(rec.Latest) == 0 {
			remove[k] = rec
		}
	}
	keepParent := func(loc mux.Location) {
		loc.WindowID = ""
		delete(remove, loc.Key())
	}
	for _, rec := range windows {
		keepParent(rec.Location)
	}
	for _, rec := range records {
		if len(rec.Agents) != 0 || len(rec.Latest) != 0 {
			keepParent(rec.Location)
		}
	}
	return remove
}

// PlanLocationRemoval expands parents once, including folded children. Unused
// cleanup is history-only: even an empty selection never means close all.
func PlanLocationRemoval(inv *mux.Inventory, records map[string]mux.LocationRecord, selected []mux.Location, unused bool) LocationRemoval {
	var p LocationRemoval
	if inv != nil {
		p.signature = inv.ScopeSignature()
	}
	if unused {
		if inv != nil {
			p.unused = true
			p.history = unusedLocations(records, inv.Windows)
		}
		return p
	}
	byKey := make(map[string]*closeTarget, len(selected))
	for _, loc := range selected {
		if loc.SessionID != "" {
			byKey[loc.Key()] = &closeTarget{loc: loc}
		}
	}
	owner := func(loc mux.Location) *closeTarget {
		parent := loc
		parent.WindowID = ""
		if t := byKey[parent.Key()]; t != nil {
			return t
		}
		return byKey[loc.Key()]
	}
	p.history = make(map[string]mux.LocationRecord)
	for k, rec := range records {
		if owner(rec.Location) != nil {
			p.history[k] = rec
		}
	}
	if inv == nil {
		return p
	}
	for k, rec := range inv.Windows {
		if t := owner(rec.Location); t != nil {
			if t.windows == nil {
				t.windows = map[string]mux.Location{}
				t.panes = map[string]closePane{}
			}
			t.windows[k] = rec.Location
		}
	}
	for _, pane := range inv.Panes {
		if t := owner(pane.Location); t != nil && t.windows != nil {
			t.panes[pane.ID] = closePane{pane.Location.Key(), pane.PID}
		}
	}
	for _, loc := range selected {
		if t := byKey[loc.Key()]; t != nil && t.windows != nil {
			p.live = append(p.live, *t)
			delete(byKey, loc.Key())
		}
	}
	// Closing a lower tab can renumber the display names of later tabs.
	slices.SortStableFunc(p.live, func(a, b closeTarget) int {
		return cmp.Compare(inv.Windows[b.loc.Key()].WindowIndex, inv.Windows[a.loc.Key()].WindowIndex)
	})
	return p
}

// matches checks both additions and removals. Never resolve a stale address
// by display name or close a new split under a previously confirmed parent.
func (t closeTarget) matches(inv mux.Inventory) bool {
	includes := func(l mux.Location) bool {
		return l.Instance == t.loc.Instance && l.SessionID == t.loc.SessionID && (t.loc.WindowID == "" || l.WindowID == t.loc.WindowID)
	}
	// Never let a composite backend fall back to its primary member.
	if _, _, tagged := mux.UnwrapLocation(t.loc); !tagged && strings.HasPrefix(inv.Scope, "composite:") {
		return false
	}
	windows, panes := 0, 0
	for k, rec := range inv.Windows {
		if includes(rec.Location) {
			// Some native close commands address a session by name. Check the
			// confirmed row too, not just the two inventory snapshots.
			if k != rec.Key() || t.windows[k] != rec.Location || t.loc.Session != rec.Session ||
				t.loc.IsTarget() && t.loc != rec.Location {
				return false
			}
			windows++
		}
	}
	for _, pane := range inv.Panes {
		if includes(pane.Location) {
			if t.panes[pane.ID] != (closePane{pane.Location.Key(), pane.PID}) {
				return false
			}
			panes++
		}
	}
	return windows == len(t.windows) && panes == len(t.panes)
}

// Apply validates each local owner immediately before closing it. History is
// conditional on a final fresh inventory and the locked records still matching.
func (p LocationRemoval) Apply(cfg config.Config, m mux.Multiplexer) (map[string]mux.LocationRecord, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok || p.signature == "" || !m.Active() {
		return nil, ErrNoMux
	}
	refresh := func() (mux.Inventory, error) {
		inv, err := inspector.Inventory()
		if err != nil {
			return inv, err
		}
		if inv.Scope == "" || inv.ScopeSignature() != p.signature {
			return inv, errors.New("Client changed")
		}
		return inv, nil
	}
	var failures []error
	for _, t := range p.live {
		loc, err := validateLocalDestination(cfg, m, t.loc)
		if err != nil {
			return nil, err
		}
		now, err := refresh()
		if err != nil {
			return nil, err
		}
		if !t.matches(now) {
			failures = append(failures, fmt.Errorf("changed Location: %s", t.loc.DisplayPath()))
			continue
		}
		if err := checkNativeControl(&now, loc, ""); err != nil {
			failures = append(failures, err)
			continue
		}
		if err := mux.ChangeLocation(m, loc, "close", "", mux.Location{}); err != nil {
			failures = append(failures, fmt.Errorf("close unconfirmed: %w", err))
		}
	}
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	now, err := refresh()
	if err != nil {
		return nil, err
	}
	for k := range p.history {
		if _, live := now.Windows[k]; live {
			return nil, errors.New("Location is live")
		}
	}
	applied := false
	records, err := mux.EditLocationHistoryWithScopes(now.Scope, now.MemberScopes(), func(records map[string]mux.LocationRecord) bool {
		check := records
		if p.unused {
			check = unusedLocations(records, now.Windows)
			if len(check) != len(p.history) {
				return false
			}
		}
		for k, old := range p.history {
			current, exists := check[k]
			if !exists || old.Location != current.Location || !old.LastSeen.Equal(current.LastSeen) ||
				old.WindowLayout != current.WindowLayout || old.WindowIndex != current.WindowIndex ||
				!slices.Equal(old.Agents, current.Agents) || !slices.Equal(old.Latest, current.Latest) ||
				!slices.Equal(old.Dirs, current.Dirs) || !slices.Equal(old.Panes, current.Panes) ||
				!slices.Equal(old.RestoredPanes, current.RestoredPanes) ||
				!maps.EqualFunc(old.AgentEndpoints, current.AgentEndpoints, slices.Equal[[]string]) ||
				!maps.EqualFunc(old.UnpinnedPanes, current.UnpinnedPanes, slices.Equal[[]string]) {
				return false
			}
		}
		for k := range p.history {
			delete(records, k)
		}
		applied = true
		return len(p.history) > 0
	})
	if err != nil {
		return nil, err
	}
	if !applied {
		return nil, errors.New("Location history changed")
	}
	return records, nil
}
