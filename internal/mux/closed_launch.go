package mux

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
)

// ClosedLaunch pins the observation behind a picker selection. The saved IDs
// are evidence only: placement receives a verified parent or a names-only draft.
type ClosedLaunch struct {
	saved, parent Location
	native        string // owning Client's scope, independent of other members
}

func (p ClosedLaunch) Parent() Location { return p.parent }
func (p ClosedLaunch) Child() string    { return p.saved.Window }

var errClosedChanged = errors.New("Location changed; refresh and select the destination again")

func recordedLocation(records map[string]LocationRecord, saved Location) bool {
	if saved.IsTarget() {
		return records[saved.Key()].Location == saved
	}
	// The sidebar also synthesizes parents from their saved children.
	found := false
	for _, rec := range records {
		if rec.ParentKey() == saved.ParentKey() {
			if rec.Session != saved.Session {
				return false
			}
			found = true
		}
	}
	return found
}

func validChildName(name string) bool {
	return name != "" && strings.TrimSpace(name) == name && utf8.ValidString(name) && strings.IndexFunc(name, unicode.IsControl) < 0
}

// PlanClosedLaunch is read-only. Never infer a parent from a matching label,
// a different composite member or the picker's origin.
func PlanClosedLaunch(inv *Inventory, records map[string]LocationRecord, saved Location) (*ClosedLaunch, error) {
	if !recordedLocation(records, saved) {
		return nil, errClosedChanged
	}
	return planClosedLaunch(inv, saved)
}

func planClosedLaunch(inv *Inventory, saved Location) (*ClosedLaunch, error) {
	if inv == nil || inv.Windows == nil || inv.Scope == "" {
		return nil, errors.New("cannot verify a closed Location without a complete inventory")
	}
	backend, _, _ := strings.Cut(inv.Scope, ":")
	owner, raw, wrapped := UnwrapLocation(saved)
	native := inv.Scope
	if backend == "composite" {
		native = inv.memberScopes[owner]
		if !wrapped || native == "" || !inv.memberComplete[owner] {
			return nil, errors.New("cannot verify the owning Client of this closed Location")
		}
	} else {
		if wrapped {
			return nil, errClosedChanged
		}
		if !inv.Complete {
			return nil, errors.New("cannot verify a closed Location without a complete inventory")
		}
		owner = backend
	}
	if _, ok := builtinControls(owner); !ok || owner == "composite" {
		return nil, fmt.Errorf("%s does not support creating a Session at a closed Location", owner)
	}
	if !strings.HasPrefix(native, owner+":") || strings.Contains(raw.Instance, compositeSep) ||
		saved.SessionID == "" || (raw.Instance == "" && owner != "zellij") ||
		(saved.IsTarget() != (saved.Window != "")) || saved.IsTarget() && !validChildName(saved.Window) {
		return nil, errors.New("missing or invalid saved Location; choose New Location instead")
	}
	if err := ValidateParentName(owner, saved.Session); err != nil {
		return nil, err
	}
	parent := Location{Instance: saved.Instance, Session: saved.Session}
	for key, rec := range inv.Windows {
		if other, _, _ := UnwrapLocation(rec.Location); wrapped && other != owner {
			continue
		}
		if key != rec.Key() || rec.SessionID == "" || rec.Instance != saved.Instance && owner != "tern" {
			return nil, errClosedChanged
		}
		if rec.Instance != saved.Instance {
			continue // Tern inventories can span multiple native windows.
		}
		if rec.ParentKey() != saved.ParentKey() {
			if rec.Session == saved.Session || owner != "zellij" && saved.IsTarget() && rec.WindowID == saved.WindowID {
				return nil, errClosedChanged
			}
			continue
		}
		if !saved.IsTarget() || rec.Session != saved.Session || rec.WindowID == saved.WindowID || rec.IsTarget() && rec.Window == saved.Window {
			return nil, errClosedChanged
		}
		parent.SessionID = rec.SessionID
	}
	return &ClosedLaunch{saved: saved, parent: parent, native: native}, nil
}

// Recheck the native snapshot under the adapter's own placement lock, after
// another creator may have won the race with the picker's inventory refresh.
func checkNewChild(windows map[string]LocationRecord, dst Location, title string) error {
	if dst.WindowID != "" || dst.Session == "" || title == "" {
		return errClosedChanged
	}
	found := false
	for _, r := range windows {
		if dst.SessionID != "" && r.ParentKey() == dst.ParentKey() {
			if r.Session != dst.Session || r.IsTarget() && r.Window == title {
				return errClosedChanged
			}
			found = true
		} else if r.Session == dst.Session {
			return errClosedChanged
		}
	}
	if dst.SessionID != "" && !found {
		return errClosedChanged
	}
	return nil
}

// WithDestination serializes competing launches across standalone and
// composite pickers. Recheck both history and live identity after all dialogs.
func (p ClosedLaunch) WithDestination(m Multiplexer, cfg config.Config, child string, launch func(Location) error) error {
	inspector, ok := m.(Inspector)
	owner, _, _ := strings.Cut(p.native, ":")
	if !ok || !validChildName(child) || p.saved.IsTarget() && child != p.saved.Window || LaunchBackendName(m, cfg, p.parent.Instance) != owner {
		return errClosedChanged
	}
	lock := locationHistoryPath(p.native) + ".new.lock"
	if owner == "tmux" {
		lock = resolvedTmuxRestoreLockPath(strings.TrimPrefix(p.native, "tmux:"))
	}
	return withEnsuredLock(lock, func() error {
		inv, err := inspector.Inventory()
		if err != nil {
			return err
		}
		fresh, err := planClosedLaunch(&inv, p.saved)
		if err != nil {
			return err
		}
		if *fresh != p {
			return errClosedChanged
		}
		// A composite selection belongs to one native history file. Do not
		// lock or read unrelated Clients' stores during launch.
		records, err := editSingleLocationHistory(p.native, nil)
		if err != nil {
			return err
		}
		_, raw, _ := UnwrapLocation(p.saved)
		if !recordedLocation(records, raw) {
			return errClosedChanged
		}
		return launch(fresh.parent)
	})
}
