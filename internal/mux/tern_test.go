package mux

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

func TestTernTargetIdentity(t *testing.T) {
	// The daemon issues 64-bit IDs. Visible tab positions, names and titles
	// can all be equal in different parents and can change during a move.
	s := ternSnapshot{instance: "socket-a"}
	if err := json.Unmarshal([]byte(`{"sessions":[{"id":1,"name":"a","tabs":[{"id":2,"name":"dev","number":1,"blocks":[{"id":3,"live":true,"focused":true}]}]},{"id":4294967297,"name":"b","tabs":[{"id":4294967298,"name":"dev","number":1,"blocks":[{"id":9007199254740993,"live":true,"focused":true}]}]}]}`), &s); err != nil {
		t.Fatal(err)
	}
	target, _, err := s.find("socket-a-9007199254740993")
	if err != nil {
		t.Fatal(err)
	}
	target.Window = "old"
	_, tab, err := s.lookup(target)
	if err != nil {
		t.Fatal(err)
	}
	if id, err := tab.anchor(); err != nil || id != "9007199254740993" {
		t.Fatal(id, err)
	}
	other := target
	other.SessionID = "1"
	if _, _, err = s.lookup(other); err == nil {
		t.Fatal("accepted the right tab in the wrong parent")
	}
	tab.Blocks[0].Hibernated = true
	if _, err := tab.anchor(); err == nil {
		t.Fatal("selected hibernated block")
	}
	s.instance = "socket-b"
	if _, _, err = s.lookup(target); err == nil {
		t.Fatal("followed recycled tab ID")
	}
	if _, _, err = s.find("socket-a-3"); err == nil {
		t.Fatal("followed recycled block ID")
	}
}

func TestTernCallerScope(t *testing.T) {
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID", "TERN_PANE_SOCKET"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "")
	if New("tern").Active() {
		t.Fatal("Tern without a scoped socket")
	}
	t.Setenv("TERN_PANE_SOCKET", t.TempDir()+"/daemon.sock")
	m := currentTern()
	if !m.Active() {
		t.Fatal("first window not recognized")
	}
	t.Setenv("TERN_WINDOW_KEY", "2")
	if m.Active() || m.scope() == currentTern().scope() {
		t.Fatal("Tern windows share routing state")
	}
	t.Setenv("TERN_PANE", "@focused")
	if currentTern().Active() {
		t.Fatal("relative selector recognized as caller ID")
	}
}

func TestTernForegroundOMPAndPi(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Tern integration is Unix-only")
	}
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("XDG_CONFIG_HOME", root)
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
		t.Setenv(k, "")
	}
	pid := os.Getpid()
	ternBin := filepath.Join(root, "fake-tern")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = process ]; then printf '{\"pane\":3,\"group\":%d}\\n'; exit 0; fi\nexit 1\n", pid)
	if err := os.WriteFile(ternBin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
	t.Setenv("TERN_EXE", ternBin)

	cfg := config.Default()
	names := cfg.HarnessNames()
	oldArgv := processArgvFn
	t.Cleanup(func() { processArgvFn = oldArgv })
	registered := map[int]ternOwner{
		pid: {id: "10000000-0000-4000-8000-000000000099", entry: live.Entry{PID: pid, Cmd: "omp --session-id 10000000-0000-4000-8000-000000000099"}},
	}

	inspect := func(argv []string) Pane {
		processArgvFn = func(got int) []string {
			if got == pid {
				return argv
			}
			return nil
		}
		p := Pane{ID: "tern:fixture-3", Location: Location{Instance: "tern:fixture", SessionID: "1", WindowID: "2"}}
		currentTern().foreground(context.Background(), "3", &p, cfg, names, registered)
		return p
	}

	// Direct omp binary sets Agent="omp" from live foreground observation without tagging.
	p := inspect([]string{"/opt/homebrew/bin/omp", "--session-id", "10000000-0000-4000-8000-000000000099"})
	if p.PID != pid || p.Cmd != "omp" || p.Agent != "omp" || p.Tag != "" {
		t.Fatalf("direct omp foreground = %+v", p)
	}

	// Interpreter-wrapped omp resolves to Agent="omp" without tagging.
	p = inspect([]string{"bun", "/usr/local/bin/omp", "--session-id", "10000000-0000-4000-8000-000000000099"})
	if p.PID != pid || p.Cmd != "omp" || p.Agent != "omp" || p.Tag != "" {
		t.Fatalf("interpreter omp foreground = %+v", p)
	}

	// Replaced foreground process or shell must never carry omp identity or stale tag.
	for _, argv := range [][]string{{"-zsh"}, {"cat", "file.txt"}} {
		p = inspect(argv)
		if p.Agent != "" || p.Tag != "" || IsOMPPane(p) {
			t.Fatalf("replacement %v leaked omp identity: %+v", argv, p)
		}
	}

	// Interpreter-wrapped Pi resolves Cmd="pi" for PiRoute identification.
	p = inspect([]string{"node", "/usr/local/bin/pi", "--session-id", "10000000-0000-4000-8000-000000000088"})
	if p.PID != pid || p.Cmd != "pi" || !IsPiPaneForConfig(p, names, cfg.Harnesses) {
		t.Fatalf("interpreter pi foreground = %+v", p)
	}
}

func TestTernFocusSessionSafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Tern integration is Unix-only")
	}
	root := t.TempDir()
	for _, k := range []string{"TMUX", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "3")
	t.Setenv("TERN_WINDOW_KEY", "win-1")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(root, "daemon.sock"))
	tm := currentTern()

	stub := &stubCompositeMux{active: true}
	// Native Tern target delegates directly to m.Focus without tmux viewer lookup.
	if err := FocusSession(stub, nil, "tern::tern:abc-1-3"); err != nil {
		t.Fatalf("native Tern focus failed: %v", err)
	}
	if len(stub.focused) != 1 || stub.focused[0] != "tern::tern:abc-1-3" {
		t.Fatalf("focused = %v", stub.focused)
	}

	loc := Location{Instance: "tmux::100:200", SessionID: "$1", WindowID: "@2", Session: "work", Window: "dev"}
	baseInv := func(p Pane) *Inventory {
		return &Inventory{
			Scope:        "composite:tern+tmux",
			memberScopes: map[string]string{"tern": tm.scope(), "tmux": "tmux:/tmp/tmux-test.sock"},
			Windows:      map[string]LocationRecord{loc.Key(): {Location: loc}},
			Panes:        []Pane{p},
		}
	}
	// Reject stale Tern scope, invalid tmux IDs, dead panes, shells, locked Codex, missing rootPID.
	if err := FocusSession(stub, nil, "tmux::%5"); err == nil {
		t.Fatal("accepted tmux target without inventory")
	}
	if err := FocusSession(stub, &Inventory{Scope: "composite:tern+tmux", memberScopes: map[string]string{"tern": "tern:other"}}, "tmux::%5"); err == nil {
		t.Fatal("accepted tmux target with mismatched Tern window scope")
	}
	for _, tc := range []struct {
		name   string
		target string
		pane   Pane
	}{
		{"invalid id", "tmux::notapane", Pane{ID: "tmux::notapane", Location: loc, Cmd: "omp", rootPID: 42}},
		{"dead pane", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", Dead: true, rootPID: 42}},
		{"shell pane", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "zsh", rootPID: 42}},
		{"codex elsewhere", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "codex", CodexOpenElsewhere: true, rootPID: 42}},
		{"missing root pid", "tmux::%5", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", rootPID: 0}},
		{"missing pane", "tmux::%9", Pane{ID: "tmux::%5", Location: loc, Cmd: "omp", rootPID: 42}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := FocusSession(stub, baseInv(tc.pane), tc.target); err == nil {
				t.Fatalf("accepted unsafe tmux viewer target %s", tc.name)
			}
		})
	}

	viewerPane := Pane{
		ID:       "%5",
		rootPID:  4242,
		Cmd:      "resolved-not-used",
		rawCmd:   "omp",
		Tag:      "sess-1",
		Location: Location{Instance: "100:200", SessionID: "$1", WindowID: "@2"},
	}
	args := ternViewerArgs("/tmp/tmux-test.sock", viewerPane) // portable-ok: literal socket in expected argv
	if len(args) != 10 || args[7] != ternViewerCondition(viewerPane) {
		t.Fatalf("unexpected ternViewerArgs shape: %q", args)
	}
	cond, commands := args[7], args[8]
	for _, want := range []string{
		"#{==:#{pane_dead},0}",
		"#{==:#{pane_pid},4242}",
		"#{!=:#{pane_current_command},zsh}",
		"#{==:#{pane_current_command},omp}",
		"#{==:#{@ax_session},sess-1}",
		"#{==:#{session_id},$1}",
		"#{==:#{window_id},@2}",
		"#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},100:200 %5 0}",
	} {
		if !strings.Contains(cond, want) {
			t.Fatalf("ternViewerCondition missing %q in %q", want, cond)
		}
	}
	if strings.Contains(cond, "resolved-not-used") {
		t.Fatalf("ternViewerCondition used Cmd instead of rawCmd: %q", cond)
	}
	joined := strings.Join(args[:7], " ")
	if joined != "-N -S /tmp/tmux-test.sock if-shell -F -t $1:@2.%5" {
		t.Fatalf("unexpected tmux target prefix: %q", joined)
	}
	for _, want := range []string{
		"new-session -d -s " + ternViewerPrefix,
		"@ax_viewer 1",
		"status off",
		"detach-on-destroy on",
		"link-window -k -s $1:@2 -t " + ternViewerPrefix,
		"destroy-unattached on",
		"select-pane -Z -t " + ternViewerPrefix,
		":@2.%5",
		"attach-session -E -f ignore-size -t " + ternViewerPrefix,
	} {
		if !strings.Contains(commands, want) {
			t.Fatalf("ternViewerArgs commands missing %q in %q", want, commands)
		}
	}
	if strings.Contains(commands, "new-session -E -f ignore-size -t $1") {
		t.Fatalf("ternViewerArgs must link only the target window, not group the full session: %q", commands)
	}
}

