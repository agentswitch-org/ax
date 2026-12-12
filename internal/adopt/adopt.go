package adopt

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

const slack = 10 * time.Second

func Match(panes []mux.Pane, sessions []session.Session, located map[string]string, harnesses map[string]bool, procStart func(pid int) time.Time) map[string]mux.Pane {
	resolvedKey := map[string]bool{}
	resolvedLoc := map[string]bool{}
	for k, loc := range located {
		resolvedKey[k] = true
		resolvedLoc[loc] = true
	}

	byDir := map[string][]session.Session{}
	for _, s := range slices.Backward(sessions) {
		key := session.Key(s)
		if s.Host != "" || s.LivePane != "" || s.Subagent || s.Harness == "grok" || resolvedKey[key] {
			continue
		}
		resolvedKey[key] = true
		if s.Dir == "" || s.Created.IsZero() {
			continue
		}
		byDir[s.Dir] = append(byDir[s.Dir], s)
	}

	claims := map[string]int{}
	pane := map[string]mux.Pane{}
	for _, p := range panes {
		if p.Agent != "" || p.SessionID != "" || p.Tag != "" || p.Cwd == "" || resolvedLoc[p.Locator] || !runsHarness(p, harnesses) {
			continue
		}
		if p.Harness(harnesses) == "grok" {
			continue
		} // A directory cannot identify Grok's current conversation.
		// OpenCode tabs can change without changing the PID or directory.
		if p.Harness(harnesses) == "opencode" {
			continue
		}
		t0 := procStart(p.PID)
		if t0.IsZero() {
			continue
		}
		agy := p.Harness(harnesses) == "agy"
		var only session.Session
		n := 0
		for _, s := range byDir[p.Cwd] {
			// An agy transcript must not be claimed by a different harness
			// launched in the same project (or vice versa).
			if (s.Harness == "antigravity") != agy {
				continue
			}
			if s.Created.After(t0.Add(-slack)) {
				only = s
				n++
			}
		}
		if n != 1 {
			continue
		}
		k := session.Key(only)
		claims[k]++
		pane[k] = p
	}

	out := map[string]mux.Pane{}
	for k, n := range claims {
		if n == 1 {
			out[k] = pane[k]
		}
	}
	return out
}

func Locators(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) map[string]string {
	loc, _, _ := Snapshot(mx, sessions, harnesses)
	return loc
}

func Snapshot(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) (map[string]string, *mux.Inventory, error) {
	if mx == nil || !mx.Active() {
		return nil, nil, nil
	}
	var panes []mux.Pane
	var inventory *mux.Inventory
	var err error
	if inspector, ok := mx.(mux.Inspector); ok {
		var inv mux.Inventory
		inv, err = inspector.Inventory()
		inventory = &inv
		panes = inv.Panes
	} else {
		panes = mx.Panes()
	}
	loc := mux.Live(panes)
	for k, p := range Match(panes, sessions, loc, harnesses, live.ProcessStartedAt) {
		loc[k] = p.Locator
		if inventory != nil {
			inventory.Associate(p, k)
		}
	}
	return loc, inventory, err
}

func Discover(mx mux.Multiplexer, sessions []session.Session, names map[string]bool) ([]session.Session, map[string]string, *mux.Inventory, error) {
	loc, inv, err := Snapshot(mx, sessions, names)
	if inv == nil || err != nil {
		return sessions, loc, inv, err
	}
	return reconcile(mx, sessions, names, inv, loc), loc, inv, nil
}

// ReconcileHostRows joins asynchronous host reports to the same local pane
// snapshot as the picker. No mux RPC or screen reads on the UI thread. A
// transport-only row is replaced by the indexed host/ID, not added beside it.
func ReconcileHostRows(sessions []session.Session, names map[string]bool, snapshot mux.Inventory) ([]session.Session, map[string]string, *mux.Inventory) {
	loc := mux.Live(snapshot.Panes)
	for key, p := range snapshot.LiveSessions {
		if !IsNativeID(key) {
			loc[key] = p.Locator
		}
	}
	return reconcile(nil, sessions, names, &snapshot, loc), loc, &snapshot
}

