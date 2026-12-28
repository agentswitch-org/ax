package service

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/state"
)

func isRexTarget(loc mux.Location) bool {
	return strings.HasPrefix(strings.TrimPrefix(loc.Instance, "rex::"), "rex:")
}

func rexSessionOwner(snap Snapshot, key string) bool {
	for _, sv := range snap.Sessions {
		if sv.Host == "" && sv.Key == key {
			if sv.Mux != "" || sv.LocationKey != "" {
				return sv.Mux == "rex" || strings.HasPrefix(sv.LocationKey, "rex:")
			}
			break
		}
	}
	return slices.ContainsFunc(snap.Locations, func(lv LocationView) bool {
		return !lv.Remote && lv.Host == "" && isRexTarget(locationFromView(lv)) && slices.Contains(lv.Latest, key)
	})
}

func readRexTarget(ctx context.Context, cfg config.Config, snap Snapshot, loc mux.Location, prefer string) (TargetLayout, *mux.RexLayout, error) {
	if !loc.IsTarget() || !isRexTarget(loc) || isRemoteLocation(loc, cfg.Hosts) {
		return TargetLayout{}, nil, fmt.Errorf("%w: expected a local Rex Location", ErrInvalidInput)
	}
	live := false
	for _, lv := range snap.Locations {
		if sameTargetLocation(locationFromView(lv), loc) {
			if lv.Remote || lv.Host != "" || lv.Mux != "rex" {
				return TargetLayout{}, nil, fmt.Errorf("%w: not a local Rex Location", ErrInvalidInput)
			}
			live = lv.Live
		}
	}
	if !live {
		return TargetLayout{}, nil, fmt.Errorf("%w: Rex Location is no longer live", ErrNotFound)
	}
	view, err := mux.ReadRexLayout(ctx, loc)
	if err != nil {
		return TargetLayout{}, nil, err
	}
	layout, err := assembleRexLayout(snap, loc, view, prefer)
	return layout, view, err
}

// Rex has no window cell grid. Encode its fractions in thousandths; the
// canvas counts one separator after each span (including the window itself).
const rexScale = 1000

func rexSpan(start, size float64) (int, int) {
	left := int(math.Round(start * rexScale))
	return left, int(math.Round((start+size)*rexScale)) - left - 1
}

func rexLeaves(node *mux.RexLayoutNode, visit func(*mux.RexLayoutNode)) {
	if s := node.Split; s != nil {
		rexLeaves(&s.Before, visit)
		rexLeaves(&s.After, visit)
	} else if node.Block != "" {
		visit(node)
	}
}

func assembleRexLayout(snap Snapshot, loc mux.Location, view *mux.RexLayout, prefer string) (TargetLayout, error) {
	// Only an observed local inventory row supplies a terminal and its key.
	// An unclaimed leaf (including the picker layer) is not a shell or agent.
	owners := make(map[string]*SessionView)
	prefix := ""
	if strings.HasPrefix(loc.Instance, "rex::") {
		prefix = "rex::"
	}
	parent := loc.ParentKey() + "\x00"
	for i := range snap.Sessions {
		sv := &snap.Sessions[i]
		if sv.Host != "" || sv.State != state.Live || sv.Key == "" || !strings.HasPrefix(sv.LocationKey, parent) || !strings.HasPrefix(sv.PaneID, prefix+"block:") {
			continue
		}
		if sv.NonAgent && (sv.Cmd == "" || sv.Cmd == "pane") {
			continue
		}
		id := strings.TrimPrefix(sv.PaneID, prefix)
		if _, dup := owners[id]; dup {
			owners[id] = nil // ambiguous ownership
		} else {
			owners[id] = sv
		}
	}
	out := TargetLayout{Mux: "rex", Live: true, Controllable: true, WindowWidth: rexScale - 1, WindowHeight: rexScale - 1}
	for i := range view.Windows {
		w := &view.Windows[i]
		current := w.ID == loc.WindowID
		wl := mux.Location{Instance: loc.Instance, SessionID: view.SessionID, Session: view.Label, WindowID: w.ID, Window: w.Label}
		key := wl.Key()
		count, agents := 0, 0
		for j := range w.Layers {
			layer := &w.Layers[j]
			if layer.State == "minimized" {
				continue
			}
			rexLeaves(&layer.Layout, func(n *mux.RexLayoutNode) {
				sv := owners[n.Block]
				if sv == nil || sv.LocationKey != key {
					return
				}
				left, width := rexSpan(n.Rect[0], n.Rect[2])
				top, height := rexSpan(n.Rect[1], n.Rect[3])
				if width <= 0 || height <= 0 {
					return
				}
				kind := "shell"
				if !sv.NonAgent && sv.Harness != "" && sv.Harness != "shell" {
					kind = "agent"
					agents++
				}
				count++
				if !current {
					return
				}
				out.Panes = append(out.Panes, TargetPane{
					PaneID: n.Block, Left: left, Top: top, Width: width, Height: height,
					Kind: kind, Session: sv, SessionID: sv.Key, Harness: sv.Harness,
					Cmd: cmp.Or(sv.Cmd, sv.Harness), Cwd: sv.Dir, Title: cmp.Or(sv.Name, sv.Title, sv.Cmd, sv.Harness),
				})
			})
		}
		if count == 0 {
			continue
		}
		out.Siblings = append(out.Siblings, TargetSibling{Location: toTargetLocation(wl), Label: wl.DisplayName(), Active: current, Agents: agents})
		if current {
			out.Location, out.Label = toTargetLocation(wl), wl.DisplayPath()
			out.ActivePaneID = cmp.Or(prefer, w.Focused)
			out.Zoomed = out.ActivePaneID == w.Zoomed || out.ActivePaneID == w.TiledZoomed
		}
	}
	if len(out.Panes) == 0 {
		return TargetLayout{}, fmt.Errorf("%w: no live terminals in Rex Location", ErrNotFound)
	}
	idx := slices.IndexFunc(out.Panes, func(p TargetPane) bool { return p.PaneID == out.ActivePaneID })
	if idx < 0 {
		if prefer != "" {
			return TargetLayout{}, fmt.Errorf("%w: block no longer in Rex Location", ErrNotFound)
		}
		// Focus may be on the excluded picker. This is a display selection
		// only; a mutation must still supply the block's explicit ID.
		idx, out.ActivePaneID, out.Zoomed = 0, out.Panes[0].PaneID, false
	}
	out.Panes[idx].Active = true
	return out, nil
}
