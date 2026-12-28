package service

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

// PlanInteractiveLaunch keeps harness-chosen IDs unset until the supervisor
// needs one. A direct exec wraps the plan at the terminal handoff.
func PlanInteractiveLaunch(cfg config.Config, h config.Harness, opts harness.LaunchPlanOptions, window bool) (harness.CommandPlan, error) {
	if strings.Contains(h.Launch, "{newid}") || slices.ContainsFunc(h.LaunchArgv, func(arg string) bool { return strings.Contains(arg, "{newid}") }) {
		opts.NewID = uuid.NewString()
	}
	if !window {
		return harness.PlanLaunch(cfg, h, opts)
	}
	plan, _, err := windowLaunchPlan(cfg, h, opts, false)
	if err == nil && broker.Available() && !plan.Managed() && harness.StockOMPLaunch(h) {
		err = harness.WrapRoutedLaunch(&plan)
	}
	return plan, err
}

func windowLaunchPlan(cfg config.Config, h config.Harness, opts harness.LaunchPlanOptions, supportsRoute bool) (harness.CommandPlan, bool, error) {
	plan, err := harness.PlanLaunch(cfg, h, opts)
	if err != nil {
		return harness.CommandPlan{}, false, err
	}
	track := supportsRoute && trackLaunchRoute(h, plan, opts.NewID)
	plan, err = harness.ManagedPlan(h, opts.NewID, plan)
	if err == nil && !broker.Available() && (harness.StockOMPLaunch(h) || track) {
		err = harness.WrapRoutedLaunch(&plan)
	}
	return plan, track, err
}

// ResolveLaunchParent keeps an explicit native identity, including its mux,
// or returns a draft. No mux mutation occurs until the launch is confirmed.
func ResolveLaunchParent(selected mux.Location, owners []mux.Location, name string) (mux.Location, error) {
	selected.Window, selected.WindowID = "", ""
	if selected.SessionID != "" && name == selected.DisplayName() {
		return selected, nil
	}
	owner, _, wrapped := mux.UnwrapLocation(selected)
	var found mux.Location
	for _, loc := range owners {
		if other, _, _ := mux.UnwrapLocation(loc); wrapped && owner != other {
			continue
		}
		if loc.DisplayName() != name {
			continue
		}
		if found.SessionID != "" && found.ParentKey() != loc.ParentKey() {
			return mux.Location{}, fmt.Errorf("multiple locations named %q; select the one you want in Locations first", name)
		}
		found = loc
	}
	if found.SessionID == "" {
		found = mux.Location{Session: name}
		if wrapped {
			found.Instance = owner + "::"
		}
		if strings.HasPrefix(selected.Instance, "rex:") {
			found.Instance = selected.Instance
		}
	}
	return found, nil
}

// LaunchInteractiveWindow places a local command, including a local SSH
// viewer. Unlike a gateway launch, a split inherits the terminal directory
// and a named child must be created at the exact selected parent.
func LaunchInteractiveWindow(cfg config.Config, m mux.Multiplexer, dst mux.Location, child, group string, req mux.AgentPlacement) error {
	if !hasLaunchMux(m) {
		return errors.New("selected location is not available")
	}
	if req.CreateOnly && (dst.Session == "" || dst.WindowID != "" || req.Pane != "" || req.NativePID != 0) {
		return errors.New("creating a Location requires a new Session and a parent")
	}
	if dst.SessionID == "" && dst.Session == "" && dst.WindowID == "" && child == "" {
		if owner, _, explicit := mux.UnwrapLocation(dst); explicit {
			group = owner + "::" + group
		} else if req.Harness != "" {
			// A local SSH viewer for a remote launch has no local harness.
			group = mux.CallerTarget(m, cfg, group)
		}
		return m.Open(req.Dir, req.Title, req.Command, req.Agent, group, true)
	}
	if !dst.IsTarget() && child == "" {
		return errors.New("missing Location destination")
	}
	if !dst.IsTarget() {
		req.Title, req.ExactTitle = child, true
	}
	_, _, err := placeLaunch(cfg, m, dst, req, true, true)
	return err
}

