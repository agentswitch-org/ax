package service

import (
	"fmt"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/mux"
)

// LocalLocations binds edits to the mux that supplied the selection. The
// interactive picker has already refreshed its inventory after the prompt;
// stateless API calls must read it here and must not open an interactive viewer.
type LocalLocations struct {
	Config config.Config
	Mux    mux.Multiplexer
	Picker *mux.Inventory
}

func (l LocalLocations) inventory(scope string) (*mux.Inventory, error) {
	inv := l.Picker
	if inv == nil {
		inspector, ok := l.Mux.(mux.Inspector)
		if !ok {
			return nil, ErrNoMux
		}
		current, err := inspector.Inventory()
		if err != nil {
			return nil, err
		}
		inv = &current
	}
	if scope != "" && scope != inv.Scope {
		return nil, fmt.Errorf("%w: Location scope changed", ErrInvalidInput)
	}
	return inv, nil
}

// Some muxes enumerate only children. A parent is live if any child belongs
// to it, never just because its name exists in another instance.
func liveLocation(inv *mux.Inventory, loc mux.Location) (mux.Location, bool) {
	if loc.SessionID == "" {
		return mux.Location{}, false
	}
	if loc.IsTarget() {
		r, ok := inv.Windows[loc.Key()]
		return r.Location, ok && r.Key() == loc.Key()
	}
	for _, r := range inv.Windows {
		if r.ParentKey() == loc.ParentKey() {
			r.Window, r.WindowID = "", ""
			return r.Location, true
		}
	}
	return mux.Location{}, false
}

// Use the mux's current labels for adapters that address a parent by name.
// Never combine a caller-provided name with a different verified ID.
func checkedLocation(inv *mux.Inventory, loc mux.Location) (mux.Location, error) {
	current, ok := liveLocation(inv, loc)
	if !ok || loc.Session != "" && loc.Session != current.Session || loc.Window != "" && loc.Window != current.Window {
		return mux.Location{}, fmt.Errorf("%w: Location changed", ErrInvalidInput)
	}
	return current, nil
}

// Inventory binds clients to their current AX owner, including secondary
// viewers. Location history, launch tags and the selected Session are not
// ownership evidence. An empty pane ID means the entire native container.
func checkNativeControl(inv *mux.Inventory, loc mux.Location, paneID string) error {
	for _, p := range inv.Panes {
		if p.Dead || p.Location.Instance != loc.Instance || paneID != "" && stripCompositePrefix(p.ID) != paneID {
			continue
		}
		if loc.IsTarget() {
			// A linked tmux window has one set of panes across parents.
			if p.Location.WindowID != loc.WindowID || p.Location.SessionID != loc.SessionID && !isTmuxTargetLocation(loc) {
				continue
			}
		} else if p.Location.SessionID != loc.SessionID {
			continue
		}
		if isManagedClient(p) {
			return fmt.Errorf("%w: managed client is read-only here; open the Session in AX", ErrInvalidInput)
		}
	}
	return nil
}

func isManagedClient(p mux.Pane) bool {
	// A new viewer may already be running before it registers with AX.
	return p.Managed || strings.Contains(p.Start, "__ax_run") || strings.Contains(p.Start, "__ax_view")
}

func (l LocalLocations) Focus(loc mux.Location) (string, error) {
	loc, err := validateLocalDestination(l.Config, l.Mux, loc)
	if err != nil {
		return "", err
	}
	inv, err := l.inventory("")
	if err != nil {
		return "", err
	}
	loc, err = checkedLocation(inv, loc)
	if err != nil || !loc.IsTarget() {
		return "", fmt.Errorf("%w: select a live Location", ErrInvalidInput)
	}
	if err := checkNativeControl(inv, loc, ""); err != nil {
		return "", err
	}
	if l.Picker != nil {
		return mux.FocusLocation(l.Mux, inv, loc)
	}
	wa, ok := l.Mux.(mux.WindowActions)
	if !ok {
		return "", fmt.Errorf("Client does not support focusing locations")
	}
	return wa.FocusLocation(loc)
}

