package mux

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestRememberLocationsCrashSafePaneOccupancy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	scope := "tmux:/tmp/test-crash.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	w1 := Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ax"}
	w2 := Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@2", Window: "api"}

	// 1. Complete snapshot on Instance 100 with two windows and three active panes.
	inv1 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]LocationRecord{},
	}
	inv1.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: "/repo/ax", Title: "claude"}, "sess-1", "claude", true, now)
	inv1.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 1, ID: "%2", Cwd: "/repo/ax", Title: "codex"}, "sess-2", "codex", false, now)
	inv1.RecordPaneBinding(Pane{Location: w2, WindowIndex: 2, PaneIndex: 0, ID: "%3", Cwd: "/repo/api", Title: "pi"}, "sess-3", "pi", false, now)

	if _, err := RememberLocations(inv1); err != nil {
		t.Fatalf("RememberLocations(inv1): %v", err)
	}

	// 2. Clean exit of sess-2 in w1 and clean close of w2 on the SAME Instance 100.
	inv2 := Inventory{
		Scope:    scope,
		Complete: true,
		Windows:  map[string]LocationRecord{},
	}
	inv2.RecordPaneBinding(Pane{Location: w1, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: "/repo/ax", Title: "claude"}, "sess-1", "claude", true, now.Add(time.Minute))
	if _, err := RememberLocations(inv2); err != nil {
		t.Fatalf("RememberLocations(inv2): %v", err)
	}
	disk, err := EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory: %v", err)
	}
	if got := disk[w1.Key()].Panes; len(got) != 1 || got[0].SessionID != "sess-1" || !got[0].Yolo {
		t.Fatalf("w1 panes after clean exit = %+v, want only sess-1(yolo=true)", got)
	}
	if got := disk[w2.Key()].Panes; len(got) != 0 {
		t.Fatalf("w2 panes after clean window close on same instance = %+v, want empty", got)
	}
	// Agents/Latest history on w2 must still be retained for `o` history view.
	if len(disk[w2.Key()].Agents) != 1 || disk[w2.Key()].Agents[0] != "sess-3" {
		t.Fatalf("w2 history lost after clean close: %+v", disk[w2.Key()])
	}

	// 3. Server 100 crashes; new server 200 starts via tmux-resurrect with empty shells.
	w1New := Location{Instance: "200:1700000500", SessionID: "$0", Session: "work", WindowID: "@0", Window: "ax"}
	invAfterReboot := Inventory{
		Scope:    scope,
		Complete: true,
		Windows: map[string]LocationRecord{
			w1New.Key(): {Location: w1New, WindowIndex: 1, Dirs: []string{"/repo/ax"}},
		},
	}
	if _, err := RememberLocations(invAfterReboot); err != nil {
		t.Fatalf("RememberLocations(invAfterReboot): %v", err)
	}

	diskAfter, err := EditLocationHistory(scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory after reboot: %v", err)
	}
	if got := diskAfter[w1.Key()].Panes; len(got) != 1 || got[0].SessionID != "sess-1" || !got[0].Yolo {
		t.Fatalf("prior instance crash snapshot clobbered after reboot: %+v", got)
	}
}

func TestRememberCompositePreservesPaneRecords(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	rawLoc := Location{Instance: "100:1700000100", SessionID: "$1", Session: "dev", WindowID: "@3", Window: "main"}
	wrapped := wrapCompositeLocation("tmux", rawLoc)
	inv := Inventory{
		Scope:          "composite:tmux+herdr",
		Complete:       true,
		memberScopes:   map[string]string{"tmux": "tmux:/tmp/comp.sock"},
		memberComplete: map[string]bool{"tmux": true},
		Windows:        map[string]LocationRecord{},
	}
	inv.RecordPaneBinding(Pane{
		Location:    wrapped,
		WindowIndex: 3,
		PaneIndex:   2,
		ID:          wrapComposite("tmux", "%9"),
		Cwd:         "/src/app",
		Title:       "codex",
	}, "sess-comp", "codex", true, now)

	if _, err := RememberLocations(inv); err != nil {
		t.Fatalf("RememberLocations composite: %v", err)
	}
	// On native tmux disk scope, PaneID should be unwrapped ("%9").
	native, err := EditLocationHistory("tmux:/tmp/comp.sock", nil)
	if err != nil {
		t.Fatalf("EditLocationHistory native: %v", err)
	}
	rec := native[rawLoc.Key()]
	if len(rec.Panes) != 1 || rec.Panes[0].PaneID != "%9" || rec.Panes[0].PaneIndex != 2 || !rec.Panes[0].Yolo || rec.WindowIndex != 3 {
		t.Fatalf("native pane record mismatch: %+v", rec)
	}

	// Reading back via composite scope wraps PaneID again ("tmux::%9").
	combined, err := EditLocationHistory(inv.Scope, nil)
	if err != nil {
		t.Fatalf("EditLocationHistory composite: %v", err)
	}
	crec := combined[wrapped.Key()]
	if len(crec.Panes) != 1 || crec.Panes[0].PaneID != "tmux::%9" || crec.Panes[0].SessionID != "sess-comp" {
		t.Fatalf("composite pane record mismatch: %+v", crec)
	}
}