func placeLaunch(cfg config.Config, m mux.Multiplexer, dst mux.Location, req mux.AgentPlacement, interactive, focus bool) (mux.Location, string, error) {
	dst, err := validateLocalDestination(cfg, m, dst)
	if err != nil {
		return mux.Location{}, "", err
	}
	if !dst.IsTarget() && dst.SessionID == "" && dst.Session == "" {
		return mux.Location{}, "", fmt.Errorf("%w: destination Location requires a parent or child Location", ErrInvalidInput)
	}
	windows, canSplit := m.(mux.WindowActions)
	if interactive {
		if !canSplit {
			return mux.Location{}, "", errors.New("selected location is not available")
		}
		owner, raw, _ := mux.UnwrapLocation(dst)
		if owner == "rex" || strings.HasPrefix(raw.Instance, "rex:") || dst.Instance == "" && mux.BackendName(m, cfg) == "rex" {
			placer, ok := m.(mux.PanePlacer)
			if !ok {
				return mux.Location{}, "", errors.New("cannot identify the new Rex block")
			}
			loc, block, err := placer.PlaceAgentPane(dst, req)
			if err != nil {
				return loc, block, err
			}
			if block == "" || !loc.IsTarget() || dst.IsTarget() && dst.Key() != loc.Key() || !dst.IsTarget() && dst.SessionID != "" && loc.ParentKey() != dst.ParentKey() ||
				req.CreateOnly && (loc.Instance != dst.Instance || loc.Session != dst.Session || loc.Window != req.Title) {
				return loc, block, errors.New("Rex did not confirm the requested Location; refresh before retrying")
			}
			if mux.RexPicker() {
				return loc, block, mux.FocusRexLaunch(m, loc, block, req)
			}
			return loc, block, focusNewBlock(m, block)
		}
	}
	if dst.IsTarget() {
		cmd := req.Command
		if !interactive {
			if loc, pane, handled, err := placeWithPane(m, dst, req); handled {
				return loc, pane, err
			}
			cmd = "cd " + shell.QuotePosix(req.Dir) + " && " + cmd
		}
		if !canSplit {
			return mux.Location{}, "", fmt.Errorf("%w: Client cannot place a session into the selected Location", ErrInvalidInput)
		}
		return dst, "", windows.NewPane(dst, cmd)
	}
	if !interactive {
		if name := strings.TrimSpace(dst.Window); name != "" {
			req.Title, req.ExactTitle = name, true
		}
	}
	if req.Command != "" || dst.SessionID == "" || req.CreateOnly {
		if handled, err := mux.LaunchInParent(m, dst, req); handled {
			return mux.Location{}, "", err
		}
	}
	if !interactive {
		if loc, pane, handled, err := placeWithPane(m, dst, req); handled {
			return loc, pane, err
		}
		return mux.Location{}, "", m.Open(req.Dir, req.Title, req.Command, req.Agent, cmp.Or(dst.Session, dst.SessionID), focus)
	}
	var loc mux.Location
	// A closed Location needs the same collision guard for a native shell
	// as for a harness. CreateLocation has no placement policy.
	if req.Command == "" && !req.CreateOnly {
		loc, err = mux.CreateLocation(m, dst, req.Title)
	} else if placer, ok := m.(mux.AgentPlacer); ok {
		loc, err = placer.PlaceAgent(dst, req)
	} else {
		return mux.Location{}, "", errors.New("this Client cannot create the requested Location")
	}
	if err != nil {
		return loc, "", err
	}
	if !loc.IsTarget() || (dst.SessionID != "" && loc.ParentKey() != dst.ParentKey()) || (dst.SessionID == "" && loc.Session != dst.Session) || loc.Window != req.Title ||
		req.CreateOnly && (loc.Instance != dst.Instance || loc.Session != dst.Session) {
		return loc, "", errors.New("Client did not return the requested Location")
	}
	if owner, _, wrapped := mux.UnwrapLocation(loc); wrapped && owner == "tmux" && slices.Contains([]string{"tern", "rex"}, mux.DetectedName()) {
		if insp, ok := m.(mux.Inspector); ok {
			if inv, invErr := insp.Inventory(); invErr == nil {
				_, err = mux.FocusLocation(m, &inv, loc)
				return loc, "", err
			}
		}
	}
	_, err = windows.FocusLocation(loc)
	return loc, "", err
}
