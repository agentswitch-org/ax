package mux

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
)

var errNoAttachedTarget = errors.New("no matching attached Location; run 'ax attach ID' there first")

// ManagedMoveTargets yields live addresses, not remembered bindings or names.
// Several attachments can independently verify the same Target.
func (inv *Inventory) ManagedMoveTargets(run *broker.Info) iter.Seq[Location] {
	return func(yield func(Location) bool) {
		for _, p := range inv.Panes {
			if !verifiedViewer(p, run) {
				continue
			}
			loc := p.Location
			complete := inv.Complete
			if owner, _, ok := UnwrapLocation(loc); ok && inv.memberComplete != nil {
				complete = inv.memberComplete[owner]
			}
			rec, ok := inv.Windows[loc.Key()]
			if !complete || !ok || inv.targetIdentity(loc) == "" || rec.Instance != loc.Instance || rec.SessionID != loc.SessionID || rec.WindowID != loc.WindowID {
				continue
			}
			if !yield(rec.Location) {
				return
			}
		}
	}
}

func (inv *Inventory) managedDestination(run *broker.Info, backend, prefix, to string, dst Location) (Location, error) {
	want, name, qualified := compositeLaunchOwner(to)
	if to != "" && (strings.TrimSpace(name) == "" || !qualified && (!inv.Complete || strings.Contains(name, compositeSep))) {
		return Location{}, errNoAttachedTarget
	}
	var match Location
	for loc := range inv.ManagedMoveTargets(run) {
		if to == "" {
			if loc.Instance == dst.Instance && loc.SessionID == dst.SessionID && loc.WindowID == dst.WindowID {
				return loc, nil
			}
			continue
		}
		owner, _, wrapped := UnwrapLocation(loc)
		if !wrapped {
			owner = backend
		}
		if qualified && owner != want {
			continue
		}
		var matches bool
		switch {
		case owner == "rex" && rexNativeID(name, "window"):
			matches = loc.WindowID == name
		case owner == "rex" && rexNativeID(name, "session"):
			matches = loc.SessionID == name
		case strings.HasPrefix(name, "session:"), strings.HasPrefix(name, "window:"):
			continue
		case owner == "tmux" && !qualified:
			if strings.HasPrefix(name, "$") || strings.HasPrefix(name, "@") || strings.HasPrefix(name, "%") {
				continue
			}
			matches = loc.Session == tmuxSessionName(prefixedName(name, prefix, "ax-"))
		default:
			matches = loc.Session == name
		}
		if matches {
			if match.IsTarget() && match.Key() != loc.Key() {
				return Location{}, fmt.Errorf("ambiguous attached Location %q; use --location-json with the exact live address", to)
			}
			match = loc
		}
	}
	if !match.IsTarget() {
		return Location{}, errNoAttachedTarget
	}
	return match, nil
}

// MoveManaged changes AX display metadata only. The selected run, not a
// source pane or a snapshot of its other clients, owns the Session.
func MoveManaged(ctx context.Context, m Multiplexer, cfg config.Config, run broker.Info, to string, dst Location) (Location, error) {
	inspector, ok := m.(Inspector)
	if !ok || !m.Active() || to == "" && !dst.IsTarget() {
		return Location{}, errNoAttachedTarget
	}
	if axdir.ValidateSessionID(run.ID) != nil || run.RunID == "" || run.PID <= 1 {
		return Location{}, errViewerChanged
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return Location{}, err
	}
	now, ok := broker.Lookup(run.ID)
	if !ok || !sameViewerRun(run, now) {
		return Location{}, errViewerChanged
	}
	loc, err := inv.managedDestination(&now, BackendName(m, cfg), cfg.MuxPrefix, to, dst)
	if err != nil {
		return Location{}, err
	}
	if err := ctx.Err(); err != nil {
		return Location{}, err
	}
	if err := meta.SetPreferredTarget(run.ID, inv.targetIdentity(loc)); err != nil {
		return Location{}, fmt.Errorf("set preferred Location: %w", err)
	}
	return loc, nil
}