func TestParseTmuxInstanceTime(t *testing.T) {
	if got := ParseTmuxInstanceTime("3021:1797268688"); got != 1797268688 {
		t.Fatalf("ParseTmuxInstanceTime plain = %d, want 1797268688", got)
	}
	if got := ParseTmuxInstanceTime("tmux::3021:1797268688"); got != 1797268688 {
		t.Fatalf("ParseTmuxInstanceTime composite = %d, want 1797268688", got)
	}
	if got := ParseTmuxInstanceTime("not-a-tmux-instance"); got != 0 {
		t.Fatalf("ParseTmuxInstanceTime invalid = %d, want 0", got)
	}
}

func TestBuildAtomicRestoreCond(t *testing.T) {
	cond, err := buildAtomicRestoreCond(Location{Instance: "200:1700000500", SessionID: "$0", WindowID: "@3"}, 42)
	if err != nil {
		t.Fatalf("buildAtomicRestoreCond: %v", err)
	}
	if cond == "" {
		t.Fatal("expected non-empty atomic condition")
	}
	if _, err := buildAtomicRestoreCond(Location{Instance: "bad", SessionID: "$0", WindowID: "@3"}, 0); err == nil {
		t.Fatal("expected invalid instance to fail")
	}
	if _, err := buildAtomicRestoreCond(Location{SessionID: "$0},#{pane_dead}", WindowID: "@3"}, 0); err == nil {
		t.Fatal("expected injected session id to fail")
	}
	if cond, err := buildAtomicSplitCond(Location{Instance: "200:1700000500", SessionID: "$0", WindowID: "@3"}); err != nil || cond == "" {
		t.Fatalf("buildAtomicSplitCond = (%q, %v)", cond, err)
	}
	if _, err := buildAtomicSplitCond(Location{SessionID: "$0", WindowID: "@3"}); err == nil {
		t.Fatal("expected buildAtomicSplitCond without Instance to fail")
	}
}

