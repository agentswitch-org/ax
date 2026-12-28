package finder

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestRememberedRecoveryWindow(t *testing.T) {
	first := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	last := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@2", Window: "jobs"}
	sidebar := locationSidebar{records: map[string]mux.LocationRecord{
		first.Key(): {Location: first, Agents: []string{"agent"}},
		last.Key():  {Location: last, Agents: []string{"agent"}},
	}}
	if choices := sidebar.rememberedWindows("agent"); len(choices) != 2 {
		t.Fatalf("legacy history should offer both destinations: %+v", choices)
	}
	record := sidebar.records[last.Key()]
	record.Latest = []string{"agent"}
	sidebar.records[last.Key()] = record
	if choices := sidebar.rememberedWindows("agent"); len(choices) != 1 || choices[0].Location != last {
		t.Fatalf("expected the last observed window: %+v", choices)
	}
	sidebar.selectRow(locationRow{Location: first, closed: true})
	if sidebar.matches("agent") {
		t.Fatal("stopped Session listed under its old Target as well as its latest one")
	}
	if choices := sidebar.rememberedWindows("agent"); len(choices) != 1 || choices[0].Location != first {
		t.Fatalf("expected the selected historical window: %+v", choices)
	}
}

func TestForegroundRecoveryUsesCallingMux(t *testing.T) {
	for _, key := range []string{"TMUX", "ZELLIJ", "HC_TERMINAL_ID", "HERDR_SOCKET_PATH", "HERDR_PANE_ID", "HERDR_ACTIVE_PANE_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("REX_BLOCK", "block:10000000-0000-4000-8000-000000000001")
	t.Setenv("TERN_PANE", "1")
	t.Setenv("TERN_PANE_SOCKET", "/fixture/tern.sock")
	for _, caller := range []string{"rex", "tern"} {
		t.Run(caller, func(t *testing.T) {
			t.Setenv("TERM_PROGRAM", caller)
			if mux.DetectedName() != caller {
				t.Skip("native caller detection unavailable")
			}
			other := "tern"
			if caller == other {
				other = "rex"
			}
			dst := mux.Location{Instance: other + "::server", SessionID: "work", WindowID: "old"}
			s := session.Session{Details: session.Details{ID: "saved", Harness: "codex"}}
			p := newTestPicker([]session.Session{s}, map[string]view.RowMeta{s.ID: {Locator: "prior"}})
			p.Config.DefaultLocation = "all"
			p.lastTargets = map[string]string{"composite:fixture": dst.Key()}
			records := map[string]mux.LocationRecord{dst.Key(): {Location: dst, Agents: []string{s.ID, "peer/" + s.ID}}}
			inv := &mux.Inventory{Scope: "composite:fixture", Windows: records, Panes: []mux.Pane{{Location: dst, Locator: "prior"}}}
			p.applyLocationsWithRecords(inv, nil, records, nil)
			p.locations.muxNames = []string{caller, other}
			p.recompute()
			if p.locations.selected.Location != dst || !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != s.ID || len(p.choice.ResumeLocations) != 0 {
				t.Fatalf("remembered Target redirected Enter: %+v", p.choice)
			}
			peer := s
			peer.Host = "peer"
			check := func(row session.Session, focus bool) {
				t.Helper()
				got, ok := p.resumeLocations([]session.Session{row}, focus)
				if !ok || got[session.Key(row)] != dst {
					t.Fatalf("lost selected or non-foreground destination: %v, %v", got, ok)
				}
			}
			check(peer, true)
			check(s, false)
			p.locations.muxNames = []string{other}
			check(s, true)
			p.locations.muxNames = []string{caller, other}
			p.chooseLocation(locationRow{Location: dst})
			check(s, true)
		})
	}
}

func TestVerifiedSplitSkipsImplicitRecoveryAndDirectoryPrompt(t *testing.T) {
	oldSplit := isVerifiedSplitFn
	t.Cleanup(func() { isVerifiedSplitFn = oldSplit })

	workDir := t.TempDir()
	remembered := mux.Location{Instance: "srv", SessionID: "$0", Session: "work", WindowID: "@1", Window: "old"}
	dirWin := mux.Location{Instance: "srv", SessionID: "$0", Session: "work", WindowID: "@2", Window: "split"}
	sRemembered := session.Session{Details: session.Details{ID: "stopped-rem", Harness: "claude", Dir: workDir}}
	sDirOnly := session.Session{Details: session.Details{ID: "stopped-dir", Harness: "claude", Dir: workDir}}
	sLiveNative := session.Session{Details: session.Details{ID: "live-native", Harness: "claude", Dir: workDir}}

	setup := func() *picker {
		p := newTestPicker([]session.Session{sRemembered, sDirOnly, sLiveNative}, map[string]view.RowMeta{
			sRemembered.ID: {},
			sDirOnly.ID:    {},
			sLiveNative.ID: {Runtime: state.Runtime{State: state.Live}, Locator: "work:1.0"},
		})
		p.Config.DefaultLocation = "all"
		records := map[string]mux.LocationRecord{
			remembered.Key(): {Location: remembered, Agents: []string{sRemembered.ID}, Latest: []string{sRemembered.ID}},
			dirWin.Key():     {Location: dirWin, Dirs: []string{workDir}},
		}
		inv := &mux.Inventory{
			Scope:   "tmux:fixture",
			Windows: map[string]mux.LocationRecord{dirWin.Key(): {Location: dirWin, Dirs: []string{workDir}}},
			Panes: []mux.Pane{
				{Location: dirWin, ID: "%1", Cmd: "zsh", Cwd: workDir},
				{Location: dirWin, ID: "%2", Cmd: "zsh", Cwd: workDir},
				{Location: remembered, ID: "%3", Cmd: "claude", SessionID: sLiveNative.ID, Locator: "work:1.0"},
			},
			LiveSessions: map[string]mux.Pane{
				sLiveNative.ID: {Location: remembered, ID: "%3", Cmd: "claude", SessionID: sLiveNative.ID, Locator: "work:1.0"},
			},
		}
		p.applyLocationsWithRecords(inv, nil, records, nil)
		p.recompute()
		return p
	}

	// 1. In a verified split, normal default single foreground Enter/E skips
	// both silent remembered-target restore and directory recovery prompts.
	isVerifiedSplitFn = func(mux.Multiplexer) bool { return true }
	p := setup()
	for _, row := range []session.Session{sRemembered, sDirOnly, sLiveNative} {
		got, ok := p.resumeLocations([]session.Session{row}, true)
		if !ok || len(got) != 0 {
			t.Fatalf("verified split normal default %s: got %v, ok=%v; want nil, true", row.ID, got, ok)
		}
	}
	// Restored startup filter is also normal default, not an explicit Target choice.
	p.locations.restoredFilter = true
	p.locations.selectRow(locationRow{Location: remembered})
	if got, ok := p.resumeLocations([]session.Session{sRemembered}, true); !ok || len(got) != 0 {
		t.Fatalf("verified split restored filter: got %v, ok=%v; want nil, true", got, ok)
	}

	// 2. Explicitly selected Target in Locations is preserved even in a split.
	p = setup()
	p.locations.hideClosed = false
	p.chooseLocation(locationRow{Location: remembered})
	if got, ok := p.resumeLocations([]session.Session{sRemembered}, true); !ok || got[sRemembered.ID] != remembered {
		t.Fatalf("explicit Target lost in split: got %v, ok=%v", got, ok)
	}

	// 3. Background batch (focus=false) and multi-select preserve remembered Target even in a split.
	p = setup()
	if got, ok := p.resumeLocations([]session.Session{sRemembered}, false); !ok || got[sRemembered.ID] != remembered {
		t.Fatalf("background batch lost recovery in split: got %v, ok=%v", got, ok)
	}
	if got, ok := p.resumeLocations([]session.Session{sRemembered, sLiveNative}, true); !ok || got[sRemembered.ID] != remembered {
		t.Fatalf("multi-select batch lost recovery in split: got %v, ok=%v", got, ok)
	}

	// 4. Unsplit keeps existing recovery unchanged (no feature loss).
	isVerifiedSplitFn = func(mux.Multiplexer) bool { return false }
	p = setup()
	if got, ok := p.resumeLocations([]session.Session{sRemembered}, true); !ok || got[sRemembered.ID] != remembered {
		t.Fatalf("unsplit lost remembered recovery: got %v, ok=%v", got, ok)
	}
}

func TestLocationClickFiltersSessionRows(t *testing.T) {
	for _, layout := range []string{"stacked", "side-by-side"} {
		t.Run(layout, func(t *testing.T) {
			p := mousePicker(t, layout)
			p.Config.DefaultLocation = "all"
			l := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
			inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{l.Key(): {Location: l, Agents: []string{"1", "2"}}}}
			p.applyLocations(&inv, nil)
			p.recompute()
			if p.geometry().list.x <= 0 {
				t.Fatal("Locations hidden on first load")
			}
			dstY := p.locations.firstRowY() + 3
			pointer(p, mouseHover, 4, dstY)
			if p.locations.focused || p.locations.selected != (locationRow{}) || len(p.matches) != len(p.Sessions) {
				t.Fatal("hover changed focus or filtered Sessions")
			}
			if click(p, 4, dstY) || !p.locations.focused || len(p.matches) != 2 || p.locations.selected.Location != l {
				t.Fatalf("single click: %v, %+v", p.matches, p.locations.selected)
			}
			if click(p, 4, dstY) {
				t.Fatal("double click opened a session")
			}
			for _, i := range p.matches {
				if k := session.Key(p.Sessions[i]); k != "1" && k != "2" {
					t.Fatal("unrelated session", k)
				}
			}
			p.applyLocations(&mux.Inventory{Scope: inv.Scope}, errors.New("disconnected"))
			if p.locations.selected.closed || len(p.locations.agents) != 2 {
				t.Fatal("failed read closed a location")
			}
			g := p.geometry()
			if g.sideBySide {
				click(p, g.preview.x+1, g.preview.y)
				if !p.previewFocused || p.locations.focused {
					t.Fatal("preview hit testing")
				}
			}
			click(p, g.header.x+3, g.header.y)
			if p.selCol != view.ColumnAt(p.Config, 1) || p.locations.focused {
				t.Fatal("session header hit testing")
			}
			p.toggleLocations()
			if !loadPrefs().HideLocations || p.geometry().list.x != 0 || len(p.matches) != len(p.Sessions) {
				t.Fatal("toggle did not clear scope and save preference")
			}
		})
	}
}