func reconcile(mx mux.Multiplexer, sessions []session.Session, names map[string]bool, inv *mux.Inventory, loc map[string]string) []session.Session {
	indexed := map[string]int{}
	rows := make([]session.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.LivePane == "" {
			rows = append(rows, s)
			indexed[session.Key(s)] = len(rows) - 1
		}
	}
	claimed := map[string]string{}
	for key, locator := range loc {
		if _, ok := indexed[key]; ok {
			claimed[locator] = key
		}
	}
	md := meta.LoadAll()
	inv.LiveSessions = map[string]mux.Pane{}
	for paneIndex, p := range inv.Panes {
		name := p.Harness(names)
		key := claimed[p.Locator]
		if name == "" && key == "" || p.Target() == "" || p.Locator == "" || p.Location.WindowID == "" {
			continue
		}
		// A verified SSH attach may be carrying a Codex TUI whose remote AX
		// predates model-change events. Keep observations on this inventory
		// so an asynchronous host report need not read a screen on the UI thread.
		screenHarness := name
		if p.Agent == "ssh" && p.Tag == p.SessionID && strings.Contains(p.SessionID, "/") {
			screenHarness = "codex" // the parser requires Codex's own TUI controls
		}
		changed := p.StatusAt
		if i, found := indexed[key]; found {
			s := rows[i]
			for _, at := range []time.Time{s.TurnAt, s.TranscriptAt, s.Last} {
				if at.After(changed) {
					changed = at
				}
			}
		}
		if mx != nil && (screenHarness == "codex" || screenHarness == "pi") {
			parser := screenHarness
			if p.Agent == "ssh" {
				parser = "ssh"
			}
			sample := sampleScreen(mx, nativeID(inv.Scope, p, name)+":"+p.SessionID, p, parser, changed)
			// A bare Codex client may share a daemon with other panes in this
			// directory. Its native thread-id footer identifies the selected
			// conversation; never choose a thread by recency, cwd or model.
			if parser == "codex" && sample.threadID != "" && sample.threadID != key {
				if old := key; old != "" && loc[old] == p.Locator {
					delete(loc, old)
					key = ""
				}
				p.SessionID = ""
				if idx, ok := indexed[sample.threadID]; ok {
					s := rows[idx]
					if s.Host == "" && s.Harness == "codex" && !s.Subagent && (loc[s.ID] == "" || loc[s.ID] == p.Locator) {
						key = s.ID
						p.SessionID = key
						loc[key] = p.Locator
						if inv.Windows != nil {
							inv.Associate(p, key)
						}
					}
				}
			}
			p.ScreenAt = sample.at
			p.ScreenModel, p.ScreenInput, p.ScreenContext = sample.model, sample.input, sample.context
			if sample.working {
				p.ScreenWorkingAt = sample.at
			} else {
				p.ScreenWorkingAt = time.Time{}
			}
			inv.Panes[paneIndex] = p
		}
		if !p.ScreenAt.IsZero() && p.ScreenAt.Before(changed) {
			p.ScreenModel, p.ScreenContext, p.ScreenInput, p.ScreenWorkingAt = "", "", false, time.Time{}
		}
		if key == "" {
			key = nativeID(inv.Scope, p, name)
			title := strings.Map(func(r rune) rune {
				if unicode.IsControl(r) {
					return ' '
				}
				return r
			}, cmp.Or(p.AgentName, p.Location.Window, name))
			// Only an unlinked live Session uses terminal output as its clock.
			// Redraws must never displace a saved conversation's last turn.
			row := session.Session{Details: session.Details{ID: key, Harness: name, Dir: p.Cwd, Title: title + " · " + p.Locator, Last: cmp.Or(p.StatusAt, p.OutputAt)}, LivePane: p.Target()}
			if name == screenHarness {
				row.Model = p.ScreenModel
			}
			row.LastOpened = meta.OpenedAt(key)
			if p.AgentName != "" {
				row.Name = title
			}
			if m, ok := md[p.SessionID]; ok {
				row.ApplyMeta(m)
			}
			if m, ok := md[key]; ok {
				row.ApplyMeta(m)
			}
			rows = append(rows, row)
			loc[key] = p.Locator
		} else {
			s := &rows[indexed[key]]
			if s.Harness == screenHarness && p.ScreenModel != "" {
				if s.Model != p.ScreenModel {
					s.CtxTok, s.CtxWindow = 0, 0
				}
				s.Model = p.ScreenModel
			}
		}
		inv.LiveSessions[key] = p
	}
	return rows
}

func nativeID(scope string, p mux.Pane, name string) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%d", scope, p.Location.Instance, p.Target(), name, p.PID)))
	return fmt.Sprintf("pane-%x", digest[:12])
}

func IsNativeID(key string) bool {
	value, ok := strings.CutPrefix(key, "pane-")
	if !ok || len(value) != 24 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func NativePane(inv *mux.Inventory, key string, names map[string]bool) (mux.Pane, error) {
	if inv != nil {
		for _, p := range inv.Panes {
			name := p.Harness(names)
			if name != "" && p.Location.WindowID != "" && nativeID(inv.Scope, p, name) == key {
				return p, nil
			}
		}
	}
	return mux.Pane{}, fmt.Errorf("Session is no longer running at this Location")
}

func FocusNative(mx mux.Multiplexer, key string, names map[string]bool) error {
	p, err := resolveNativePane(mx, nil, key, names)
	if err != nil {
		return err
	}
	return mx.Focus(p.Target())
}

func ReadNativeScreen(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, string, error) {
	reader, ok := mx.(mux.ScreenReader)
	if !ok {
		return mux.Pane{}, "", fmt.Errorf("this adapter cannot read a Session screen")
	}
	p, err := resolveNativePane(mx, inventory, key, names)
	if err != nil {
		return mux.Pane{}, "", err
	}
	text, err := reader.ReadScreen(p.Target())
	return p, text, err
}

func resolveNativePane(mx mux.Multiplexer, inventory *mux.Inventory, key string, names map[string]bool) (mux.Pane, error) {
	if inventory != nil {
		return NativePane(inventory, key, names)
	}
	inspector, ok := mx.(mux.Inspector)
	if !ok || !mx.Active() {
		return mux.Pane{}, fmt.Errorf("Session requires its original Location")
	}
	inv, err := inspector.Inventory()
	if err != nil {
		return mux.Pane{}, err
	}
	return NativePane(&inv, key, names)
}

func runsHarness(p mux.Pane, names map[string]bool) bool { return p.Harness(names) != "" }