func TestInventoryHasLiveSessionIgnoresStaleOpenCodeTagAndDetectsRestoreWrapper(t *testing.T) {
	staleOpenCode := Inventory{
		Panes: []Pane{
			{ID: "%1", Tag: "sess-a", SessionID: "", Cmd: "opencode", Start: "opencode"},
		},
	}
	if inventoryHasLiveSession(staleOpenCode, "sess-a") {
		t.Fatal("expected stale opencode home-screen tag not to count as live")
	}
	bootingWrapper := Inventory{
		Panes: []Pane{
			{ID: "%2", Tag: "sess-a", SessionID: "", Cmd: "sh", Start: "/bin/sh /tmp/ax-restore-" + restoreAgentTag("sess-a") + "-1234.sh"},
		},
	}
	if !inventoryHasLiveSession(bootingWrapper, "sess-a") {
		t.Fatal("expected starting restore wrapper pane to count as live")
	}
	bootingRemoteTmux := Inventory{
		Panes: []Pane{
			{ID: "%3", Tag: "devbox/rem-9", SessionID: "", Cmd: "tmux", Start: `/bin/sh -c "tmux set-option ... && { exec ssh old-box -- ax attach rem-9 }" ` + restoreWrapperMarker("devbox/rem-9")},
		},
	}
	if !inventoryHasLiveSession(bootingRemoteTmux, "devbox/rem-9") {
		t.Fatal("expected starting remote tmux RestoreWindow wrapper to count as live")
	}
	staleOpenCodeWithMarker := Inventory{
		Panes: []Pane{
			{ID: "%4", Tag: "ses_a", SessionID: "", Cmd: "opencode", Start: `/bin/sh -c "opencode --session ses_a" ` + restoreWrapperMarker("ses_a")},
		},
	}
	if inventoryHasLiveSession(staleOpenCodeWithMarker, "ses_a") {
		t.Fatal("expected opencode home-screen pane not to match restore wrapper even when pane_start_command has marker")
	}

	herdrTok := map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-h1"))}
	var bootInfo, fallbackInfo, unrelatedScriptInfo herdrProcessInfo
	bootInfo.Processes = append(bootInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 50, Name: "sh", Cmdline: `/bin/sh -c "claude --resume sess-h1" ` + restoreWrapperMarker("sess-h1")})
	herdrBoot := herdrInventoryPane(herdrPane{ID: "p1", Tokens: herdrTok}, bootInfo, map[string]bool{"claude": true}, nil)
	if !isRestoreWrapperPane(herdrBoot, "sess-h1") {
		t.Fatalf("expected starting Herdr shell wrapper to be detected as live: %+v", herdrBoot)
	}

	remoteTok := map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("devbox/rem-9"))}
	var remoteBootInfo herdrProcessInfo
	remoteBootInfo.Processes = append(remoteBootInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 52, Name: "sh", Cmdline: `/bin/sh -c "exec ssh old-box -- ax attach rem-9" ` + restoreWrapperMarker("devbox/rem-9")})
	herdrRemoteBoot := herdrInventoryPane(herdrPane{ID: "p3", Tokens: remoteTok}, remoteBootInfo, map[string]bool{"claude": true}, nil)
	if !isRestoreWrapperPane(herdrRemoteBoot, "devbox/rem-9") {
		t.Fatalf("expected starting remote Herdr shell wrapper with mismatched SSH target to be detected as live: %+v", herdrRemoteBoot)
	}

	fallbackInfo.Processes = append(fallbackInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 51, Name: "zsh", Cmdline: "-zsh"})
	herdrFallback := herdrInventoryPane(herdrPane{ID: "p2", Tokens: herdrTok}, fallbackInfo, map[string]bool{"claude": true}, nil)
	if isRestoreWrapperPane(herdrFallback, "sess-h1") {
		t.Fatalf("expected post-exit Herdr shell not to count as booting wrapper: %+v", herdrFallback)
	}

	unrelatedScriptInfo.Processes = append(unrelatedScriptInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 53, Name: "sh", Cmdline: `/bin/sh /tmp/inspect-sess-h1.sh`})
	herdrUnrelated := herdrInventoryPane(herdrPane{ID: "p4", Tokens: herdrTok}, unrelatedScriptInfo, map[string]bool{"claude": true}, nil)
	if herdrUnrelated.Tag != "" || isRestoreWrapperPane(herdrUnrelated, "sess-h1") {
		t.Fatalf("expected unrelated shell referencing session ID on stale-tagged Herdr pane not to count as live: %+v", herdrUnrelated)
	}
}

type testWindowActionsMux struct {
	none
	inv     Inventory
	newCmds []string
}

func (m *testWindowActionsMux) Inventory() (Inventory, error)          { return m.inv, nil }
func (m *testWindowActionsMux) FocusLocation(Location) (string, error) { return "", nil }
func (m *testWindowActionsMux) NewPane(_ Location, cmd string) error {
	m.newCmds = append(m.newCmds, cmd)
	return nil
}

func TestRestoreSplitWithAgentPlacerRejectsUntaggedWindowActionsOnly(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dst := Location{Instance: "zj1", SessionID: "s1", Session: "work", WindowID: "tab1", Window: "dev"}
	zm := &testWindowActionsMux{
		inv: Inventory{
			Scope:   "zellij:zj1",
			Windows: map[string]LocationRecord{dst.Key(): {Location: dst}},
		},
	}
	if err := RestoreSplitWithAgentPlacer(zm, dst, AgentPlacement{Agent: "sess-zj", Dir: "/tmp", Command: "claude --resume sess-zj"}); err == nil {
		t.Fatal("expected WindowActions-only backend without SplitRestorer/AgentPlacer to be rejected")
	}
	if len(zm.newCmds) != 0 {
		t.Fatalf("expected 0 NewPane calls, got %v", zm.newCmds)
	}
}