func TestNewSessionKeyKeepsSelectedWorkspaceOrTab(t *testing.T) {
	for _, window := range []string{"", "tab"} {
		for _, focused := range []bool{true, false} {
			if window == "" && !focused {
				continue
			} // A parent is a creation choice only in Locations.
			for _, key := range []string{"c", "C"} {
				p := mousePicker(t, "stacked")
				loc := mux.Location{SessionID: "space", WindowID: window}
				row := locationRow{Location: loc}
				p.locations = locationSidebar{focused: focused, selected: row, visible: []locationRow{row}, live: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}
				e, _ := keyEvent(key)
				if !p.handle(e) || p.choice.NewLocation != loc || p.choice.New != (key != "C") || p.choice.NewArgs != (key == "C") {
					t.Fatalf("key=%s focused=%v location=%v: choice=%+v", key, focused, loc, p.choice)
				}
			}
		}
	}
}

func TestNewSessionOnSynthesizedParent(t *testing.T) {
	p := mousePicker(t, "stacked")
	child := mux.Location{SessionID: "fixture", Session: "fixture", WindowID: "3", Window: "desk"}
	records := map[string]mux.LocationRecord{child.Key(): {Location: child}}
	l := &p.locations
	*l = locationSidebar{scope: "tmux:fixture", focused: true, live: records, records: records}
	l.rebuild()
	parent := child
	parent.WindowID, parent.Window = "", ""
	for _, row := range l.visible {
		if row.Location == parent {
			l.selectRow(row)
			break
		}
	}
	if !l.selectedLive() || p.liveWindowSelected() {
		t.Fatal("live parent is selectable for creation but must not be focusable as a target")
	}
	if !p.handle(ev{t: evRune, r: 'c'}) || p.choice.NewLocation != parent || !p.choice.New {
		t.Fatalf("did not preserve selected parent for child creation: %+v", p.choice)
	}
	l.live = nil
	if l.selectedLive() {
		t.Fatal("accepted parent without a live record or live child")
	}
}

func TestContextualLocationCreation(t *testing.T) {
	for _, tc := range []struct{ backend, parent, child string }{
		{"tmux", "tmux session", "window"}, {"zellij", "Zellij session", "tab"},
		{"herdr", "workspace", "tab"}, {"herdr-app", "space", "tab"}, {"rex", "Rex session", "window"},
	} {
		t.Run(tc.backend, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			parent := mux.Location{Instance: "fixture", SessionID: "s", Session: "dev"}
			child := parent
			child.WindowID, child.Window = "w", "editor"
			live := map[string]mux.LocationRecord{child.Key(): {Location: child}}
			l := &p.locations
			*l = locationSidebar{scope: tc.backend + ":fixture", focused: true, records: live, live: live}
			l.rebuild()
			for _, row := range l.visible {
				l.selectRow(row)
				got, kind := l.creation()
				hints := view.StripANSI(p.hintLine())
				switch {
				case row.unlocated:
					if kind != "" || strings.Contains(hints, "t new ") {
						t.Fatalf("No Location advertised creation: %q", hints)
					}
				case row.SessionID == "":
					if got != (mux.Location{}) || kind != tc.parent || !strings.Contains(hints, "t new "+tc.parent) {
						t.Fatalf("%s: destination %+v, hints %q", row.label(), got, hints)
					}
				default:
					if got != parent || kind != tc.child || !strings.Contains(hints, "t new "+tc.child+" in dev") {
						t.Fatalf("%s: destination %+v, hints %q", row.path(), got, hints)
					}
				}
			}
			l.query = "editor"
			l.filterRows()
			p.handle(ev{t: evRune, r: 'g'})
			if l.query != "" || l.selected != (locationRow{}) {
				t.Fatal("g did not return to All Locations from a filtered child")
			}
			// No uppercase creation binding: T must neither prompt nor change the selection.
			if p.handle(ev{t: evRune, r: 'T'}) || l.selected != (locationRow{}) {
				t.Fatal("T acted in Locations")
			}
			l.live = nil
			l.rebuild()
			l.selectRow(locationRow{Location: child, closed: true})
			if _, kind := l.creation(); kind != "" {
				t.Fatal("closed parent fell back to another destination")
			}
			l.unavailable = true
			l.selectRow(locationRow{})
			if _, kind := l.creation(); kind != "" {
				t.Fatal("unavailable inventory advertised creation")
			}
		})
	}
}

func TestCreateHintFitsLongParentAndIsClickable(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 80
	parent := locationRow{Location: mux.Location{SessionID: "s2", Session: strings.Repeat("界", 60)}}
	child := parent
	child.WindowID, child.Window = "w", "editor"
	p.locations = locationSidebar{scope: "tmux:fixture", focused: true, selected: child, rows: []locationRow{parent, child}, visible: []locationRow{child}}
	line := view.StripANSI(p.hintLine())
	i := strings.Index(line, "t new window in ")
	if i < 0 || !strings.Contains(line, "…") || !strings.Contains(line, "? help") {
		t.Fatalf("long parent name displaced the action or help: %q", line)
	}
	if _, e, ok := p.hintBar(view.Width(line[:i]) + 2); !ok || e != (ev{t: evRune, r: 't'}) {
		t.Fatal("clicking the creation hint did not resolve to lowercase t")
	}
}

func TestFilteredLocationCreation(t *testing.T) {
	p := mousePicker(t, "stacked")
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc.out, p.sc.events = out, make(chan ev, 1)
	p.locations = locationSidebar{scope: "composite:fixture", focused: true, muxNames: []string{"herdr", "herdr-app", "rex", "tmux"}}
	p.locations.rebuild()
	for _, tc := range []struct{ backend, noun string }{
		{"herdr", "workspace"}, {"herdr-app", "space"}, {"rex", "Rex session"}, {"tmux", "tmux session"},
	} {
		p.sc.events <- ev{t: evEsc}
		p.handle(ev{t: evRune, r: 'X'})
		for _, row := range []locationRow{{}, {liveOnly: true}} {
			p.chooseLocation(row)
			parent, kind := p.locations.creation()
			hint := view.StripANSI(p.hintLine())
			if parent != (mux.Location{Instance: tc.backend + "::"}) || kind != tc.noun || !strings.Contains(hint, "t new "+tc.noun) {
				t.Fatalf("%s on %s: parent %+v, kind %q, hint %q", row.label(), tc.backend, parent, kind, hint)
			}
			p.sc.events <- ev{t: evEsc}
			p.handle(ev{t: evRune, r: 't'})
			frame := view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
			if !strings.Contains(frame, "New "+tc.noun+" ") || p.locations.selected != row || !p.locations.focused {
				t.Fatalf("wrong prompt or cancel changed focus on %s: %s", tc.backend, frame)
			}
		}
	}
}

func TestCompositeLocationControlsFollowSelectedOwner(t *testing.T) {
	p := mousePicker(t, "stacked")
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc.out, p.sc.cols = out, 360
	tab := mux.Location{Instance: "herdr::fixture", SessionID: "s", Session: "studio", WindowID: "t", Window: "editor"}
	window := mux.Location{Instance: "tmux::fixture", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	other := mux.Location{Instance: "tmux::fixture", SessionID: "$2", Session: "tools", WindowID: "@2", Window: "log"}
	live := map[string]mux.LocationRecord{tab.Key(): {Location: tab}, window.Key(): {Location: window}, other.Key(): {Location: other}}
	p.locations = locationSidebar{scope: "composite:fixture", focused: true, live: live, records: live}
	p.locations.rebuild()
	popup := func(key rune) string {
		t.Helper()
		p.sc.lastFrame = nil
		p.sc.events = make(chan ev, 1)
		p.sc.events <- ev{t: evCtrlC}
		p.handle(ev{t: evRune, r: key})
		var body []string
		for _, line := range p.sc.lastFrame {
			body = append(body, ansiSkip(line, p.sidebarWidth()))
		}
		return view.StripANSI(strings.Join(body, "\n"))
	}
	p.chooseLocation(locationRow{Location: tab})
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "t new tab in studio") || !strings.Contains(hint, "M reorder") || strings.Contains(hint, "S swap") {
		t.Errorf("Herdr hints: %q", hint)
	}
	if !strings.Contains(popup('t'), "New tab ") {
		t.Error("expected the Herdr tab prompt")
	}
	if frame := popup('M'); !strings.Contains(frame, "Reorder tab") || !strings.Contains(frame, "Left") || !strings.Contains(frame, "Right") {
		t.Error("Herdr did not offer native left/right reorder")
	}
	if popup('S') != "" || !strings.Contains(p.flashText, "does not support swapping Locations") {
		t.Error("Herdr did not reject swap")
	}
	p.chooseLocation(locationRow{Location: window})
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "t new window in dev") || !strings.Contains(hint, "M move") || !strings.Contains(hint, "S swap") {
		t.Errorf("tmux hints: %q", hint)
	}
	if !strings.Contains(popup('t'), "New window ") {
		t.Error("expected the tmux window prompt")
	}
	for _, key := range "MS" {
		frame := popup(key)
		if !strings.Contains(frame, "tools") || strings.Contains(frame, "studio") || strings.Contains(frame, "log") != (key == 'S') {
			t.Errorf("%c should offer only tmux destinations", key)
		}
	}
}