func TestTernDuplicateViewersKeepExactOrigin(t *testing.T) {
	orig := ternViewerClientsFn
	t.Cleanup(func() { ternViewerClientsFn = orig })
	ternViewerClientsFn = func([]string) map[int]ternViewerClient {
		return map[int]ternViewerClient{
			10: {instance: "100:200", windowID: "@1", paneID: "%2"},
			20: {instance: "100:200", windowID: "@1", paneID: "%2"},
			30: {instance: "100:200", windowID: "@1", paneID: "%gone"},
		}
	}
	target := Location{Instance: "tmux::100:200", SessionID: "$1", WindowID: "@1"}
	sock := filepath.Join(t.TempDir(), "s")
	for _, origin := range []int{10, 20, 30} {
		inv := Inventory{Scope: "composite:tern+tmux", memberScopes: map[string]string{"tern": "tern:test", "tmux": "tmux:" + sock},
			Windows: map[string]LocationRecord{target.Key(): {Location: target}},
			Panes:   []Pane{{Location: target, ID: "tmux::%1"}, {Location: target, ID: "tmux::%2"}}}
		for _, pid := range []int{10, 20, 30} {
			loc := Location{Instance: "tern::inst", SessionID: "1", WindowID: fmt.Sprint(pid)}
			id := fmt.Sprintf("tern::inst-%d", pid)
			inv.Windows[loc.Key()] = LocationRecord{Location: loc}
			inv.Panes = append(inv.Panes, Pane{Location: loc, ID: id, Cmd: "tmux", PID: pid})
			if pid == origin {
				inv.Origin, inv.OriginPane = loc, id
			}
		}
		deduplicateTernTmuxViewers(&inv)
		if len(inv.Windows) != 1 || len(inv.viewerPanes) != 3 || len(inv.Panes) != 2 {
			t.Fatalf("viewer leaked into Locations: %+v", inv)
		}
		if origin == 30 {
			if inv.OriginPane != "" {
				t.Fatal("guessed a sibling for a vanished split")
			}
		} else if inv.Origin != target || inv.OriginPane != "tmux::%2" {
			t.Fatalf("origin %d resolved to %+v %s", origin, inv.Origin, inv.OriginPane)
		}
	}
}

