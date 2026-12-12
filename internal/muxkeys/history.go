package muxkeys

import (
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
	ID            string
	Prefix        string
	Configured    int
	Observed      []Observation
	TabNavigation []Binding
}

func (h History) bindings() []Binding {
	var bindings []Binding
	for _, o := range h.Observed {
		bindings = append(bindings, o.Binding)
	}
	for _, b := range h.TabNavigation {
		if !slices.Contains(bindings, b) {
			bindings = append(bindings, b)
		}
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := axdir.Lock(f, true); err != nil {
		return err
	}
	return work()
}

func historyDir() string { return axdir.State("mux-bindings") }

func Latest() (History, error) {
	dir := historyDir()
	id, err := os.ReadFile(filepath.Join(dir, "tmux-current"))
	if os.IsNotExist(err) {
		return History{}, errors.New("open AX in tmux, then use your mux bindings")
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
			if stored.TabNavigation != nil && slices.Equal(stored.TabNavigation, profile.TabNavigation) {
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
		for i, b := range h.Observed {
			if strings.HasPrefix(b.Action, "unsupported ") {
				for source, action := range menuActions {
					if b.Signature == digest(source) {
						h.Observed[i].Action = action
						break
					}
				}
			}
		}
	}
	return h, err
}

func (h History) Coverage(target string) string {
	if h.Configured == 0 {
		return "No tmux bindings inventoried"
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

func (h History) Lines(target string) []string {
	lines := []string{h.Coverage(target)}
	for _, o := range h.Observed {
		action := o.Action
		if TargetSupported(target) {
			mapped, ok := mapping(target, h.Prefix, o.Binding)
			if ok {
				action = mapped
			} else if mapped != "" {
				action = "partial (" + mappingLimit(target, o.Action) + ")"
			} else {
				action = "unmapped (" + o.Action + ")"
			}
		}
		lines = append(lines, fmt.Sprintf("%s  ×%d  %s", o.Label(h.Prefix), o.Count, action))
	}
	for _, b := range h.TabNavigation {
		if !slices.ContainsFunc(h.Observed, func(o Observation) bool { return o.Binding == b }) {
			lines = append(lines, fmt.Sprintf("%s  configured  %s", b.Label(h.Prefix), b.Action))
		}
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