func TestLocationCloseKeysRequireConfirmation(t *testing.T) {
	p := mousePicker(t, "stacked")
	for _, closed := range []bool{false, true} {
		row := locationRow{Location: mux.Location{SessionID: "space", Session: "AgentSwitch", WindowID: "tab", Window: "5"}, closed: closed}
		records := map[string]mux.LocationRecord{row.Key(): {Location: row.Location}}
		p.Inventory = &mux.Inventory{Scope: "fixture"}
		if !closed {
			p.Inventory.Windows = records
		}
		p.locations = locationSidebar{focused: true, scope: p.Inventory.Scope, records: records, selected: row, visible: []locationRow{row}}
		for _, key := range "xX" {
			var prompt string
			p.confirmFn = func(msg string) bool { prompt = msg; return false }
			want := "Close AgentSwitch / 5 and its terminals?"
			if closed {
				want = "Forget AgentSwitch / 5 from location history?"
			}
			if key == 'X' {
				want = ""
			} // no second destructive shortcut
			if p.handle(ev{t: evRune, r: key}) || prompt != want || p.locations.selected != row {
				t.Fatalf("key %c, closed=%t: confirmation %q, selection %+v", key, closed, prompt, p.locations.selected)
			}
		}
	}
}

type shellTargetMux struct {
	fakeMux
	inv      mux.Inventory
	focused  mux.Location
	focusErr error
}

func (*shellTargetMux) Active() bool                        { return true }
func (m *shellTargetMux) Inventory() (mux.Inventory, error) { return m.inv, nil }
func (m *shellTargetMux) FocusLocation(dst mux.Location) (string, error) {
	m.focused = dst
	return "", m.focusErr
}
func (*shellTargetMux) NewPane(mux.Location, string) error { panic("unexpected split") }

func TestEnterNonSessionTarget(t *testing.T) {
	dst := mux.Location{Instance: "server", SessionID: "space", WindowID: "tab"}
	other := mux.Location{Instance: "server", SessionID: "other", WindowID: "tab"}
	for _, scenario := range []string{"focus shell", "focus editor", "now hosting agent", "focus error"} {
		t.Run(scenario, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			p.sc.cols = 80
			inv := mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, Panes: []mux.Pane{
				{Location: dst, Cmd: "sh"}, {Location: dst, Cmd: "zsh"}, {Location: other, Cmd: "vi"},
			}}
			if scenario == "focus editor" {
				inv.Panes = []mux.Pane{{Location: dst, Cmd: "vi"}, {Location: other, Cmd: "sh"}}
			}
			m := &shellTargetMux{inv: inv}
			p.mx = m
			p.applyLocations(&inv, nil)
			p.locations.focused = true
			p.chooseLocation(locationRow{Location: dst})
			hints := view.StripANSI(p.hintLine())
			if !strings.Contains(hints, "enter focus location  c new session") {
				t.Fatal("missing non-Session Location actions:", hints)
			}
			switch scenario {
			case "now hosting agent":
				m.inv.Panes = []mux.Pane{{Location: dst, Cmd: "sh"}, {Location: dst, Cmd: "claude", Agent: "claude"}}
			case "focus error":
				m.focusErr = errors.New("tab disappeared")
			}
			wantFocus := scenario == "focus shell" || scenario == "focus editor"
			done := p.handle(ev{t: evEnter})
			if done != wantFocus || p.choice.New || len(p.choice.Picked) != 0 {
				t.Fatalf("done=%v choice=%+v", done, p.choice)
			}
			if scenario == "now hosting agent" {
				if m.focused.IsTarget() || p.locationEnterAction() != enterNew {
					t.Fatalf("focused Target that changed to host an agent: %+v", m.focused)
				}
			} else if m.focused != dst {
				t.Fatalf("focused %+v, want %+v", m.focused, dst)
			}
			if !done && (p.notice == "" || !p.locations.focused) {
				t.Fatal("focus failure should stay in Locations with a diagnostic")
			}
		})
	}
}

func TestPickerLocationActionRejectsReusedIDs(t *testing.T) {
	loc := historyLocation("space", "tab")
	for _, key := range []ev{{t: evEnter}, {t: evRune, r: 't'}, {t: evRune, r: 'R'}} {
		p, m := historyPicker(t, []mux.Location{loc})
		m.inv.Panes = []mux.Pane{{ID: "p1", Location: loc, Cmd: "sh"}}
		initial := m.inv
		p.applyLocations(&initial, nil)
		p.chooseLocation(locationRow{Location: loc})
		m.inv.Scope = "herdr-app:replacement"
		if key.t == evEnter {
			if p.handle(key) || m.focused.IsTarget() {
				t.Fatalf("focused replacement Target: %+v", m.focused)
			}
		} else {
			runPopupEvs(t, p, key, ev{t: evRune, r: '!'}, ev{t: evEnter})
		}
		if !p.locations.focused || !strings.Contains(p.notice, "changed") {
			t.Fatalf("key=%+v: no scope diagnostic: %q", key, p.notice)
		}
	}
}

func TestPickerFocusRejectsInactiveAndSSHOwners(t *testing.T) {
	for _, owner := range []string{"tmux", "peer"} {
		loc := historyLocation("space", "tab")
		loc.Instance = owner + "::server"
		p, m := historyPicker(t, []mux.Location{loc})
		p.Config.Mux = "herdr-app"
		p.Config.Hosts = []config.Host{{Name: "peer", Transport: "ssh peer"}}
		m.inv.Panes = []mux.Pane{{ID: "p1", Location: loc, Cmd: "sh"}}
		p.applyLocations(&m.inv, nil)
		p.chooseLocation(locationRow{Location: loc})
		if p.locationEnterAction() != enterFocus || p.handle(ev{t: evEnter}) || m.focused.IsTarget() ||
			!p.locations.focused || !strings.Contains(p.notice, map[string]string{"tmux": "inactive", "peer": "read-only"}[owner]) {
			t.Fatalf("owner=%s: focused=%+v notice=%q", owner, m.focused, p.notice)
		}
	}
}

func TestPickerClosedLocationRenameStaysInHistory(t *testing.T) {
	loc, other := historyLocation("work", "old"), historyLocation("other", "old")
	p, m := historyPicker(t, nil, mux.LocationRecord{Location: loc, Agents: []string{"1"}}, mux.LocationRecord{Location: other})
	p.chooseLocation(locationRow{Location: loc, closed: true})
	runPopupEvs(t, p, ev{t: evRune, r: 'R'}, ev{t: evRune, r: '!'}, ev{t: evEnter})
	parent := historyLocation("work", "")
	p.chooseLocation(locationRow{Location: parent, closed: true})
	runPopupEvs(t, p, ev{t: evRune, r: 'R'}, ev{t: evRune, r: '?'}, ev{t: evEnter})
	records, err := mux.EditLocationHistory(m.inv.Scope, nil)
	got := records[loc.Key()]
	if err != nil || got.Session != "work?" || got.Window != "old!" || !slices.Equal(got.Agents, []string{"1"}) ||
		records[other.Key()].Location != other || p.locations.selected.Session != "work?" || len(m.inv.Windows) != 0 {
		t.Fatalf("rename crossed history: %+v err=%v notice=%q", records, err, p.notice)
	}
}

func TestEnterLiveWindowWithoutAgent(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{Instance: "server", SessionID: "space", WindowID: "tab"}
	row := locationRow{Location: dst}
	p.Sessions = nil
	p.locations = locationSidebar{focused: true, typing: true, selected: row, visible: []locationRow{row}, live: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}}
	if !p.handle(ev{t: evEnter}) || !p.choice.New || p.choice.NewLocation != dst || len(p.choice.Picked) != 0 {
		t.Fatalf("Enter must open the new Session flow at the exact empty Target: %+v", p.choice)
	}
	p.choice = Choice{}
	p.locations.visible = nil
	if p.handle(ev{t: evEnter}) || !p.locations.focused {
		t.Fatal("an empty filter opened a location")
	}
	p.locations.visible = []locationRow{row}
	p.locations.unavailable = true
	if p.handle(ev{t: evEnter}) {
		t.Fatal("opened a location after losing the inventory")
	}
}