func TestDeduplicateTernTmuxViewers(t *testing.T) {
	orig := ternViewerClientsFn
	t.Cleanup(func() { ternViewerClientsFn = orig })
	ternViewerClientsFn = func(sockets []string) map[int]ternViewerClient {
		return map[int]ternViewerClient{
			10101: {instance: "100:200", windowID: "@11", paneID: "%21", pid: 10101},
			10202: {instance: "100:200", windowID: "@12", paneID: "%22", pid: 10202},
			10303: {instance: "100:200", windowID: "@2", paneID: "%2", pid: 10303},
		}
	}

	ternDefaultParent := Location{Instance: "tern::inst", SessionID: "4", Session: "Default"}
	ternDefaultViewerTab := Location{Instance: "tern::inst", SessionID: "4", Session: "Default", WindowID: "10", Window: "tmux demo-alpha / api review"}
	ternProjectParent := Location{Instance: "tern::inst", SessionID: "5", Session: "demo:alpha"}
	ternNativeTab := Location{Instance: "tern::inst", SessionID: "5", Session: "demo:alpha", WindowID: "20", Window: "ui·omp"}
	ternPureViewerTab := Location{Instance: "tern::inst", SessionID: "5", Session: "demo:alpha", WindowID: "21", Window: "tmux ops / core integration"}
	ternMixedTab := Location{Instance: "tern::inst", SessionID: "5", Session: "demo:alpha", WindowID: "22", Window: "mixed split"}

	tmuxParent := Location{Instance: "tmux::100:200", SessionID: "$1", Session: "demo-alpha"}
	tmuxDev := Location{Instance: "tmux::100:200", SessionID: "$1", Session: "demo-alpha", WindowID: "@2", Window: "Development"}
	tmuxReview := Location{Instance: "tmux::100:200", SessionID: "$1", Session: "demo-alpha", WindowID: "@11", Window: "api review"}
	tmuxTernInt := Location{Instance: "tmux::100:200", SessionID: "$12", Session: "ops", WindowID: "@12", Window: "core integration"}

	sock := filepath.Join(t.TempDir(), "tmux-test.sock")
	inv := Inventory{
		Scope: "composite:tern+tmux",
		memberScopes: map[string]string{
			"tern": "tern:scope",
			"tmux": "tmux:" + sock,
		},
		Origin:     ternDefaultViewerTab,
		OriginPane: "tern::inst-101",
		Windows: map[string]LocationRecord{
			ternDefaultParent.Key():    {Location: ternDefaultParent},
			ternDefaultViewerTab.Key(): {Location: ternDefaultViewerTab},
			ternProjectParent.Key():    {Location: ternProjectParent},
			ternNativeTab.Key():        {Location: ternNativeTab},
			ternPureViewerTab.Key():    {Location: ternPureViewerTab},
			ternMixedTab.Key():         {Location: ternMixedTab},
			tmuxParent.Key():           {Location: tmuxParent},
			tmuxDev.Key():              {Location: tmuxDev},
			tmuxReview.Key():           {Location: tmuxReview},
			tmuxTernInt.Key():          {Location: tmuxTernInt},
		},
		Panes: []Pane{
			{Location: ternDefaultViewerTab, ID: "tern::inst-101", PID: 10101, Cmd: "tmux"},
			{Location: ternNativeTab, ID: "tern::inst-201", PID: 10404, Cmd: "omp", Agent: "omp", SessionID: "omp-1"},
			{Location: ternPureViewerTab, ID: "tern::inst-211", PID: 10202, Cmd: "tmux"},
			{Location: ternMixedTab, ID: "tern::inst-221", PID: 10303, Cmd: "tmux"},
			{Location: ternMixedTab, ID: "tern::inst-222", PID: 10505, Cmd: "zsh"},
			{Location: tmuxDev, ID: "tmux::%2", PID: 20101, Cmd: "node"},
			{Location: tmuxReview, ID: "tmux::%21", PID: 20202, Cmd: "codex"},
			{Location: tmuxTernInt, ID: "tmux::%22", PID: 20303, Cmd: "agy"},
		},
	}

	deduplicateTernTmuxViewers(&inv)

	// Pure viewer tabs and empty viewer-only parent must be hidden from Windows.
	for _, hidden := range []Location{ternDefaultParent, ternDefaultViewerTab, ternPureViewerTab} {
		if _, exists := inv.Windows[hidden.Key()]; exists {
			t.Fatalf("expected pure viewer Location %s to be hidden from Windows", hidden.DisplayPath())
		}
	}
	// Native Tern parent, native tab, mixed native+viewer tab, and tmux Targets remain visible.
	for _, kept := range []Location{ternProjectParent, ternNativeTab, ternMixedTab, tmuxParent, tmuxDev, tmuxReview, tmuxTernInt} {
		if _, exists := inv.Windows[kept.Key()]; !exists {
			t.Fatalf("expected non-viewer Location %s to remain visible", kept.DisplayPath())
		}
	}
	// Origin inside a hidden Tern viewer tab resolves to the authoritative tmux Target and pane.
	if inv.Origin.Key() != tmuxReview.Key() || inv.OriginPane != "tmux::%21" {
		t.Fatalf("origin = (%+v, %q), want (%+v, %q)", inv.Origin, inv.OriginPane, tmuxReview, "tmux::%21")
	}
	// Hidden viewer blocks are moved out of inv.Panes and retained in viewerPanes for reuse.
	for _, p := range inv.Panes {
		if p.ID == "tern::inst-101" || p.ID == "tern::inst-211" {
			t.Fatalf("hidden viewer pane %q leaked into inv.Panes", p.ID)
		}
	}
	search := inv.ternViewerSearchPanes()
	found101, found211, found221 := false, false, false
	for _, p := range search {
		switch p.ID {
		case "tern::inst-101":
			found101 = true
		case "tern::inst-211":
			found211 = true
		case "tern::inst-221":
			found221 = true
		}
	}
	if !found101 || !found211 || !found221 {
		t.Fatalf("ternViewerSearchPanes missing viewer blocks: 101=%v 211=%v 221=%v", found101, found211, found221)
	}
}

