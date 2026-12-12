package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
)

// Names without IDs are a draft. Only the launch step allocates IDs.
type sessionDestination struct {
	mux.Location
	controls      mux.LocationControls
	owners        []mux.Location // live locations from the picker, not history
	newTargetName string
}

func (d sessionDestination) specified() bool { return d.SessionID != "" || d.Session != "" }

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
	selected := d.Location
	selected.Window, selected.WindowID = "", ""
	if selected.SessionID != "" && name == selected.DisplayName() {
		return selected, nil
	}
	var found mux.Location
	for _, loc := range d.owners {
		if loc.DisplayName() != name {
			continue
		}
		if found.SessionID != "" && found.ParentKey() != loc.ParentKey() {
			return mux.Location{}, fmt.Errorf("multiple locations named %q; select the one you want in Locations first", name)
		}
		found = loc
	}
	if found.SessionID == "" {
		return mux.Location{Session: name}, nil
	}
	return found, nil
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
	return d.promptChild(f, owner)
}

func (d *sessionDestination) promptChild(f finder.Finder, owner mux.Location) error {
	child, err := targetComponent(f, d.controls.ChildName+" name", owner.DisplayName()+" / ", "")
	if err != nil {
		return err
	}
	d.Location, d.newTargetName = owner, child
	return nil
}

func (d *sessionDestination) choose(f finder.Finder, prompt string, items []string) (string, error) {
	for {
		choices, action := items, ""
		if d.IsTarget() {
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