func TestEnterLocationDoesNotOpenOrAcknowledgeASession(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{SessionID: "space", WindowID: "tab"}
	row := locationRow{Location: dst}
	p.locations = locationSidebar{focused: true, selected: row, visible: []locationRow{row}, live: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, native: map[string]mux.Pane{
		"1": {Location: dst, ID: "p1"}, "2": {Location: dst, ID: "p2"},
	}}
	p.chooseLocation(row)
	if p.handle(ev{t: evEnter}) || p.locations.focused || p.choice.New || len(p.choice.Picked) != 0 || !meta.OpenedAt("2").IsZero() {
		t.Fatal("first Enter must only focus Sessions")
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 {
		t.Fatal("second Enter must open the selected Session")
	}
	p.choice = Choice{}
	p.locations.focused = true
	p.hostFilter = "no such host"
	p.Inventory = &mux.Inventory{Panes: []mux.Pane{{Location: dst, Cmd: "sh"}}}
	p.recompute()
	if len(p.matches) != 0 || p.locationEnterAction() != enterSessions || p.handle(ev{t: evEnter}) || p.locations.focused || p.choice.New || p.hostFilter != "" || len(p.matches) != 2 {
		t.Fatal("hidden Sessions must still lead to the Sessions list")
	}
}

func TestLocationEnterRevealsFilteredSessions(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{Instance: "tmux::fixture", SessionID: "space", WindowID: "tab"}
	row := locationRow{Location: dst}
	p.locations = locationSidebar{focused: true, muxFilter: "tmux", query: "tab", visible: []locationRow{row},
		live:   map[string]mux.LocationRecord{dst.Key(): {Location: dst}},
		native: map[string]mux.Pane{"1": {Location: dst}, "2": {Location: dst}},
	}
	p.Sessions[2].Archived = true
	p.scope, p.archive = scopeWorking, retention.All
	p.Meta["1"] = view.RowMeta{Runtime: state.Runtime{Activity: state.Working}}
	p.hostFilter, p.groupFilter = "local", "other"
	p.committed, p.query, p.filterKey = mFilter, "missing", filterAllKey
	p.groupBy = "dir"
	p.chooseLocation(row)
	if len(p.matches) != 0 || p.handle(ev{t: evEnter}) || p.locations.focused || p.summary.Sessions != 2 {
		t.Fatalf("blocked Sessions after Enter: %v", p.matches)
	}
	if _, ok := p.cur(); !ok || p.hostFilter != "local" || p.groupFilter != "" || p.scope != scopeAll || p.query != "" || p.committed != 0 || p.locations.selected != row || p.locations.muxFilter != "tmux" || p.locations.query != "tab" {
		t.Fatalf("wrong focus or filters after Enter: %s", view.StripANSI(p.statusSegment()))
	}
	p.locations.focused = true
	p.archive = retention.ActiveOnly
	p.committed, p.query = mContent, "hit"
	p.searches[localSearch] = contentSearch{query: "hit", hits: map[string]bool{"1": true}}
	p.recompute()
	if p.summary.Sessions != 1 || p.handle(ev{t: evEnter}) || p.summary.Sessions != 2 || p.archive != retention.All || p.contentMode() || p.searches[localSearch].hits != nil {
		t.Fatalf("partially filtered Sessions after Enter: %v", p.matches)
	}
	p.locations.focused = true
	p.committed, p.query, p.filterKey = mFilter, "session", filterAllKey
	p.recompute()
	if p.handle(ev{t: evEnter}) || p.committed != mFilter || p.query != "session" || p.summary.Sessions != 2 {
		t.Fatal("Enter discarded a matching filter")
	}
}

func TestLocationEnterRevealsTargetOverAXQL(t *testing.T) {
	a, b := historyLocation("work", "a"), historyLocation("work", "b")
	p := newAXQLFixture(t, []session.Session{
		{Details: session.Details{ID: "one", Harness: "codex"}},
		{Details: session.Details{ID: "two", Harness: "codex"}},
	}, map[string]view.RowMeta{
		"one": {Runtime: state.Runtime{State: state.Live}},
		"two": {Runtime: state.Runtime{State: state.Live}},
	}).picker
	inv := mux.Inventory{Scope: "tmux:fixture",
		Windows:      map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}},
		LiveSessions: map[string]mux.Pane{"one": {Location: a}, "two": {Location: b}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	p.chooseLocation(locationRow{Location: a})
	const query = "SELECT id FROM sessions WHERE id = 'two'"
	p.axqlLastQuery, p.axqlLastSaved = query, "elsewhere"
	driveAXQLEvs(t, p, ev{t: evRune, r: ';'}, ev{t: evCtrl, r: 'r'}, ev{t: evRune, r: 'a'})
	locationKeys(p, "VH")
	if !p.locations.focused || p.locations.selected.Location != a || !p.axqlFilter.active || !slices.Equal(testMatchIDs(p), []string{"two"}) {
		t.Fatalf("expected Target A highlighted with only B's Session visible: %+v %v", p.locations.selected, testMatchIDs(p))
	}
	if p.handle(ev{t: evEsc}) || p.locations.focused || !p.axqlFilter.active || !p.marks["two"] {
		t.Fatal("cancelling Location focus changed the query or marks")
	}
	locationKeys(p, "H")
	if p.handle(ev{t: evEnter}) || p.locations.focused || p.axqlFilter.active || !slices.Equal(testMatchIDs(p), []string{"one"}) {
		t.Fatalf("Location Enter left AXQL=%v, Sessions=%v", p.axqlFilter.active, testMatchIDs(p))
	}
	if p.locations.selected.Location != a || len(p.marks) != 0 || p.axqlLastQuery != query || p.axqlLastSaved != "elsewhere" {
		t.Fatalf("lost Target or draft, or kept a hidden mark: %+v %q %q %v", p.locations.selected, p.axqlLastQuery, p.axqlLastSaved, p.marks)
	}
}

func TestLocationEnterAXQLFocusAndHistory(t *testing.T) {
	p := mousePicker(t, "stacked")
	a := historyLocation("work", "a")
	inv := mux.Inventory{Scope: "tmux:fixture",
		Windows:      map[string]mux.LocationRecord{a.Key(): {Location: a, Agents: []string{"1", "2"}}},
		LiveSessions: map[string]mux.Pane{"1": {Location: a}},
	}
	p.applyLocationsWithRecords(&inv, nil, inv.Windows, nil)
	for _, row := range []locationRow{{}, {liveOnly: true}, {Location: a}} {
		p.chooseLocation(row)
		p.applyAXQLFilter("SELECT id FROM sessions WHERE id IN ('1', '3')", "", "", []string{"1", "3"})
		p.marks["1"], p.marks["3"] = true, true
		locationKeys(p, "H")
		if p.handle(ev{t: evEnter}) || p.locations.focused || !p.marks["1"] {
			t.Fatalf("%s: expected Sessions focus and visible mark", row.label())
		}
		if !row.IsTarget() {
			if !p.axqlFilter.active || !p.marks["3"] || !slices.Equal(testMatchIDs(p), []string{"1", "3"}) {
				t.Fatalf("%s: aggregate changed AXQL membership or marks", row.label())
			}
		} else if p.axqlFilter.active || p.marks["3"] || !slices.Equal(testMatchIDs(p), []string{"1", "2"}) {
			t.Fatalf("expected live and historical members, got %v with marks %v", testMatchIDs(p), p.marks)
		}
	}
}

func TestLocationFocusAndEmptyTable(t *testing.T) {
	p := mousePicker(t, "stacked")
	inv := mux.Inventory{Scope: "tmux:demo", Windows: map[string]mux.LocationRecord{}}
	for _, w := range []string{"api", "jobs"} {
		l := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: w, Window: w}
		inv.Windows[l.Key()] = mux.LocationRecord{Location: l}
	}
	p.applyLocations(&inv, nil)
	p.recompute()
	p.handle(ev{t: evEsc})
	if !p.locations.focused {
		t.Fatal("Escape did not focus the sidebar")
	}
	p.handle(ev{t: evRune, r: 'G'})
	if !p.locations.selected.unlocated || len(p.matches) != len(p.Sessions) {
		t.Fatal("G did not select sessions without a recorded location")
	}
	p.handle(ev{t: evRune, r: 'k'})
	if p.locations.selected.Window != "jobs" {
		t.Fatal("last window missing above No Location")
	}
	g := p.geometry()
	text := "No sessions in this location"
	line := view.StripANSI(p.frameLines()[g.list.y+(g.list.h-1)/2])
	if want := g.list.x + (g.list.w-view.Width(text))/2; !strings.Contains(line, text) || view.Width(strings.SplitN(line, text, 2)[0]) != want {
		t.Fatalf("centered empty state at column %d: %q", want, line)
	}
	p.handle(ev{t: evRune, r: 'g'})
	if p.locations.selected.SessionID != "" {
		t.Fatal("g did not select All Locations")
	}
	for _, r := range "iapi" {
		p.handle(ev{t: evRune, r: r})
	}
	if len(p.locations.visible) != 1 || p.locations.selected.Window != "api" {
		t.Fatalf("sidebar filter: %+v", p.locations.visible)
	}
	if p.handle(ev{t: evRight}) || p.locations.focused || len(p.choice.Picked) > 0 {
		t.Fatal("Right should focus even an empty filtered table")
	}
	p.handle(ev{t: evRune, r: 'H'})
	if !p.locations.focused {
		t.Fatal("H did not focus the sidebar")
	}
	p.handle(ev{t: evEsc})
	if len(p.locations.visible) != 6 || p.locations.selected.Window != "api" {
		t.Fatal("clearing sidebar search lost the selected location")
	}
	p.handle(ev{t: evRight})
	if p.locations.focused || len(p.matches) != 0 {
		t.Fatal("Right changed the location filter")
	}
}

func TestLocationWidthFollowsColumnBindings(t *testing.T) {
	p := mousePicker(t, "side-by-side")
	p.locations.scope = "tmux:test"
	p.locations.focused = true
	row := locationRow{Location: mux.Location{SessionID: "$1", Session: "work", WindowID: "@1", Window: strings.Repeat("界", 20)}}
	p.locations.visible = []locationRow{row}
	p.locations.selected = row
	col := view.ColumnWidth(p.Config, p.selCol)
	key := func(r rune) { p.handle(ev{t: evRune, r: r}) }
	key(']')
	if p.sidebarWidth() != 29 || loadPrefs().LocationsWidth != 29 {
		t.Fatalf("widened width %d", p.sidebarWidth())
	}
	key('z')
	if p.sidebarWidth() != 47 {
		t.Fatalf("fitted width %d", p.sidebarWidth())
	}
	key('z')
	key('[')
	if p.sidebarWidth() != 27 || !p.locations.focused || p.locations.selected != row || col != view.ColumnWidth(p.Config, p.selCol) {
		t.Fatal("restoring and narrowing changed the wrong pane")
	}
	pointer(p, mouseDown, 26, 3)
	pointer(p, mouseDrag, 100, 3)
	if p.sidebarWidth() != 80 || loadPrefs().LocationsWidth != 27 {
		t.Fatal("drag did not clamp live width or persisted it before release")
	}
	pointer(p, mouseUp, 44, 3)
	if loadPrefs().LocationsWidth != 45 || !p.locations.focused || p.locations.selected != row {
		t.Fatal("release did not retain width, focus and selection")
	}
	p.sc.cols = 29
	if p.sidebarWidth() != 9 {
		t.Fatal("saved width crowded out Sessions on a small terminal")
	}
	p.sc.cols = 120
	if p.sidebarWidth() != 45 {
		t.Fatal("resizing the terminal overwrote the preferred width")
	}
}