func TestTernFocusLocationSafety(t *testing.T) {
	td := t.TempDir()
	t.Setenv("TERM_PROGRAM", "tern")
	t.Setenv("TERN_PANE", "1")
	t.Setenv("TERN_PANE_SOCKET", filepath.Join(td, "tern.sock"))
	t.Setenv("TERN_WINDOW_KEY", "")

	scope := currentTern().scope()
	dst := Location{Instance: "tmux::100:200", SessionID: "$1", Session: "proj", WindowID: "@2", Window: "shell"}
	inv := &Inventory{
		Scope:        "composite:tern+tmux",
		memberScopes: map[string]string{"tern": scope, "tmux": "tmux:" + filepath.Join(td, "tmux-test.sock")},
		Windows:      map[string]LocationRecord{dst.Key(): {Location: dst}},
	}
	if _, err := FocusLocation(none{}, nil, dst); err == nil {
		t.Fatal("accepted tmux FocusLocation from Tern without inventory")
	}
	// Dead pane must be rejected.
	inv.Panes = []Pane{{Location: dst, ID: "tmux::%5", rootPID: 4242, rawCmd: "zsh", Dead: true}}
	if _, err := FocusLocation(none{}, inv, dst); err == nil {
		t.Fatal("accepted dead pane in FocusLocation")
	}
	// Target viewer condition allows shells and editors while still checking pane identity and broadcast.
	cond := ternTargetViewerCondition(Pane{
		Location: Location{Instance: "100:200", SessionID: "$1", WindowID: "@2"},
		ID:       "%5",
		rootPID:  4242,
		rawCmd:   "zsh",
	})
	for _, want := range []string{
		"#{==:#{pane_dead},0}",
		"#{==:#{pane_pid},4242}",
		"#{==:#{pane_current_command},zsh}",
		"#{==:#{session_id},$1}",
		"#{==:#{window_id},@2}",
		"#{==:#{pid}:#{start_time} #{pane_id} #{synchronize-panes},100:200 %5 0}",
	} {
		if !strings.Contains(cond, want) {
			t.Fatalf("ternTargetViewerCondition missing %q in %q", want, cond)
		}
	}
	if strings.Contains(cond, "#{!=:#{pane_current_command},zsh}") {
		t.Fatalf("ternTargetViewerCondition must allow shell targets: %q", cond)
	}
}