type activePaneRestorerMock struct {
	none
}

func (activePaneRestorerMock) Active() bool                                            { return true }
func (activePaneRestorerMock) RestorePane(Location, string, int, AgentPlacement) error { return nil }
func (activePaneRestorerMock) RestoreSplit(Location, AgentPlacement) error             { return nil }

func TestCanRestoreSplitGatesBackendsDeterministically(t *testing.T) {
	t.Setenv("TMUX", "")
	t.Setenv("ZELLIJ", "")
	dst := Location{Instance: "1:2", SessionID: "$0", Session: "work", WindowID: "@1", Window: "dev"}
	if CanRestoreSplit(zellij{}, dst) {
		t.Fatal("expected zellij not to support RestoreSplit")
	}
	if CanRestoreSplit(&externalMux{}, dst) {
		t.Fatal("expected externalMux not to support RestoreSplit")
	}
	if err := RestoreSplitWithAgentPlacer(&externalMux{}, dst, AgentPlacement{Agent: "sess-ext", Command: "claude"}); err == nil {
		t.Fatal("expected RestoreSplitWithAgentPlacer to reject externalMux")
	}
	if !CanRestoreSplit(tmux{}, dst) {
		t.Fatal("expected tmux to support RestoreSplit")
	}
	if !CanRestoreSplit(herdr{}, dst) {
		t.Fatal("expected herdr to support RestoreSplit")
	}
	if !CanRestoreSplit(desktop{}, dst) {
		t.Fatal("expected herdr desktop to support RestoreSplit")
	}

	c := newCompositeMembers([]compositeMember{
		{name: "tmux", backend: activePaneRestorerMock{}},
		{name: "zellij", backend: zellij{}},
		{name: "wezterm", backend: &externalMux{}},
	})
	if !CanRestoreSplit(c, wrapCompositeLocation("tmux", dst)) {
		t.Fatal("expected active composite tmux target to support RestoreSplit")
	}
	if CanRestoreSplit(c, wrapCompositeLocation("zellij", dst)) {
		t.Fatal("expected composite zellij target not to support RestoreSplit")
	}
	if CanRestoreSplit(c, wrapCompositeLocation("wezterm", dst)) {
		t.Fatal("expected composite externalMux target not to support RestoreSplit")
	}
}