func TestLocationResizeWithCustomKeys(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.locations.scope, p.locations.focused = "tmux:test", true
	p.km = keys.Build(map[string][]string{string(keys.ColNarrow): {"<"}, string(keys.ColWiden): {">"}})
	for _, key := range "]>>[" {
		p.handle(ev{t: evRune, r: key})
	}
	if p.sidebarWidth() != 31 {
		t.Fatalf("custom widen binding gave %d", p.sidebarWidth())
	}
	p.handle(ev{t: evRune, r: '<'})
	if p.sidebarWidth() != 29 {
		t.Fatalf("custom narrow binding gave %d", p.sidebarWidth())
	}
}

func TestLiveLocationsIsSelectable(t *testing.T) {
	p := mousePicker(t, "stacked")
	dst := mux.Location{Instance: "desktop", SessionID: "s", WindowID: "tab"}
	inv := mux.Inventory{Scope: "herdr-app:test", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst, Agents: []string{"1", "2"}}}, LiveSessions: map[string]mux.Pane{"1": {Location: dst}}}
	p.applyLocations(&inv, nil)
	p.locations.focused = true
	check := func() {
		t.Helper()
		want := 2
		if p.locations.hideClosed {
			want = 1
		}
		if !p.locations.selected.liveOnly || len(p.matches) != want || session.Key(p.Sessions[p.matches[0]]) != "1" {
			t.Fatalf("live row selected=%+v matches=%v", p.locations.selected, p.matches)
		}
	}
	p.recompute()
	check() // Live is selected on startup, below All.
	for range 2 {
		if p.locations.visible[0] != (locationRow{}) || !p.locations.visible[1].liveOnly {
			t.Fatalf("unexpected location order: %v", p.locations.visible)
		}
		p.handle(ev{t: evRune, r: 'o'})
		check()
	}
	liveY := p.locations.firstRowY() + 1
	p.handle(ev{t: evDown})
	pointer(p, mouseWheel, 4, liveY)
	check()
	p.handle(ev{t: evDown})
	click(p, 4, liveY)
	check()
	p.applyLocations(&inv, nil)
	p.recompute()
	check()
	p.applyLocations(&mux.Inventory{Scope: inv.Scope}, errors.New("disconnected"))
	p.recompute()
	if len(p.matches) != 0 {
		t.Fatal("stale inventory exposed live sessions")
	}
}

func TestHistoryToggleFromSessionsKeepsStoppedRowsSelectable(t *testing.T) {
	p := mousePicker(t, "stacked")
	target := mux.Location{Instance: "server", SessionID: "s", WindowID: "w"}
	inv := mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{target.Key(): {Location: target, Agents: []string{"0", "1", "2"}}}, LiveSessions: map[string]mux.Pane{"0": {Location: target}}}
	p.locations.hideClosed = true
	p.applyLocations(&inv, nil)
	p.Meta = map[string]view.RowMeta{"2": {Runtime: state.Runtime{State: state.Live}}} // live elsewhere; history isn't a locator
	p.chooseLocation(locationRow{Location: target})
	if len(p.matches) != 1 {
		t.Fatal("closed history leaked into live view", p.matches)
	}
	if p.handle(ev{t: evRune, r: 'o'}) || p.locations.hideClosed || len(p.matches) != 2 {
		t.Fatal("o should only show history", p.matches)
	}
	p.cursor = p.matchIndexOf("1")
	if !strings.Contains(p.rowLine(p.cursor, 120), view.ANSI("2;90", view.StripANSI(view.Row(p.Config, p.Models, p.Sessions[1], p.Meta["1"], p.frame)))) {
		t.Fatal("history row not gray")
	}
	if !p.handle(ev{t: evEnter}) || len(p.choice.Picked) != 1 || p.choice.Picked[0].ID != "1" || p.choice.ResumeLocations["1"] != target {
		t.Fatal("dim row lost its resume action", p.choice)
	}
}

func TestLocationSearchAndFilterUseSeparateKeys(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.locations.focused = true
	p.handle(ev{t: evRune, r: 'i'})
	if !p.locations.typing || p.mode != mNormal {
		t.Fatal("i should edit the Locations filter")
	}
	p.handle(ev{t: evEsc})
	p.handle(ev{t: evRune, r: '/'})
	if !p.locations.typing || !p.locations.focused || p.mode != mNormal {
		t.Fatal("/ in Locations should filter Locations instead of jumping to Session search")
	}
	p.handle(ev{t: evEsc})
	p.locations.focused = false
	p.handle(ev{t: evRune, r: '/'})
	if p.locations.typing || p.locations.focused || p.mode != mContent {
		t.Fatal("/ in Sessions should search Session transcripts")
	}
}

func TestLocationsGroupCyclesOnMultiMux(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.DefaultLocation = "all"
	l1 := mux.Location{Instance: "tmux::s1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	l2 := mux.Location{Instance: "herdr::h1", SessionID: "sp1", Session: "dev", WindowID: "t1", Window: "web"}
	inv := mux.Inventory{
		Scope: "composite:fixture",
		Windows: map[string]mux.LocationRecord{
			l1.Key(): {Location: l1},
			l2.Key(): {Location: l2},
		},
	}
	p.applyLocations(&inv, nil)
	p.locations.focused = true
	if p.locations.groupBy != "" {
		t.Fatalf("initial location groupBy=%q", p.locations.groupBy)
	}
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'b'})
	if p.locations.groupBy != "mux" {
		t.Fatalf("b in Locations did not group by mux: %q", p.locations.groupBy)
	}
	hasHeader := false
	for _, r := range p.locations.visible {
		if r.sectionHeader == "herdr" || r.sectionHeader == "tmux" {
			hasHeader = true
		}
	}
	if !hasHeader {
		t.Fatalf("expected mux section headers in visible locations: %+v", p.locations.visible)
	}
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'b'})
	if p.locations.groupBy != "" {
		t.Fatalf("second b did not cycle back to None: %q", p.locations.groupBy)
	}
}

func TestLocationsClientGroupHostNamedMux(t *testing.T) {
	local := mux.Location{Instance: "unqualified", SessionID: "s", Session: "local work", WindowID: "w", Window: "local tab"}
	peer := mux.Location{Instance: "mux::tmux", SessionID: "p", Session: "remote work", WindowID: "t", Window: "peer tab"}
	l := locationSidebar{
		groupBy:  "mux",
		muxNames: []string{"rex", "tmux"},
		records: map[string]mux.LocationRecord{
			local.Key(): {Location: local, Agents: []string{"one"}},
		},
		remoteRecords: map[string]RemoteLocation{
			peer.Key(): {Host: "mux", LocationRecord: mux.LocationRecord{Location: peer}},
		},
		remoteLive: map[string]mux.Location{"mux/two": peer},
	}
	l.rebuild()
	var titles []string
	for i, row := range l.visible {
		if row.sectionHeader == "" {
			continue
		}
		text, _ := l.rowParts(i, 36, true)
		titles = append(titles, view.StripANSI(text))
		l.selectRow(row)
		remote := row.label() == "mux"
		if l.matches("one") == remote || l.matches("mux/two") != remote {
			t.Fatalf("%q selected the wrong Sessions: %v", row.label(), l.agents)
		}
	}
	if !slices.Contains(titles, "▾ mux") || !slices.Contains(titles, "▾ Unknown Client") {
		t.Fatalf("expected distinct host and fallback headings, got %q", titles)
	}
}

func TestDefaultLocationOnlyAppliesOnStartup(t *testing.T) {
	for _, tc := range []struct {
		name, setting    string
		hidden, wantLive bool
	}{
		{"default", "", false, true}, {"live", "live", false, true}, {"all", "all", false, false}, {"hidden", "live", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			p.Config.DefaultLocation = tc.setting
			p.locations.hidden = tc.hidden
			inv := mux.Inventory{Scope: "herdr-app:test"}
			p.applyLocations(nil, nil)
			if p.locations.selected.liveOnly {
				t.Fatal("no mux: startup hid saved sessions")
			}
			p.applyLocations(&inv, nil)
			if p.locations.selected.liveOnly != tc.wantLive {
				t.Fatalf("startup selection = %+v", p.locations.selected)
			}
			p.chooseLocation(locationRow{liveOnly: !tc.wantLive})
			p.applyLocations(&inv, nil)
			if p.locations.selected.liveOnly == tc.wantLive {
				t.Fatal("refresh reapplied startup selection")
			}
		})
	}
}

func TestRememberedTargetRequiresLiveMatchInSameMux(t *testing.T) {
	dst := mux.Location{Instance: "server", SessionID: "space", WindowID: "tab", Window: "work"}
	for _, tc := range []struct {
		name, scope, setting string
		hidden, closed       bool
		wantLive             bool
	}{
		{"different mux", "herdr-app:other", "live", false, false, true},
		{"hidden sidebar", "herdr-app:test", "live", true, false, false},
		{"closed", "herdr-app:test", "live", false, true, true},
		{"closed with all default", "herdr-app:test", "all", false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			p.lastTargets = map[string]string{"herdr-app:test": dst.Key()}
			p.Config.DefaultLocation, p.locations.hidden = tc.setting, tc.hidden
			inv := mux.Inventory{Scope: tc.scope, Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}}
			if tc.closed {
				if _, err := mux.RememberLocations(inv); err != nil {
					t.Fatal(err)
				}
				inv.Windows = nil
			}
			p.applyLocations(&inv, nil)
			if p.locations.selected != (locationRow{liveOnly: tc.wantLive}) {
				t.Fatalf("unexpected startup selection: %+v", p.locations.selected)
			}
		})
	}
}