func TestTernLauncherOpaqueOrigin(t *testing.T) {
	// Window plugins and the daemon need not use the same numeric namespace.
	// The caller, tab and owner would collide if decoded as floating point.
	const raw = `{"sessions":[{"id":1,"shown":true,"tabs":[
		{"id":18014398509481985,"shown":true,"blocks":[
			{"id":7,"live":true},
			{"id":18014398509481986,"live":true},
			{"id":18014398509481987,"command":"exec env AX_ORIGIN_TERN_PANE=4503599627632642 'ax' pick",
			 "live":true,"focused":true,"pip":{"owner":18014398509481986}}]},
		{"id":5,"blocks":[{"id":6,"live":true}]}]}]}`
	const caller, hint, owner = "18014398509481987", "4503599627632642", "18014398509481986"
	t.Setenv("TERN_PANE", caller)
	t.Setenv("AX_ORIGIN_TERN_PANE", hint)
	for _, tc := range []struct {
		name, from, to string
	}{
		{"native owner", "", ""},
		{"stale launch", "PANE=4503599627632642 ", "PANE=45035996276326420 "},
		{"different tab", `"owner":18014398509481986`, `"owner":6`},
		{"dead owner", `"id":18014398509481986,"live":true`, `"id":18014398509481986,"live":false`},
		{"stashed", `"pip":{`, `"pip":{"stashed":"left",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var s ternSnapshot
			if err := json.Unmarshal([]byte(strings.Replace(raw, tc.from, tc.to, 1)), &s); err != nil {
				t.Fatal(err)
			}
			_, block := s.shownBlock()
			origin := s.launcherOrigin(block, hint)
			src, err := s.pickerSource(caller, origin)
			if tc.from != "" {
				if err == nil {
					t.Fatalf("accepted wrong picker owner %s", origin)
				}
				return
			}
			if err != nil || origin != owner || ternID(src.Block) != caller {
				t.Fatalf("wrong picker source %+v via %q: %v", src, origin, err)
			}
			if got, err := s.Sessions[0].Tabs[0].anchor(); err != nil || got != owner {
				t.Fatalf("split anchored to %q, want %s: %v", got, owner, err)
			}
		})
	}
}

func TestTernTabAnchorSkipsPopupCaller(t *testing.T) {
	t.Setenv("TERN_PANE", "99")
	t.Setenv("AX_ORIGIN_TERN_PANE", "42")
	tab := ternTab{
		ID: 10,
		Blocks: []ternBlock{
			{ID: 42, Live: true, Focused: false},
			{ID: 99, Live: true, Focused: true},
		},
	}
	got, err := tab.anchor()
	if err != nil {
		t.Fatalf("anchor() error: %v", err)
	}
	if got != "42" {
		t.Fatalf("anchor() = %q, want origin block \"42\" instead of popup caller \"99\"", got)
	}
}
