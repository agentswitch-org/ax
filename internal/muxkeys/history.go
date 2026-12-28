package muxkeys

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
)

type Binding struct {
	Table     string
	Key       string
	Action    string
	Context   string `json:",omitempty"`
	Signature string
	Repeat    bool
}

type Observation struct {
	Binding
	Count int
}

type History struct {
	ID                 string
	Source             string `json:",omitempty"`
	Prefix             string
	Prefix2            string `json:",omitempty"`
	Configured         int
	Observed           []Observation
	TabNavigation      []Binding
	ConfiguredBindings []Binding `json:",omitempty"`
}

func (h History) bindings() []Binding {
	var bindings []Binding
	seen := map[[2]string]bool{}
	add := func(b Binding) {
		k := [2]string{b.Table, b.Key}
		if seen[k] {
			return
		}
		seen[k] = true
		bindings = append(bindings, b)
	}
	for _, o := range h.Observed {
		add(o.Binding)
	}
	for _, b := range h.TabNavigation {
		add(b)
	}
	for _, b := range h.ConfiguredBindings {
		add(b)
	}
	return bindings
}

func (h History) ApplySummary(target string) string {
	bindings := h.bindings()
	mapped, partial := 0, 0
	for _, b := range bindings {
		if action, ok := mapping(target, h.Prefix, b); ok {
			mapped++
		} else if action != "" {
			partial++
		}
	}
	return fmt.Sprintf("%d of %d bindings supported · %d partial · %d unmapped", mapped, len(bindings), partial, len(bindings)-mapped-partial)
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func locked(path string, work func() error) error {
	return axdir.WithLock(path, work)
}

func historyDir() string { return axdir.State("mux-bindings") }

func Latest() (History, error) {
	dir := historyDir()
	id, err := os.ReadFile(filepath.Join(dir, "tmux-current"))
	if os.IsNotExist(err) {
		return History{}, errors.New("open ax in tmux, then use your Client bindings")
	}
	if err != nil {
		return History{}, err
	}
	return readHistory(dir, string(id))
}

func storeInventory(dir string, profile History) error {
	return locked(filepath.Join(dir, "history.lock"), func() error {
		stored, err := readHistory(dir, profile.ID)
		if err == nil {
			if stored.TabNavigation != nil && slices.Equal(stored.TabNavigation, profile.TabNavigation) &&
				slices.Equal(stored.ConfiguredBindings, profile.ConfiguredBindings) &&
				stored.Prefix2 == profile.Prefix2 {
				return nil
			}
			profile.Observed = stored.Observed
		} else if !os.IsNotExist(err) {
			return err
		}
		return axdir.WriteJSON(filepath.Join(dir, profile.ID+".json"), profile)
	})
}

func readHistory(dir, id string) (History, error) {
	var h History
	decoded, err := hex.DecodeString(id)
	if err != nil || len(decoded) != sha256.Size {
		return h, errors.New("invalid tmux profile ID")
	}
	err = axdir.ReadJSON(filepath.Join(dir, id+".json"), &h)
	if err == nil {
		resolve := func(b *Binding) {
			// Older inventories also called targeted last-pane commands "last-pane".
			if b.Action == "last-pane" && b.Signature != digest("last-pane") && b.Signature != digest("lastp") {
				b.Action = "unsupported last-pane"
			}
			if action := tmuxSavedActions[b.Signature]; action != "" && strings.HasPrefix(b.Action, "unsupported ") {
				b.Action = action
			}
		}
		for i := range h.Observed {
			resolve(&h.Observed[i].Binding)
		}
		for i := range h.ConfiguredBindings {
			resolve(&h.ConfiguredBindings[i])
		}
	}
	return h, err
}

func (h History) Coverage(target string) string {
	src := cmp.Or(h.Source, "tmux")
	if h.Configured == 0 {
		return "No " + src + " bindings inventoried"
	}
	if len(h.Observed) == 0 && len(h.ConfiguredBindings) > 0 {
		s := fmt.Sprintf("%d configured %s bindings", h.Configured, src)
		if !TargetSupported(target) {
			return s
		}
		return s + "; " + target + ": " + h.ApplySummary(target)
	}
	mapped, uses, mappedUses, unknown := 0, 0, 0, 0
	for _, b := range h.Observed {
		uses += b.Count
		if b.opensMenu() {
			unknown += b.Count
			continue
		}
		if _, ok := mapping(target, h.Prefix, b.Binding); ok {
			mapped++
			mappedUses += b.Count
		}
	}
	unique := map[[2]string]bool{}
	for _, o := range h.Observed {
		unique[[2]string{o.Table, o.Key}] = true
	}
	s := fmt.Sprintf("%d/%d configured keyboard bindings observed (%.1f%%)", len(unique), h.Configured, 100*float64(len(unique))/float64(h.Configured))
	if !TargetSupported(target) {
		return s
	}
	if uses == 0 {
		return s + "; " + target + ": no observed uses to translate"
	}
	return menuUsage(fmt.Sprintf("%s; %s: %d/%d observed bindings mapped (%.1f%%), %d/%d uses (%.1f%%)", s, target, mapped, len(h.Observed), 100*float64(mapped)/float64(len(h.Observed)), mappedUses, uses, 100*float64(mappedUses)/float64(uses)), unknown)
}

func menuUsage(s string, unknown int) string {
	if unknown > 0 {
		return fmt.Sprintf("%s; %d menu openings with unknown selection", s, unknown)
	}
	return s
}

func (b Binding) Label(prefix string) string {
	switch b.Table {
	case "prefix":
		return prefix + " " + b.Key
	case "root":
		if b.Context != "" {
			return b.Key + " (" + b.Context + ")"
		}
		return b.Key
	default:
		return b.Table + " " + b.Key
	}
}

// Limits lists the gestures an apply cannot preserve exactly.
func (h History) Limits(target string) []string {
	var lines []string
	for _, b := range h.bindings() {
		action, ok := mapping(target, h.Prefix, b)
		if !ok {
			reason := "unmapped (" + b.Action + ")"
			if action != "" {
				reason = "partial (" + mappingLimit(target, b) + ")"
			}
			lines = append(lines, b.Label(h.Prefix)+"  "+reason)
		}
	}
	return lines
}

func formatMappedAction(target, prefix string, b Binding) string {
	if !TargetSupported(target) {
		return b.Action
	}
	mapped, ok := mapping(target, prefix, b)
	if ok {
		return mapped
	}
	if mapped != "" {
		return "partial (" + mappingLimit(target, b) + ")"
	}
	return "unmapped (" + b.Action + ")"
}

func (h History) Lines(target string) []string {
	lines := []string{h.Coverage(target)}
	seen := map[[2]string]bool{}
	for _, o := range h.Observed {
		seen[[2]string{o.Table, o.Key}] = true
		lines = append(lines, fmt.Sprintf("%s  ×%d  %s", o.Label(h.Prefix), o.Count, formatMappedAction(target, h.Prefix, o.Binding)))
	}
	for _, b := range append(slices.Clone(h.TabNavigation), h.ConfiguredBindings...) {
		k := [2]string{b.Table, b.Key}
		if seen[k] {
			continue
		}
		seen[k] = true
		lines = append(lines, fmt.Sprintf("%s  configured  %s", b.Label(h.Prefix), formatMappedAction(target, h.Prefix, b)))
	}
	return lines
}

func observe(id string, b Binding) error {
	dir := historyDir()
	return locked(filepath.Join(dir, "history.lock"), func() error {
		h, err := readHistory(dir, id)
		if err != nil {
			return err
		}
		found := false
		for i := range h.Observed {
			if resultKey(h.Observed[i].Binding) == resultKey(b) {
				h.Observed[i].Count++
				found = true
				break
			}
		}
		if !found {
			h.Observed = append(h.Observed, Observation{Binding: b, Count: 1})
			slices.SortFunc(h.Observed, func(a, c Observation) int { return strings.Compare(a.Table+" "+a.Key, c.Table+" "+c.Key) })
		}
		return axdir.WriteJSON(filepath.Join(dir, id+".json"), h)
	})
}