func TestHideClosedLocationKeepsParentAndHistory(t *testing.T) {
	p := mousePicker(t, "stacked")
	live := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	closed := mux.Location{Instance: "server", SessionID: "$0", Session: "work", WindowID: "@2", Window: "logs"}
	old := mux.Location{Instance: "server", SessionID: "$1", Session: "retired", WindowID: "@3", Window: "notes"}
	inv := mux.Inventory{Scope: "tmux:history", Windows: map[string]mux.LocationRecord{
		live.Key(): {Location: live}, closed.Key(): {Location: closed, Agents: []string{"1"}}, old.Key(): {Location: old},
	}}
	p.applyLocations(&inv, nil)
	delete(inv.Windows, closed.Key())
	delete(inv.Windows, old.Key())
	p.applyLocations(&inv, nil)
	p.locations.focused = true
	p.chooseLocation(locationRow{Location: closed, closed: true})
	p.handle(ev{t: evRune, r: 'o'})
	if p.locations.selected.SessionID != live.SessionID || p.locations.selected.WindowID != "" || !p.locations.matches("1") || !loadPrefs().HideClosedLocations {
		t.Fatal("hiding the selected window lost its open parent or history")
	}
	if len(p.locations.visible) != 5 {
		t.Fatalf("expected All Locations, Live Locations, work, api and No Location, got %v", p.locations.visible)
	}
	for _, r := range "ilogs" {
		p.handle(ev{t: evRune, r: r})
	}
	if len(p.locations.visible) != 0 || p.locations.matches("1") {
		t.Fatal("sidebar search exposed a hidden window")
	}
	p.handle(ev{t: evEnter})
	p.handle(ev{t: evRune, r: 'o'})
	if len(p.locations.visible) != 1 || p.locations.selected.Location != closed || !p.locations.matches("1") {
		t.Fatal("showing closed locations did not restore the search result")
	}
}

func TestHerdrWorkspaceRowsAndRememberedTab(t *testing.T) {
	p := mousePicker(t, "stacked")
	workspace := mux.Location{Instance: "socket", SessionID: "w1", Session: "work"}
	tab := workspace
	tab.WindowID, tab.Window = "w1:t2", "agents"
	p.applyLocations(&mux.Inventory{Scope: "herdr:fixture", Windows: map[string]mux.LocationRecord{
		workspace.Key(): {Location: workspace},
		tab.Key():       {Location: tab, Agents: []string{"1"}, Latest: []string{"1"}},
	}}, nil)
	if len(p.locations.rows) != 5 || p.locations.rows[2].Location != workspace || p.locations.rows[3].Location != tab {
		t.Fatalf("expected one workspace row and one tab row: %+v", p.locations.rows)
	}
	p.chooseLocation(p.locations.rows[3])
	if len(p.matches) != 1 || session.Key(p.Sessions[p.matches[0]]) != "1" {
		t.Fatal("tab did not filter to the placed session")
	}
	targets, ok := p.resumeLocations([]session.Session{p.Sessions[p.matches[0]]}, true)
	if !ok || targets["1"] != tab {
		t.Fatalf("resume target = %+v, %v", targets, ok)
	}
}

func TestLiveSessionFollowsItsMuxTarget(t *testing.T) {
	old := mux.Location{Instance: "server", SessionID: "space", WindowID: "before"}
	next := old
	next.WindowID = "after"
	l := locationSidebar{records: map[string]mux.LocationRecord{old.Key(): {Location: old, Agents: []string{"running"}}, next.Key(): {Location: next}}, native: map[string]mux.Pane{"running": {Location: next}}}
	l.rebuild()
	for _, tc := range []struct {
		row  locationRow
		want bool
	}{
		{locationRow{Location: old}, false}, {locationRow{Location: next}, true}, {locationRow{unlocated: true}, false},
	} {
		l.selectRow(tc.row)
		if l.matches("running") != tc.want {
			t.Errorf("selected %v: want %v", tc.row, tc.want)
		}
	}
	l.selectRow(locationRow{Location: next})
	if !l.matches("running") || l.matches("saved") {
		t.Fatal("live target must match only its running session")
	}
}

func TestLocationChoiceMarksCurrentWaitingWindow(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.sc.cols = 50
	out, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	p.sc.out, p.sc.events = out, make(chan ev, 1)
	p.locations.hidden = true
	current := mux.Location{Instance: "server", SessionID: "s", Session: "work", WindowID: "@1", Window: strings.Repeat("界", 30)}
	other := current
	other.WindowID = "@2"
	p.locations.native = map[string]mux.Pane{"1": {Location: current}}
	p.Meta = map[string]view.RowMeta{"1": {Runtime: state.Runtime{Waiting: "auth"}}}
	p.updateUnread(false, nil)
	p.recompute()
	p.sc.events <- ev{t: evEnter}
	rows := []locationRow{{Location: current}, {Location: other}}
	if chosen, ok := p.chooseLocationFrom("Move to Location", rows, false); !ok || chosen.Location != current {
		t.Fatal("marked destination was not selectable")
	}
	frame := view.StripANSI(strings.Join(p.sc.lastFrame, "\n"))
	if !strings.Contains(frame, "@1 •  │") || !strings.Contains(frame, "@2") || strings.Count(frame, "•") != 1 {
		t.Fatalf("attention dot or duplicate window IDs are misplaced:\n%s", frame)
	}
	p.locations.native["1"] = mux.Pane{Location: other}
	p.recompute()
	if p.locations.activityDot(rows[0]) != "" || p.locations.activityDot(rows[1]) == "" {
		t.Fatal("attention did not move with the session")
	}
}

func TestGroupedLocationTreeAlignment(t *testing.T) {
	for _, dim := range []string{"host", "mux"} {
		t.Run(dim, func(t *testing.T) {
			p := mousePicker(t, "stacked")
			a, b := historyLocation("work", "build"), historyLocation("work", "review")
			a.Instance, b.Instance = "tmux::server", "tmux::server"
			live := map[string]mux.LocationRecord{a.Key(): {Location: a}, b.Key(): {Location: b}}
			l := &p.locations
			*l = locationSidebar{scope: "composite:test", groupBy: dim, hosts: []string{"local", "remote"},
				muxNames: []string{"tmux", "herdr"}, records: live, live: live, origin: b, focused: true}
			if dim == "host" {
				l.muxNames = []string{"tmux"}
			}
			l.rebuild()
			l.markLocation(a, locationNeedsInput)
			l.selectRow(l.visible[3])
			draw := func(w int) []string {
				t.Helper()
				lines := make([]string, l.firstRowY()+len(l.visible))
				p.drawLocations(lines, w)
				rows := lines[l.firstRowY():]
				for i, line := range rows {
					rows[i] = view.StripANSI(line)
					if view.Width(line) != w || !strings.HasSuffix(rows[i], "│") {
						t.Fatalf("misaligned divider at width %d: %q", w, line)
					}
				}
				return rows
			}
			header := l.visible[2].sectionHeader
			for _, w := range []int{27, 38} {
				rows := draw(w)
				for i, want := range []string{"  All Locations", "  Live Locations", "  ▾ " + header, "›   ▾ work", "     ├─ build", "     └─ review", "  No Location"} {
					if !strings.HasPrefix(rows[i], want) {
						t.Fatalf("want prefix %q:\n%s", want, strings.Join(rows, "\n"))
					}
				}
				for i, want := range []string{" 2 │", " • │", " • │", " ← │"} {
					if !strings.HasSuffix(rows[i+2], want) {
						t.Fatalf("want aligned suffix %q on %q", want, rows[i+2])
					}
				}
			}
			if got := draw(12)[5]; got != "     └r… ← │" {
				t.Fatalf("narrow origin: %q", got)
			}
			l.markLocation(b, locationUnread)
			if got := draw(27)[5]; !strings.HasSuffix(got, " ← • │") {
				t.Fatalf("origin and unread: %q", got)
			}
			if got := draw(12)[5]; got != "     └r…←• │" {
				t.Fatalf("narrow origin and unread: %q", got)
			}
			p.toggleLocationsFit()
			if got := draw(p.sidebarWidth())[5]; got != "     └─ review ← • │" {
				t.Fatalf("auto-fit missed a marker or tree level: %q", got)
			}
			l.collapsed = map[string]bool{l.visible[2].groupKey: true}
			l.filterRows()
			if got := draw(27)[2]; !strings.HasPrefix(got, "› ▸ "+header) || !strings.HasSuffix(got, " 2 • │") {
				t.Fatalf("collapsed group: %q", got)
			}
			l.query = "build"
			l.filterRows()
			if got := draw(27)[0]; !strings.HasPrefix(got, "› ▫ work / build") || !strings.HasSuffix(got, " • │") {
				t.Fatalf("flat search result: %q", got)
			}
		})
	}
}

func TestLocationActivityDots(t *testing.T) {
	p := mousePicker(t, "stacked")
	parent := mux.Location{Instance: "desktop", SessionID: "space"}
	first, second := parent, parent
	first.WindowID, second.WindowID = "first", "second"
	p.locations.native = map[string]mux.Pane{"0": {Location: first}, "1": {Location: second}}
	p.Meta = map[string]view.RowMeta{
		"0": {Runtime: state.Runtime{Waiting: "input"}},
		"1": {Runtime: state.Runtime{Activity: state.Working}},
	}
	check := func(loc mux.Location, want string) {
		t.Helper()
		if got := p.locations.activityDot(locationRow{Location: loc}); got != want {
			t.Fatalf("dot for %q = %q, want %q", loc.Key(), got, want)
		}
	}
	red := " " + view.ANSI("31", "•") + " "
	p.updateUnread(false, nil)
	p.recompute()
	check(first, red)
	check(second, "")
	check(parent, red)
	p.Meta["0"] = view.RowMeta{Runtime: state.Runtime{Activity: state.Working}}
	p.updateUnread(false, nil)
	p.recompute()
	check(first, "")
	check(parent, "")
	if p.attention != 0 {
		t.Fatal("a working session was counted as needing attention")
	}
	delete(p.locations.native, "1")
	p.recompute()
	check(second, "")
	check(parent, "")
}