func TestHerdrRestoreWindowIgnoresExitedFallbackShellMetadata(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Herdr requires Unix sockets")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("/tmp", "axh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "h.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var procMode atomic.Int32
	procMode.Store(0)
	var splitCalls atomic.Int32
	tok := map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-exited"))}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var req struct {
					ID     string
					Method string
					Params map[string]any
				}
				if err := json.NewDecoder(c).Decode(&req); err != nil {
					return
				}
				mode := procMode.Load()
				var res any
				switch req.Method {
				case "session.snapshot":
					paneObj := map[string]any{"pane_id": "p1", "workspace_id": "ws1", "tab_id": "tab1", "cwd": "/tmp", "tokens": tok}
					if mode == 3 {
						paneObj["agent"] = "ssh"
					}
					res = map[string]any{"snapshot": map[string]any{
						"workspaces": []map[string]any{{"workspace_id": "ws1", "label": "work"}},
						"tabs":       []map[string]any{{"tab_id": "tab1", "workspace_id": "ws1", "label": "dev", "number": 1}},
						"panes":      []map[string]any{paneObj},
					}}
				case "pane.process_info":
					switch mode {
					case 0:
						res = map[string]any{"process_info": map[string]any{
							"shell_pid":            100,
							"foreground_processes": []map[string]any{{"pid": 100, "name": "zsh", "cmdline": "-zsh"}},
						}}
					case 1:
						res = map[string]any{"process_info": map[string]any{
							"shell_pid":            100,
							"foreground_processes": []map[string]any{{"pid": 200, "name": "claude", "cmdline": "claude --resume sess-exited"}},
						}}
					case 2:
						res = map[string]any{"process_info": map[string]any{
							"shell_pid":            100,
							"foreground_processes": []map[string]any{{"pid": 201, "name": "vim", "cmdline": "vim notes.txt"}},
						}}
					case 3:
						_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": "EIO", "message": "process_info unavailable"}})
						return
					}
				case "layout.apply":
					splitCalls.Add(1)
					res = map[string]any{"layout": map[string]any{"focused_pane_id": "p2", "tab_id": "tab1", "workspace_id": "ws1"}}
				case "pane.move":
					res = map[string]any{"move_result": map[string]any{
						"pane":    map[string]any{"pane_id": "p2", "workspace_id": "ws1", "tab_id": "tab1", "cwd": "/tmp", "tokens": tok},
						"changed": true,
					}}
				default:
					res = map[string]any{"ok": true}
				}
				_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
			}(conn)
		}
	}()

	h := herdr{socket: sock}
	dst := Location{Instance: sock, SessionID: "ws1", Session: "work", WindowID: "tab1", Window: "dev"}
	err = h.RestoreWindow(dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}, false)
	if errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("expected exited Herdr fallback shell not to return ErrAlreadyLive")
	}
	if splitCalls.Load() != 1 {
		t.Fatalf("expected exited Herdr fallback shell to trigger reopen launch, calls=%d err=%v", splitCalls.Load(), err)
	}

	procMode.Store(2)
	err = h.RestoreWindow(dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}, false)
	if errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("expected vim in exited Herdr fallback shell not to return ErrAlreadyLive")
	}
	if splitCalls.Load() != 2 {
		t.Fatalf("expected vim in exited Herdr fallback shell to allow reopen launch, calls=%d err=%v", splitCalls.Load(), err)
	}

	procMode.Store(3)
	err = h.RestoreWindow(dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}, false)
	if err == nil || errors.Is(err, ErrAlreadyLive) || splitCalls.Load() != 2 {
		t.Fatalf("expected process_info failure on tagged agent pane to abort without launching, calls=%d err=%v", splitCalls.Load(), err)
	}

	procMode.Store(1)
	err = h.RestoreWindow(dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}, false)
	if !errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("expected live Herdr claude pane to return ErrAlreadyLive, got %v", err)
	}

	if err := RestoreSplitWithAgentPlacer(h, dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}); !errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("expected Herdr split restore with live claude pane to return ErrAlreadyLive, got %v", err)
	}
	procMode.Store(3)
	if err := RestoreSplitWithAgentPlacer(h, dst, AgentPlacement{Agent: "sess-exited", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-exited"}); err == nil || errors.Is(err, ErrAlreadyLive) {
		t.Fatalf("expected Herdr split restore to propagate process_info error, got %v", err)
	}
}

func TestTmuxForegroundEnvEndpointChangeAndPSFailure(t *testing.T) {
	hosts := []config.Host{
		{Name: "podbox", Transport: "env KUBECONFIG=/tmp/cluster-b kubectl exec -it pod --", RawArgv: true},
	}
	staleClusterA := Pane{
		Tag:   "podbox/rem-1",
		Cmd:   "kubectl",
		Start: `/bin/sh -c "exec 'env' 'KUBECONFIG=/tmp/cluster-a' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`,
	}
	attach, _ := prepareTmuxForeground(&staleClusterA, map[string]bool{"claude": true}, hosts)
	if attach != "" || staleClusterA.SessionID != "" {
		t.Fatalf("expected changed KUBECONFIG not to validate cluster-a pane, attach=%q sid=%q", attach, staleClusterA.SessionID)
	}

	sameClusterB := Pane{
		Tag:   "podbox/rem-1",
		Cmd:   "kubectl",
		Start: `/bin/sh -c "exec 'env' 'KUBECONFIG=/tmp/cluster-b' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`,
	}
	ps := []Pane{sameClusterB}
	unverified := inspectTmuxForegroundBatch(ps, []string{"/dev/nonexistent-ax-tty"}, map[string]bool{"claude": true}, hosts)
	if !unverified["podbox/rem-1"] {
		t.Fatalf("expected failed ps lookup on configured transport pane to mark unverifiedTags, got %+v", unverified)
	}
}
