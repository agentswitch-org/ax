package service

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/google/uuid"
)

func (s *Service) rexTargetAction(ctx context.Context, cfg config.Config, m mux.Multiplexer, opts TargetActionOptions) (TargetLayout, error) {
	loc := opts.Location.ToMux()
	if !isRexTarget(loc) || !loc.IsTarget() || isRemoteLocation(loc, cfg.Hosts) {
		return TargetLayout{}, fmt.Errorf("%w: expected a local Rex Location", ErrInvalidInput)
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return TargetLayout{}, err
	}
	layout, view, err := readRexTarget(ctx, cfg, snap, loc, "")
	if err != nil {
		return TargetLayout{}, err
	}
	action, err := rexLayoutAction(layout, view, opts)
	if err != nil {
		return TargetLayout{}, err
	}
	// Rex block IDs survive a process change. Recheck the actual affected
	// blocks (including the destination window), not just their display rows.
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return TargetLayout{}, ErrNoMux
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return TargetLayout{}, err
	}
	if err := checkRexControl(&inv, loc, action, opts.PaneID); err != nil {
		return TargetLayout{}, err
	}
	var track bool
	var window, created string
	if action.Action == "close_pane" {
		// A display-only conversation association is not proof of ownership.
		err = closeRexPane(ctx, m, &inv, view, opts, cfg.HarnessNames(), cfg.Harnesses)
	} else {
		if action.Action == "split_h" || action.Action == "split_v" || action.Action == "new_target" {
			action.Launch, track, err = rexLayoutLaunch(ctx, cfg, opts)
			if err != nil {
				return TargetLayout{}, err
			}
		}
		window, created, err = view.Apply(ctx, action)
	}
	if err != nil {
		return TargetLayout{}, err
	}
	loc.WindowID = cmp.Or(window, action.Window, loc.WindowID)
	if created != "" && action.Launch.Command == "" {
		snap, err = s.rexShellSnapshot(ctx, cfg, view, loc, created)
		if err != nil {
			return TargetLayout{}, fmt.Errorf("Rex created %s; inspect the terminal before retrying: %w", created, err)
		}
		s.NotifyRefresh()
	} else if created != "" || action.Action == "close_pane" {
		s.NotifyRefresh()
		if track {
			if _, err := waitForRoutedLaunch(ctx, m, action.Launch.Agent, created); err != nil {
				return TargetLayout{}, err
			}
		}
		snap, err = s.Snapshot(ctx, ListOptions{IncludeArchived: true})
		if err != nil {
			return TargetLayout{}, err
		}
		if action.Action == "close_pane" && !slices.ContainsFunc(snap.Locations, func(l LocationView) bool {
			return l.Live && sameTargetLocation(locationFromView(l), loc)
		}) {
			return TargetLayout{Location: layout.Location, Mux: "rex", Closed: true}, nil
		}
	}
	out, _, err := readRexTarget(ctx, cfg, snap, loc, created)
	return out, err
}

// Snapshot samples the foreground independently of Rex's launch response.
// Publish only the proc-* key for the observed login shell, never a startup
// command. A mismatch repeats observation only, not the creating action.
func (s *Service) rexShellSnapshot(ctx context.Context, cfg config.Config, view *mux.RexLayout, loc mux.Location, id string) (Snapshot, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for {
		shell, err := view.WaitShell(ctx, loc, id)
		if err != nil {
			return Snapshot{}, err
		}
		snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
		if err != nil {
			return Snapshot{}, err
		}
		for i := range snap.Sessions {
			sv := &snap.Sessions[i]
			if sv.Host != "" || sv.PaneID != shell.ID {
				continue
			}
			if sv.LocationKey != loc.Key() || !sv.NonAgent {
				return Snapshot{}, fmt.Errorf("%w: Rex block changed Location or owner", ErrNotFound)
			}
			observed := mux.Inventory{Scope: snap.Scope, Panes: []mux.Pane{shell}}
			if _, err := adopt.NonAgentPane(&observed, sv.Key, cfg.HarnessNames()); err == nil {
				return snap, nil
			}
		}
	}
}