func TestLiveLocationsWithUnwritableHistory(t *testing.T) {
	p := mousePicker(t, "stacked")
	path := t.TempDir() + "/not-a-directory"
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", path)
	origin := mux.Location{Instance: "fixture", SessionID: "space", Session: "Orchard", WindowID: "tab", Window: "Seedbed"}
	p.locations.hideClosed = true
	p.applyLocations(&mux.Inventory{Scope: "herdr-app:fixture", Origin: origin, Windows: map[string]mux.LocationRecord{origin.Key(): {Location: origin}}}, nil)
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"Live Locations", "← Orchard / Seedbed", "Seedbed", "←"} {
		if !strings.Contains(frame, want) {
			t.Errorf("missing %q", want)
		}
	}
	p.chooseLocation(locationRow{Location: origin})
	if !p.liveWindowSelected() || len(p.matches) != 0 {
		t.Fatal("agentless live tab lost or populated with session rows")
	}
}

func TestCollapsibleParentLocations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	w1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	w2 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "web"}
	p.applyLocations(&mux.Inventory{
		Scope: "tmux:test",
		Windows: map[string]mux.LocationRecord{
			w1.Key(): {Location: w1},
			w2.Key(): {Location: w2},
		},
	}, nil)
	p.locations.focused = true

	parent := locationRow{Location: mux.Location{Instance: "1:1", SessionID: "$1", Session: "work"}}
	p.chooseLocation(parent)
	initialVis := len(p.locations.visible)
	if initialVis < 5 {
		t.Fatalf("expected parent + 2 children visible, got %d rows", initialVis)
	}

	// Space collapses parent and hides its two child Targets.
	p.handleLocationKey(ev{t: evRune, r: ' '})
	if len(p.locations.visible) != initialVis-2 {
		t.Fatalf("collapse should hide 2 children: got %d, want %d", len(p.locations.visible), initialVis-2)
	}
	if saved := loadPrefs(); len(saved.CollapsedLocations) != 1 {
		t.Fatalf("expected collapsed parent persisted in ui.json, got %+v", saved.CollapsedLocations)
	}

	// Filtering still finds collapsed children.
	p.locations.query = "web"
	p.locations.filterRows()
	if len(p.locations.visible) != 1 || p.locations.visible[0].Window != "web" {
		t.Fatalf("filter must surface collapsed child Target, got %+v", p.locations.visible)
	}

	// Clearing filter returns to collapsed state; Space expands again.
	p.locations.query = ""
	p.locations.filterRows()
	p.chooseLocation(parent)
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "space expand") {
		t.Fatalf("collapsed parent hint missing space expand: %q", hint)
	}
	// Lowercase `l` expands a collapsed parent first, then focuses Sessions on the next press.
	p.handleLocationKey(ev{t: evRune, r: 'l'})
	if len(p.locations.visible) != initialVis || !p.locations.focused {
		t.Fatalf("first l on collapsed parent should expand and stay focused: rows=%d focused=%v", len(p.locations.visible), p.locations.focused)
	}
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "space collapse") {
		t.Fatalf("expanded parent hint missing space collapse: %q", hint)
	}
	p.handleLocationKey(ev{t: evRune, r: 'l'})
	if p.locations.focused {
		t.Fatal("second l on expanded parent should focus Sessions")
	}
}

func TestMuxHeaderCountsLiveOwnersWhileBrowsingHistory(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.hostMux = "tmux"
	tmuxLoc := mux.Location{Instance: "tmux::fixture", SessionID: "work", WindowID: "1"}
	offline := mux.Location{Instance: "herdr::fixture", SessionID: "studio", WindowID: "2"}
	l := &p.locations
	*l = locationSidebar{
		scope: "composite:fixture", focused: true, hideClosed: true,
		muxNames: []string{"tmux", "zellij"},
		live:     map[string]mux.LocationRecord{tmuxLoc.Key(): {Location: tmuxLoc}},
		records:  map[string]mux.LocationRecord{tmuxLoc.Key(): {Location: tmuxLoc}, offline.Key(): {Location: offline}},
	}
	l.rebuild()
	p.handle(ev{t: evRune, r: 'o'})
	if l.hideClosed || p.muxControlLabel() != "tmux +1" {
		t.Errorf("showing closed Locations changed the active mux count: %q", view.StripANSI(p.navbar()))
	}
	l.muxNames = nil
	p.hostMux = "herdr"
	if header := view.StripANSI(p.navbar()); strings.Contains(header, "tmux +") || !strings.Contains(header, "Client: tmux") {
		t.Errorf("only tmux is active: %q", header)
	}
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'X'})
	if l.muxFilter != "herdr" || len(l.visible) != 5 || l.visible[3].Location != offline || !l.visible[3].closed {
		t.Fatalf("offline history not browsable: %q %+v", l.muxFilter, l.visible)
	}
	p.handle(ev{t: evRune, r: 'o'})
	if l.muxFilter != "" || !l.hideClosed {
		t.Fatal("hiding closed Locations retained the history-only filter")
	}
}

func TestCycleMuxFilterInLocationsAndSessions(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	// mousePicker creates Sessions with IDs "0", "1", "2", ...
	tmuxLoc := mux.Location{Instance: "tmux::1:1", SessionID: "$1", Session: "dev", WindowID: "@1", Window: "api"}
	herdrLoc := mux.Location{Instance: "herdr-app::core", SessionID: "sp1", Session: "studio", WindowID: "tab1", Window: "ui"}
	inv := &mux.Inventory{
		Scope: "composite:herdr-app+tmux",
		Windows: map[string]mux.LocationRecord{
			tmuxLoc.Key():  {Location: tmuxLoc, Agents: []string{"0"}, Latest: []string{"0"}},
			herdrLoc.Key(): {Location: herdrLoc, Agents: []string{"1"}, Latest: []string{"1"}},
		},
		LiveSessions: map[string]mux.Pane{
			"0": {ID: "%1", Location: tmuxLoc},
			"1": {ID: "tab1", Location: herdrLoc},
		},
	}
	p.hostMux = "tmux"
	p.applyLocations(inv, nil)
	p.recompute()

	// Default Live Locations shows both live Sessions and elevates the active host mux concisely.
	if got := len(p.matches); got != 2 {
		t.Fatalf("unfiltered Live Locations: got %d sessions, want 2", got)
	}
	frame := view.StripANSI(strings.Join(p.frameLines(), "\n"))
	for _, want := range []string{"↻ tmux +1", "tmux", "herdr-app"} {
		if !strings.Contains(frame, want) {
			t.Errorf("frame missing %q:\n%s", want, frame)
		}
	}
	if strings.Contains(frame, "herdr-app+tmux") {
		t.Errorf("frame still shows redundant spelled-out mux list:\n%s", frame)
	}

	// Focus Locations: X Client:all hint is visible right in the Locations hint bar.
	p.locations.focused = true
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "X Client:all") {
		t.Fatalf("Locations hint missing X Client:all: %q", hint)
	}

	// Press X in Locations: cycles all -> herdr-app.
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'X'})
	if p.locations.muxFilter != "herdr-app" {
		t.Fatalf("first X in Locations: muxFilter = %q, want herdr-app", p.locations.muxFilter)
	}
	if len(p.matches) != 1 || session.Key(p.Sessions[p.matches[0]]) != "1" {
		t.Fatalf("herdr-app filter sessions = %v, want only session 1", p.matches)
	}
	for _, r := range p.locations.visible {
		if r.SessionID != "" && locationOwner(r.Location) != "herdr-app" {
			t.Fatalf("unexpected non-herdr-app location visible: %+v", r)
		}
	}
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "X Client:herdr-app") {
		t.Fatalf("Locations hint missing X Client:herdr-app: %q", hint)
	}

	// Unfocus Locations (Sessions focus) and press X: cycles herdr-app -> tmux.
	p.locations.focused = false
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'X'})
	if p.locations.muxFilter != "tmux" {
		t.Fatalf("second X in Sessions: muxFilter = %q, want tmux", p.locations.muxFilter)
	}
	if len(p.matches) != 1 || session.Key(p.Sessions[p.matches[0]]) != "0" {
		t.Fatalf("tmux filter sessions = %v, want only session 0", p.matches)
	}

	// No Location must still exclude located sessions from BOTH muxes.
	p.chooseLocation(locationRow{unlocated: true})
	for _, i := range p.matches {
		k := session.Key(p.Sessions[i])
		if k == "0" || k == "1" {
			t.Fatalf("located session %q leaked into No Location while muxFilter=tmux", k)
		}
	}

	// Clicking Mux navbar control cycles tmux -> all.
	body, _ := p.navbarParts()
	plainNav := view.StripANSI(body)
	at := strings.Index(plainNav, "↻ tmux")
	if at < 0 {
		t.Fatalf("navbar missing ↻ tmux: %q", plainNav)
	}
	if ctrl := p.navControlAt(view.Width(plainNav[:at]) + 2); ctrl != "mux" {
		t.Fatalf("navControlAt = %q, want mux", ctrl)
	}
	p.sc.events <- ev{t: evEsc}
	p.cycleNavControl("mux")
	if p.locations.muxFilter != "" {
		t.Fatalf("third cycle: muxFilter = %q, want empty", p.locations.muxFilter)
	}

	// Ctrl-r resets an active mux filter back to all.
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'X'})
	if p.locations.muxFilter == "" {
		t.Fatal("expected muxFilter set before Ctrl-r")
	}
	p.handle(ev{t: evCtrl, r: 'r'})
	if p.locations.muxFilter != "" {
		t.Fatalf("Ctrl-r did not clear muxFilter: got %q", p.locations.muxFilter)
	}
}