func (l LocalLocations) Create(parent mux.Location, name string) (mux.Location, error) {
	parent, err := validateLocalDestination(l.Config, l.Mux, parent)
	if err != nil {
		return mux.Location{}, err
	}
	if parent.WindowID != "" || strings.TrimSpace(name) == "" {
		return mux.Location{}, fmt.Errorf("%w: select a parent and enter a name", ErrInvalidInput)
	}
	if parent.SessionID != "" {
		inv, err := l.inventory("")
		if err != nil {
			return mux.Location{}, err
		}
		parent, err = checkedLocation(inv, parent)
		if err != nil {
			return mux.Location{}, err
		}
	}
	created, err := mux.CreateLocation(l.Mux, parent, name)
	if err == nil && (created.SessionID == "" || parent.SessionID != "" && (!created.IsTarget() || created.ParentKey() != parent.ParentKey())) {
		return mux.Location{}, fmt.Errorf("Client did not confirm the requested Location; refresh before retrying")
	}
	return created, err
}

func (l LocalLocations) Change(scope string, loc mux.Location, verb, value string, dest mux.Location) error {
	loc, err := validateLocalDestination(l.Config, l.Mux, loc)
	if err != nil {
		return err
	}
	if dest != (mux.Location{}) {
		dest, err = validateLocalDestination(l.Config, l.Mux, dest)
		if err != nil {
			return err
		}
	}
	inv, err := l.inventory(scope)
	if err != nil {
		return err
	}
	loc, err = checkedLocation(inv, loc)
	if err != nil {
		return err
	}
	if err := checkNativeControl(inv, loc, ""); err != nil {
		return err
	}
	if verb == "move" || verb == "swap" {
		dest, err = checkedLocation(inv, dest)
		if err != nil {
			return err
		}
		if verb == "swap" {
			if err := checkNativeControl(inv, dest, ""); err != nil {
				return err
			}
		}
		owner, _, _ := mux.UnwrapLocation(loc)
		other, _, _ := mux.UnwrapLocation(dest)
		if !loc.IsTarget() || owner != other || (verb == "swap") != dest.IsTarget() || loc.Key() == dest.Key() || verb == "move" && loc.ParentKey() == dest.ParentKey() {
			return fmt.Errorf("%w: invalid Location destination", ErrInvalidInput)
		}
	}
	if err := mux.ChangeLocation(l.Mux, loc, verb, value, dest); err != nil {
		return err
	}
	if verb == "rename" && !loc.IsTarget() && inv.Scope != "" {
		return renameLocationHistory(inv, loc, value, true)
	}
	return nil
}

// RenameClosed changes only the display label, even for a mux whose live
// parent ID follows its name. Offline composite members retain their history.
func (l LocalLocations) RenameClosed(loc mux.Location, value string) error {
	if l.Picker == nil || l.Picker.Scope == "" || loc.SessionID == "" || isRemoteLocation(loc, hostreg.Merge(l.Config.Hosts)) {
		return fmt.Errorf("%w: select a closed local Location", ErrInvalidInput)
	}
	if _, live := liveLocation(l.Picker, loc); live {
		return fmt.Errorf("%w: Location is live", ErrInvalidInput)
	}
	return renameLocationHistory(l.Picker, loc, value, false)
}

func renameLocationHistory(inv *mux.Inventory, loc mux.Location, value string, live bool) error {
	owner, _, tagged := mux.UnwrapLocation(loc)
	members := inv.MemberScopes()
	if !tagged {
		owner, _, _ = strings.Cut(inv.Scope, ":")
	} else if !live && members[owner] == "" {
		members = nil // use the same offline member scopes as RememberLocations
	}
	rekey := live && mux.Controls(owner).NamedParentID
	changed := false
	_, err := mux.EditLocationHistoryWithScopes(inv.Scope, members, func(records map[string]mux.LocationRecord) bool {
		for key, r := range records {
			if r.ParentKey() != loc.ParentKey() || loc.IsTarget() && r.WindowID != loc.WindowID {
				continue
			}
			if loc.IsTarget() {
				r.Window = value
			} else {
				r.Session = value
				if rekey {
					delete(records, key)
					r.SessionID = value
				}
			}
			records[r.Key()] = r
			changed = true
		}
		return changed
	})
	if err != nil {
		return fmt.Errorf("Location history: %w", err)
	}
	if !live && !changed {
		return fmt.Errorf("%w: closed Location changed", ErrNotFound)
	}
	return nil
}
