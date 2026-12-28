package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

// Names without IDs are a draft. Only the launch step allocates IDs.
type sessionDestination struct {
	mux.Location
	controls      mux.LocationControls
	owners        []mux.Location // live locations from the picker, not history
	newTargetName string
	closed        *mux.ClosedLaunch
}

func (d sessionDestination) specified() bool { return d.SessionID != "" || d.Session != "" }

func (d sessionDestination) launch(cfg config.Config, m mux.Multiplexer, group string, req mux.AgentPlacement) error {
	if d.closed == nil {
		return service.LaunchInteractiveWindow(cfg, m, d.Location, d.newTargetName, group, req)
	}
	return d.closed.WithDestination(m, cfg, d.newTargetName, func(parent mux.Location) error {
		req.CreateOnly, req.NoRelocate = true, true
		return service.LaunchInteractiveWindow(cfg, m, parent, d.newTargetName, "", req)
	})
}

func (d sessionDestination) heading() string {
	if d.newTargetName != "" {
		return "New session in " + d.DisplayPath() + " / " + d.newTargetName
	}
	if d.specified() {
		return "New session in " + d.DisplayPath()
	}
	return "New session"
}

func targetComponent(f finder.Finder, label, prefix, defaultName string) (string, error) {
	if defaultName != "" {
		label += " (Enter for " + defaultName + ")"
	}
	name, err := f.PromptPath(label, prefix)
	if err != nil {
		return "", err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = defaultName
	}
	if name == "" {
		return "", context.Canceled
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("names cannot contain control characters")
	}
	return name, nil
}

func (d sessionDestination) resolveOwner(name string) (mux.Location, error) {
	return service.ResolveLaunchParent(d.Location, d.owners, name)
}

// Both creation menus use the same two fields. An existing first component
// keeps its native ID; a new name stays a draft until the launch is confirmed.
func (d *sessionDestination) promptTarget(f finder.Finder) error {
	selected := d.Location
	selected.WindowID = ""
	name, err := targetComponent(f, d.controls.ParentName+" name", "❯ ", selected.DisplayName())
	if err != nil {
		return err
	}
	owner, err := d.resolveOwner(name)
	if err != nil {
		return err
	}
	d.closed = nil // explicit New Location replaces the saved destination
	return d.promptChild(f, owner)
}

func (d *sessionDestination) promptChild(f finder.Finder, owner mux.Location) error {
	controls := d.controls
	if backend, _, wrapped := mux.UnwrapLocation(owner); wrapped {
		controls = mux.Controls(backend)
	}
	childLabel := controls.ChildName
	if childLabel == "" || strings.EqualFold(childLabel, "target") {
		childLabel = "child Location"
	}
	child, err := targetComponent(f, childLabel+" name", owner.DisplayName()+" / ", "")
	if err != nil {
		return err
	}
	d.Location, d.newTargetName = owner, child
	return nil
}

func (d *sessionDestination) choose(f finder.Finder, prompt string, items []string) (string, error) {
	for {
		choices, action := items, ""
		if d.IsTarget() || d.closed != nil && d.closed.Child() != "" {
			action = finder.NewTargetLabel
			for slices.Contains(items, action) {
				action += " (create)"
			}
			choices = append(slices.Clone(items), action)
		}
		item, _, err := f.Choose(prompt, d.heading(), choices, nil)
		if err != nil {
			return "", err
		}
		if item == "" {
			return "", context.Canceled
		}
		if item != action {
			return item, nil
		}
		if err := d.promptTarget(f); err != nil {
			return "", err
		}
	}
}