func TestLocationsGroupByHostAndRemoteFiltering(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	p.Config.DefaultLocation = "all"
	localLive := mux.Location{Instance: "s1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	localClosed := mux.Location{Instance: "s1", SessionID: "$9", Session: "old", WindowID: "@9", Window: "legacy"}
	remoteTarget := mux.Location{Instance: "worker-a::tmux", SessionID: "$0", Session: "lab", WindowID: "@1", Window: "agent"}

	p.Sessions = []session.Session{
		{Details: session.Details{ID: "l1", Harness: "codex"}},
		{Details: session.Details{ID: "r1", Harness: "codex"}, Host: "worker-a"},
	}
	p.Meta = map[string]view.RowMeta{
		"l1":          {Runtime: state.Runtime{State: state.Live}},
		"worker-a/r1": {Runtime: state.Runtime{State: state.Live}},
	}
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostLocal, Sessions: 1},
		{Name: "worker-a", State: view.HostOnline, Sessions: 1},
		{Name: "worker-b", State: view.HostOnline, Sessions: 0},
	}
	p.RemoteLocations = []RemoteLocation{
		{
			LocationRecord: mux.LocationRecord{
				Location: remoteTarget,
				Agents:   []string{"worker-a/r1"},
				Latest:   []string{"worker-a/r1"},
			},
			Host: "worker-a",
		},
	}
	inv := mux.Inventory{
		Scope: "tmux:fixture",
		Windows: map[string]mux.LocationRecord{
			localLive.Key(): {Location: localLive, Agents: []string{"l1"}, Latest: []string{"l1"}},
		},
		LiveSessions: map[string]mux.Pane{
			"l1": {ID: "%1", Location: localLive, SessionID: "l1"},
		},
	}
	p.syncLocationPeers()
	p.applyLocationsWithRecords(&inv, nil, map[string]mux.LocationRecord{
		localLive.Key():   {Location: localLive, Agents: []string{"l1"}, Latest: []string{"l1"}},
		localClosed.Key(): {Location: localClosed},
	}, nil)
	p.recompute()

	if dims := p.locations.groupDims(); !slices.Equal(dims, []string{"", "host"}) {
		t.Fatalf("groupDims = %v, want [\"\" host]", dims)
	}
	p.locations.focused = true
	p.sc.cols = 140
	if hint := view.StripANSI(p.hintLine()); !strings.Contains(hint, "b group:none") {
		t.Fatalf("Locations hint missing b group:none: %q", hint)
	}
	if frame := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(frame, "Group: ↻ None") {
		t.Fatalf("Locations toolbar missing Group: ↻ None:\n%s", frame)
	}

	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'b'})
	if p.locations.groupBy != "host" || p.locations.activeGroupBy() != "host" {
		t.Fatalf("b in Locations did not group by host: groupBy=%q active=%q", p.locations.groupBy, p.locations.activeGroupBy())
	}
	if frame := view.StripANSI(strings.Join(p.frameLines(), "\n")); !strings.Contains(frame, "Group: ↻ Host") {
		t.Fatalf("Locations toolbar missing Group: ↻ Host:\n%s", frame)
	}
	var headers []string
	for _, r := range p.locations.visible {
		if r.sectionHeader != "" {
			headers = append(headers, r.sectionHeader)
		}
	}
	if !slices.Equal(headers, []string{"local", "worker-a"}) {
		t.Fatalf("section headers = %v, want [local worker-a]", headers)
	}
	if got := loadPrefs().locationsGroupBy(); got != "host" {
		t.Fatalf("persisted locationsGroupBy = %q, want host", got)
	}

	var remoteRow locationRow
	for _, r := range p.locations.visible {
		if r.remote() && r.IsTarget() {
			remoteRow = r
			break
		}
	}
	if remoteRow.SessionID == "" {
		t.Fatalf("remote Target missing from visible rows: %+v", p.locations.visible)
	}
	p.chooseLocation(remoteRow)
	if len(p.matches) != 1 || session.Key(p.Sessions[p.matches[0]]) != "worker-a/r1" {
		t.Fatalf("selecting remote Target filtered matches = %v, want worker-a/r1", p.matches)
	}
	if p.locations.historyRow("worker-a/r1") {
		t.Fatal("live remote session must not be marked as dim history row")
	}
	if remoteRow.moveDestination() {
		t.Fatal("remote Location must not be a local move destination")
	}
	if _, kind := p.locations.creation(); kind != "" {
		t.Fatalf("remote Location creation kind = %q, want empty", kind)
	}
	p.editLocation("R")
	if !strings.Contains(view.StripANSI(p.flashText), "read-only") {
		t.Fatalf("expected read-only flash on remote editLocation, got %q", p.flashText)
	}

	p.locations.hostFilter = "worker-a"
	p.locations.rebuild()
	if p.locations.activeGroupBy() != "" {
		t.Fatalf("activeGroupBy with hostFilter = %q, want empty", p.locations.activeGroupBy())
	}
	if p.locations.groupBy != "host" {
		t.Fatalf("hostFilter should preserve saved groupBy=host, got %q", p.locations.groupBy)
	}
	p.locations.hostFilter = ""
	p.locations.rebuild()
	if p.locations.activeGroupBy() != "host" {
		t.Fatalf("clearing hostFilter did not restore activeGroupBy=host, got %q", p.locations.activeGroupBy())
	}
}

func TestLocationsGroupByHostAccordionCollapse(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	p := mousePicker(t, "stacked")
	p.Config.DefaultLocation = "all"
	localTarget := mux.Location{Instance: "s1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "api"}
	remoteTarget := mux.Location{Instance: "worker-a::tmux", SessionID: "$0", Session: "lab", WindowID: "@1", Window: "agent"}

	p.Sessions = []session.Session{
		{Details: session.Details{ID: "l1", Harness: "codex"}},
		{Details: session.Details{ID: "r1", Harness: "codex"}, Host: "worker-a"},
	}
	p.Meta = map[string]view.RowMeta{
		"l1":          {Runtime: state.Runtime{State: state.Live}},
		"worker-a/r1": {Runtime: state.Runtime{State: state.Live}},
	}
	p.Hosts = []view.HostStatus{
		{Name: "local", State: view.HostLocal, Sessions: 1},
		{Name: "worker-a", State: view.HostOnline, Sessions: 1},
	}
	p.RemoteLocations = []RemoteLocation{
		{
			LocationRecord: mux.LocationRecord{
				Location: remoteTarget,
				Agents:   []string{"worker-a/r1"},
				Latest:   []string{"worker-a/r1"},
			},
			Host: "worker-a",
		},
	}
	inv := mux.Inventory{
		Scope: "tmux:fixture",
		Windows: map[string]mux.LocationRecord{
			localTarget.Key(): {Location: localTarget, Agents: []string{"l1"}, Latest: []string{"l1"}},
		},
		LiveSessions: map[string]mux.Pane{
			"l1": {ID: "%1", Location: localTarget, SessionID: "l1"},
		},
	}
	p.syncLocationPeers()
	p.applyLocations(&inv, nil)
	p.locations.focused = true
	p.sc.events <- ev{t: evEsc}
	p.handle(ev{t: evRune, r: 'b'})
	if p.locations.activeGroupBy() != "host" {
		t.Fatalf("expected host grouping, got %q", p.locations.activeGroupBy())
	}

	var workerHdr locationRow
	for _, r := range p.locations.visible {
		if r.sectionHeader == "worker-a" {
			workerHdr = r
			break
		}
	}
	if workerHdr.sectionHeader == "" || workerHdr.groupKey != "group:host:worker-a" {
		t.Fatalf("missing worker-a accordion header: %+v", p.locations.visible)
	}
	p.chooseLocation(workerHdr)
	if _, kind := p.locations.creation(); kind != "" {
		t.Fatalf("group header must not allow creation, got %q", kind)
	}
	if len(p.matches) != 1 || session.Key(p.Sessions[p.matches[0]]) != "worker-a/r1" {
		t.Fatalf("selecting worker-a group filtered matches = %v, want worker-a/r1", p.matches)
	}

	beforeVis := len(p.locations.visible)
	p.handleLocationKey(ev{t: evRune, r: ' '})
	if len(p.locations.visible) != beforeVis-2 {
		t.Fatalf("collapsing worker-a should hide parent + target: got %d, want %d", len(p.locations.visible), beforeVis-2)
	}
	if saved := loadPrefs(); !slices.Contains(saved.CollapsedLocations, "group:host:worker-a") {
		t.Fatalf("expected group:host:worker-a persisted in ui.json, got %+v", saved.CollapsedLocations)
	}

	p.locations.query = "agent"
	p.locations.filterRows()
	if len(p.locations.visible) != 1 || p.locations.visible[0].Window != "agent" {
		t.Fatalf("filter should reveal Target inside collapsed host group, got %+v", p.locations.visible)
	}
	p.locations.query = ""
	p.locations.filterRows()
	p.chooseLocation(workerHdr)

	p.handleLocationKey(ev{t: evRune, r: 'l'})
	if len(p.locations.visible) != beforeVis || !p.locations.focused {
		t.Fatalf("first l on collapsed host group should expand and stay focused: rows=%d focused=%v", len(p.locations.visible), p.locations.focused)
	}
	p.handleLocationKey(ev{t: evRune, r: 'l'})
	if p.locations.focused {
		t.Fatal("second l on expanded host group should focus Sessions")
	}

	p.locations.focused = true
	p.handleLocationKey(ev{t: evRune, r: '-'})
	for _, r := range p.locations.visible {
		if r.SessionID != "" {
			t.Fatalf("collapse all should hide all grouped Locations, found %+v", r)
		}
	}
	p.handleLocationKey(ev{t: evRune, r: '='})
	if len(p.locations.visible) != beforeVis {
		t.Fatalf("expand all should restore all Locations: got %d, want %d", len(p.locations.visible), beforeVis)
	}
}

func TestLiveIncludesRuntimeConfirmedLocalSessionWithoutTarget(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Meta = map[string]view.RowMeta{"2": {Runtime: state.Runtime{State: state.Live}}}
	p.locations.hideClosed = true
	p.applyLocations(&mux.Inventory{Scope: "tmux:example", Windows: map[string]mux.LocationRecord{}}, nil)
	p.chooseLocation(locationRow{liveOnly: true})
	if len(p.matches) != 1 || p.Sessions[p.matches[0]].ID != "2" {
		t.Fatalf("live matches %v", p.matches)
	}
	if _, claimed := p.locations.native["2"]; claimed {
		t.Fatal("live filter created a pane association")
	}
}