func checkRexControl(inv *mux.Inventory, loc mux.Location, action mux.RexLayoutAction, source string) error {
	if action.Action == "focus_pane" {
		if err := checkNativeControl(inv, loc, source); err != nil {
			return err
		}
		return checkNativeControl(inv, loc, action.Block)
	}
	if action.Window != "" {
		dest := loc
		dest.WindowID = action.Window
		if err := checkNativeControl(inv, dest, ""); err != nil {
			return err
		}
	}
	return checkNativeControl(inv, loc, "")
}

func closeRexPane(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, view *mux.RexLayout, opts TargetActionOptions, names map[string]bool, harnesses []config.Harness) error {
	if opts.SessionID == "" {
		return fmt.Errorf("%w: closing a Rex block requires its live Session or process key", ErrInvalidInput)
	}
	var p mux.Pane
	var err error
	switch {
	case adopt.IsNonAgentID(opts.SessionID):
		p, err = adopt.NonAgentPane(inv, opts.SessionID, names)
	case adopt.IsNativeID(opts.SessionID):
		p, err = adopt.NativePane(inv, opts.SessionID, names)
	default:
		p = inv.LiveSessions[opts.SessionID]
	}
	if err != nil || isManagedClient(p) || p.PID <= 1 || p.Dead || !sameTargetLocation(p.Location, opts.Location.ToMux()) || stripCompositePrefix(p.ID) != opts.PaneID {
		return fmt.Errorf("%w: Rex block owner changed; refresh before closing", ErrNotFound)
	}
	if adopt.IsNonAgentID(opts.SessionID) {
		return view.CloseProcess(ctx, p)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return adopt.CloseSessionPane(m, p, opts.SessionID, names, harnesses)
}

func rexLayoutLaunch(ctx context.Context, cfg config.Config, opts TargetActionOptions) (mux.AgentPlacement, bool, error) {
	p := mux.AgentPlacement{Dir: config.ExpandHome(strings.TrimSpace(opts.Dir))}
	name := strings.TrimSpace(opts.Harness)
	if name == "" || strings.EqualFold(name, "shell") {
		return p, false, nil
	}
	h, ok := lookupHarness(cfg.Harnesses, name)
	if !ok {
		return p, false, fmt.Errorf("%w: unknown harness %q", ErrInvalidInput, name)
	}
	p.Agent, p.Harness = uuid.NewString(), h.Name
	launch, err := buildLaunchCommand(ctx, cfg, h, harness.LaunchPlanOptions{
		Dir: cmp.Or(p.Dir, "."), NewID: p.Agent, Model: opts.Model, Yolo: opts.Yolo,
	}, true)
	if err != nil {
		return p, false, err
	}
	p.Dir, p.Command = launch.dir, launch.command
	return p, launch.trackRoute, adopt.RecordLaunchHandle(p.Agent, h)
}

func rexLayoutAction(layout TargetLayout, v *mux.RexLayout, opts TargetActionOptions) (mux.RexLayoutAction, error) {
	a := mux.RexLayoutAction{Action: opts.Action, Block: opts.PaneID}
	windowAction := opts.Action == "new_target" || opts.Action == "next_target" || opts.Action == "prev_target"
	idx := slices.IndexFunc(layout.Panes, func(p TargetPane) bool { return p.PaneID == a.Block })
	if idx < 0 && (!windowAction || a.Block != "" || opts.SessionID != "") || idx >= 0 && opts.SessionID != "" && opts.SessionID != layout.Panes[idx].SessionID {
		return a, fmt.Errorf("%w: Rex block or owner no longer in Location", ErrNotFound)
	}
	dir := strings.ToLower(strings.TrimSpace(opts.Direction))
	switch a.Action {
	case "split_h", "split_v", "new_target", "zoom_pane", "close_pane":
	case "next_target", "prev_target":
		i := slices.IndexFunc(layout.Siblings, func(s TargetSibling) bool { return s.Active })
		a.Window = layout.Siblings[cycleIndex(i, len(layout.Siblings), a.Action == "prev_target")].Location.WindowID
	case "swap_pane":
		if len(layout.Panes) < 2 || dir != "up" && dir != "down" && dir != "" {
			return a, fmt.Errorf("%w: swap needs two Rex blocks and up or down", ErrInvalidInput)
		}
		a.Other = layout.Panes[cycleIndex(idx, len(layout.Panes), dir == "up")].PaneID
	case "focus_pane", "resize_pane":
		if dir == "" && a.Action == "focus_pane" {
			break
		}
		if dir != "left" && dir != "right" && dir != "up" && dir != "down" {
			return a, fmt.Errorf("%w: direction must be left, right, up, or down", ErrInvalidInput)
		}
		if a.Action == "focus_pane" {
			a.Block = rexNeighbor(layout.Panes, idx, dir)
		} else if !rexResize(&a, v, layout, dir, opts.Amount) {
			return a, fmt.Errorf("%w: no resizable Rex split in that direction", ErrInvalidInput)
		}
	default:
		return a, fmt.Errorf("%w: unsupported Rex Location action %q", ErrInvalidInput, a.Action)
	}
	return a, nil
}

// session.focus_direction acts on whichever window is active at execution
// time. Resolve the neighbor in this view and focus its exact ID instead.
func rexNeighbor(panes []TargetPane, idx int, dir string) string {
	center := func(p TargetPane) (int, int) {
		x, y := 2*p.Left+p.Width, 2*p.Top+p.Height
		if dir == "up" || dir == "down" {
			x, y = y, x
		}
		if dir == "up" || dir == "left" {
			x = -x
		}
		return x, y
	}
	x, y := center(panes[idx])
	best, distance := panes[idx].PaneID, math.MaxInt
	for _, p := range panes {
		px, py := center(p)
		if d := (px-x)*(px-x) + (py-y)*(py-y); px > x && d <= distance {
			best, distance = p.PaneID, d
		}
	}
	return best
}

// The Web handle moves the pane's right/bottom border, or its left/top
// border at the far edge. Rex needs two IDs across that exact split and a
// ratio relative to the split, not to the whole window.
func rexResize(a *mux.RexLayoutAction, v *mux.RexLayout, layout TargetLayout, dir string, amount int) bool {
	axis := 0
	a.Direction = "horizontal"
	if dir == "up" || dir == "down" {
		axis, a.Direction = 1, "vertical"
	}
	amount = clampResizeAmount(amount)
	if dir == "up" || dir == "left" {
		amount = -amount
	}
	var border *mux.RexLayoutNode
	var trailing bool
	var find func(*mux.RexLayoutNode) bool
	find = func(n *mux.RexLayoutNode) bool {
		s := n.Split
		if s == nil {
			return n.Block == a.Block
		}
		before := find(&s.Before)
		if !before && !find(&s.After) {
			return false
		}
		if s.Direction == a.Direction && (border == nil || before && !trailing) {
			border, trailing = n, before
		}
		return true
	}
	for i := range v.Windows {
		w := &v.Windows[i]
		if w.ID == layout.Location.WindowID {
			for j := range w.Layers {
				if find(&w.Layers[j].Layout) {
					break
				}
			}
		}
	}
	if border == nil {
		return false
	}
	s := border.Split
	other := &s.Before
	if trailing {
		other = &s.After
	}
	rexLeaves(other, func(n *mux.RexLayoutNode) {
		if a.Other == "" && slices.ContainsFunc(layout.Panes, func(p TargetPane) bool { return p.PaneID == n.Block }) {
			a.Other = n.Block
		}
	})
	if a.Other == "" {
		return false
	}
	if !trailing {
		a.Block, a.Other = a.Other, a.Block
	}
	a.Ratio = s.Ratio + float64(amount)/(rexScale*border.Rect[2+axis])
	return a.Ratio > 0 && a.Ratio < 1
}
