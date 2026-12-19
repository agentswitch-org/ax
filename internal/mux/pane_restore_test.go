package mux

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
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
	herdrBoot := herdrInventoryPane(herdrPane{ID: "p1", Tokens: herdrTok}, bootInfo, map[string]bool{"claude": true}, nil, nil)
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
	herdrRemoteBoot := herdrInventoryPane(herdrPane{ID: "p3", Tokens: remoteTok}, remoteBootInfo, map[string]bool{"claude": true}, nil, nil)
	if !isRestoreWrapperPane(herdrRemoteBoot, "devbox/rem-9") {
		t.Fatalf("expected starting remote Herdr shell wrapper with mismatched SSH target to be detected as live: %+v", herdrRemoteBoot)
	}

	fallbackInfo.Processes = append(fallbackInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 51, Name: "zsh", Cmdline: "-zsh"})
	herdrFallback := herdrInventoryPane(herdrPane{ID: "p2", Tokens: herdrTok}, fallbackInfo, map[string]bool{"claude": true}, nil, nil)
	if isRestoreWrapperPane(herdrFallback, "sess-h1") {
		t.Fatalf("expected post-exit Herdr shell not to count as booting wrapper: %+v", herdrFallback)
	}

	unrelatedScriptInfo.Processes = append(unrelatedScriptInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 53, Name: "sh", Cmdline: `/bin/sh /tmp/inspect-sess-h1.sh`})
	herdrUnrelated := herdrInventoryPane(herdrPane{ID: "p4", Tokens: herdrTok}, unrelatedScriptInfo, map[string]bool{"claude": true}, nil, nil)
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
							"foreground_processes": []map[string]any{{"pid": 200, "name": "claude", "cmdline": "claude --resume sess-exited", "argv": []string{"claude", "--resume", "sess-exited"}}},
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

func TestTmuxPartialPSMarksOmittedTransportUnverified(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ps")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
*"tty-a,tty-b"*|*"tty-b,tty-a"*)
	printf 'tty-a 101 101 101 claude\n'
	exit 0
	;;
*"tty-b"*)
	exit 0
	;;
*)
	printf '101 101 101 claude\n'
	exit 0
	;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	hosts := []config.Host{
		{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true},
	}
	panes := []Pane{
		{Tag: "sess-a", Cmd: "claude", PID: 101},
		{Tag: "podbox/rem-1", Cmd: "kubectl", PID: 102},
	}
	unverified := inspectTmuxForegroundBatch(panes, []string{"/dev/tty-a", "/dev/tty-b"}, map[string]bool{"claude": true}, hosts)
	if !unverified["podbox/rem-1"] {
		t.Fatalf("expected omitted tty in partial ps batch to mark podbox/rem-1 unverified, got %+v", unverified)
	}
}

func TestEnvWrappedTransportMatchesWithEndpointTagAcrossTmuxAndHerdr(t *testing.T) {
	clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/cluster-a kubectl exec -it pod --", RawArgv: true}
	clusterB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/cluster-b kubectl exec -it pod --", RawArgv: true}
	epA := RemoteEndpointTag(clusterA)
	epB := RemoteEndpointTag(clusterB)
	if epA == "" || epB == "" || epA == epB {
		t.Fatalf("expected distinct endpoint tags, got A=%q B=%q", epA, epB)
	}

	tmuxPane := Pane{
		Tag:      "podbox/rem-1",
		Endpoint: epA,
		Cmd:      "kubectl",
		Start:    "/bin/sh /tmp/" + restoreWrapperMarker("podbox/rem-1") + "1234.sh",
	}
	attachA, needPSA := prepareTmuxForeground(&tmuxPane, map[string]bool{"claude": true}, []config.Host{clusterA})
	if attachA == "" || !needPSA {
		t.Fatalf("expected tmux env-wrapped transport with matching endpoint tag to verify foreground, attach=%q needPS=%v", attachA, needPSA)
	}
	tmuxPaneB := tmuxPane
	attachB, _ := prepareTmuxForeground(&tmuxPaneB, map[string]bool{"claude": true}, []config.Host{clusterB})
	if attachB != "" || tmuxPaneB.SessionID != "" {
		t.Fatalf("expected changed KUBECONFIG to reject cluster-A endpoint tag, attach=%q sid=%q", attachB, tmuxPaneB.SessionID)
	}

	herdrRaw := herdrPane{
		ID: "p1",
		Tokens: map[string]string{
			"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
			"ax_endpoint":  epA,
		},
	}
	var kubectlInfo herdrProcessInfo
	kubectlInfo.Processes = append(kubectlInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 700, Name: "kubectl", Cmdline: "kubectl exec -it pod -- ax attach rem-1", Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}})

	gotA := herdrInventoryPane(herdrRaw, kubectlInfo, map[string]bool{"claude": true}, []config.Host{clusterA}, nil)
	if gotA.Tag != "podbox/rem-1" || !herdrPaneOwnsSession(gotA, herdrRaw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{clusterA}, nil) {
		t.Fatalf("expected Herdr env-wrapped transport with matching endpoint tag to match cluster A: %+v", gotA)
	}
	gotB := herdrInventoryPane(herdrRaw, kubectlInfo, map[string]bool{"claude": true}, []config.Host{clusterB}, nil)
	if gotB.Tag != "" || herdrPaneOwnsSession(gotB, herdrRaw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{clusterB}, nil) {
		t.Fatalf("expected Herdr changed KUBECONFIG to reject cluster-A pane: %+v", gotB)
	}

	vimRaw := herdrPane{
		ID:    "p2",
		Agent: "claude",
		Tokens: map[string]string{
			"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-stale")),
		},
	}
	var vimInfo herdrProcessInfo
	vimInfo.Processes = append(vimInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 800, Name: "vim", Cmdline: "vim README.md", Argv: []string{"vim", "README.md"}})
	gotVim := herdrInventoryPane(vimRaw, vimInfo, map[string]bool{"claude": true}, nil, nil)
	if gotVim.Tag != "" || gotVim.Agent != "" {
		t.Fatalf("expected vim pane with stale Herdr token not to inherit Tag/Agent: %+v", gotVim)
	}
	inv := Inventory{Scope: "herdr:/tmp/x.sock", Windows: map[string]LocationRecord{}}
	inv.Finalize([]Pane{gotVim}, map[string]bool{"claude": true}, nil)
	if len(Live(inv.Panes)) != 0 {
		t.Fatalf("expected vim pane not to appear in mux.Live: %+v", Live(inv.Panes))
	}
}

func TestHerdrWindowAndSplitRestoreSerializeOnPlacementLock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Herdr uses Unix sockets")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sockDir, err := os.MkdirTemp("/tmp", "axhs-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "herdr.sock")
	server, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })

	var launched atomic.Int32
	enterLaunch := make(chan struct{})
	releaseLaunch := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			var req struct {
				Method string
				Params herdrParams
			}
			_ = json.NewDecoder(conn).Decode(&req)
			res := herdrParams{"id": "ax", "result": herdrParams{}}
			switch req.Method {
			case "session.snapshot":
				panes := []herdrPane{{ID: "p-shell", Workspace: "w1", Tab: "t1"}}
				if launched.Load() > 0 {
					panes = append(panes, herdrPane{
						ID:        "p-new",
						Workspace: "w1",
						Tab:       "t1",
						Agent:     "claude",
						Tokens: map[string]string{
							"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-race")),
						},
					})
				}
				snap := herdrSnapshot{
					Workspaces: []herdrWorkspace{{ID: "w1", Label: "work"}},
					Tabs:       []herdrTab{{ID: "t1", Workspace: "w1", Label: "dev", Number: 1}},
					Panes:      panes,
				}
				res["result"] = herdrParams{"snapshot": snap}
			case "pane.process_info":
				pid, _ := req.Params["pane_id"].(string)
				if pid == "p-new" {
					res["result"] = herdrParams{
						"process_info": herdrParams{
							"shell_pid": 90,
							"foreground_processes": []herdrParams{
								{"pid": 191, "name": "claude", "cmdline": "claude --resume sess-race", "argv": []string{"claude", "--resume", "sess-race"}},
							},
						},
					}
				} else {
					res["result"] = herdrParams{
						"process_info": herdrParams{
							"shell_pid": 90,
							"foreground_processes": []herdrParams{
								{"pid": 90, "name": "zsh", "cmdline": "-zsh"},
							},
						},
					}
				}
			case "layout.apply":
				n := launched.Add(1)
				if n == 1 {
					close(enterLaunch)
					<-releaseLaunch
				}
				res["result"] = herdrParams{"layout": herdrParams{"workspace_id": "w1", "tab_id": "t1", "focused_pane_id": "p-new"}}
			case "pane.report_metadata":
			}
			_ = json.NewEncoder(conn).Encode(res)
			conn.Close()
		}
	}()

	h := herdr{socket: sock}
	dst := Location{Instance: sock, SessionID: "w1", Session: "work", WindowID: "t1", Window: "dev"}
	req := AgentPlacement{Agent: "sess-race", Dir: t.TempDir(), Title: "dev", Command: "claude --resume sess-race"}

	errWin := make(chan error, 1)
	go func() {
		errWin <- h.RestoreWindow(dst, req, false)
	}()
	<-enterLaunch

	errSplit := make(chan error, 1)
	go func() {
		errSplit <- RestoreSplitWithAgentPlacer(h, dst, req)
	}()
	time.Sleep(80 * time.Millisecond)
	close(releaseLaunch)

	e1 := <-errWin
	e2 := <-errSplit
	server.Close()
	<-done

	if e1 != nil {
		t.Fatalf("RestoreWindow failed: %v", e1)
	}
	if !errors.Is(e2, ErrAlreadyLive) {
		t.Fatalf("concurrent RestoreSplit = %v, want ErrAlreadyLive", e2)
	}
	if launched.Load() != 1 {
		t.Fatalf("expected exactly 1 layout.apply across concurrent window+split restore, got %d", launched.Load())
	}
}

func TestUpgradeEnvTransportAndBackgroundPSFailClosedAndHerdrHarnessSwitch(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if runtime.GOOS == "windows" {
		t.Skip("shell script fake ps")
	}
	clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/cluster-a kubectl exec -it pod --", RawArgv: true}
	hosts := []config.Host{clusterA}

	dir := t.TempDir()
	script := `#!/bin/sh
case "$*" in
*"tty-bg"*)
	printf '100 100 101 -zsh\n'
	exit 0
	;;
*"tty-up"*)
	printf '101 101 101 kubectl exec -it pod -- ax attach rem-1\n'
	exit 0
	;;
*)
	exit 1
	;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	bgPanes := []Pane{{Tag: "podbox/rem-bg", Endpoint: RemoteEndpointTag(clusterA), Cmd: "kubectl", PID: 100}}
	unvBG := inspectTmuxForegroundBatch(bgPanes, []string{"/dev/tty-bg"}, map[string]bool{"claude": true}, hosts)
	if !unvBG["podbox/rem-bg"] {
		t.Fatalf("expected background-only ps listing to mark podbox/rem-bg unverified, got %+v", unvBG)
	}

	upgradePanes := []Pane{{Tag: "podbox/rem-1", Cmd: "kubectl", Start: "/bin/sh /tmp/ax-spill-1234.sh", PID: 101}}
	unvUp := inspectTmuxForegroundBatch(upgradePanes, []string{"/dev/tty-up"}, map[string]bool{"claude": true}, hosts)
	if !unvUp["podbox/rem-1"] || upgradePanes[0].SessionID != "" {
		t.Fatalf("expected pre-upgrade env-wrapped tmux spill pane to fail closed as unverified, unv=%+v pane=%+v", unvUp, upgradePanes[0])
	}

	herdrPreUpgrade := herdrPane{
		ID: "p-up",
		Tokens: map[string]string{
			"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
		},
	}
	var kInfo herdrProcessInfo
	kInfo.Processes = append(kInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 701, Name: "kubectl", Cmdline: "kubectl exec -it pod -- ax attach rem-1", Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}})
	upPane := herdrInventoryPane(herdrPreUpgrade, kInfo, map[string]bool{"claude": true}, hosts, nil)
	owns, unverified := herdrPaneOwnsSessionStatus(upPane, herdrPreUpgrade, "podbox/rem-1", map[string]bool{"claude": true}, nil, hosts, nil)
	if owns || !unverified {
		t.Fatalf("expected pre-upgrade Herdr post-exec env transport to fail closed as unverified, owns=%v unverified=%v", owns, unverified)
	}

	switchedRaw := herdrPane{
		ID:           "p-sw",
		Agent:        "claude",
		AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
		Tokens: map[string]string{
			"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a")),
		},
	}
	var codexInfo herdrProcessInfo
	codexInfo.Processes = append(codexInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 801, Name: "codex", Cmdline: "codex resume sess-b", Argv: []string{"codex", "resume", "sess-b"}})
	gotSw := herdrInventoryPane(switchedRaw, codexInfo, map[string]bool{"claude": true, "codex": true}, nil, nil)
	if gotSw.Cmd != "codex" || gotSw.Agent != "" || gotSw.Tag != "" {
		t.Fatalf("expected stale Claude metadata cleared when foreground is codex resume sess-b, got %+v", gotSw)
	}
	ownsA, _ := herdrPaneOwnsSessionStatus(gotSw, switchedRaw, "sess-a", map[string]bool{"claude": true, "codex": true}, nil, nil, nil)
	ownsB, _ := herdrPaneOwnsSessionStatus(gotSw, switchedRaw, "sess-b", map[string]bool{"claude": true, "codex": true}, nil, nil, nil)
	if ownsA || !ownsB {
		t.Fatalf("expected switched Herdr pane to own sess-b only, ownsA=%v ownsB=%v", ownsA, ownsB)
	}

	var bareCodexInfo herdrProcessInfo
	bareCodexInfo.Processes = append(bareCodexInfo.Processes, struct {
		PID                int
		Name, Cmdline, Cwd string
		Argv               []string
	}{PID: 802, Name: "codex", Cmdline: "codex", Argv: []string{"codex"}})
	gotBare := herdrInventoryPane(switchedRaw, bareCodexInfo, map[string]bool{"claude": true, "codex": true}, nil, nil)
	if gotBare.Tag != "" || gotBare.Agent != "" {
		t.Fatalf("expected bare codex not to inherit stale Claude token, got %+v", gotBare)
	}
	if paneRecordsSemanticallyEqual([]PaneRecord{{PaneIndex: 0, SessionID: "podbox/rem-1"}}, []PaneRecord{{PaneIndex: 0, SessionID: "podbox/rem-1", Endpoint: "ep-a"}}) {
		t.Fatal("expected paneRecordsSemanticallyEqual to detect Endpoint change")
	}

	updatedAgentRaw := herdrPane{
		ID:     "p-sw2",
		Agent:  "codex",
		Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-claude"))},
	}
	gotUpdated := herdrInventoryPane(updatedAgentRaw, bareCodexInfo, map[string]bool{"claude": true, "codex": true}, nil, nil)
	if gotUpdated.Tag != "" {
		t.Fatalf("expected bare codex with updated Herdr Agent=codex not to inherit stale Claude token, got %+v", gotUpdated)
	}
	finInv := Inventory{Scope: "herdr:test", Complete: true, Windows: map[string]LocationRecord{}}
	finInv.Finalize([]Pane{gotUpdated}, map[string]bool{"claude": true, "codex": true}, nil)
	if finInv.Panes[0].SessionID != "" {
		t.Fatalf("expected finalized bare codex pane not to claim sess-claude, got %+v", finInv.Panes[0])
	}

	epScope := "tmux:/tmp/endpoint-preserve.sock"
	epLoc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
	epInv1 := Inventory{Scope: epScope, Complete: true, Windows: map[string]LocationRecord{}}
	epInv1.RecordPaneBinding(Pane{Location: epLoc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: "ep-old"}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	if _, err := RememberLocations(epInv1); err != nil {
		t.Fatal(err)
	}
	epInv2 := Inventory{Scope: epScope, Complete: true, Windows: map[string]LocationRecord{}}
	epInv2.RecordPaneBinding(Pane{Location: epLoc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: ""}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	savedEP, err := RememberLocations(epInv2)
	if err != nil {
		t.Fatal(err)
	}
	if got := savedEP[epLoc.Key()].Panes; len(got) != 1 || got[0].Endpoint != "ep-old" {
		t.Fatalf("expected complete inventory with empty endpoint to preserve saved ep-old, got %+v", got)
	}

	if runtime.GOOS != "windows" {
		moveCfgPath := filepath.Join(t.TempDir(), "ax.toml")
		if err := os.WriteFile(moveCfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"ssh host-new\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", moveCfgPath)
		moveScope := "tmux:/tmp/moved-remote-ep.sock"
		moveLoc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "rem"}
		fakeDir := t.TempDir()
		script := "#!/bin/sh\ncase \"$1\" in\n-u) shift ;;\nesac\ncase \"$1\" in\nlist-panes)\n  printf '%%5\\t100:1\\t$0\\twork\\t@1\\trem\\t1\\t0\\t/tmp\\trem\\t/tmp/moved-remote-ep.sock\\t\\n'\n  exit 0\n  ;;\n*)\n  exit 0\n  ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(fakeDir, "tmux"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		if _, err := rememberPlacedPaneWithPlacement(moveLoc, "%5", AgentPlacement{Agent: "podbox/rem-1", Pane: "%5"}); err != nil {
			t.Fatal(err)
		}
		movedRecs, err := EditLocationHistory(moveScope, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := movedRecs[moveLoc.Key()].Panes; len(got) != 1 || got[0].Endpoint != "" {
			t.Fatalf("expected moved untagged pre-upgrade pane not to synthesize new endpoint, got %+v", got)
		}
	}

	epMoveScope := "tmux:/tmp/endpoint-move-target.sock"
	epSrc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
	epDst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
	epMove1 := Inventory{Scope: epMoveScope, Complete: true, Windows: map[string]LocationRecord{}}
	epMove1.RecordPaneBinding(Pane{Location: epSrc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: "ep-old"}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	if _, err := RememberLocations(epMove1); err != nil {
		t.Fatal(err)
	}
	epMove2 := Inventory{Scope: epMoveScope, Complete: true, Windows: map[string]LocationRecord{}}
	epMove2.RecordPaneBinding(Pane{Location: epDst, WindowIndex: 2, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: ""}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	savedMove, err := RememberLocations(epMove2)
	if err != nil {
		t.Fatal(err)
	}
	if got := savedMove[epDst.Key()].Panes; len(got) != 1 || got[0].Endpoint != "ep-old" {
		t.Fatalf("expected complete inventory after moving last pane out of disappeared source Target to preserve ep-old, got %+v", got)
	}

	ocSpill := "/bin/sh /tmp/" + restoreWrapperMarker("ses_a") + "123.sh"
	if isRestoreWrapperPaneForEndpoint(Pane{Tag: "ses_a", SessionID: "ses_b", Cmd: "opencode", Start: ocSpill}, "ses_a", "") {
		t.Fatal("expected restored OpenCode pane switched to ses_b not to suppress ses_a")
	}
	if isRestoreWrapperPaneForEndpoint(Pane{Tag: "ses_a", SessionID: "", Cmd: "opencode", Start: ocSpill}, "ses_a", "") {
		t.Fatal("expected restored OpenCode pane on home screen not to suppress ses_a")
	}
	piSpill := "/bin/sh /tmp/" + restoreWrapperMarker("pi-a") + "123.sh"
	if isRestoreWrapperPaneForEndpoint(Pane{Tag: "pi-a", SessionID: "", Cmd: "node", Start: piSpill}, "pi-a", "") {
		t.Fatal("expected restored Pi node pane with cleared SessionID not to suppress pi-a")
	}

	ocPID := os.Getpid()
	if !live.ProcessStartedAt(ocPID).IsZero() {
		ocRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "opencode-tui")
		if err := os.MkdirAll(ocRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocRouteDir, strconv.Itoa(ocPID)), []byte("ses_bun_live"), 0o600); err != nil {
			t.Fatal(err)
		}
		bunPane := Pane{ID: "p-bun", Cmd: "bun", Start: "bun /fixture/bin/opencode", PID: ocPID}
		ownsBun, _ := herdrPaneOwnsSessionStatus(bunPane, herdrPane{ID: "p-bun"}, "ses_bun_live", map[string]bool{"opencode": true}, nil, nil, nil)
		if !ownsBun {
			t.Fatal("expected herdrPaneOwnsSessionStatus to recognize interpreter-launched bun opencode route")
		}
	}

	moveWinScope := "tmux:/tmp/follow-moved-win-ep.sock"
	srcWin := Location{Instance: "100:1", SessionID: "$1", Session: "s1", WindowID: "@7", Window: "rem"}
	dstWin := Location{Instance: "100:1", SessionID: "$2", Session: "s2", WindowID: "@7", Window: "rem"}
	mwInit := Inventory{Scope: moveWinScope, Complete: false, Windows: map[string]LocationRecord{}}
	mwInit.RecordPaneBinding(Pane{Location: srcWin, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: "ep-src"}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	mwInit.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 1, ID: "%6", Cwd: t.TempDir()}, "local-other", "claude", false, time.Now().UTC())
	if _, err := RememberLocations(mwInit); err != nil {
		t.Fatal(err)
	}
	mwAfter := Inventory{Scope: moveWinScope, Complete: true, completeTmux: true, Windows: map[string]LocationRecord{}}
	mwAfter.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: t.TempDir(), Endpoint: ""}, "podbox/rem-1", "ssh", false, time.Now().UTC())
	mwSaved, err := RememberLocations(mwAfter)
	if err != nil {
		t.Fatal(err)
	}
	if got := mwSaved[dstWin.Key()].Panes; len(got) != 1 || got[0].Endpoint != "ep-src" {
		t.Fatalf("expected followMovedWindows with pre-existing destination pane record to preserve ep-src, got %+v", got)
	}

	if runtime.GOOS != "windows" {
		sockDir, err := os.MkdirTemp("/tmp", "axhp-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sockPath := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sockPath)
		if err == nil {
			defer ln.Close()
			var sendInputCount atomic.Int32
			var sendKeysCount atomic.Int32
			var procMode atomic.Int32
			var procCalls atomic.Int32
			go func() {
				for {
					conn, cErr := ln.Accept()
					if cErr != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						dec := json.NewDecoder(c)
						enc := json.NewEncoder(c)
						var req struct {
							ID     string `json:"id"`
							Method string `json:"method"`
						}
						if dec.Decode(&req) != nil {
							return
						}
						switch req.Method {
						case "session.snapshot":
							_ = enc.Encode(map[string]any{
								"id": req.ID,
								"result": map[string]any{
									"snapshot": map[string]any{
										"workspaces": []map[string]any{{"workspace_id": "w1", "label": "work"}},
										"tabs":       []map[string]any{{"tab_id": "t1", "workspace_id": "w1", "label": "dev"}},
										"panes": []map[string]any{{
											"pane_id":       "p1",
											"workspace_id":  "w1",
											"tab_id":        "t1",
											"agent":         "claude",
											"agent_session": map[string]any{"kind": "id", "value": "sess-a"},
											"tokens":        map[string]any{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
										}},
									},
								},
							})
						case "pane.process_info":
							call := procCalls.Add(1)
							mode := procMode.Load()
							switch mode {
							case 0:
								_ = enc.Encode(map[string]any{
									"id":    req.ID,
									"error": map[string]any{"code": "unavailable", "message": "process info unavailable"},
								})
							case 1:
								_ = enc.Encode(map[string]any{
									"id": req.ID,
									"result": map[string]any{
										"process_info": map[string]any{
											"foreground_processes": []map[string]any{{"pid": 555, "name": "vim", "cmdline": "vim notes.txt"}},
										},
									},
								})
							case 2:
								cmd := "claude --resume sess-a"
								argv := []string{"claude", "--resume", "sess-a"}
								if call >= 2 {
									cmd = "claude --resume sess-b"
									argv = []string{"claude", "--resume", "sess-b"}
								}
								_ = enc.Encode(map[string]any{
									"id": req.ID,
									"result": map[string]any{
										"process_info": map[string]any{
											"foreground_processes": []map[string]any{{"pid": 555, "name": "claude", "cmdline": cmd, "argv": argv}},
										},
									},
								})
							case 3:
								_ = enc.Encode(map[string]any{
									"id": req.ID,
									"result": map[string]any{
										"process_info": map[string]any{
											"foreground_processes": []map[string]any{{"pid": 555, "name": "2.1.42", "cmdline": "/home/user/.local/share/claude/versions/2.1.42 --resume sess-a", "argv": []string{"/home/user/.local/share/claude/versions/2.1.42", "--resume", "sess-a"}}},
										},
									},
								})
							}
						case "pane.send_input":
							sendInputCount.Add(1)
							_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
						case "pane.send_keys":
							sendKeysCount.Add(1)
							_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
						}
					}(conn)
				}
			}()
			h := herdr{socket: sockPath}
			if err := h.SendVerified("p1", "sess-a", "never send when process_info fails", true); err == nil {
				t.Fatal("expected Herdr SendVerified to fail when process_info fails")
			}
			if err := h.InterruptVerified("p1", "sess-a"); err == nil {
				t.Fatal("expected Herdr InterruptVerified to fail when process_info fails")
			}
			procMode.Store(1)
			if err := h.SendVerified("p1", "sess-a", "never send to vim", true); err == nil {
				t.Fatal("expected Herdr SendVerified to fail when foreground is vim")
			}
			if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
				t.Fatalf("expected zero Herdr sends after error/vim, input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
			}
			procMode.Store(2)
			procCalls.Store(0)
			if err := h.SendVerified("p1", "sess-a", "abort before enter on session switch", true); err == nil {
				t.Fatal("expected Herdr SendVerified to abort Enter when foreground switched from sess-a to sess-b at same PID")
			}
			if sendKeysCount.Load() != 0 {
				t.Fatalf("expected zero Enter keys sent after same-PID session switch, got %d", sendKeysCount.Load())
			}
			procMode.Store(3)
			procCalls.Store(0)
			if err := h.SendVerified("p1", "sess-a", "deliver to versioned claude", true); err != nil {
				t.Fatalf("expected versioned Claude 2.1.42 send to succeed: %v", err)
			}
		}
	}
}

func TestCodexRoundElevenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("herdr-versioned-conflict-empty-fg-and-two-pane-switch", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket fixture")
		}
		sockDir, err := os.MkdirTemp("/tmp", "axh11-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(sockDir)
		sockPath := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mode atomic.Int32
		var p1Switched atomic.Bool
		var sendInputCount atomic.Int32
		var sendKeysCount atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     string          `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if dec.Decode(&req) != nil {
						return
					}
					switch req.Method {
					case "session.snapshot":
						panes := []map[string]any{{
							"pane_id":       "p1",
							"workspace_id":  "w1",
							"tab_id":        "t1",
							"agent":         "claude",
							"agent_session": map[string]any{"kind": "id", "value": "sess-a"},
							"tokens":        map[string]any{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
						}}
						if mode.Load() == 2 {
							panes = append(panes, map[string]any{
								"pane_id":      "p2",
								"workspace_id": "w1",
								"tab_id":       "t1",
								"agent":        "claude",
							})
						}
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"snapshot": map[string]any{
									"workspaces": []map[string]any{{"workspace_id": "w1", "label": "work"}},
									"tabs":       []map[string]any{{"tab_id": "t1", "workspace_id": "w1", "label": "dev"}},
									"panes":      panes,
								},
							},
						})
					case "pane.process_info":
						var p struct {
							PaneID string `json:"pane_id"`
						}
						_ = json.Unmarshal(req.Params, &p)
						switch mode.Load() {
						case 0:
							_ = enc.Encode(map[string]any{
								"id": req.ID,
								"result": map[string]any{
									"process_info": map[string]any{
										"foreground_processes": []map[string]any{{"pid": 555, "name": "2.1.42", "cmdline": "/home/user/.local/share/claude/versions/2.1.42 --resume sess-b", "argv": []string{"/home/user/.local/share/claude/versions/2.1.42", "--resume", "sess-b"}}},
									},
								},
							})
						case 1:
							_ = enc.Encode(map[string]any{
								"id": req.ID,
								"result": map[string]any{
									"process_info": map[string]any{
										"foreground_processes": []map[string]any{},
									},
								},
							})
						case 2:
							if p.PaneID == "p2" {
								p1Switched.Store(true)
								_ = enc.Encode(map[string]any{
									"id": req.ID,
									"result": map[string]any{
										"process_info": map[string]any{
											"foreground_processes": []map[string]any{{"pid": 666, "name": "claude", "cmdline": "claude --resume sess-other", "argv": []string{"claude", "--resume", "sess-other"}}},
										},
									},
								})
								return
							}
							cmd := "claude --resume sess-a"
							argv := []string{"claude", "--resume", "sess-a"}
							if p1Switched.Load() {
								cmd = "claude --resume sess-b"
								argv = []string{"claude", "--resume", "sess-b"}
							}
							_ = enc.Encode(map[string]any{
								"id": req.ID,
								"result": map[string]any{
									"process_info": map[string]any{
										"foreground_processes": []map[string]any{{"pid": 555, "name": "claude", "cmdline": cmd, "argv": argv}},
									},
								},
							})
						}
					case "pane.send_input":
						sendInputCount.Add(1)
						_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
					case "pane.send_keys":
						sendKeysCount.Add(1)
						_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
					}
				}(conn)
			}
		}()

		h := herdr{socket: sockPath}
		if err := h.SendVerified("p1", "sess-a", "conflict", true); err == nil {
			t.Fatal("expected Herdr SendVerified to reject 2.1.42 --resume sess-b against metadata sess-a")
		}
		if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
			t.Fatalf("expected zero sends for conflicting versioned Claude, got input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
		}

		mode.Store(1)
		if err := live.StartDirect("sess-a", os.Getpid(), "claude"); err != nil {
			t.Fatal(err)
		}
		if err := h.SendVerified("p1", "sess-a", "empty fg", true); err == nil {
			t.Fatal("expected Herdr SendVerified to reject empty foreground_processes even with live registry entry")
		}
		if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
			t.Fatalf("expected zero sends for empty foreground_processes, got input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
		}

		mode.Store(2)
		p1Switched.Store(false)
		if err := h.SendVerified("p1", "sess-a", "stale target by pane id", true); err == nil {
			t.Fatal("expected Herdr SendVerified by pane ID to reject target switched while sibling pane was inspected")
		}
		p1Switched.Store(false)
		if err := h.SendVerified("sess-a", "sess-a", "stale target by session id", true); err == nil {
			t.Fatal("expected Herdr SendVerified by session ID to reject target switched while sibling pane was inspected")
		}
		if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
			t.Fatalf("expected zero sends on stale target switches, got input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
		}
	})

	t.Run("opencode-node-launcher-does-not-break-pi-and-oc-alias-tmux-ps", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "oc", Format: "opencode", Launch: "oc"},
			{Name: "oc-node", Format: "opencode", Launch: "node /fixture/opencode"},
			{Name: "pi", Format: "pi", Launch: "node /fixture/pi"},
		}
		names := map[string]bool{"oc": true, "oc-node": true, "pi": true, "opencode": true}

		piPane := Pane{ID: "z1", Cmd: "node", Start: "node /fixture/pi", Tag: "pi-sess-1", PID: 0}
		if isOpenCodePaneForConfig(piPane, names, harnesses) {
			t.Fatal("expected node /fixture/pi not to be classified as OpenCode when another harness uses node /fixture/opencode")
		}
		if got := paneSessionIDForConfig(piPane, names, harnesses, true); got != "pi-sess-1" {
			t.Fatalf("expected pi pane in Zellij to preserve SessionID pi-sess-1, got %q", got)
		}

		ocNodePane := Pane{ID: "z2", Cmd: "node", Start: "node /fixture/opencode", Tag: "oc-sess-1", PID: 0}
		if !isOpenCodePaneForConfig(ocNodePane, names, harnesses) {
			t.Fatal("expected node /fixture/opencode to be classified as OpenCode")
		}
		if got := paneSessionIDForConfig(ocNodePane, names, harnesses, true); got != "" {
			t.Fatalf("expected PID-less node /fixture/opencode to clear SessionID, got %q", got)
		}

		ocPID := os.Getpid()
		if !live.ProcessStartedAt(ocPID).IsZero() {
			oldArgv := processArgvFn
			t.Cleanup(func() { processArgvFn = oldArgv })
			processArgvFn = func(pid int) []string {
				if pid == ocPID {
					return []string{"/usr/local/bin/oc"}
				}
				return nil
			}
			ocRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "opencode-tui")
			if err := os.MkdirAll(ocRouteDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ocRouteDir, strconv.Itoa(ocPID)), []byte("ses_route_b"), 0o600); err != nil {
				t.Fatal(err)
			}
			ocPane := Pane{ID: "%9", Cmd: "oc", Tag: "ses_tag_a", PID: 1, SessionID: "ses_tag_a"}
			_, needPS, _ := prepareTmuxForegroundForConfig(&ocPane, names, harnesses, nil)
			if !needPS {
				t.Fatal("expected OpenCode alias oc to trigger tmux foreground ps inspection")
			}
			listing := strconv.Itoa(ocPID) + " 500 500 /usr/local/bin/oc\n"
			applyTmuxForegroundListingForConfig(&ocPane, listing, names, harnesses, "")
			if ocPane.PID != ocPID || ocPane.SessionID != "ses_route_b" {
				t.Fatalf("expected oc alias foreground ps to resolve PID=%d and route ses_route_b, got PID=%d SessionID=%q", ocPID, ocPane.PID, ocPane.SessionID)
			}
			if err := tmuxPaneMatchesExpected(ocPane, "ses_tag_a", names); err == nil {
				t.Fatal("expected stale ses_tag_a send to fail once oc foreground route is ses_route_b")
			}
		}
	})

	t.Run("grok-startup-wrapper-blocks-duplicate-restore", func(t *testing.T) {
		grokSpill := "/bin/sh /tmp/" + restoreWrapperMarker("grok-a") + "123.sh"
		if !isRestoreWrapperPaneForEndpoint(Pane{Tag: "grok-a", SessionID: "", Cmd: "grok", Agent: "grok", Start: grokSpill}, "grok-a", "") {
			t.Fatal("expected starting Grok spill-script pane before ownership publication to suppress duplicate restore")
		}
		if isRestoreWrapperPaneForEndpoint(Pane{Tag: "grok-a", SessionID: "grok-b", Cmd: "grok", Agent: "grok", Start: grokSpill}, "grok-a", "") {
			t.Fatal("expected Grok pane switched to grok-b not to suppress grok-a")
		}
	})

	t.Run("moved-tmux-window-endpoint-pin-deterministic-64-runs", func(t *testing.T) {
		t1 := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
		t2 := t1.Add(10 * time.Minute)
		srcWin := Location{Instance: "100:1", SessionID: "$1", Session: "s1", WindowID: "@7", Window: "rem"}
		dstWin := Location{Instance: "100:1", SessionID: "$2", Session: "s2", WindowID: "@7", Window: "rem"}
		for i := range 64 {
			scope := "tmux:/tmp/follow-moved-pin-" + strconv.Itoa(i) + ".sock"
			initInv := Inventory{Scope: scope, Complete: false, Windows: map[string]LocationRecord{}}
			initInv.RecordPaneBinding(Pane{Location: srcWin, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: "/tmp", Endpoint: "ep-old"}, "podbox/rem-1", "ssh", false, t1)
			initInv.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: "/tmp", Endpoint: "ep-new"}, "podbox/rem-1", "ssh", false, t2)
			if _, err := RememberLocations(initInv); err != nil {
				t.Fatal(err)
			}
			after := Inventory{Scope: scope, Complete: true, completeTmux: true, Windows: map[string]LocationRecord{}}
			after.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cwd: "/tmp", Endpoint: ""}, "podbox/rem-1", "ssh", false, t2.Add(time.Minute))
			saved, err := RememberLocations(after)
			if err != nil {
				t.Fatal(err)
			}
			got := saved[dstWin.Key()].Panes
			if len(got) != 1 || got[0].Endpoint != "ep-new" {
				t.Fatalf("run %d: expected newer destination pin ep-new to survive deterministically, got %+v", i, got)
			}
		}
	})
}

func useForegroundListingOnly(t *testing.T) {
	t.Helper()
	original := processArgvFn
	processArgvFn = func(int) []string { return nil }
	t.Cleanup(func() { processArgvFn = original })
}

func TestCodexRoundTwelveHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", cfgPath)

	t.Run("tmux-opencode-failed-or-ambiguous-ps-clears-stale-tag", func(t *testing.T) {
		harnesses := []config.Harness{{Name: "oc", Format: "opencode", Launch: "oc"}}
		names := map[string]bool{"oc": true, "opencode": true}

		ambigPane := Pane{ID: "%1", Cmd: "oc", Tag: "ses_a", SessionID: "ses_a", PID: 1}
		_, needPS, _ := prepareTmuxForegroundForConfig(&ambigPane, names, harnesses, nil)
		if !needPS || ambigPane.SessionID != "" {
			t.Fatalf("expected prepareTmuxForegroundForConfig to clear stale OpenCode SessionID and require ps, got needPS=%v SessionID=%q", needPS, ambigPane.SessionID)
		}
		applyTmuxForegroundListingForConfig(&ambigPane, "101 500 500 /usr/local/bin/oc\n102 500 500 /usr/local/bin/oc\n", names, harnesses, "")
		if ambigPane.SessionID != "" {
			t.Fatalf("expected ambiguous OpenCode ps listing to leave SessionID empty, got %q", ambigPane.SessionID)
		}
		if err := tmuxPaneMatchesExpected(ambigPane, "ses_a", names); err == nil {
			t.Fatal("expected stale ses_a send to fail after ambiguous ps listing")
		}

		noTTY := []Pane{{ID: "%2", Cmd: "oc", Tag: "ses_a", SessionID: "ses_a", PID: 1}}
		unverified := inspectTmuxForegroundBatchForConfig(noTTY, []string{""}, names, harnesses, nil)
		if noTTY[0].SessionID != "" || !unverified["ses_a"] {
			t.Fatalf("expected missing TTY on OpenCode pane to clear SessionID and mark tag unverified, got SessionID=%q unverified=%v", noTTY[0].SessionID, unverified)
		}
	})

	t.Run("versioned-grok-and-muse-match-foreground-client", func(t *testing.T) {
		useForegroundListingOnly(t)
		names := map[string]bool{"grok": true, "claude": true}
		pidG, nameG := foregroundClientForConfig("777 777 777 /usr/local/bin/grok-1.2.3-macos-arm64\n", "grok-1.2.3-macos-arm64", names, nil, "")
		if pidG != 777 || nameG != "grok" {
			t.Fatalf("expected full versioned Grok binary to match grok, got pid=%d name=%q", pidG, nameG)
		}
		pidM, nameM := foregroundClientForConfig("888 888 888 /usr/local/bin/muse-bin-1.0.0\n", "muse-bin-1.0.0", names, nil, "")
		if pidM != 888 || nameM != "muse" {
			t.Fatalf("expected full versioned Muse binary to match muse, got pid=%d name=%q", pidM, nameM)
		}
	})

	t.Run("interpreter-node-in-names-and-bun-run-subcommand", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "oc-node", Format: "opencode", Launch: "node /fixture/opencode"},
			{Name: "oc-bun", Format: "opencode", Launch: "bun run /apps/opencode.ts"},
			{Name: "pi-bun", Format: "pi", Launch: "bun run /apps/pi.ts"},
		}
		names := map[string]bool{"node": true, "bun": true, "oc-node": true, "oc-bun": true, "pi-bun": true, "opencode": true}

		if got := sessionIDFromCmdForConfig("node viewer.js --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected unrelated node viewer.js not to claim sess-a, got %q", got)
		}
		if got := (Pane{Cmd: "node", Start: "node viewer.js --session sess-a"}).Harness(names); got != "" {
			t.Fatalf("expected unrelated node viewer.js Pane.Harness to be empty, got %q", got)
		}

		piBun := Pane{ID: "z1", Cmd: "bun", Start: "bun run /apps/pi.ts", Tag: "pi-1", PID: 0}
		if isOpenCodePaneForConfig(piBun, names, harnesses) {
			t.Fatal("expected bun run /apps/pi.ts not to be classified as OpenCode")
		}
		if got := paneSessionIDForConfig(piBun, names, harnesses, true); got != "pi-1" {
			t.Fatalf("expected bun run /apps/pi.ts to preserve SessionID pi-1, got %q", got)
		}
		ocBun := Pane{ID: "z2", Cmd: "bun", Start: "bun run /apps/opencode.ts", Tag: "oc-1", PID: 0}
		if !isOpenCodePaneForConfig(ocBun, names, harnesses) {
			t.Fatal("expected bun run /apps/opencode.ts to be classified as OpenCode")
		}
		if got := paneSessionIDForConfig(ocBun, names, harnesses, true); got != "" {
			t.Fatalf("expected PID-less bun run /apps/opencode.ts to clear SessionID, got %q", got)
		}
	})

	t.Run("herdr-failed-sibling-rechecks-target-and-restore-rejects-versioned-conflict", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket fixture")
		}
		if err := live.StartDirect("sess-a", os.Getpid(), "claude"); err != nil {
			t.Fatal(err)
		}
		running := live.Snapshot()
		names := map[string]bool{"claude": true}
		conflictPane := Pane{ID: "p1", PID: os.Getpid(), Cmd: "2.1.42", Start: "/home/user/.local/share/claude/versions/2.1.42 --resume sess-b", Agent: "claude"}
		raw := herdrPane{ID: "p1", Agent: "claude", AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"}}
		if owns, _ := herdrPaneOwnsSessionStatus(conflictPane, raw, "sess-a", names, nil, nil, running); owns {
			t.Fatal("expected herdrPaneOwnsSessionStatus to reject sess-a when PID runs 2.1.42 --resume sess-b")
		}

		sockDir, err := os.MkdirTemp("/tmp", "axh12-")
		if err != nil {
			t.Fatal(err)
		}
		defer os.RemoveAll(sockDir)
		sockPath := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var switched atomic.Bool
		var sendInputCount atomic.Int32
		var sendKeysCount atomic.Int32
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     string          `json:"id"`
						Method string          `json:"method"`
						Params json.RawMessage `json:"params"`
					}
					if dec.Decode(&req) != nil {
						return
					}
					switch req.Method {
					case "session.snapshot":
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"snapshot": map[string]any{
									"workspaces": []map[string]any{{"workspace_id": "w1", "label": "work"}},
									"tabs":       []map[string]any{{"tab_id": "t1", "workspace_id": "w1", "label": "dev"}},
									"panes": []map[string]any{
										{
											"pane_id":       "p1",
											"workspace_id":  "w1",
											"tab_id":        "t1",
											"agent":         "claude",
											"agent_session": map[string]any{"kind": "id", "value": "sess-a"},
											"tokens":        map[string]any{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
										},
										{
											"pane_id":      "p2",
											"workspace_id": "w1",
											"tab_id":       "t1",
											"agent":        "claude",
										},
									},
								},
							},
						})
					case "pane.process_info":
						var p struct {
							PaneID string `json:"pane_id"`
						}
						_ = json.Unmarshal(req.Params, &p)
						if p.PaneID == "p2" {
							switched.Store(true)
							_ = enc.Encode(map[string]any{
								"id":    req.ID,
								"error": map[string]any{"code": "unavailable", "message": "sibling failed"},
							})
							return
						}
						cmd := "claude --resume sess-a"
						argv := []string{"claude", "--resume", "sess-a"}
						if switched.Load() {
							cmd = "claude --resume sess-b"
							argv = []string{"claude", "--resume", "sess-b"}
						}
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"process_info": map[string]any{
									"foreground_processes": []map[string]any{{"pid": 555, "name": "claude", "cmdline": cmd, "argv": argv}},
								},
							},
						})
					case "pane.send_input":
						sendInputCount.Add(1)
						_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
					case "pane.send_keys":
						sendKeysCount.Add(1)
						_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{}})
					}
				}(conn)
			}
		}()

		h := herdr{socket: sockPath}
		if err := h.SendVerified("sess-a", "sess-a", "must fail when sibling error hid switch", true); err == nil {
			t.Fatal("expected Herdr SendVerified by Session ID to recheck target even after sibling process_info error")
		}
		if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
			t.Fatalf("expected zero sends after failed sibling switch, got input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
		}

		switched.Store(false)
		paneIdentifierMu.RLock()
		prevIdentifier := paneIdentifier
		paneIdentifierMu.RUnlock()
		t.Cleanup(func() { SetPaneIdentifier(prevIdentifier) })
		SetPaneIdentifier(func(panes []Pane, _ []config.Harness) {
			switched.Store(true)
		})
		if err := h.SendVerified("p1", "sess-a", "must fail when finalize adapter blocks during switch", true); err == nil {
			t.Fatal("expected Herdr SendVerified to reject target switched while Finalize/IdentifyPanes ran")
		}
		if sendInputCount.Load() != 0 || sendKeysCount.Load() != 0 {
			t.Fatalf("expected zero sends after Finalize switch, got input=%d keys=%d", sendInputCount.Load(), sendKeysCount.Load())
		}
	})

	t.Run("window-move-does-not-copy-pin-between-distinct-pane-ids", func(t *testing.T) {
		t1 := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
		t2 := t1.Add(5 * time.Minute)
		srcWin := Location{Instance: "100:1", SessionID: "$1", Session: "s1", WindowID: "@7", Window: "rem"}
		dstWin := Location{Instance: "100:1", SessionID: "$2", Session: "s2", WindowID: "@7", Window: "rem"}
		scope := "tmux:/tmp/follow-moved-distinct-pane-id.sock"

		initInv := Inventory{Scope: scope, Complete: false, Windows: map[string]LocationRecord{}}
		initInv.RecordPaneBinding(Pane{Location: srcWin, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: "/tmp", Endpoint: "ep-old"}, "podbox/rem-1", "ssh", false, t1)
		initInv.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 0, ID: "%2", Cwd: "/tmp", Endpoint: ""}, "podbox/rem-1", "ssh", false, t2)
		if _, err := RememberLocations(initInv); err != nil {
			t.Fatal(err)
		}
		after := Inventory{Scope: scope, Complete: true, completeTmux: true, Windows: map[string]LocationRecord{}}
		after.RecordPaneBinding(Pane{Location: dstWin, WindowIndex: 1, PaneIndex: 0, ID: "%2", Cwd: "/tmp", Endpoint: ""}, "podbox/rem-1", "ssh", false, t2.Add(time.Minute))
		saved, err := RememberLocations(after)
		if err != nil {
			t.Fatal(err)
		}
		got := saved[dstWin.Key()].Panes
		if len(got) != 1 || got[0].PaneID != "%2" || got[0].Endpoint != "" {
			t.Fatalf("expected distinct physical pane %%2 not to inherit %%1 endpoint pin, got %+v", got)
		}
	})
}

func TestCodexRoundThirteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("conflicting-script-paths-and-python-I-flag", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "pi-cli", Format: "pi", Launch: "node /opt/pi/cli.js"},
			{Name: "py-agent", Format: "pi", Launch: "python3 /opt/agent.py"},
		}
		names := map[string]bool{"node": true, "python3": true, "pi-cli": true, "py-agent": true}

		if got := sessionIDFromCmdForConfig("node /opt/viewer/cli.js --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected conflicting absolute path /opt/viewer/cli.js not to match /opt/pi/cli.js, got %q", got)
		}
		if got := (Pane{Cmd: "node", Start: "node /opt/viewer/cli.js --session sess-a"}).harnessForConfig(names, harnesses); got != "" {
			t.Fatalf("expected conflicting absolute path /opt/viewer/cli.js Pane.harnessForConfig to be empty, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("node /opt/pi/cli.js --session sess-a", names, harnesses); got != "sess-a" {
			t.Fatalf("expected exact configured path /opt/pi/cli.js to match sess-a, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3 -I viewer.py /opt/agent.py --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected python3 -I viewer.py /opt/agent.py not to skip viewer.py, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3 -I /opt/agent.py --session sess-a", names, harnesses); got != "sess-a" {
			t.Fatalf("expected python3 -I /opt/agent.py to match sess-a, got %q", got)
		}
	})

	t.Run("tmux-opencode-tag-not-reapplied-when-foreground-switches-to-pi", func(t *testing.T) {
		useForegroundListingOnly(t)
		harnesses := []config.Harness{
			{Name: "opencode", Format: "opencode", Launch: "node /fixture/opencode"},
			{Name: "pi", Format: "pi", Launch: "node /fixture/pi"},
		}
		names := map[string]bool{"opencode": true, "pi": true, "node": true}
		p := Pane{ID: "%8", Cmd: "node", Start: "node /fixture/opencode -s ses_a", Tag: "ses_a", SessionID: "ses_a", PID: 1}
		_, needPS, _ := prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		if !needPS || p.SessionID != "" {
			t.Fatalf("expected prepareTmuxForegroundForConfig to clear OpenCode SessionID, got needPS=%v SessionID=%q", needPS, p.SessionID)
		}
		applyTmuxForegroundListingForConfig(&p, "999 500 500 node /fixture/pi\n", names, harnesses, "")
		if p.Agent != "pi" || p.PID != 999 {
			t.Fatalf("expected foreground Pi detection, got Agent=%q PID=%d", p.Agent, p.PID)
		}
		if p.SessionID != "" {
			t.Fatalf("expected OpenCode tag ses_a not to be reapplied to foreground Pi pane, got %q", p.SessionID)
		}
	})

	t.Run("herdr-pi-new-route-allows-restore-of-launch-session", func(t *testing.T) {
		piPID := os.Getpid()
		if live.ProcessStartedAt(piPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchID := "019aa000-1111-7222-8333-444444444444"
		if err := live.StartDirect(launchID, piPID, "pi --extension /tmp/pi-tui/route.ts --session-id "+launchID); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piRouteDir, strconv.Itoa(piPID)), []byte(launchID+"\t"), 0o600); err != nil {
			t.Fatal(err)
		}
		if gotLaunch, gotActive := live.PiRoute(piPID); gotLaunch != launchID || gotActive != "" {
			t.Fatalf("expected PiRoute=(%q, \"\"), got (%q, %q)", launchID, gotLaunch, gotActive)
		}
		p := Pane{ID: "p-pi", PID: piPID, Cmd: "pi", Agent: "pi", Start: "pi --session-id " + launchID}
		raw := herdrPane{ID: "p-pi", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(launchID))}}
		if owns, _ := herdrPaneOwnsSessionStatus(p, raw, launchID, map[string]bool{"pi": true}, nil, nil, live.Snapshot()); owns {
			t.Fatal("expected Herdr restore check not to treat Pi pane after /new (empty active route) as owning launch session")
		}
	})

	t.Run("upsert-pane-record-preserves-distinct-physical-pane-pin", func(t *testing.T) {
		t1 := time.Date(2026, 12, 17, 5, 0, 0, 0, time.UTC)
		t2 := t1.Add(time.Minute)
		panes := []PaneRecord{
			{PaneIndex: 0, PaneID: "%1", SessionID: "podbox/rem-1", Endpoint: "ep-old", UpdatedAt: t1},
		}
		updated := upsertPaneRecord(panes, PaneRecord{PaneIndex: 1, PaneID: "%2", SessionID: "podbox/rem-1", Endpoint: "", UpdatedAt: t2})
		if len(updated) != 2 {
			t.Fatalf("expected distinct physical panes %%1 and %%2 both preserved, got %+v", updated)
		}
		if updated[0].PaneID != "%1" || updated[0].Endpoint != "ep-old" || updated[1].PaneID != "%2" || updated[1].Endpoint != "" {
			t.Fatalf("expected %%1 to retain ep-old and %%2 to stay empty, got %+v", updated)
		}
	})
}

func TestCodexRoundFourteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("tmux-interpreter-unrelated-node-clears-session-id", func(t *testing.T) {
		harnesses := []config.Harness{{Name: "pi-cli", Format: "pi", Launch: "node /opt/pi/cli.js"}}
		names := map[string]bool{"pi-cli": true, "node": true}
		p := Pane{ID: "%1", Cmd: "node", Start: "node /opt/pi/cli.js --session sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, needPS, _ := prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		if !needPS || p.SessionID != "" {
			t.Fatalf("expected interpreter pane to clear SessionID before ps, got needPS=%v SessionID=%q", needPS, p.SessionID)
		}
		applyTmuxForegroundListingForConfig(&p, "999 500 500 node /opt/viewer/cli.js\n", names, harnesses, "")
		if p.SessionID != "" || p.Agent != "" {
			t.Fatalf("expected unrelated node viewer not to retain sess-a, got Agent=%q SessionID=%q", p.Agent, p.SessionID)
		}
		if err := tmuxPaneMatchesExpected(p, "sess-a", names); err == nil {
			t.Fatal("expected verified send for sess-a to fail against unrelated node viewer")
		}
	})

	t.Run("path-pinned-pi-and-node-eval-equals-rejected", func(t *testing.T) {
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		if got := sessionIDFromCmdForConfig("node /opt/viewer/pi --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected /opt/viewer/pi not to bypass path-pinned /opt/pi/pi, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("node --eval=console.log(1) /opt/pi/pi --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected node --eval=... not to treat data arg /opt/pi/pi as executing script, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("node /opt/pi/pi --session sess-a", names, harnesses); got != "sess-a" {
			t.Fatalf("expected exact /opt/pi/pi to resolve sess-a, got %q", got)
		}
	})

	t.Run("relabeled-interpreter-codex-still-classified-as-codex", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "codex-js", Format: "codex", Launch: "node /opt/codex/cli.js"},
			{Name: "custom-ext", Format: "adapter:custom-ext"},
		}
		names := map[string]bool{"codex-js": true, "custom-ext": true, "codex": true}
		p := Pane{ID: "%2", Cmd: "node", Start: "node /opt/codex/cli.js", Agent: "custom-ext", SessionID: "sess-a"}
		if !isCodexPaneForConfig(p, names, harnesses) {
			t.Fatal("expected external-adapter relabeled node /opt/codex/cli.js pane to still match isCodexPaneForConfig")
		}
	})

	t.Run("pi-to-opencode-switch-keeps-verified-opencode-route", func(t *testing.T) {
		ocPID := os.Getpid()
		if live.ProcessStartedAt(ocPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			if pid == ocPID {
				return []string{"node", "/fixture/opencode"}
			}
			return nil
		}
		ocRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "opencode-tui")
		if err := os.MkdirAll(ocRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocRouteDir, strconv.Itoa(ocPID)), []byte("ses_live_b"), 0o600); err != nil {
			t.Fatal(err)
		}
		harnesses := []config.Harness{
			{Name: "pi", Format: "pi", Launch: "node /fixture/pi"},
			{Name: "opencode", Format: "opencode", Launch: "node /fixture/opencode"},
		}
		names := map[string]bool{"pi": true, "opencode": true, "node": true}
		p := Pane{ID: "%3", Cmd: "node", Start: "node /fixture/pi --session-id pi-a", Tag: "pi-a", SessionID: "pi-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&p, strconv.Itoa(ocPID)+" 500 500 node /fixture/opencode\n", names, harnesses, "")
		if p.Agent != "opencode" || p.PID != ocPID || p.SessionID != "ses_live_b" {
			t.Fatalf("expected Pi->OpenCode switch to preserve verified OpenCodeRoute ses_live_b, got Agent=%q PID=%d SessionID=%q", p.Agent, p.PID, p.SessionID)
		}
	})

	t.Run("expired-pi-heartbeat-prevents-duplicate-herdr-restore", func(t *testing.T) {
		piPID := os.Getpid()
		if live.ProcessStartedAt(piPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchID := "019bb000-1111-7222-8333-444444444444"
		if err := live.StartDirect(launchID, piPID, "pi --extension /tmp/pi-tui/route.ts --session-id "+launchID); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		routeFile := filepath.Join(piRouteDir, strconv.Itoa(piPID))
		if err := os.WriteFile(routeFile, []byte(launchID+"\t"+launchID), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-20 * time.Second)
		if err := os.Chtimes(routeFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		p := Pane{ID: "p-pi-stale", PID: piPID, Cmd: "pi", Agent: "pi", Start: "pi --session-id " + launchID}
		raw := herdrPane{ID: "p-pi-stale", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(launchID))}}
		if owns, _ := herdrPaneOwnsSessionStatus(p, raw, launchID, map[string]bool{"pi": true}, nil, nil, live.Snapshot()); !owns {
			t.Fatal("expected expired Pi heartbeat while owning launch session to still count as live for restore dedup")
		}
	})
}

func TestCodexRoundFifteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("tmux-fg-argv-overrides-stale-tag-and-identifies-untagged-and-blocks-viewer-native", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			switch pid {
			case 901, 902:
				return []string{"node", "/opt/pi/pi", "--session-id", "sess-b"}
			case 903:
				return []string{"node", "/opt/viewer/cli.js"}
			case 904, 905:
				return []string{"node", "/opt/pi/pi"}
			default:
				return nil
			}
		}
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}

		tagged := Pane{ID: "%1", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&tagged, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&tagged, "901 500 500 node /opt/pi/pi --session-id sess-b\n", names, harnesses, "")
		if tagged.SessionID != "sess-b" {
			t.Fatalf("expected foreground argv --session-id sess-b to override stale tag sess-a, got %q", tagged.SessionID)
		}

		untagged := Pane{ID: "%2", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-b", Tag: "", SessionID: "sess-b", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&untagged, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&untagged, "902 500 500 node /opt/pi/pi --session-id sess-b\n", names, harnesses, "")
		if untagged.SessionID != "sess-b" {
			t.Fatalf("expected untagged interpreter pane to recover sess-b from foreground argv, got %q", untagged.SessionID)
		}

		viewer := Pane{ID: "%3", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&viewer, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&viewer, "903 500 500 node /opt/viewer/cli.js\n", names, harnesses, "")
		if viewer.Harness(names) != "" || paneCmdMayOwnTagForConfig(viewer, names, harnesses) {
			t.Fatalf("expected rejected node viewer not to retain historical Pi harness or tag ownership, harness=%q", viewer.Harness(names))
		}

		ambig := Pane{ID: "%4", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&ambig, names, harnesses, nil)
		isAmbig := applyTmuxForegroundListingStatusForConfig(&ambig, "904 500 500 node /opt/pi/pi\n905 500 500 node /opt/pi/pi\n", names, harnesses, "")
		if !isAmbig || ambig.SessionID != "" || ambig.Harness(names) != "" {
			t.Fatalf("expected ambiguous Pi listing to report ambiguous=true and clear identity, ambig=%v SessionID=%q Harness=%q", isAmbig, ambig.SessionID, ambig.Harness(names))
		}
	})

	t.Run("stdin-dash-and-versioned-python-and-adapter-claude-codex", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"},
			{Name: "py-agent", Format: "pi", Launch: "python3.12 /opt/agent.py"},
			{Name: "codex-js", Format: "codex", Launch: "node /opt/codex/cli.js"},
			{Name: "claude", Format: "adapter:claude"},
		}
		names := map[string]bool{"pi": true, "py-agent": true, "node": true, "python3.12": true, "codex-js": true, "codex": true, "claude": true}

		if got := sessionIDFromCmdForConfig("node - /opt/pi/pi --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected node - stdin mode not to treat /opt/pi/pi as executing script, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3.12 - /opt/agent.py --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected python3.12 - stdin mode not to treat /opt/agent.py as executing script, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3.12 -I viewer.py /opt/agent.py --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected versioned python3.12 viewer.py not to bypass script matching, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3.12 -I /opt/agent.py --session sess-a", names, harnesses); got != "sess-a" {
			t.Fatalf("expected versioned python3.12 /opt/agent.py to match sess-a, got %q", got)
		}

		p := Pane{ID: "%5", Cmd: "node", Start: "node /opt/codex/cli.js", Agent: "claude", SessionID: "sess-a"}
		if !isCodexPaneForConfig(p, names, harnesses) {
			t.Fatal("expected adapter:claude relabeling node /opt/codex/cli.js still to match isCodexPaneForConfig")
		}
	})

	t.Run("expired-pi-heartbeat-other-session-fails-closed-as-unverified", func(t *testing.T) {
		piPID := os.Getpid()
		if live.ProcessStartedAt(piPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchA := "019cc000-1111-7222-8333-444444444444"
		otherB := "019dd000-1111-7222-8333-444444444444"
		if err := live.StartDirect(launchA, piPID, "pi --extension /tmp/pi-tui/route.ts --session-id "+launchA); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		routeFile := filepath.Join(piRouteDir, strconv.Itoa(piPID))
		if err := os.WriteFile(routeFile, []byte(launchA+"\t"+otherB), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-20 * time.Second)
		if err := os.Chtimes(routeFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		p := Pane{ID: "p-pi-exp", PID: piPID, Cmd: "pi", Agent: "pi", Start: "pi --session-id " + launchA}
		raw := herdrPane{ID: "p-pi-exp", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(launchA))}}
		owns, unverified := herdrPaneOwnsSessionStatus(p, raw, launchA, map[string]bool{"pi": true}, nil, nil, live.Snapshot())
		if owns || !unverified {
			t.Fatalf("expected expired Pi heartbeat recording B to return unverified=true for launch A, got owns=%v unverified=%v", owns, unverified)
		}
	})
}

func TestCodexRoundSixteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("positional-pi-prompt-and-bare-pi-restart-and-rejected-codex-viewer-and-perl-we", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"},
			{Name: "codex-js", Format: "codex", Launch: "node /opt/codex/cli.js"},
			{Name: "perl-agent", Format: "pi", Launch: "perl /opt/agent.pl"},
		}
		names := map[string]bool{"pi": true, "codex-js": true, "codex": true, "perl-agent": true, "node": true, "perl": true}
		uuidB := "019bb000-1111-7222-8333-444444444444"

		promptPane := Pane{ID: "%1", Cmd: "node", Start: "node /opt/pi/pi", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&promptPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&promptPane, "910 500 500 node /opt/pi/pi Explain how to resume "+uuidB+"\n", names, harnesses, "")
		if promptPane.SessionID != "" {
			t.Fatalf("expected positional Pi prompt containing resume UUID not to become SessionID, got %q", promptPane.SessionID)
		}

		bareTagged := Pane{ID: "%2", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&bareTagged, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&bareTagged, "911 500 500 node /opt/pi/pi\n", names, harnesses, "")
		if bareTagged.SessionID != "" {
			t.Fatalf("expected new bare Pi process not to inherit previous tagged Session sess-a, got %q", bareTagged.SessionID)
		}

		bareUntagged := Pane{ID: "%3", Cmd: "node", Start: "node /opt/pi/pi --session-id sess-a", Tag: "", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&bareUntagged, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&bareUntagged, "912 500 500 node /opt/pi/pi\n", names, harnesses, "")
		if bareUntagged.SessionID != "" {
			t.Fatalf("expected new bare Pi process in untagged pane not to inherit start Session sess-a, got %q", bareUntagged.SessionID)
		}

		codexViewer := Pane{ID: "%4", Cmd: "node", Start: "node /opt/codex/cli.js", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&codexViewer, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&codexViewer, "913 500 500 node /opt/viewer/cli.js\n", names, harnesses, "")
		if isCodexPaneForConfig(codexViewer, names, harnesses) {
			t.Fatal("expected rejected Node viewer not to be classified as Codex via historical Start")
		}

		if got := sessionIDFromCmdForConfig("perl -we 'print 1' /opt/agent.pl --session sess-a", names, harnesses); got != "" {
			t.Fatalf("expected bundled perl -we inline execution not to match /opt/agent.pl, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("perl -I/opt/env /opt/agent.pl --session sess-a", names, harnesses); got != "sess-a" {
			t.Fatalf("expected perl -I/opt/env /opt/agent.pl to match sess-a, got %q", got)
		}
	})

	t.Run("herdr-moved-pi-pane-with-updated-tag-still-owns-fresh-active-session", func(t *testing.T) {
		piPID := os.Getpid()
		if live.ProcessStartedAt(piPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchA := "019ee000-1111-7222-8333-444444444444"
		activeB := "019ff000-1111-7222-8333-444444444444"
		if err := live.StartDirect(launchA, piPID, "pi --extension /tmp/pi-tui/route.ts --session-id "+launchA); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piRouteDir, strconv.Itoa(piPID)), []byte(launchA+"\t"+activeB), 0o600); err != nil {
			t.Fatal(err)
		}
		p := Pane{ID: "p-pi-moved", PID: piPID, Cmd: "pi", Agent: "pi", Start: "pi --session-id " + launchA}
		raw := herdrPane{ID: "p-pi-moved", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(activeB))}}
		owns, unverified := herdrPaneOwnsSessionStatus(p, raw, activeB, map[string]bool{"pi": true}, nil, nil, live.Snapshot())
		if !owns || unverified {
			t.Fatalf("expected moved Pi pane with rawTag=B and fresh active=B to own B, got owns=%v unverified=%v", owns, unverified)
		}
	})
}

func TestCodexRoundSeventeenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("nil-argv-blocks-prompt-spoofing-and-marks-unverified-for-restore", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }

		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		uuidB := "019bb000-1111-7222-8333-444444444444"

		promptPane := Pane{ID: "%1", Cmd: "node", Start: "node /opt/pi/pi", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&promptPane, names, harnesses, nil)
		_, unvPrompt := applyTmuxForegroundListingFullForConfig(&promptPane, "910 500 500 node /opt/pi/pi Explain --session-id "+uuidB+"\n", names, harnesses, "")
		if promptPane.SessionID != "" || len(unvPrompt) != 0 {
			t.Fatalf("expected prompt with --session-id when ProcessArgv is nil to leave SessionID and unverified empty, got SessionID=%q unv=%v", promptPane.SessionID, unvPrompt)
		}

		realPane := Pane{ID: "%2", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&realPane, names, harnesses, nil)
		_, unvReal := applyTmuxForegroundListingFullForConfig(&realPane, "911 500 500 node /opt/pi/pi --session-id "+uuidB+"\n", names, harnesses, "")
		if realPane.SessionID != "" {
			t.Fatalf("expected missing ProcessArgv never to populate SessionID from flattened ps, got %q", realPane.SessionID)
		}
		if !slices.Contains(unvReal, uuidB) {
			t.Fatalf("expected missing ProcessArgv on --session-id B to mark B unverified for restore dedup, got %v", unvReal)
		}
	})

	t.Run("tagged-shell-or-wrapper-pane-with-bare-pi-or-opencode-clears-stale-tag", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			switch pid {
			case 920, 921:
				return []string{"node", "/opt/pi/pi"}
			case 922:
				return []string{"node", "/opt/opencode/oc"}
			default:
				return nil
			}
		}
		harnesses := []config.Harness{
			{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"},
			{Name: "opencode", Format: "opencode", Launch: "node /opt/opencode/oc"},
		}
		names := map[string]bool{"pi": true, "opencode": true, "node": true}

		for idx, start := range []string{"zsh", "/bin/sh /tmp/wrapper.sh"} {
			p := Pane{ID: "%1", Cmd: "node", Start: start, Tag: "sess-a", SessionID: "sess-a", PID: 1}
			_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
			applyTmuxForegroundListingForConfig(&p, strconv.Itoa(920+idx)+" 500 500 node /opt/pi/pi\n", names, harnesses, "")
			if p.SessionID != "" {
				t.Fatalf("start=%q: expected bare Pi in tagged shell/wrapper pane not to inherit stale Tag sess-a, got %q", start, p.SessionID)
			}
			if err := tmuxPaneMatchesExpected(p, "sess-a", names); err == nil {
				t.Fatalf("start=%q: expected repeated send verification for sess-a to reject bare Pi", start)
			}
		}

		oc := Pane{ID: "%3", Cmd: "node", Start: "zsh", Tag: "ses_a", SessionID: "ses_a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&oc, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&oc, "922 500 500 node /opt/opencode/oc\n", names, harnesses, "")
		if oc.SessionID != "" {
			t.Fatalf("expected bare OpenCode in tagged shell pane without route not to inherit stale Tag ses_a, got %q", oc.SessionID)
		}
	})

	t.Run("spaced-configured-script-path-matched-with-exact-argv-and-fails-closed-without-argv", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		uuidB := "019cc000-1111-7222-8333-444444444444"
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: `node "/opt/Agent Tools/pi.js"`}}
		names := map[string]bool{"pi": true, "node": true}

		processArgvFn = func(pid int) []string {
			if pid == 930 {
				return []string{"node", "/opt/Agent Tools/pi.js", "--session-id", uuidB}
			}
			return nil
		}
		exactPane := Pane{ID: "%1", Cmd: "node", Start: `node "/opt/Agent Tools/pi.js"`, PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&exactPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&exactPane, "930 500 500 node /opt/Agent Tools/pi.js --session-id "+uuidB+"\n", names, harnesses, "")
		if exactPane.Agent != "pi" || exactPane.SessionID != uuidB || exactPane.fgRejected {
			t.Fatalf("expected exact OS argv to match spaced script path and identify %s, got Agent=%q SessionID=%q fgRejected=%v", uuidB, exactPane.Agent, exactPane.SessionID, exactPane.fgRejected)
		}

		processArgvFn = func(int) []string { return nil }
		bsdPane := Pane{ID: "%2", Cmd: "node", Start: `node "/opt/Agent Tools/pi.js"`, PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&bsdPane, names, harnesses, nil)
		_, unvBSD := applyTmuxForegroundListingFullForConfig(&bsdPane, "931 500 500 node /opt/Agent Tools/pi.js --session-id "+uuidB+"\n", names, harnesses, "")
		if bsdPane.Agent != "" || bsdPane.SessionID != "" || !bsdPane.fgRejected || !slices.Contains(unvBSD, uuidB) {
			t.Fatalf("expected nil-argv spaced script to reject native Agent, clear SessionID, and mark %s unverified, got Agent=%q SessionID=%q fgRejected=%v unv=%v", uuidB, bsdPane.Agent, bsdPane.SessionID, bsdPane.fgRejected, unvBSD)
		}

		nonCanon := Pane{ID: "%3", Cmd: "node", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&nonCanon, names, harnesses, nil)
		_, unvNonCanon := applyTmuxForegroundListingFullForConfig(&nonCanon, "932 500 500 node /opt/Agent Tools/./pi.js --session-id "+uuidB+"\n", names, harnesses, "")
		if !slices.Contains(unvNonCanon, uuidB) {
			t.Fatalf("expected zero-match spaced interpreter without ProcessArgv to mark %s unverified, got %v", uuidB, unvNonCanon)
		}
	})

	t.Run("bundled-short-value-flags-consume-operand-in-python-ruby-perl", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "py-agent", Format: "pi", Launch: "python3 /opt/agent.py"},
			{Name: "rb-agent", Format: "pi", Launch: "ruby /opt/agent.rb"},
			{Name: "pl-agent", Format: "pi", Launch: "perl /opt/agent.pl"},
		}
		names := map[string]bool{"py-agent": true, "rb-agent": true, "pl-agent": true, "python3": true, "ruby": true, "perl": true}

		if got := sessionIDFromCmdForConfig("python3 -IX /opt/agent.py viewer.py --session sess-b", names, harnesses); got != "" {
			t.Fatalf("expected python3 -IX /opt/agent.py viewer.py not to identify /opt/agent.py as executing script, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("python3 -IX utf8 /opt/agent.py --session sess-b", names, harnesses); got != "sess-b" {
			t.Fatalf("expected python3 -IX utf8 /opt/agent.py to resolve sess-b, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("ruby -wI /opt/agent.rb viewer.rb --session sess-b", names, harnesses); got != "" {
			t.Fatalf("expected ruby -wI /opt/agent.rb viewer.rb not to identify /opt/agent.rb, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("perl -wI /opt/agent.pl viewer.pl --session sess-b", names, harnesses); got != "" {
			t.Fatalf("expected perl -wI /opt/agent.pl viewer.pl not to identify /opt/agent.pl, got %q", got)
		}
	})

	t.Run("expired-pi-heartbeat-blocks-duplicate-herdr-restore-for-third-session-c", func(t *testing.T) {
		piPID := os.Getpid()
		if live.ProcessStartedAt(piPID).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchA := "019dd000-1111-7222-8333-444444444441"
		activeB := "019dd000-1111-7222-8333-444444444442"
		sessionC := "019dd000-1111-7222-8333-444444444443"
		claudeID := "019dd000-1111-7222-8333-444444444444"
		if err := live.StartDirect(launchA, piPID, "pi --extension /tmp/pi-tui/route.ts --session-id "+launchA); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		routeFile := filepath.Join(piRouteDir, strconv.Itoa(piPID))
		if err := os.WriteFile(routeFile, []byte(launchA+"\t"+activeB), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-20 * time.Second)
		if err := os.Chtimes(routeFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		p := Pane{ID: "p-pi-stale", PID: piPID, Cmd: "pi", Agent: "pi", Start: "pi --session-id " + launchA}
		raw := herdrPane{ID: "p-pi-stale", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(launchA))}}
		names := map[string]bool{"pi": true, "claude": true}

		ownsC, unvC := herdrPaneOwnsSessionStatusForHarness(p, raw, sessionC, "pi", names, nil, nil, live.Snapshot())
		if ownsC || !unvC {
			t.Fatalf("expected expired Pi heartbeat (launch=A, active=B) to fail closed as unverified for Pi session C, got owns=%v unverified=%v", ownsC, unvC)
		}
		ownsEmpty, unvEmpty := herdrPaneOwnsSessionStatus(p, raw, sessionC, names, nil, nil, live.Snapshot())
		if ownsEmpty || !unvEmpty {
			t.Fatalf("expected expired Pi heartbeat with untyped targetHarness to fail closed as unverified for C, got owns=%v unverified=%v", ownsEmpty, unvEmpty)
		}
		ownsClaude, unvClaude := herdrPaneOwnsSessionStatusForHarness(p, raw, claudeID, "claude", names, nil, nil, live.Snapshot())
		if ownsClaude || unvClaude {
			t.Fatalf("expected expired Pi heartbeat not to block unrelated Claude session restore, got owns=%v unverified=%v", ownsClaude, unvClaude)
		}
		ownsB, unvB := herdrPaneOwnsSessionStatusForHarness(p, raw, activeB, "pi", names, nil, nil, live.Snapshot())
		if !ownsB || unvB {
			t.Fatalf("expected expired Pi heartbeat last reporting B to still treat B as owned, got owns=%v unverified=%v", ownsB, unvB)
		}
	})
}

func TestCodexRoundEighteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("native-claude-failed-or-ambiguous-ps-and-custom-alias-clear-stale-tag", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			if pid == 941 {
				return []string{"cl-work"}
			}
			return nil
		}
		harnesses := []config.Harness{
			{Name: "claude", Format: "claude", Launch: "claude"},
			{Name: "work-claude", Format: "claude", Launch: "cl-work"},
		}
		names := map[string]bool{"claude": true, "work-claude": true}

		noTTY := []Pane{{ID: "%1", Cmd: "claude", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}}
		unv := inspectTmuxForegroundBatchForConfig(noTTY, []string{""}, names, harnesses, nil)
		if noTTY[0].SessionID != "" || !noTTY[0].fgRejected || !unv["sess-a"] {
			t.Fatalf("expected missing TTY on native claude to clear SessionID, set fgRejected, and mark sess-a unverified, got pane=%+v unv=%v", noTTY[0], unv)
		}
		if err := tmuxPaneMatchesExpected(noTTY[0], "sess-a", names); err == nil {
			t.Fatal("expected send check for sess-a to fail after missing TTY ps failure")
		}

		ambig := Pane{ID: "%2", Cmd: "claude", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&ambig, names, harnesses, nil)
		isAmbig, unvAmbig := applyTmuxForegroundListingFullForConfig(&ambig, "939 500 500 claude\n940 500 500 claude\n", names, harnesses, "")
		if !isAmbig || ambig.SessionID != "" || !ambig.fgRejected || !slices.Contains(unvAmbig, "sess-a") {
			t.Fatalf("expected ambiguous claude ps to clear SessionID and mark sess-a unverified, ambig=%v pane=%+v unv=%v", isAmbig, ambig, unvAmbig)
		}

		aliasPane := Pane{ID: "%3", Cmd: "cl-work", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, needPS, _ := prepareTmuxForegroundForConfig(&aliasPane, names, harnesses, nil)
		if !needPS || aliasPane.SessionID != "" {
			t.Fatalf("expected custom native alias cl-work to require ps and clear stale SessionID, needPS=%v pane=%+v", needPS, aliasPane)
		}
		applyTmuxForegroundListingForConfig(&aliasPane, "941 500 500 cl-work\n", names, harnesses, "")
		if aliasPane.Agent != "work-claude" || aliasPane.SessionID != "" {
			t.Fatalf("expected bare custom alias cl-work without PID proof not to inherit stale Tag sess-a, got Agent=%q SessionID=%q", aliasPane.Agent, aliasPane.SessionID)
		}
		if err := tmuxPaneMatchesExpected(aliasPane, "sess-a", names); err == nil {
			t.Fatal("expected send check for sess-a to reject bare custom alias cl-work")
		}
	})

	t.Run("bsd-flattened-session-path-with-spaces-marks-uuid-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		uuidB := "019ee111-1111-7222-8333-444444444444"
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}

		for _, line := range []string{
			"950 500 500 node /opt/pi/pi --session /work/Client Files/2026-12-17_" + uuidB + ".jsonl\n",
			"951 500 500 node /opt/pi/pi --session=/work/Client Files/2026-12-17_" + uuidB + ".jsonl\n",
		} {
			p := Pane{ID: "%1", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
			_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
			_, unv := applyTmuxForegroundListingFullForConfig(&p, line, names, harnesses, "")
			if p.SessionID != "" {
				t.Fatalf("expected nil-argv spaced transcript path not to populate SessionID, got %q", p.SessionID)
			}
			if !slices.Contains(unv, uuidB) {
				t.Fatalf("expected nil-argv spaced transcript path to mark UUID %s unverified for restore dedup, got %v", uuidB, unv)
			}
		}
	})

	t.Run("perl-le-de-and-ruby-We-bundled-inline-flags-rejected", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "pl-agent", Format: "pi", Launch: "perl /opt/agent.pl"},
			{Name: "rb-agent", Format: "pi", Launch: "ruby /opt/agent.rb"},
		}
		names := map[string]bool{"pl-agent": true, "rb-agent": true, "perl": true, "ruby": true}

		for _, bad := range []string{
			"perl -le0 /opt/agent.pl --session sess-b",
			"perl -l012e0 /opt/agent.pl --session sess-b",
			"perl -de0 /opt/agent.pl --session sess-b",
			"ruby -We0 /opt/agent.rb --session sess-b",
			"ruby -W2e0 /opt/agent.rb --session sess-b",
		} {
			if got := sessionIDFromCmdForConfig(bad, names, harnesses); got != "" {
				t.Fatalf("expected %q not to identify harness script, got %q", bad, got)
			}
		}
		if got := sessionIDFromCmdForConfig("perl -d:Trace /opt/agent.pl --session sess-b", names, harnesses); got != "sess-b" {
			t.Fatalf("expected perl -d:Trace /opt/agent.pl to resolve sess-b, got %q", got)
		}
		if got := sessionIDFromCmdForConfig("ruby -W:deprecated /opt/agent.rb --session sess-b", names, harnesses); got != "sess-b" {
			t.Fatalf("expected ruby -W:deprecated /opt/agent.rb to resolve sess-b, got %q", got)
		}
	})
}

func TestCodexRoundNineteenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("fallback-shell-wrapper-never-uses-direct-start-fallback", func(t *testing.T) {
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		names := map[string]bool{"claude": true}
		panes := []Pane{{
			ID:        "%1",
			Cmd:       "claude",
			Start:     "sh -c 'claude --resume sess-a; exec zsh -l'",
			Tag:       "sess-a",
			SessionID: "sess-a",
			PID:       1,
		}}
		unv := inspectTmuxForegroundBatchForConfig(panes, []string{""}, names, harnesses, nil)
		if panes[0].SessionID != "" || !panes[0].fgRejected || !unv["sess-a"] {
			t.Fatalf("expected sh -c fallback shell wrapper not to recover sess-a on failed ps, got pane=%+v unv=%v", panes[0], unv)
		}
	})

	t.Run("flattened-interpreter-with-trailing-args-cannot-become-native-session", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		harnesses := []config.Harness{{Name: "review", Format: "pi", Launch: "node /opt/tools/review"}}
		names := map[string]bool{"review": true, "node": true}
		p := Pane{ID: "%2", Cmd: "node", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&p, "960 500 500 node /opt/tools/review tools/viewer.js\n", names, harnesses, "")
		if p.Agent != "" || !p.fgRejected || p.Harness(names) != "" {
			t.Fatalf("expected flattened node '/opt/tools/review tools/viewer.js' not to receive Agent=review, got pane=%+v", p)
		}
	})

	t.Run("unrelated-semver-binary-not-classified-as-claude", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		uuidB := "019ff111-1111-7222-8333-444444444444"
		processArgvFn = func(pid int) []string {
			switch pid {
			case 961:
				return []string{"/opt/other-tool/1.2.3", "--session-id", uuidB}
			case 962:
				return []string{"/home/user/.local/share/claude/versions/2.1.42", "--resume", uuidB}
			default:
				return nil
			}
		}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		names := map[string]bool{"claude": true}

		other := Pane{ID: "%3", Cmd: "1.2.3", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&other, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&other, "961 500 500 /opt/other-tool/1.2.3 --session-id "+uuidB+"\n", names, harnesses, "")
		if other.Agent != "" || other.SessionID != "" || !other.fgRejected {
			t.Fatalf("expected /opt/other-tool/1.2.3 not to be classified as claude, got pane=%+v", other)
		}

		realClaude := Pane{ID: "%4", Cmd: "2.1.42", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&realClaude, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&realClaude, "962 500 500 /home/user/.local/share/claude/versions/2.1.42 --resume "+uuidB+"\n", names, harnesses, "")
		if realClaude.Agent != "claude" || realClaude.SessionID != uuidB {
			t.Fatalf("expected /claude/versions/2.1.42 to match claude and %s, got pane=%+v", uuidB, realClaude)
		}
	})

	t.Run("bsd-relative-spaced-transcript-path-marks-uuid-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		uuidB := "019ff222-1111-7222-8333-444444444444"
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		p := Pane{ID: "%5", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		_, unv := applyTmuxForegroundListingFullForConfig(&p, "963 500 500 node /opt/pi/pi --session Client Files/"+uuidB+".jsonl\n", names, harnesses, "")
		if p.SessionID != "" || !slices.Contains(unv, uuidB) {
			t.Fatalf("expected relative spaced transcript path to leave SessionID empty and mark %s unverified, got SessionID=%q unv=%v", uuidB, p.SessionID, unv)
		}
	})

	t.Run("ambiguous-untagged-foreground-listing-preserves-session-ids-in-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		uuidB := "019ff333-1111-7222-8333-444444444444"
		processArgvFn = func(pid int) []string {
			switch pid {
			case 964:
				return []string{"node", "/opt/pi/pi", "--session-id", uuidB}
			case 965:
				return []string{"node", "/opt/pi/pi"}
			default:
				return nil
			}
		}
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		p := Pane{ID: "%6", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		isAmbig, unv := applyTmuxForegroundListingFullForConfig(&p, "964 500 500 node /opt/pi/pi --session-id "+uuidB+"\n965 500 500 node /opt/pi/pi\n", names, harnesses, "")
		if !isAmbig || p.SessionID != "" || !p.fgRejected || !slices.Contains(unv, uuidB) {
			t.Fatalf("expected ambiguous untagged foreground listing to refuse send and mark %s unverified, ambig=%v pane=%+v unv=%v", uuidB, isAmbig, p, unv)
		}
	})
}

func TestCodexRoundTwentyHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("direct-pi-start-and-bare-semver-never-bypass-failed-ps-or-herdr", func(t *testing.T) {
		harnesses := []config.Harness{
			{Name: "pi", Format: "pi", Launch: "pi"},
			{Name: "claude", Format: "claude", Launch: "claude"},
		}
		names := map[string]bool{"pi": true, "claude": true}

		piPanes := []Pane{{ID: "%1", Cmd: "pi", Start: "pi --session-id sess-a", Tag: "sess-a", SessionID: "sess-a", PID: 1}}
		unvPi := inspectTmuxForegroundBatchForConfig(piPanes, []string{""}, names, harnesses, nil)
		if piPanes[0].SessionID != "" || !piPanes[0].fgRejected || !unvPi["sess-a"] {
			t.Fatalf("expected direct pi --session-id A on failed ps not to reinstate A, got pane=%+v unv=%v", piPanes[0], unvPi)
		}

		semverPanes := []Pane{{ID: "%2", Cmd: "1.2.3", Start: "1.2.3 --session-id sess-b", Tag: "", SessionID: "", PID: 1}}
		_ = inspectTmuxForegroundBatchForConfig(semverPanes, []string{""}, names, harnesses, nil)
		if semverPanes[0].SessionID != "" || !semverPanes[0].fgRejected {
			t.Fatalf("expected bare semver 1.2.3 --session-id B not to recover sess-b on failed ps, got pane=%+v", semverPanes[0])
		}
		if got := sessionIDFromCmdForConfig("1.2.3 --session-id sess-b", names, harnesses); got != "" {
			t.Fatalf("expected bare semver 1.2.3 not to match claude, got %q", got)
		}
		if herdrCmdMatchesAgent(Pane{Cmd: "1.2.3", Start: "1.2.3 --session-id sess-b"}, "claude", names) {
			t.Fatal("expected herdrCmdMatchesAgent to reject bare numeric executable 1.2.3 as claude")
		}
	})

	t.Run("flattened-python-option-value-cannot-become-native-agent", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		harnesses := []config.Harness{{Name: "py-agent", Format: "pi", Launch: "python3 /opt/agent.py"}}
		names := map[string]bool{"py-agent": true, "python3": true}
		p := Pane{ID: "%3", Cmd: "python3", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&p, "970 500 500 python3 -X note /opt/agent.py\n", names, harnesses, "")
		if p.Agent != "" || !p.fgRejected || p.Harness(names) != "" {
			t.Fatalf("expected flattened python3 -X 'note /opt/agent.py' not to receive Agent=py-agent, got pane=%+v", p)
		}
	})

	t.Run("bsd-interpreter-rejects-expired-opencode-route-and-accepts-registered-ax-pid", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{
			{Name: "opencode", Format: "opencode", Launch: "node /opt/opencode/oc"},
			{Name: "my-agent", Format: "pi", Launch: "node /opt/agent.js"},
		}
		names := map[string]bool{"opencode": true, "my-agent": true, "node": true}

		ocRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "opencode-tui")
		if err := os.MkdirAll(ocRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		ocFile := filepath.Join(ocRouteDir, strconv.Itoa(pid))
		if err := os.WriteFile(ocFile, []byte("ses_stale_123456"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-20 * time.Second)
		if err := os.Chtimes(ocFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		staleViewer := Pane{ID: "%4", Cmd: "node", Start: "zsh", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&staleViewer, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&staleViewer, strconv.Itoa(pid)+" 500 500 node /opt/agent.js --extra\n", names, harnesses, "")
		if staleViewer.Agent != "" || !staleViewer.fgRejected {
			t.Fatalf("expected expired OpenCode route file not to authorize flattened script match, got pane=%+v", staleViewer)
		}

		if err := live.StartDirect("sess-reg-a", pid, "node /opt/agent.js"); err != nil {
			t.Fatal(err)
		}
		regPane := Pane{ID: "%5", Cmd: "node", Start: "zsh", Tag: "sess-reg-a", SessionID: "sess-reg-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&regPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&regPane, strconv.Itoa(pid)+" 500 500 node /opt/agent.js\n", names, harnesses, "")
		if regPane.Agent != "my-agent" || regPane.SessionID != "sess-reg-a" || regPane.fgRejected {
			t.Fatalf("expected bare registered AX PID to authenticate tagged interpreter pane on BSD, got pane=%+v", regPane)
		}

		if err := live.StartDirect("sess-reg-b", pid, "node /opt/agent.js --session-id sess-reg-b"); err != nil {
			t.Fatal(err)
		}
		multiArgPane := Pane{ID: "%6", Cmd: "node", Start: "zsh", Tag: "sess-reg-b", SessionID: "sess-reg-b", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&multiArgPane, names, harnesses, nil)
		_, unvMulti := applyTmuxForegroundListingFullForConfig(&multiArgPane, strconv.Itoa(pid)+" 500 500 node /opt/agent.js --session-id sess-reg-b\n", names, harnesses, "")
		if multiArgPane.Agent != "" || multiArgPane.SessionID != "" || !multiArgPane.fgRejected || !slices.Contains(unvMulti, "sess-reg-b") {
			t.Fatalf("expected multi-arg registered AX PID on BSD to fail closed and mark sess-reg-b unverified, got pane=%+v unv=%v", multiArgPane, unvMulti)
		}
	})

	t.Run("mixed-foreground-rows-and-dash-in-spaced-transcript-path-preserve-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		uuidB := "019ff444-1111-7222-8333-444444444444"
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}

		mixed := Pane{ID: "%6", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&mixed, names, harnesses, nil)
		isAmbig, unvMixed := applyTmuxForegroundListingFullForConfig(&mixed, "971 500 500 node /opt/pi/pi\n972 500 500 node /opt/pi/pi --session-id "+uuidB+"\n", names, harnesses, "")
		if !isAmbig || mixed.SessionID != "" || !mixed.fgRejected || !slices.Contains(unvMixed, uuidB) {
			t.Fatalf("expected mixed accepted+unresolved rows to fail closed and keep %s in unverified, ambig=%v pane=%+v unv=%v", uuidB, isAmbig, mixed, unvMixed)
		}

		dashed := Pane{ID: "%7", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&dashed, names, harnesses, nil)
		_, unvDash := applyTmuxForegroundListingFullForConfig(&dashed, "973 500 500 node /opt/pi/pi --session Client - Archive/"+uuidB+".jsonl\n", names, harnesses, "")
		if dashed.SessionID != "" || !slices.Contains(unvDash, uuidB) {
			t.Fatalf("expected --session 'Client - Archive/<uuid>.jsonl' to mark %s unverified, got SessionID=%q unv=%v", uuidB, dashed.SessionID, unvDash)
		}
	})
}

func TestCodexRoundTwentyOneHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("replacement-python-repl-keeping-registered-pid-is-rejected", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{{Name: "py-agent", Format: "pi", Launch: "python3 /opt/agent.py"}}
		names := map[string]bool{"py-agent": true, "python3": true}
		if err := live.StartDirect("sess-py-a", pid, "python3 /opt/agent.py --session-id sess-py-a"); err != nil {
			t.Fatal(err)
		}
		p := Pane{ID: "%1", Cmd: "python3", Start: "zsh", Tag: "sess-py-a", SessionID: "sess-py-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&p, strconv.Itoa(pid)+" 500 500 python3 -i\n", names, harnesses, "")
		if p.Agent != "" || p.SessionID != "" || !p.fgRejected {
			t.Fatalf("expected replacement python3 -i keeping PID not to inherit sess-py-a, got pane=%+v", p)
		}
	})

	t.Run("herdr-bare-version-cmdline-uses-exact-argv-to-reject-stale-agent-session", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			if pid == 555 {
				return []string{"/home/user/.local/share/claude/versions/2.1.42", "--resume", "sess-b"}
			}
			return nil
		}
		names := map[string]bool{"claude": true}
		raw := herdrPane{
			ID:           "p1",
			Agent:        "claude",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 555, Name: "2.1.42", Cmdline: "2.1.42 --resume sess-b"}},
		}
		pane := herdrInventoryPane(raw, info, names, nil, nil)
		if pane.Tag == "sess-a" {
			t.Fatalf("expected herdrInventoryPane not to bind stale sess-a while exact argv runs sess-b, got pane=%+v", pane)
		}
		ownsA, _ := herdrPaneOwnsSessionStatus(pane, raw, "sess-a", names, nil, nil, nil)
		ownsB, _ := herdrPaneOwnsSessionStatus(pane, raw, "sess-b", names, nil, nil, nil)
		if ownsA || !ownsB {
			t.Fatalf("expected Herdr to report ownsA=false ownsB=true, got ownsA=%v ownsB=%v", ownsA, ownsB)
		}
	})

	t.Run("bsd-expired-pi-heartbeat-sets-expiredPi-even-when-row-rejected", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		launchA := "019aa555-1111-7222-8333-444444444441"
		activeB := "019bb555-1111-7222-8333-444444444442"
		if err := live.StartDirect(launchA, pid, "node /opt/pi/pi --extension /tmp/pi-tui/route.ts --session-id "+launchA); err != nil {
			t.Fatal(err)
		}
		piRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "pi-tui")
		if err := os.MkdirAll(piRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		routeFile := filepath.Join(piRouteDir, strconv.Itoa(pid))
		if err := os.WriteFile(routeFile, []byte(launchA+"\t"+activeB), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-20 * time.Second)
		if err := os.Chtimes(routeFile, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		p := Pane{ID: "%2", Cmd: "node", Start: "zsh", Tag: launchA, PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		_, unv, expiredPi := applyTmuxForegroundListingDetailForConfig(&p, strconv.Itoa(pid)+" 500 500 node /opt/pi/pi --session-id "+launchA+"\n", names, harnesses, "")
		if !expiredPi || !slices.Contains(unv, activeB) {
			t.Fatalf("expected BSD expired Pi heartbeat to report expiredPi=true and preserve %s in unverified, got expiredPi=%v unv=%v pane=%+v", activeB, expiredPi, unv, p)
		}
	})

	t.Run("mixed-foreground-rows-preserve-fresh-opencode-route-in-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		ocRouteDir := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "opencode-tui")
		if err := os.MkdirAll(ocRouteDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocRouteDir, strconv.Itoa(pid)), []byte("ses_live_route_b"), 0o600); err != nil {
			t.Fatal(err)
		}
		harnesses := []config.Harness{
			{Name: "opencode", Format: "opencode", Launch: "node /opt/opencode/oc"},
			{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"},
		}
		names := map[string]bool{"opencode": true, "pi": true, "node": true}
		p := Pane{ID: "%3", Cmd: "node", Start: "zsh", Tag: "", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&p, names, harnesses, nil)
		listing := strconv.Itoa(pid) + " 500 500 node /opt/opencode/oc --session ses_launch_a\n980 500 500 node /opt/pi/pi --session-id 019cc555-1111-7222-8333-444444444443\n"
		isAmbig, unv := applyTmuxForegroundListingFullForConfig(&p, listing, names, harnesses, "")
		if !isAmbig || p.SessionID != "" || !p.fgRejected || !slices.Contains(unv, "ses_live_route_b") {
			t.Fatalf("expected mixed foreground rows to refuse send and preserve fresh OpenCode route ses_live_route_b in unverified, ambig=%v pane=%+v unv=%v", isAmbig, p, unv)
		}
	})
}

func TestCodexRoundTwentyTwoHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("exact-argv-reexec-and-bsd-pre-script-option-cannot-inherit-tag", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{
			{Name: "agent", Format: "pi", Launch: "agent"},
			{Name: "py-agent", Format: "pi", Launch: "python3 /opt/agent.py"},
		}
		names := map[string]bool{"agent": true, "py-agent": true, "python3": true}
		if err := live.StartDirect("sess-a", pid, "agent sess-a"); err != nil {
			t.Fatal(err)
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"agent", "sess-b"}
			}
			return nil
		}
		reexec := Pane{ID: "%1", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&reexec, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&reexec, strconv.Itoa(pid)+" 500 500 agent sess-b\n", names, harnesses, "")
		if reexec.SessionID != "" {
			t.Fatalf("expected re-exec agent sess-b keeping PID not to retain sess-a, got %q", reexec.SessionID)
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"agent", "sess-a"}
			}
			return nil
		}
		same := Pane{ID: "%2", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&same, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&same, strconv.Itoa(pid)+" 500 500 agent sess-a\n", names, harnesses, "")
		if same.SessionID != "sess-a" {
			t.Fatalf("expected unchanged agent sess-a to keep sess-a, got %q", same.SessionID)
		}

		if err := live.StartDirect("sess-py-opt", pid, "python3 -X review /opt/agent.py --session-id sess-py-opt"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(int) []string { return nil }
		pyOpt := Pane{ID: "%3", Cmd: "python3", Start: "zsh", Tag: "sess-py-opt", SessionID: "sess-py-opt", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&pyOpt, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&pyOpt, strconv.Itoa(pid)+" 500 500 python3 -X review /opt/agent.py --session-id sess-py-opt\n", names, harnesses, "")
		if pyOpt.Agent != "" || pyOpt.SessionID != "" || !pyOpt.fgRejected {
			t.Fatalf("expected BSD flattened python3 -X launch not to authenticate via flattened string match, got pane=%+v", pyOpt)
		}
	})

	t.Run("herdr-finalize-keeps-exact-argv-session-and-rejects-prompt-text-fallback", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			if pid == 555 {
				return []string{"/home/user/.local/share/claude/versions/2.1.42", "--resume", "sess-b"}
			}
			return nil
		}
		names := map[string]bool{"claude": true}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}

		for _, cmdline := range []string{"2.1.42 --resume sess-b", "claude --resume sess-a"} {
			raw := herdrPane{
				ID:           "p1",
				Agent:        "claude",
				AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
			}
			info := herdrProcessInfo{
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{PID: 555, Name: "2.1.42", Cmdline: cmdline}},
			}
			pane := herdrInventoryPane(raw, info, names, nil, nil)
			pane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t1"}
			inv := Inventory{Windows: map[string]LocationRecord{pane.Location.Key(): {Location: pane.Location}}}
			inv.Finalize([]Pane{pane}, names, harnesses)
			gotB, okB := SessionPane(inv.Panes, "sess-b")
			_, okA := SessionPane(inv.Panes, "sess-a")
			if inv.Panes[0].SessionID != "sess-b" || !okB || gotB.ID != "p1" || okA {
				t.Fatalf("cmdline=%q: expected finalized Herdr inventory to resolve sess-b and drop stale sess-a, got pane=%+v okB=%v okA=%v", cmdline, inv.Panes[0], okB, okA)
			}
		}

		rawPrompt := herdrPane{ID: "p2", Agent: "claude"}
		infoPrompt := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 556, Name: "claude", Argv: []string{"claude", "explain --resume sess-a"}}},
		}
		promptPane := herdrInventoryPane(rawPrompt, infoPrompt, names, nil, nil)
		promptPane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t2"}
		invPrompt := Inventory{Windows: map[string]LocationRecord{promptPane.Location.Key(): {Location: promptPane.Location}}}
		invPrompt.Finalize([]Pane{promptPane}, names, harnesses)
		if _, okPromptA := SessionPane(invPrompt.Panes, "sess-a"); invPrompt.Panes[0].SessionID != "" || okPromptA {
			t.Fatalf("expected Herdr prompt text 'explain --resume sess-a' never to become SessionID, got pane=%+v okA=%v", invPrompt.Panes[0], okPromptA)
		}
		if owns, _ := herdrPaneOwnsSessionStatus(invPrompt.Panes[0], rawPrompt, "sess-a", names, harnesses, nil, nil); owns {
			t.Fatal("expected herdrPaneOwnsSessionStatus not to treat prompt text as owning sess-a")
		}
	})

	t.Run("failed-ps-on-pi-or-interpreter-pane-sets-unverifiedPi", func(t *testing.T) {
		harnesses := []config.Harness{{Name: "pi", Format: "pi", Launch: "node /opt/pi/pi"}}
		names := map[string]bool{"pi": true, "node": true}
		panes := []Pane{{ID: "%9", Cmd: "node", Start: "zsh", Tag: "sess-a", PID: 1}}
		unv, expiredPi := inspectTmuxForegroundBatchStatusForConfig(panes, []string{""}, names, harnesses, nil)
		if !expiredPi || !unv["sess-a"] {
			t.Fatalf("expected missing TTY / failed ps on interpreter pane to set unverifiedPi=true, got expiredPi=%v unv=%v", expiredPi, unv)
		}
	})
}

func TestCodexRoundTwentyThreeHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("inactive-if-branches-never-leak-into-yolo-or-endpoint-matching", func(t *testing.T) {
		cmds, err := shell.Commands("if false; then claude --dangerously-skip-permissions; fi; claude --resume sess-a")
		if err != nil {
			t.Fatal(err)
		}
		for _, argv := range cmds {
			if slices.Contains(argv, "--dangerously-skip-permissions") {
				t.Fatalf("expected shell.Commands not to emit flags from inactive if-branch, got %+v", cmds)
			}
		}

		clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		fieldsA, _, err := clusterA.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		branchedStart := "if true; then env KUBECONFIG=/tmp/b kubectl exec -it pod -- ax attach rem-1; else env KUBECONFIG=/tmp/a kubectl exec -it pod -- ax attach rem-1; fi"
		if startMatchesFullTransport(branchedStart, fieldsA, clusterA, "rem-1") {
			t.Fatal("expected inactive else transport branch not to satisfy startMatchesFullTransport")
		}
	})

	t.Run("reexec-contradicting-ps-uses-newer-exact-argv-and-bsd-extra-flag-rejected", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{
			{Name: "agent", Format: "pi", Launch: "agent"},
			{Name: "my-agent", Format: "pi", Launch: "node /opt/agent.js"},
		}
		names := map[string]bool{"agent": true, "my-agent": true, "node": true}

		if err := live.StartDirect("sess-a", pid, "agent sess-a"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"agent", "sess-b"}
			}
			return nil
		}
		racePane := Pane{ID: "%1", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&racePane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&racePane, strconv.Itoa(pid)+" 500 500 agent sess-a\n", names, harnesses, "")
		if racePane.SessionID != "" {
			t.Fatalf("expected newer exact argv ['agent','sess-b'] contradicting stale ps 'agent sess-a' to reject sess-a, got %q", racePane.SessionID)
		}

		if err := live.StartDirect("sess-title-a", pid, "node /opt/agent.js --title work --session-id sess-title-a"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(int) []string { return nil }
		titlePane := Pane{ID: "%2", Cmd: "node", Start: "zsh", Tag: "sess-title-a", SessionID: "sess-title-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&titlePane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&titlePane, strconv.Itoa(pid)+" 500 500 node /opt/agent.js --title work --session-id sess-title-a\n", names, harnesses, "")
		if titlePane.Agent != "" || titlePane.SessionID != "" || !titlePane.fgRejected {
			t.Fatalf("expected BSD flattened launch with extra --title flag not to authenticate, got pane=%+v", titlePane)
		}
	})

	t.Run("herdr-prompt-containing-ax-restore-substring-never-disables-argv-quoting", func(t *testing.T) {
		names := map[string]bool{"claude": true}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		raw := herdrPane{ID: "p9", Agent: "claude"}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     557,
				Name:    "claude",
				Cmdline: "claude explain ax-restore- and --resume sess-a",
				Argv:    []string{"claude", "explain ax-restore- and --resume sess-a"},
			}},
		}
		pane := herdrInventoryPane(raw, info, names, nil, nil)
		pane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t9"}
		inv := Inventory{Windows: map[string]LocationRecord{pane.Location.Key(): {Location: pane.Location}}}
		inv.Finalize([]Pane{pane}, names, harnesses)
		if _, okA := SessionPane(inv.Panes, "sess-a"); inv.Panes[0].SessionID != "" || okA {
			t.Fatalf("expected prompt containing ax-restore- substring never to become SessionID sess-a, got pane=%+v okA=%v", inv.Panes[0], okA)
		}
	})
}

func TestCodexRoundTwentyFourHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("trailing-conditional-transport-never-validates-earlier-endpoint", func(t *testing.T) {
		clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		fieldsA, _, err := clusterA.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		start := "env KUBECONFIG=/tmp/a kubectl exec -it pod -- ax attach rem-1; if true; then env KUBECONFIG=/tmp/b kubectl exec -it pod -- ax attach rem-1; fi"
		if startMatchesFullTransport(start, fieldsA, clusterA, "rem-1") {
			t.Fatal("expected trailing conditional transport to invalidate earlier cluster A match")
		}
		p := Pane{ID: "%1", Cmd: "kubectl", Start: start, Tag: "podbox/rem-1"}
		_, _, envUnv := prepareTmuxForegroundForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{clusterA})
		if !envUnv {
			t.Fatalf("expected legacy pane with trailing conditional transport to require envUnverified, got envUnv=%v", envUnv)
		}
	})

	t.Run("exec-to-different-binary-never-falls-back-to-stale-ps", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{{Name: "agent", Format: "pi", Launch: "agent"}}
		names := map[string]bool{"agent": true}
		if err := live.StartDirect("sess-a", pid, "agent"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/bin/zsh"}
			}
			return nil
		}
		pane := Pane{ID: "%1", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&pane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&pane, strconv.Itoa(pid)+" 500 500 agent\n", names, harnesses, "")
		if pane.Agent != "" || pane.SessionID != "" || !pane.fgRejected {
			t.Fatalf("expected exec to different binary (/bin/zsh) to override stale ps row, got pane=%+v", pane)
		}
	})

	t.Run("herdr-cmdline-only-never-assigns-session-from-prompt", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		names := map[string]bool{"claude": true}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		rawPrompt := herdrPane{ID: "p10", Agent: "claude"}
		infoPrompt := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     558,
				Name:    "claude",
				Cmdline: "claude explain --resume sess-a",
			}},
		}
		panePrompt := herdrInventoryPane(rawPrompt, infoPrompt, names, nil, nil)
		panePrompt.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t10"}
		invPrompt := Inventory{Windows: map[string]LocationRecord{panePrompt.Location.Key(): {Location: panePrompt.Location}}}
		invPrompt.Finalize([]Pane{panePrompt}, names, harnesses)
		if invPrompt.Panes[0].SessionID != "" {
			t.Fatalf("expected Cmdline-only Herdr prompt not to assign SessionID, got pane=%+v", invPrompt.Panes[0])
		}
		if owns, unv := herdrPaneOwnsSessionStatus(invPrompt.Panes[0], rawPrompt, "sess-a", names, harnesses, nil, nil); owns || unv {
			t.Fatalf("expected Cmdline-only Herdr prompt not to own or mark sess-a unverified, got owns=%v unv=%v", owns, unv)
		}

		infoReal := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     559,
				Name:    "claude",
				Cmdline: "claude --resume sess-a",
			}},
		}
		paneReal := herdrInventoryPane(rawPrompt, infoReal, names, nil, nil)
		paneReal.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t10"}
		invReal := Inventory{Windows: map[string]LocationRecord{paneReal.Location.Key(): {Location: paneReal.Location}}}
		invReal.Finalize([]Pane{paneReal}, names, harnesses)
		if invReal.Panes[0].SessionID != "" {
			t.Fatalf("expected Cmdline-only Herdr resume without exact argv not to assign SessionID, got pane=%+v", invReal.Panes[0])
		}
		if owns, unv := herdrPaneOwnsSessionStatus(invReal.Panes[0], rawPrompt, "sess-a", names, harnesses, nil, nil); owns || !unv {
			t.Fatalf("expected Cmdline-only Herdr resume to fail closed as unverified for restore dedup, got owns=%v unv=%v", owns, unv)
		}
	})
}

func TestCodexRoundTwentyFiveHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("herdr-cmdline-disagreement-and-system-prompt-fail-closed", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		names := map[string]bool{"claude": true}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		rawA := herdrPane{
			ID:           "p11",
			Agent:        "claude",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
			Tokens:       map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
		}

		for _, cmdline := range []string{
			"claude --resume sess-b",
			"claude --system-prompt review --resume sess-b",
		} {
			info := herdrProcessInfo{
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{
					PID:     560,
					Name:    "claude",
					Cmdline: cmdline,
				}},
			}
			pane := herdrInventoryPane(rawA, info, names, nil, nil)
			pane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t11"}
			inv := Inventory{Windows: map[string]LocationRecord{pane.Location.Key(): {Location: pane.Location}}}
			inv.Finalize([]Pane{pane}, names, harnesses)
			if inv.Panes[0].SessionID != "" || inv.Panes[0].Tag != "" {
				t.Fatalf("cmdline=%q: expected Cmdline-only Herdr pane with stale AgentSession=sess-a not to assign SessionID/Tag, got %+v", cmdline, inv.Panes[0])
			}
			if ownsB, unvB := herdrPaneOwnsSessionStatus(inv.Panes[0], rawA, "sess-b", names, harnesses, nil, nil); ownsB || !unvB {
				t.Fatalf("cmdline=%q: expected sess-b check to fail closed as unverified instead of allowing duplicate launch, got owns=%v unv=%v", cmdline, ownsB, unvB)
			}
			if ownsA, unvA := herdrPaneOwnsSessionStatus(inv.Panes[0], rawA, "sess-a", names, harnesses, nil, nil); ownsA || !unvA {
				t.Fatalf("cmdline=%q: expected sess-a check to fail closed as unverified, got owns=%v unv=%v", cmdline, ownsA, unvA)
			}
		}

		codexNames := map[string]bool{"codex": true}
		codexHarnesses := []config.Harness{{Name: "codex", Format: "codex", Launch: "codex"}}
		rawCodexA := herdrPane{
			ID:           "p12",
			Agent:        "codex",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
		}
		infoCodexB := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     561,
				Name:    "codex",
				Cmdline: "codex -c model=o3 resume sess-b",
			}},
		}
		codexPane := herdrInventoryPane(rawCodexA, infoCodexB, codexNames, nil, nil)
		if ownsB, unvB := herdrPaneOwnsSessionStatus(codexPane, rawCodexA, "sess-b", codexNames, codexHarnesses, nil, nil); ownsB || !unvB {
			t.Fatalf("expected Cmdline-only codex -c ... resume sess-b to fail closed as unverified for sess-b, got owns=%v unv=%v", ownsB, unvB)
		}
	})

	t.Run("tmux-conflicting-absolute-executable-paths-rejected", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{{Name: "agent", Format: "pi", Launch: "/opt/a/agent"}}
		names := map[string]bool{"agent": true}
		if err := live.StartDirect("sess-a", pid, "/opt/a/agent"); err != nil {
			t.Fatal(err)
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/opt/b/agent"}
			}
			return nil
		}
		exactPane := Pane{ID: "%1", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&exactPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&exactPane, strconv.Itoa(pid)+" 500 500 /opt/b/agent\n", names, harnesses, "")
		if exactPane.SessionID != "" {
			t.Fatalf("expected conflicting exact path /opt/b/agent not to authenticate /opt/a/agent registration, got %q", exactPane.SessionID)
		}

		processArgvFn = func(int) []string { return nil }
		bsdPane := Pane{ID: "%2", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&bsdPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&bsdPane, strconv.Itoa(pid)+" 500 500 /opt/b/agent\n", names, harnesses, "")
		if bsdPane.SessionID != "" {
			t.Fatalf("expected conflicting BSD path /opt/b/agent not to authenticate /opt/a/agent registration, got %q", bsdPane.SessionID)
		}
	})

	t.Run("legacy-relative-kubeconfig-after-cd-never-validates-endpoint", func(t *testing.T) {
		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		fieldsRel, _, err := relHost.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		start := "cd /clusters/b && env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1"
		if startMatchesFullTransport(start, fieldsRel, relHost, "rem-1") {
			t.Fatal("expected cd before relative KUBECONFIG transport not to satisfy startMatchesFullTransport")
		}
		p := Pane{ID: "%1", Cmd: "kubectl", Start: start, Tag: "podbox/rem-1"}
		_, _, envUnv := prepareTmuxForegroundForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{relHost})
		if !envUnv {
			t.Fatalf("expected legacy pane with cd before relative KUBECONFIG to mark envUnverified, got envUnv=%v", envUnv)
		}
	})
}

func TestCodexRoundTwentySixHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("herdr-bare-claude-with-stale-metadata-never-routes-without-pid-proof", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		names := map[string]bool{"claude": true}
		harnesses := []config.Harness{{Name: "claude", Format: "claude", Launch: "claude"}}
		rawA := herdrPane{
			ID:           "p13",
			Agent:        "claude",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
			Tokens:       map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
		}
		infoBare := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     562,
				Name:    "claude",
				Cmdline: "claude",
			}},
		}
		pane := herdrInventoryPane(rawA, infoBare, names, nil, nil)
		pane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t13"}
		inv := Inventory{Windows: map[string]LocationRecord{pane.Location.Key(): {Location: pane.Location}}}
		inv.Finalize([]Pane{pane}, names, harnesses)
		if inv.Panes[0].Tag != "" || inv.Panes[0].SessionID != "" {
			t.Fatalf("expected bare Cmdline claude with stale AgentSession=sess-a and no PID proof not to assign Tag/SessionID, got %+v", inv.Panes[0])
		}
		if ownsA, unvA := herdrPaneOwnsSessionStatus(inv.Panes[0], rawA, "sess-a", names, harnesses, nil, nil); ownsA || !unvA {
			t.Fatalf("expected bare claude with stale AgentSession=sess-a to fail closed as unverified for restore, got owns=%v unv=%v", ownsA, unvA)
		}
	})

	t.Run("herdr-flattened-remote-transport-never-reports-live", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		host := config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true}
		rawRem := herdrPane{
			ID:     "p14",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1"))},
		}
		infoFlat := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     563,
				Name:    "kubectl",
				Cmdline: "kubectl exec -it pod -- ax attach rem-1",
			}},
		}
		pane := herdrInventoryPane(rawRem, infoFlat, map[string]bool{"claude": true}, []config.Host{host}, nil)
		if pane.Tag != "" {
			t.Fatalf("expected flattened Cmdline-only remote transport not to bind pane.Tag, got %+v", pane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(pane, rawRem, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil); owns || !unv {
			t.Fatalf("expected flattened Cmdline-only remote transport to fail closed as unverified (not ErrAlreadyLive), got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("herdr-codex-configured-absolute-script-path-fails-closed", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		names := map[string]bool{"codex": true, "node": true}
		harnesses := []config.Harness{{Name: "codex", Format: "codex", Launch: "node /opt/codex/cli.js"}}
		rawA := herdrPane{
			ID:           "p15",
			Agent:        "codex",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "sess-a"},
		}
		infoB := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     564,
				Name:    "node",
				Cmdline: "node /opt/codex/cli.js -c model=o3 resume sess-b",
			}},
		}
		pane := herdrInventoryPane(rawA, infoB, names, nil, nil)
		if ownsB, unvB := herdrPaneOwnsSessionStatus(pane, rawA, "sess-b", names, harnesses, nil, nil); ownsB || !unvB {
			t.Fatalf("expected configured absolute script node /opt/codex/cli.js -c ... resume sess-b to fail closed as unverified, got owns=%v unv=%v", ownsB, unvB)
		}
	})

	t.Run("tmux-relative-exec-path-and-relative-kubeconfig-without-cd-fail-closed", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		harnesses := []config.Harness{{Name: "agent", Format: "pi", Launch: "./agent"}}
		names := map[string]bool{"agent": true}
		if err := live.StartDirect("sess-a", pid, "./agent"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"./agent"}
			}
			return nil
		}
		relPane := Pane{ID: "%1", Cmd: "agent", Start: "zsh", Tag: "sess-a", SessionID: "sess-a", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&relPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&relPane, strconv.Itoa(pid)+" 500 500 ./agent\n", names, harnesses, "")
		if relPane.SessionID != "" {
			t.Fatalf("expected relative executable path ./agent not to authenticate across cwd changes, got %q", relPane.SessionID)
		}

		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		directStart := "env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1"
		legacyPane := Pane{ID: "%2", Cmd: "kubectl", Start: directStart, Tag: "podbox/rem-1"}
		_, _, envUnv := prepareTmuxForegroundForConfig(&legacyPane, map[string]bool{"claude": true}, nil, []config.Host{relHost})
		if !envUnv {
			t.Fatalf("expected legacy pane with relative KUBECONFIG=./config without cd to fail closed as envUnverified, got envUnv=%v", envUnv)
		}
	})
}

func TestCodexRoundTwentySevenHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("herdr-opencode-switch-and-empty-start-never-bind-stale-session", func(t *testing.T) {
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("ses_a", pid, "opencode"); err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{"opencode": true, "claude": true}
		harnesses := []config.Harness{
			{Name: "opencode", Format: "opencode", Launch: "opencode"},
			{Name: "claude", Format: "claude", Launch: "claude"},
		}
		rawOC := herdrPane{
			ID:           "p20",
			Agent:        "opencode",
			AgentSession: &struct{ Kind, Value string }{Kind: "id", Value: "ses_a"},
			Tokens:       map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("ses_a"))},
		}
		infoOC := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     pid,
				Name:    "opencode",
				Cmdline: "opencode --session ses_b",
				Argv:    []string{"opencode", "--session", "ses_b"},
			}},
		}
		ocPane := herdrInventoryPane(rawOC, infoOC, names, nil, live.Snapshot())
		ocPane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t20"}
		invOC := Inventory{Windows: map[string]LocationRecord{ocPane.Location.Key(): {Location: ocPane.Location}}}
		invOC.Finalize([]Pane{ocPane}, names, harnesses)
		if invOC.Panes[0].Tag != "" || invOC.Panes[0].SessionID != "ses_b" {
			t.Fatalf("expected opencode --session ses_b with stale AgentSession=ses_a not to assign Tag/SessionID ses_a, got %+v", invOC.Panes[0])
		}

		rawEmpty := herdrPane{
			ID:     "p21",
			Agent:  "claude",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-a"))},
		}
		infoEmpty := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:  565,
				Name: "claude",
			}},
		}
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }
		emptyPane := herdrInventoryPane(rawEmpty, infoEmpty, names, nil, nil)
		emptyPane.Location = Location{Instance: "h1", SessionID: "w1", WindowID: "t21"}
		invEmpty := Inventory{Windows: map[string]LocationRecord{emptyPane.Location.Key(): {Location: emptyPane.Location}}}
		invEmpty.Finalize([]Pane{emptyPane}, names, harnesses)
		if invEmpty.Panes[0].Tag != "" || invEmpty.Panes[0].SessionID != "" {
			t.Fatalf("expected empty-Start Herdr claude pane without PID proof not to assign Tag/SessionID, got %+v", invEmpty.Panes[0])
		}
		if owns, unv := herdrPaneOwnsSessionStatus(invEmpty.Panes[0], rawEmpty, "sess-a", names, harnesses, nil, nil); owns || !unv {
			t.Fatalf("expected empty-Start Herdr claude pane to fail closed as unverified on restore, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("kubectl-boolean-i-flag-and-preupgrade-relative-endpoint-hash", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "kubectl exec -i -t pod --", RawArgv: true}
		if HostTransportUsesRelativePaths(kHost) {
			t.Fatal("expected kubectl exec -i -t pod -- not to treat -t as a relative path")
		}
		if epA, epB := RemoteEndpointTagInDir(kHost, "/clusters/a"), RemoteEndpointTagInDir(kHost, "/clusters/b"); epA != epB {
			t.Fatalf("expected kubectl exec -i -t endpoint tag to be cwd-independent, got %q != %q", epA, epB)
		}

		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		legacyEP := legacyRemoteEndpointTag(relHost)
		p := Pane{ID: "%1", Cmd: "kubectl", Start: "env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1", Tag: "podbox/rem-1", Endpoint: legacyEP}
		attach, _, _, envUnv := prepareTmuxForegroundWithArgvForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{relHost})
		if attach == "" || !envUnv {
			t.Fatalf("expected pre-upgrade cwd-independent endpoint hash on relative transport to mark envUnverified instead of epMismatch, got attach=%q envUnv=%v", attach, envUnv)
		}
	})

	t.Run("raw-argv-boundary-preserved-on-tmux-and-spaced-kubeconfig-on-herdr", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		host := config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true}
		p := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: RemoteEndpointTag(host)}
		attach, attachArgv, _, _ := prepareTmuxForegroundWithArgvForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{host})
		processArgvFn = func(pid int) []string {
			if pid == 981 {
				return []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach rem-1"}
			}
			return nil
		}
		applyTmuxForegroundListingDetailWithAttachArgvForConfig(&p, "981 500 500 kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, attach, attachArgv)
		if p.SessionID != "" || p.Agent != "" {
			t.Fatalf("expected exact kernel argv ['...','ax','attach rem-1'] not to match raw-argv ['...','ax','attach','rem-1'], got %+v", p)
		}

		processArgvFn = func(int) []string { return nil }
		spacedHost := config.Host{Name: "podbox", Transport: "kubectl --kubeconfig '/opt/Client Files/config' exec -it pod --", RawArgv: true}
		rawRem := herdrPane{
			ID:     "p22",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1"))},
		}
		infoSpaced := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     566,
				Name:    "kubectl",
				Cmdline: "kubectl --kubeconfig /opt/Client Files/config exec -it pod -- ax attach rem-1",
			}},
		}
		spacedPane := herdrInventoryPane(rawRem, infoSpaced, map[string]bool{"claude": true}, []config.Host{spacedHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(spacedPane, rawRem, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{spacedHost}, nil); owns || !unv {
			t.Fatalf("expected flattened spaced --kubeconfig Herdr pane to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("relative-interpreter-script-rejected-across-cwd-changes", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("sess-rel", pid, "/usr/bin/node ./agent.js"); err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{"my-agent": true, "node": true}
		harnesses := []config.Harness{{Name: "my-agent", Format: "pi", Launch: "/usr/bin/node ./agent.js"}}
		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/usr/bin/node", "./agent.js"}
			}
			return nil
		}
		exactPane := Pane{ID: "%1", Cmd: "node", Start: "zsh", Tag: "sess-rel", SessionID: "sess-rel", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&exactPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&exactPane, strconv.Itoa(pid)+" 500 500 /usr/bin/node ./agent.js\n", names, harnesses, "")
		if exactPane.SessionID != "" {
			t.Fatalf("expected relative interpreter script /usr/bin/node ./agent.js not to authenticate via exact argv, got %q", exactPane.SessionID)
		}

		processArgvFn = func(int) []string { return nil }
		bsdPane := Pane{ID: "%2", Cmd: "node", Start: "zsh", Tag: "sess-rel", SessionID: "sess-rel", PID: 1}
		_, _, _ = prepareTmuxForegroundForConfig(&bsdPane, names, harnesses, nil)
		applyTmuxForegroundListingForConfig(&bsdPane, strconv.Itoa(pid)+" 500 500 /usr/bin/node ./agent.js\n", names, harnesses, "")
		if bsdPane.SessionID != "" {
			t.Fatalf("expected relative interpreter script /usr/bin/node ./agent.js not to authenticate on BSD, got %q", bsdPane.SessionID)
		}
	})
}

func TestCodexRoundTwentyEightHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("tmux-raw-argv-rejects-wrong-binary-extra-host-flag-and-bsd-fallback", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })

		hostA := config.Host{Name: "podbox", Transport: "/opt/a/kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(hostA)

		processArgvFn = func(pid int) []string {
			switch pid {
			case 981:
				return []string{"/opt/b/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			case 982:
				return []string{"/opt/a/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1", "--host", "other"}
			case 983:
				return []string{"/opt/a/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1", "--yolo"}
			}
			return nil
		}

		pWrongBin := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA}
		spec1, _, _ := prepareTmuxForegroundWithSpecForConfig(&pWrongBin, map[string]bool{"claude": true}, nil, []config.Host{hostA})
		_, unv1, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pWrongBin, "981 500 500 /opt/b/kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec1)
		if pWrongBin.SessionID != "" || pWrongBin.Agent != "" || len(unv1) != 0 {
			t.Fatalf("expected /opt/b/kubectl not to match /opt/a/kubectl, pane=%+v unv=%v", pWrongBin, unv1)
		}

		pExtraHost := Pane{ID: "%2", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA}
		spec2, _, _ := prepareTmuxForegroundWithSpecForConfig(&pExtraHost, map[string]bool{"claude": true}, nil, []config.Host{hostA})
		_, unv2, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pExtraHost, "982 500 500 /opt/a/kubectl exec -it pod -- ax attach rem-1 --host other\n", map[string]bool{"claude": true}, nil, spec2)
		if pExtraHost.SessionID != "" || pExtraHost.Agent != "" || len(unv2) != 0 {
			t.Fatalf("expected --host other tail not to match podbox/rem-1, pane=%+v unv=%v", pExtraHost, unv2)
		}

		pYolo := Pane{ID: "%3", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA}
		spec3, _, _ := prepareTmuxForegroundWithSpecForConfig(&pYolo, map[string]bool{"claude": true}, nil, []config.Host{hostA})
		_, unv3, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pYolo, "983 500 500 /opt/a/kubectl exec -it pod -- ax attach rem-1 --yolo\n", map[string]bool{"claude": true}, nil, spec3)
		if pYolo.SessionID != "podbox/rem-1" || len(unv3) != 0 {
			t.Fatalf("expected exact /opt/a/kubectl with --yolo to match podbox/rem-1, pane=%+v unv=%v", pYolo, unv3)
		}

		processArgvFn = func(int) []string { return nil }
		bareHost := config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true}
		pBSD := Pane{ID: "%4", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: RemoteEndpointTag(bareHost)}
		spec4, _, _ := prepareTmuxForegroundWithSpecForConfig(&pBSD, map[string]bool{"claude": true}, nil, []config.Host{bareHost})
		_, unv4, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pBSD, "984 500 500 kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec4)
		if pBSD.SessionID != "" || !slices.Contains(unv4, "podbox/rem-1") {
			t.Fatalf("expected BSD raw-argv fallback not to authenticate and to fail closed as unverified, pane=%+v unv=%v", pBSD, unv4)
		}

		pBSDHost := Pane{ID: "%5", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: RemoteEndpointTag(bareHost)}
		spec5, _, _ := prepareTmuxForegroundWithSpecForConfig(&pBSDHost, map[string]bool{"claude": true}, nil, []config.Host{bareHost})
		_, unv5, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pBSDHost, "985 500 500 kubectl exec -it pod -- ax attach rem-1 --host other\n", map[string]bool{"claude": true}, nil, spec5)
		if pBSDHost.SessionID != "" || len(unv5) != 0 {
			t.Fatalf("expected BSD raw-argv --host other not to match or block restore, pane=%+v unv=%v", pBSDHost, unv5)
		}
	})

	t.Run("relative-transport-binary-and-attached-ssh-options-pin-cwd", func(t *testing.T) {
		relHosts := []config.Host{
			{Name: "h1", Transport: "./kubectl exec -it pod --", RawArgv: true},
			{Name: "h2", Transport: "./transport exec -it pod --", RawArgv: true},
			{Name: "h3", Transport: "bin/kubectl exec -it pod --", RawArgv: true},
			{Name: "h4", Transport: "ssh -Fconfig peer"},
			{Name: "h5", Transport: "ssh -tFconfig peer"},
			{Name: "h6", Transport: "ssh -i./key peer"},
			{Name: "h7", Transport: "ssh -o IdentityFile=key.pem peer"},
		}
		for _, h := range relHosts {
			if !HostTransportUsesRelativePaths(h) {
				t.Fatalf("expected %q to be classified as using relative paths", h.Transport)
			}
			if epA, epB := RemoteEndpointTagInDir(h, "/dir-a"), RemoteEndpointTagInDir(h, "/dir-b"); epA == epB {
				t.Fatalf("expected %q endpoint tag to vary across dirs, got %q", h.Transport, epA)
			}
		}

		relK := config.Host{Name: "podbox", Transport: "./kubectl exec -it pod --", RawArgv: true}
		pLegacy := Pane{ID: "%1", Cmd: "kubectl", Start: "./kubectl exec -it pod -- ax attach rem-1", Tag: "podbox/rem-1"}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pLegacy, map[string]bool{"claude": true}, nil, []config.Host{relK})
		if spec.line == "" || !envUnv {
			t.Fatalf("expected untagged ./kubectl pane to mark envUnverified, spec=%+v envUnv=%v", spec, envUnv)
		}

		rawHerdr := herdrPane{
			ID:     "p-rel",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1"))},
		}
		var relInfo herdrProcessInfo
		relInfo.Processes = append(relInfo.Processes, struct {
			PID                int
			Name, Cmdline, Cwd string
			Argv               []string
		}{PID: 711, Name: "kubectl", Argv: []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}})
		hPane := herdrInventoryPane(rawHerdr, relInfo, map[string]bool{"claude": true}, []config.Host{relK}, nil)
		if hPane.Tag != "" {
			t.Fatalf("expected untagged Herdr ./kubectl pane not to verify Tag, got %+v", hPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, rawHerdr, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relK}, nil); owns || !unv {
			t.Fatalf("expected untagged Herdr ./kubectl pane to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}

		absHostA := config.Host{Name: "podbox", Transport: "/opt/a/kubectl exec -it pod --", RawArgv: true}
		var wrongBinInfo herdrProcessInfo
		wrongBinInfo.Processes = append(wrongBinInfo.Processes, struct {
			PID                int
			Name, Cmdline, Cwd string
			Argv               []string
		}{PID: 712, Name: "kubectl", Argv: []string{"/opt/b/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}})
		wrongPane := herdrInventoryPane(rawHerdr, wrongBinInfo, map[string]bool{"claude": true}, []config.Host{absHostA}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(wrongPane, rawHerdr, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{absHostA}, nil); owns || unv {
			t.Fatalf("expected Herdr /opt/b/kubectl not to match /opt/a/kubectl, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("cb09c5d-kubectl-exec-i-t-upgrade-compatibility", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "kubectl exec -i -t pod --", RawArgv: true}
		otherPod := config.Host{Name: "podbox", Transport: "kubectl exec -i -t other-pod --", RawArgv: true}
		oldWD := "/clusters/previous-wd"
		legacyWDHash := remoteEndpointTagWithWD(kHost, oldWD)
		if legacyWDHash == "" || legacyWDHash == RemoteEndpointTag(kHost) {
			t.Fatalf("expected distinct legacy wd hash vs current tag, got legacy=%q cur=%q", legacyWDHash, RemoteEndpointTag(kHost))
		}
		if !RemoteEndpointTagMatches(kHost, legacyWDHash, oldWD) {
			t.Fatal("expected cb09c5d wd-hashed kubectl exec -i -t endpoint tag to match after upgrade")
		}
		if RemoteEndpointTagMatches(otherPod, legacyWDHash, oldWD) {
			t.Fatal("expected different pod transport not to match cb09c5d endpoint hash")
		}
		p := Pane{ID: "%1", Cmd: "kubectl", Cwd: oldWD, Tag: "podbox/rem-1", Endpoint: legacyWDHash}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{kHost})
		if spec.line == "" || envUnv {
			t.Fatalf("expected cb09c5d kubectl exec -i -t pane to verify cleanly, spec=%+v envUnv=%v", spec, envUnv)
		}
	})

	t.Run("placement-endpoint-pin-prevents-toctou-tag-mismatch", func(t *testing.T) {
		bin := t.TempDir()
		name := "tmux"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		if err := os.WriteFile(filepath.Join(bin, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin)
		clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		clusterB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/b kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(clusterA)
		epB := RemoteEndpointTag(clusterB)
		if epA == "" || epB == "" || epA == epB {
			t.Fatalf("expected distinct cluster tags, got A=%q B=%q", epA, epB)
		}
		cmd, err := tmuxWindowCommandWithEndpoint("exec env KUBECONFIG=/tmp/a kubectl exec -it pod -- ax attach rem-1", "podbox/rem-1", epA, config.Config{Hosts: []config.Host{clusterB}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(cmd, epA) || strings.Contains(cmd, epB) {
			t.Fatalf("expected pinned endpoint %q instead of reloaded %q in command %q", epA, epB, cmd)
		}
	})

	t.Run("herdr-registered-pid-after-exec-to-vim-or-other-harness-does-not-own-session", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("sess-exec-a", pid, "/usr/bin/claude"); err != nil {
			t.Fatal(err)
		}
		running := live.Snapshot()
		names := map[string]bool{"claude": true, "codex": true}
		raw := herdrPane{
			ID:     "p-exec",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("sess-exec-a"))},
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/usr/bin/vim", "notes.txt"}
			}
			return nil
		}
		vimInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: pid, Name: "vim", Argv: []string{"/usr/bin/vim", "notes.txt"}}},
		}
		vimPane := herdrInventoryPane(raw, vimInfo, names, nil, running)
		if owns, unv := herdrPaneOwnsSessionStatus(vimPane, raw, "sess-exec-a", names, nil, nil, running); owns || unv {
			t.Fatalf("expected registered PID after exec to vim not to own sess-exec-a, got owns=%v unv=%v", owns, unv)
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/usr/bin/codex"}
			}
			return nil
		}
		codexInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: pid, Name: "codex", Argv: []string{"/usr/bin/codex"}}},
		}
		codexPane := herdrInventoryPane(raw, codexInfo, names, nil, running)
		if owns, unv := herdrPaneOwnsSessionStatus(codexPane, raw, "sess-exec-a", names, nil, nil, running); owns || unv {
			t.Fatalf("expected registered claude PID after exec to codex not to own sess-exec-a, got owns=%v unv=%v", owns, unv)
		}

		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/usr/bin/claude"}
			}
			return nil
		}
		claudeInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: pid, Name: "claude", Argv: []string{"/usr/bin/claude"}}},
		}
		claudePane := herdrInventoryPane(raw, claudeInfo, names, nil, running)
		if owns, unv := herdrPaneOwnsSessionStatus(claudePane, raw, "sess-exec-a", names, nil, nil, running); !owns || unv {
			t.Fatalf("expected registered PID still running /usr/bin/claude to own sess-exec-a, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("herdr-name-only-remote-transport-fails-closed-as-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }

		hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/b kubectl exec -it pod --", RawArgv: true}
		rawRem := herdrPane{
			ID:     "p-nameonly",
			Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1"))},
		}
		infoNameOnly := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 577, Name: "kubectl"}},
		}
		pane := herdrInventoryPane(rawRem, infoNameOnly, map[string]bool{"claude": true}, []config.Host{hostA}, nil)
		if pane.Tag != "" || pane.SessionID != "" {
			t.Fatalf("expected name-only Herdr remote pane not to set Tag/SessionID, got %+v", pane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(pane, rawRem, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{hostA}, nil); owns || !unv {
			t.Fatalf("expected name-only Herdr remote pane to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}

		rawMismatch := herdrPane{
			ID: "p-nameonly-mismatch",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  RemoteEndpointTag(hostA),
			},
		}
		paneMismatch := herdrInventoryPane(rawMismatch, infoNameOnly, map[string]bool{"claude": true}, []config.Host{hostB}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(paneMismatch, rawMismatch, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{hostB}, nil); owns || unv {
			t.Fatalf("expected mismatched cluster endpoint on name-only Herdr remote pane not to block restore, got owns=%v unv=%v", owns, unv)
		}
	})
}

func TestCodexRoundTwentyNineHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("relative-transport-rejects-bare-path-executable", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })

		relK := config.Host{Name: "podbox", Transport: "./kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(relK)
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}

		processArgvFn = func(pid int) []string {
			switch pid {
			case 991:
				return []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			case 992:
				return []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			}
			return nil
		}

		pBare := Pane{ID: "%1", Cmd: "kubectl", Cwd: wd, Tag: "podbox/rem-1", Endpoint: ep}
		spec1, _, _ := prepareTmuxForegroundWithSpecForConfig(&pBare, map[string]bool{"claude": true}, nil, []config.Host{relK})
		applyTmuxForegroundListingDetailWithSpecForConfig(&pBare, "991 500 500 kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec1)
		if pBare.SessionID != "" || pBare.Agent != "" {
			t.Fatalf("expected bare PATH kubectl not to authenticate ./kubectl transport, got %+v", pBare)
		}

		pRel := Pane{ID: "%2", Cmd: "kubectl", Cwd: wd, Tag: "podbox/rem-1", Endpoint: ep}
		spec2, _, _ := prepareTmuxForegroundWithSpecForConfig(&pRel, map[string]bool{"claude": true}, nil, []config.Host{relK})
		applyTmuxForegroundListingDetailWithSpecForConfig(&pRel, "992 500 500 ./kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec2)
		if pRel.SessionID != "podbox/rem-1" {
			t.Fatalf("expected exact ./kubectl with pinned endpoint to match, got %+v", pRel)
		}

		raw := herdrPane{
			ID: "p-rel",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		bareInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 991, Name: "kubectl", Cwd: wd, Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		bareHerdr := herdrInventoryPane(raw, bareInfo, map[string]bool{"claude": true}, []config.Host{relK}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(bareHerdr, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relK}, nil); owns || unv {
			t.Fatalf("expected Herdr bare PATH kubectl not to match ./kubectl, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("picker-args-flag-matches-herdr-and-bsd-tmux", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })

		host := config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(host)
		raw := herdrPane{
			ID: "p-picker",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}

		for _, tc := range []struct {
			name string
			argv []string
			want bool
		}{
			{"empty-args", []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1", "--args", ""}, true},
			{"model-args", []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1", "--args", "--model foo"}, true},
			{"host-other", []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1", "--host", "other"}, false},
		} {
			info := herdrProcessInfo{
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{PID: 810, Name: "kubectl", Argv: tc.argv}},
			}
			pane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{host}, nil)
			owns, unv := herdrPaneOwnsSessionStatus(pane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil)
			if owns != tc.want || unv {
				t.Fatalf("%s: expected owns=%v unv=false, got owns=%v unv=%v", tc.name, tc.want, owns, unv)
			}
		}

		processArgvFn = func(int) []string { return nil }
		for _, line := range []string{
			"986 500 500 kubectl exec -it pod -- ax attach rem-1 --args\n",
			"987 500 500 kubectl exec -it pod -- ax attach rem-1 --args --model foo\n",
		} {
			pBSD := Pane{ID: "%4", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
			spec, _, _ := prepareTmuxForegroundWithSpecForConfig(&pBSD, map[string]bool{"claude": true}, nil, []config.Host{host})
			_, unv, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pBSD, line, map[string]bool{"claude": true}, nil, spec)
			if pBSD.SessionID != "" || !slices.Contains(unv, "podbox/rem-1") {
				t.Fatalf("line=%q: expected BSD flattened picker attach to fail closed as unverified, pane=%+v unv=%v", line, pBSD, unv)
			}
		}
	})

	t.Run("spaced-executable-path-verifies-on-tmux-and-herdr", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })

		spacedHost := config.Host{Name: "podbox", Transport: "'/opt/SDK Tools/kubectl' exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(spacedHost)

		processArgvFn = func(pid int) []string {
			if pid == 988 {
				return []string{"/opt/SDK Tools/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			}
			return nil
		}
		p := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
		spec, _, _ := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{spacedHost})
		applyTmuxForegroundListingDetailWithSpecForConfig(&p, "988 500 500 /opt/SDK Tools/kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec)
		if p.SessionID != "podbox/rem-1" || p.Agent != "kubectl" {
			t.Fatalf("expected spaced transport binary /opt/SDK Tools/kubectl to verify SessionID, got %+v", p)
		}

		processArgvFn = func(int) []string { return nil }
		pBSD := Pane{ID: "%2", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
		specBSD, _, _ := prepareTmuxForegroundWithSpecForConfig(&pBSD, map[string]bool{"claude": true}, nil, []config.Host{spacedHost})
		_, unvBSD, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pBSD, "989 500 500 /opt/SDK Tools/kubectl exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, specBSD)
		if pBSD.SessionID != "" || !slices.Contains(unvBSD, "podbox/rem-1") {
			t.Fatalf("expected BSD spaced transport binary to fail closed as unverified, pane=%+v unv=%v", pBSD, unvBSD)
		}

		raw := herdrPane{
			ID: "p-spaced",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 990, Name: "kubectl", Cmdline: "/opt/SDK Tools/kubectl exec -it pod -- ax attach rem-1"}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{spacedHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{spacedHost}, nil); owns || !unv {
			t.Fatalf("expected Herdr flattened spaced transport binary to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("env-chdir-transport-preserves-endpoint-pin-and-empty-path-pins-cwd", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		root := t.TempDir()
		clusterDir := filepath.Join(root, "cluster")
		if err := os.MkdirAll(clusterDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(root); err != nil {
			t.Fatal(err)
		}

		chdirHost := config.Host{Name: "podbox", Transport: "env -C cluster kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(chdirHost)

		pTmux := Pane{ID: "%1", Cmd: "kubectl", Cwd: clusterDir, Tag: "podbox/rem-1", Endpoint: ep}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pTmux, map[string]bool{"claude": true}, nil, []config.Host{chdirHost})
		if spec.line == "" || envUnv {
			t.Fatalf("expected env -C cluster pane with cwd inside cluster to verify cleanly, spec=%+v envUnv=%v", spec, envUnv)
		}

		pOtherDir := Pane{ID: "%2", Cmd: "kubectl", Cwd: t.TempDir(), Tag: "podbox/rem-1", Endpoint: ep}
		specOther, _, envUnvOther := prepareTmuxForegroundWithSpecForConfig(&pOtherDir, map[string]bool{"claude": true}, nil, []config.Host{chdirHost})
		if specOther.line == "" || !envUnvOther {
			t.Fatalf("expected env -C cluster pane in unexpected cwd to mark envUnverified instead of epMismatch, spec=%+v envUnv=%v", specOther, envUnvOther)
		}

		raw := herdrPane{
			ID: "p-chdir",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 993, Name: "kubectl", Cwd: clusterDir, Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{chdirHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{chdirHost}, nil); !owns || unv {
			t.Fatalf("expected Herdr env -C cluster pane to own podbox/rem-1, got owns=%v unv=%v", owns, unv)
		}

		for _, tr := range []string{
			"env PATH=:/usr/bin transport exec -it pod --",
			"env PATH=/usr/bin: transport exec -it pod --",
			"env PATH=/usr/bin::/bin transport exec -it pod --",
		} {
			h := config.Host{Name: "p", Transport: tr, RawArgv: true}
			if !HostTransportUsesRelativePaths(h) {
				t.Fatalf("expected %q with empty PATH component to be cwd-relative", tr)
			}
			if RemoteEndpointTagInDir(h, "/dir-a") == RemoteEndpointTagInDir(h, "/dir-b") {
				t.Fatalf("expected %q endpoint tag to vary across dirs", tr)
			}
		}
		absPathHost := config.Host{Name: "p", Transport: "env PATH=/usr/local/bin:/usr/bin transport exec -it pod --", RawArgv: true}
		if HostTransportUsesRelativePaths(absPathHost) {
			t.Fatal("expected absolute PATH entries not to be treated as cwd-relative")
		}
	})

	t.Run("locked-duplicate-check-honors-placement-endpoint-after-config-change", func(t *testing.T) {
		clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		clusterB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/b kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(clusterA)
		epB := RemoteEndpointTag(clusterB)
		cfgB := config.Config{Hosts: []config.Host{clusterB}}

		liveB := Pane{ID: "%1", Tag: "podbox/rem-1", SessionID: "podbox/rem-1", Endpoint: epB, Cmd: "kubectl"}
		invB := Inventory{
			Panes:        []Pane{liveB},
			LiveSessions: map[string]Pane{"podbox/rem-1": liveB},
		}
		if _, ok := liveSessionPaneForEndpointMode(invB, "podbox/rem-1", epA, true, cfgB); ok {
			t.Fatal("expected live cluster-B pane not to suppress cluster-A restore")
		}
		if _, ok := liveSessionPaneForEndpointMode(invB, "podbox/rem-1", epB, false, cfgB); !ok {
			t.Fatal("expected live cluster-B pane to suppress duplicate cluster-B restore")
		}

		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=/tmp/b kubectl exec -it pod --\"\nraw_argv = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		sockDir, err := os.MkdirTemp("", "axr29-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })

		paneEndpoint := epB
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     any            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := dec.Decode(&req); err != nil {
						return
					}
					switch req.Method {
					case "pane.process_info":
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"process_info": map[string]any{
									"foreground_processes": []map[string]any{{
										"pid":  777,
										"name": "kubectl",
										"argv": []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"},
									}},
								},
							},
						})
					}
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		mkSnap := func(ep string) herdrSnapshot {
			return herdrSnapshot{
				Workspaces: []herdrWorkspace{{ID: "w1", Label: "work"}},
				Tabs:       []herdrTab{{ID: "t1", Workspace: "w1", Label: "dev", Number: 1}},
				Panes: []herdrPane{{
					ID:        "p1",
					Workspace: "w1",
					Tab:       "t1",
					Tokens: map[string]string{
						"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
						"ax_endpoint":  ep,
					},
				}},
			}
		}

		if _, liveNow, err := h.liveSessionPaneForRestore(mkSnap(paneEndpoint), "podbox/rem-1", "ssh", epA, ""); err != nil || liveNow {
			t.Fatalf("expected Herdr live cluster-B pane not to suppress cluster-A restore, liveNow=%v err=%v", liveNow, err)
		}
		if _, liveNow, err := h.liveSessionPaneForRestore(mkSnap(paneEndpoint), "podbox/rem-1", "ssh", epB, ""); err != nil || !liveNow {
			t.Fatalf("expected Herdr live cluster-B pane to suppress duplicate cluster-B restore, liveNow=%v err=%v", liveNow, err)
		}
		if _, liveNow, err := h.liveSessionPaneForRestore(mkSnap(epA), "podbox/rem-1", "ssh", epA, ""); err == nil || liveNow {
			t.Fatalf("expected Herdr live cluster-A pane under changed cluster-B config to fail closed as unverified, liveNow=%v err=%v", liveNow, err)
		}
	})
}

func TestCodexRoundThirtyHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("long-form-env-chdir-unwraps-and-pins-cwd", func(t *testing.T) {
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })
		root := t.TempDir()
		clusterDir := filepath.Join(root, "cluster")
		if err := os.MkdirAll(clusterDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(root); err != nil {
			t.Fatal(err)
		}

		for _, tr := range []string{
			"env --chdir=cluster KUBECONFIG=config kubectl exec -it pod --",
			"env --chdir cluster kubectl exec -it pod --",
			"env -iC cluster kubectl exec -it pod --",
		} {
			h := config.Host{Name: "podbox", Transport: tr, RawArgv: true}
			fields, _, err := h.TransportFields(true)
			if err != nil {
				t.Fatalf("%q: %v", tr, err)
			}
			execFields := unwrapEnvFields(fields)
			if len(execFields) == 0 || execFields[0] != "kubectl" {
				t.Fatalf("%q: expected unwrapEnvFields to reach kubectl, got %v", tr, execFields)
			}
			if !HostTransportUsesRelativePaths(h) {
				t.Fatalf("%q: expected HostTransportUsesRelativePaths=true", tr)
			}
			if RemoteEndpointTagInDir(h, "/dir-a") == RemoteEndpointTagInDir(h, "/dir-b") {
				t.Fatalf("%q: expected cwd-dependent endpoint tag", tr)
			}
			ep := RemoteEndpointTag(h)
			pTmux := Pane{ID: "%1", Cmd: "kubectl", Cwd: clusterDir, Tag: "podbox/rem-1", Endpoint: ep}
			spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pTmux, map[string]bool{"claude": true}, nil, []config.Host{h})
			if spec.execBase() != "kubectl" || envUnv {
				t.Fatalf("%q: expected tmux to verify kubectl in clusterDir, spec=%+v envUnv=%v", tr, spec, envUnv)
			}

			raw := herdrPane{
				ID: "p-chdir",
				Tokens: map[string]string{
					"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
					"ax_endpoint":  ep,
				},
			}
			info := herdrProcessInfo{
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{PID: 994, Name: "kubectl", Cwd: clusterDir, Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
			}
			hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{h}, nil)
			if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{h}, nil); !owns || unv {
				t.Fatalf("%q: expected Herdr to own podbox/rem-1, got owns=%v unv=%v", tr, owns, unv)
			}
		}

		altPath := config.Host{Name: "podbox", Transport: "env -P :/usr/bin kubectl exec -it pod --", RawArgv: true}
		if !HostTransportUsesRelativePaths(altPath) {
			t.Fatal("expected env -P :/usr/bin to be treated as cwd-relative")
		}
	})

	t.Run("ssh-unquoted-multiword-args-rejected-on-herdr", func(t *testing.T) {
		sshHost := config.Host{Name: "peer", Transport: "ssh peer"}
		ep := RemoteEndpointTag(sshHost)
		raw := herdrPane{
			ID: "p-ssh",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("peer/rem-1")),
				"ax_endpoint":  ep,
			},
		}

		spoofInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 995, Name: "ssh", Argv: []string{"ssh", "-t", "peer", "ax", "attach", "rem-1", "--args", "--verbose --host other"}}},
		}
		spoofPane := herdrInventoryPane(raw, spoofInfo, map[string]bool{"claude": true}, []config.Host{sshHost}, nil)
		if spoofPane.Tag != "" {
			t.Fatalf("expected unquoted SSH --args '--verbose --host other' not to verify Tag, got %+v", spoofPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(spoofPane, raw, "peer/rem-1", map[string]bool{"claude": true}, nil, []config.Host{sshHost}, nil); owns || unv {
			t.Fatalf("expected unquoted SSH forwarding to --host other not to own peer/rem-1, got owns=%v unv=%v", owns, unv)
		}

		validInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 996, Name: "ssh", Argv: []string{"ssh", "-t", "peer", "'ax' 'attach' 'rem-1' '--args' '--verbose --host other'"}}},
		}
		validPane := herdrInventoryPane(raw, validInfo, map[string]bool{"claude": true}, []config.Host{sshHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(validPane, raw, "peer/rem-1", map[string]bool{"claude": true}, nil, []config.Host{sshHost}, nil); !owns || unv {
			t.Fatalf("expected properly shell-quoted SSH --args '--verbose --host other' to own peer/rem-1, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("bsd-flattened-ssh-fails-closed-as-unverified", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(int) []string { return nil }

		sshHost := config.Host{Name: "peer", Transport: "ssh -F '/opt/a -o ProxyCommand=evil' peer"}
		ep := RemoteEndpointTag(sshHost)
		p := Pane{ID: "%1", Cmd: "ssh", Tag: "peer/rem-1", Endpoint: ep}
		spec, _, _ := prepareTmuxForegroundWithSpecForConfig(&p, map[string]bool{"claude": true}, nil, []config.Host{sshHost})
		_, unv, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&p, "997 500 500 ssh -t -F /opt/a -o ProxyCommand=evil peer 'ax' 'attach' 'rem-1'\n", map[string]bool{"claude": true}, nil, spec)
		if p.SessionID != "" || !slices.Contains(unv, "peer/rem-1") {
			t.Fatalf("expected BSD flattened SSH not to set SessionID and to mark unverified, pane=%+v unv=%v", p, unv)
		}

		spacedSSH := config.Host{Name: "peer", Transport: "'/opt/SDK Tools/ssh' peer"}
		pSpaced := Pane{ID: "%2", Cmd: "ssh", Tag: "peer/rem-1", Endpoint: RemoteEndpointTag(spacedSSH)}
		specSpaced, _, _ := prepareTmuxForegroundWithSpecForConfig(&pSpaced, map[string]bool{"claude": true}, nil, []config.Host{spacedSSH})
		_, unvSpaced, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pSpaced, "998 500 500 /opt/SDK Tools/ssh -t peer 'ax' 'attach' 'rem-1'\n", map[string]bool{"claude": true}, nil, specSpaced)
		if pSpaced.SessionID != "" || !slices.Contains(unvSpaced, "peer/rem-1") {
			t.Fatalf("expected BSD spaced SSH not to set SessionID and to mark unverified, pane=%+v unv=%v", pSpaced, unvSpaced)
		}
	})

	t.Run("missing-cwd-on-relative-transport-fails-closed", func(t *testing.T) {
		relK := config.Host{Name: "podbox", Transport: "./kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(relK)

		pNoCwd := Pane{ID: "%1", Cmd: "kubectl", Cwd: "", Tag: "podbox/rem-1", Endpoint: ep}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pNoCwd, map[string]bool{"claude": true}, nil, []config.Host{relK})
		if spec.line == "" || !envUnv {
			t.Fatalf("expected relative transport with empty pane Cwd to mark envUnverified, spec=%+v envUnv=%v", spec, envUnv)
		}

		raw := herdrPane{
			ID: "p-nocwd",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 999, Name: "kubectl", Cwd: "", Argv: []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{relK}, nil)
		if hPane.Tag != "" {
			t.Fatalf("expected Herdr relative transport without Cwd not to verify Tag, got %+v", hPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relK}, nil); owns || !unv {
			t.Fatalf("expected Herdr relative transport without Cwd to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("herdr-starting-wrapper-after-config-change-and-legacy-relative-pin", func(t *testing.T) {
		sockDir, err := os.MkdirTemp("", "axr30-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Skipf("unix socket bind unavailable: %v", err)
		}
		t.Cleanup(func() { ln.Close() })

		var procMu sync.Mutex
		var procResp map[string]any
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     any            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := dec.Decode(&req); err != nil {
						return
					}
					if req.Method == "pane.process_info" {
						procMu.Lock()
						resp := procResp
						procMu.Unlock()
						_ = enc.Encode(map[string]any{"id": req.ID, "result": resp})
					}
				}(conn)
			}
		}()

		clusterA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/tmp/a kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(clusterA)
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=/tmp/b kubectl exec -it pod --\"\nraw_argv = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		procMu.Lock()
		procResp = map[string]any{
			"process_info": map[string]any{
				"foreground_processes": []map[string]any{{
					"pid":  801,
					"name": "sh",
					"argv": []string{"/bin/sh", "-c", "exec env KUBECONFIG=/tmp/a kubectl exec -it pod -- ax attach rem-1", restoreWrapperMarker("podbox/rem-1")},
				}},
			},
		}
		procMu.Unlock()

		h := herdr{socket: sock}
		mkSnap := func(ep string) herdrSnapshot {
			return herdrSnapshot{
				Workspaces: []herdrWorkspace{{ID: "w1", Label: "work"}},
				Tabs:       []herdrTab{{ID: "t1", Workspace: "w1", Label: "dev", Number: 1}},
				Panes: []herdrPane{{
					ID:        "p1",
					Workspace: "w1",
					Tab:       "t1",
					Tokens: map[string]string{
						"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
						"ax_endpoint":  ep,
					},
				}},
			}
		}

		if _, liveNow, err := h.liveSessionPaneForRestore(mkSnap(epA), "podbox/rem-1", "ssh", epA, ""); err != nil || !liveNow {
			t.Fatalf("expected starting Herdr sh wrapper for cluster A to remain live after config changed to B, liveNow=%v err=%v", liveNow, err)
		}

		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		legacyRelEP := legacyRemoteEndpointTag(relHost)
		curRelEP := RemoteEndpointTag(relHost)
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=./config kubectl exec -it pod --\"\nraw_argv = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		procMu.Lock()
		procResp = map[string]any{
			"process_info": map[string]any{
				"foreground_processes": []map[string]any{{
					"pid":  802,
					"name": "kubectl",
					"argv": []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"},
				}},
			},
		}
		procMu.Unlock()
		if _, liveNow, err := h.liveSessionPaneForRestore(mkSnap(legacyRelEP), "podbox/rem-1", "ssh", curRelEP, ""); err == nil || liveNow {
			t.Fatalf("expected Herdr live pane carrying legacy relative-transport pin to fail closed as unverified, liveNow=%v err=%v", liveNow, err)
		}
	})
}

func TestCodexRoundThirtyOneHardeningMux(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	t.Run("bsd-unverified-ssh-preserves-saved-pane-record-on-complete-refresh", func(t *testing.T) {
		scope := "tmux:/tmp/r31-bsd-ssh.sock"
		loc := Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ssh"}
		now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		initial := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		initial.RecordPaneBinding(Pane{Location: loc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cmd: "ssh", Endpoint: "ep-ssh-1"}, "peer/rem-1", "ssh", false, now)
		if _, err := RememberLocations(initial); err != nil {
			t.Fatal(err)
		}

		bsdRefresh := Inventory{
			Scope:          scope,
			Complete:       true,
			Windows:        map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes:          []Pane{{Location: loc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cmd: "ssh", Tag: "peer/rem-1", Endpoint: "ep-ssh-1"}},
			unverifiedTags: map[string]bool{"peer/rem-1": true},
		}
		saved, err := RememberLocations(bsdRefresh)
		if err != nil {
			t.Fatal(err)
		}
		got := saved[loc.Key()].Panes
		if len(got) != 1 || got[0].SessionID != "peer/rem-1" || got[0].Endpoint != "ep-ssh-1" {
			t.Fatalf("expected BSD unverified SSH refresh to preserve saved pane record, got %+v", got)
		}

		exitedRefresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes:    []Pane{{Location: loc, WindowIndex: 1, PaneIndex: 0, ID: "%5", Cmd: "zsh"}},
		}
		savedExited, err := RememberLocations(exitedRefresh)
		if err != nil {
			t.Fatal(err)
		}
		if len(savedExited[loc.Key()].Panes) != 0 {
			t.Fatalf("expected exited shell pane to clear saved pane record, got %+v", savedExited[loc.Key()].Panes)
		}
	})

	t.Run("env-split-string-splicing-and-optional-signal-flags", func(t *testing.T) {
		splitKube := config.Host{Name: "podbox", Transport: "env -S 'kubectl --kubeconfig' config exec -it pod --", RawArgv: true}
		fields, _, err := splitKube.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		if execFields := unwrapEnvFields(fields); len(execFields) == 0 || execFields[0] != "kubectl" {
			t.Fatalf("expected env -S to splice kubectl command, got %v", execFields)
		}
		if !HostTransportUsesRelativePaths(splitKube) {
			t.Fatal("expected env -S 'kubectl --kubeconfig' config to detect relative kubeconfig")
		}
		if RemoteEndpointTagInDir(splitKube, "/dir-a") == RemoteEndpointTagInDir(splitKube, "/dir-b") {
			t.Fatal("expected env -S relative kubeconfig to vary across dirs")
		}

		defSigRel := config.Host{Name: "podbox", Transport: "env --default-signal ./transport exec -it pod --", RawArgv: true}
		fieldsDef, _, err := defSigRel.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		if execFields := unwrapEnvFields(fieldsDef); len(execFields) == 0 || execFields[0] != "./transport" {
			t.Fatalf("expected env --default-signal not to consume ./transport, got %v", execFields)
		}
		if !HostTransportUsesRelativePaths(defSigRel) {
			t.Fatal("expected env --default-signal ./transport to pin cwd")
		}

		blkSig := config.Host{Name: "podbox", Transport: "env --block-signal kubectl exec -it pod --", RawArgv: true}
		fieldsBlk, _, err := blkSig.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		if execFields := unwrapEnvFields(fieldsBlk); len(execFields) == 0 || execFields[0] != "kubectl" {
			t.Fatalf("expected env --block-signal not to consume kubectl, got %v", execFields)
		}
		epBlk := RemoteEndpointTag(blkSig)
		rawBlk := herdrPane{
			ID: "p-blk",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  epBlk,
			},
		}
		infoBlk := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 901, Name: "kubectl", Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		blkPane := herdrInventoryPane(rawBlk, infoBlk, map[string]bool{"claude": true}, []config.Host{blkSig}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(blkPane, rawBlk, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{blkSig}, nil); !owns || unv {
			t.Fatalf("expected env --block-signal kubectl to verify on Herdr, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("env-argv0-override-verifies-tmux-and-herdr", func(t *testing.T) {
		oldArgv := processArgvFn
		oldExe := processExePathFn
		t.Cleanup(func() {
			processArgvFn = oldArgv
			processExePathFn = oldExe
		})

		host := config.Host{Name: "podbox", Transport: "env --argv0=cluster-client /opt/a/kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(host)
		processArgvFn = func(pid int) []string {
			if pid == 902 {
				return []string{"cluster-client", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			}
			return nil
		}
		processExePathFn = func(pid int) string {
			if pid == 902 {
				return "/opt/a/kubectl"
			}
			return ""
		}

		pPinned := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pPinned, map[string]bool{"claude": true}, nil, []config.Host{host})
		if envUnv || spec.execBase() != "cluster-client" {
			t.Fatalf("expected pinned env --argv0=cluster-client spec, spec=%+v envUnv=%v", spec, envUnv)
		}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pPinned, "902 500 500 cluster-client exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec)
		if pPinned.SessionID != "podbox/rem-1" {
			t.Fatalf("expected pinned env --argv0=cluster-client pane to verify SessionID, got %+v", pPinned)
		}

		pUnpinned := Pane{ID: "%2", Cmd: "kubectl", Tag: "podbox/rem-1"}
		specUnp, _, envUnvUnp := prepareTmuxForegroundWithSpecForConfig(&pUnpinned, map[string]bool{"claude": true}, nil, []config.Host{host})
		if !envUnvUnp || specUnp.execBase() != "cluster-client" {
			t.Fatalf("expected unpinned env --argv0=cluster-client to mark envUnverified, spec=%+v envUnv=%v", specUnp, envUnvUnp)
		}

		raw := herdrPane{
			ID: "p-argv0",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 902, Name: "kubectl", Argv: []string{"cluster-client", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{host}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil); !owns || unv {
			t.Fatalf("expected Herdr env --argv0=cluster-client pane to own podbox/rem-1, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("herdr-empty-proc-cwd-does-not-inherit-pane-or-prior-process-cwd", func(t *testing.T) {
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		relK := config.Host{Name: "podbox", Transport: "./kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(relK)
		raw := herdrPane{
			ID:            "p-inherit",
			Cwd:           wd,
			ForegroundCwd: wd,
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{
				{PID: 903, Name: "sh", Cwd: wd},
				{PID: 904, Name: "kubectl", Cwd: "", Argv: []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}},
			},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{relK}, nil)
		if hPane.Tag != "" {
			t.Fatalf("expected empty proc.Cwd not to inherit pane/prior cwd to verify Tag, got %+v", hPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relK}, nil); owns || !unv {
			t.Fatalf("expected empty proc.Cwd on relative Herdr transport to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("ssh-rejects-cd-prefix-and-accepts-pwsh-apostrophes", func(t *testing.T) {
		relAxHost := config.Host{Name: "peer", Transport: "ssh peer", Ax: "./ax"}
		rawPeer := herdrPane{
			ID: "p-cd",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("peer/rem-1")),
				"ax_endpoint":  RemoteEndpointTag(relAxHost),
			},
		}
		cdInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 905, Name: "ssh", Argv: []string{"ssh", "-t", "peer", "cd /other && ./ax attach rem-1"}}},
		}
		cdPane := herdrInventoryPane(rawPeer, cdInfo, map[string]bool{"claude": true}, []config.Host{relAxHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(cdPane, rawPeer, "peer/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relAxHost}, nil); owns || unv {
			t.Fatalf("expected ssh cd /other && ./ax not to verify peer/rem-1, got owns=%v unv=%v", owns, unv)
		}

		pwshHost := config.Host{Name: "win", Transport: "ssh win", Shell: "pwsh", Ax: `C:\Users\O'Neil\ax.exe`}
		epWin := RemoteEndpointTag(pwshHost)
		rawWin := herdrPane{
			ID: "p-pwsh",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("win/rem-1")),
				"ax_endpoint":  epWin,
			},
		}
		pwshCmd := strings.Join(pwshHost.AXWords("attach", "rem-1", "--args", "it's ok"), " ")
		pwshInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 906, Name: "ssh", Argv: []string{"ssh", "-t", "win", pwshCmd}}},
		}
		pwshPane := herdrInventoryPane(rawWin, pwshInfo, map[string]bool{"claude": true}, []config.Host{pwshHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(pwshPane, rawWin, "win/rem-1", map[string]bool{"claude": true}, nil, []config.Host{pwshHost}, nil); !owns || unv {
			t.Fatalf("expected AX-generated pwsh command with apostrophes (%q) to verify on Herdr, got owns=%v unv=%v", pwshCmd, owns, unv)
		}

		pwshSpoofInfo := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 907, Name: "ssh", Argv: []string{"ssh", "-t", "win", `& 'C:\Users\O''Neil\ax.exe' 'attach' 'rem-1' --args --verbose --host other`}}},
		}
		pwshSpoofPane := herdrInventoryPane(rawWin, pwshSpoofInfo, map[string]bool{"claude": true}, []config.Host{pwshHost}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(pwshSpoofPane, rawWin, "win/rem-1", map[string]bool{"claude": true}, nil, []config.Host{pwshHost}, nil); owns || unv {
			t.Fatalf("expected spoofed pwsh --host other not to verify win/rem-1, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("herdr-starting-wrapper-with-legacy-relative-pin-fails-closed", func(t *testing.T) {
		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		legacyRelEP := legacyRemoteEndpointTag(relHost)
		raw := herdrPane{
			ID: "p-wrap-legacy",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  legacyRelEP,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 908, Name: "sh", Argv: []string{"/bin/sh", "-c", "exec env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1", restoreWrapperMarker("podbox/rem-1")}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{relHost}, nil)
		if hPane.Tag != "" {
			t.Fatalf("expected legacy relative-pin starting wrapper not to set Tag, got %+v", hPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relHost}, nil); owns || !unv {
			t.Fatalf("expected legacy relative-pin starting wrapper to fail closed as unverified, got owns=%v unv=%v", owns, unv)
		}
	})
}

func TestCodexRoundThirtyTwoHardeningMux(t *testing.T) {
	t.Run("composite-remember-preserves-unverified-member-panes", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

		tmuxScope := "tmux:/tmp/r32-comp.sock"
		herdrScope := "herdr:/tmp/r32-comp.hsock"
		tLoc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ssh"}
		hLoc := Location{Instance: "herdr-1", SessionID: "ws-1", Session: "work", WindowID: "tab-1", Window: "dev"}

		tSeed := Inventory{Scope: tmuxScope, Complete: true, Windows: map[string]LocationRecord{}}
		tSeed.RecordPaneBinding(Pane{Location: tLoc, ID: "%5", Endpoint: "ep-ssh-1", Cwd: "/tmp"}, "peer/rem-1", "ssh", false, now)
		if _, err := RememberLocations(tSeed); err != nil {
			t.Fatal(err)
		}
		hSeed := Inventory{Scope: herdrScope, Complete: true, Windows: map[string]LocationRecord{}}
		hSeed.RecordPaneBinding(Pane{Location: hLoc, ID: "p1", Cwd: "/tmp"}, "local-old", "claude", false, now)
		if _, err := RememberLocations(hSeed); err != nil {
			t.Fatal(err)
		}

		comp := newCompositeMembers([]compositeMember{
			{
				name: "tmux",
				backend: &stubCompositeMux{
					active: true,
					inv: Inventory{
						Scope:          tmuxScope,
						Complete:       true,
						Windows:        map[string]LocationRecord{tLoc.Key(): {Location: tLoc, WindowIndex: 1}},
						Panes:          []Pane{{Location: tLoc, ID: "%5", Cmd: "ssh", Tag: "peer/rem-1", Endpoint: "ep-ssh-1", paneUnverified: true}},
						unverifiedTags: map[string]bool{"peer/rem-1": true},
					},
				},
			},
			{
				name: "herdr",
				backend: &stubCompositeMux{
					active: true,
					inv: Inventory{
						Scope:    herdrScope,
						Complete: true,
						Windows:  map[string]LocationRecord{hLoc.Key(): {Location: hLoc, WindowIndex: 1}},
						Panes:    []Pane{{Location: hLoc, ID: "p1", Cmd: "zsh"}},
					},
				},
			},
		})
		merged, err := comp.Inventory()
		if err != nil {
			t.Fatalf("comp.Inventory: %v", err)
		}
		got, err := RememberLocations(merged)
		if err != nil {
			t.Fatalf("RememberLocations: %v", err)
		}
		wrappedT := wrapCompositeLocation("tmux", tLoc)
		recT := got[wrappedT.Key()]
		if len(recT.Panes) != 1 || recT.Panes[0].SessionID != "peer/rem-1" || recT.Panes[0].Endpoint != "ep-ssh-1" {
			t.Fatalf("expected composite RememberLocations to preserve unverified tmux member pane record, got %+v", recT.Panes)
		}
		wrappedH := wrapCompositeLocation("herdr", hLoc)
		recH := got[wrappedH.Key()]
		if len(recH.Panes) != 0 {
			t.Fatalf("expected exited herdr member pane to clear its PaneRecord, got %+v", recH.Panes)
		}
	})

	t.Run("remember-locations-per-pane-pi-retention-and-no-displacement-duplication", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		now := time.Date(2026, 12, 17, 12, 5, 0, 0, time.UTC)
		scope := "tmux:/tmp/r32-pi.sock"
		loc := Location{Instance: "100:2", SessionID: "$0", Session: "work", WindowID: "@1", Window: "pi"}

		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%5", PaneIndex: 0, Cwd: "/tmp"}, "pi-active-b", "pi", false, now)
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		expiredRefresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes: []Pane{{
				Location:         loc,
				ID:               "%5",
				PaneIndex:        0,
				Cmd:              "node",
				Tag:              "pi-launch-a",
				paneUnverifiedPi: true,
			}},
			unverifiedPi: true,
		}
		gotExpired, err := RememberLocations(expiredRefresh)
		if err != nil {
			t.Fatalf("RememberLocations expired Pi: %v", err)
		}
		if panes := gotExpired[loc.Key()].Panes; len(panes) != 1 || panes[0].SessionID != "pi-active-b" || panes[0].PaneID != "%5" {
			t.Fatalf("expected expired switched Pi pane to preserve active B despite launch Tag A, got %+v", panes)
		}

		displacedRefresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes: []Pane{
				{
					Location:  loc,
					ID:        "%5",
					PaneIndex: 0,
					Cmd:       "node",
					Tag:       "pi-launch-a",
					SessionID: "pi-active-c",
					Agent:     "pi",
				},
				{
					Location:         loc,
					ID:               "%9",
					PaneIndex:        1,
					Cmd:              "node",
					Tag:              "pi-other",
					paneUnverifiedPi: true,
				},
			},
			unverifiedPi: true,
		}
		displacedRefresh.RecordPaneBinding(displacedRefresh.Panes[0], "pi-active-c", "pi", false, now.Add(time.Minute))
		gotDisplaced, err := RememberLocations(displacedRefresh)
		if err != nil {
			t.Fatalf("RememberLocations displaced Pi: %v", err)
		}
		if panes := gotDisplaced[loc.Key()].Panes; len(panes) != 1 || panes[0].SessionID != "pi-active-c" || panes[0].PaneID != "%5" {
			t.Fatalf("expected verified pane %%5 not to duplicate displaced B alongside C, got %+v", panes)
		}
	})

	t.Run("herdr-exact-argv-relative-empty-proc-cwd-populates-inv-unverified-tags", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		cfgDir := t.TempDir()
		cfgPath := filepath.Join(cfgDir, "config.toml")
		cfgBody := "[[host]]\nname = \"podbox\"\ntransport = \"./kubectl exec -it pod --\"\nraw_argv = true\n"
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		sockDir, err := os.MkdirTemp("", "axr32-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Skipf("unix socket listen unavailable: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		relHost := config.Host{Name: "podbox", Transport: "./kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(relHost)
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		processArgvFn = func(pid int) []string {
			if pid == 950 {
				return []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			}
			return nil
		}

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     string `json:"id"`
						Method string `json:"method"`
					}
					if err := dec.Decode(&req); err != nil {
						return
					}
					switch req.Method {
					case "session.snapshot":
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"snapshot": map[string]any{
									"workspaces": []map[string]any{{"workspace_id": "ws1", "label": "work"}},
									"tabs":       []map[string]any{{"tab_id": "t1", "workspace_id": "ws1", "label": "k8s"}},
									"panes": []map[string]any{{
										"pane_id":        "p1",
										"workspace_id":   "ws1",
										"tab_id":         "t1",
										"cwd":            wd,
										"foreground_cwd": wd,
										"tokens": map[string]string{
											"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
											"ax_endpoint":  ep,
										},
									}},
								},
							},
						})
					case "pane.process_info":
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"process_info": map[string]any{
									"foreground_processes": []map[string]any{{
										"pid":  950,
										"name": "kubectl",
										"cwd":  "",
										"argv": []string{"./kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"},
									}},
								},
							},
						})
					}
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		loc := Location{Instance: sock, SessionID: "ws1", Session: "work", WindowID: "t1", Window: "k8s"}
		seed := Inventory{Scope: "herdr:" + sock, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "p1", Endpoint: ep, Cwd: wd}, "podbox/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		inv, err := h.Inventory()
		if err != nil {
			t.Fatalf("h.Inventory: %v", err)
		}
		if !inv.unverifiedTags["podbox/rem-1"] {
			t.Fatalf("expected exact-argv Herdr relative transport with empty proc.Cwd to populate inv.unverifiedTags, got %+v", inv.unverifiedTags)
		}
		got, err := RememberLocations(inv)
		if err != nil {
			t.Fatalf("RememberLocations: %v", err)
		}
		if panes := got[loc.Key()].Panes; len(panes) != 1 || panes[0].SessionID != "podbox/rem-1" || panes[0].Endpoint != ep {
			t.Fatalf("expected Herdr RememberLocations to preserve saved PaneRecord for exact-argv empty-proc.Cwd pane, got %+v", panes)
		}
	})

	t.Run("herdr-starting-wrapper-dir-a-does-not-suppress-dir-b-restore", func(t *testing.T) {
		dirA := t.TempDir()
		dirB := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTagInDir(relHost, dirA)
		epB := RemoteEndpointTagInDir(relHost, dirB)
		if epA == epB {
			t.Fatalf("expected distinct endpoint tags for dirA vs dirB, got %q", epA)
		}
		if err := os.Chdir(dirB); err != nil {
			t.Fatal(err)
		}

		raw := herdrPane{
			ID:  "p-wrap-a",
			Cwd: dirA,
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  epA,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 951, Name: "sh", Cwd: dirA, Argv: []string{"/bin/sh", "-c", "exec env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1", restoreWrapperMarker("podbox/rem-1")}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{relHost}, nil)
		if hPane.Tag != "" {
			t.Fatalf("expected dirA starting wrapper not to set Tag under dirB, got %+v", hPane)
		}
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{relHost}, nil); owns || unv {
			t.Fatalf("expected dirA starting wrapper not to own or block dirB restore, got owns=%v unv=%v", owns, unv)
		}

		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		cfgBody := "[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=./config kubectl exec -it pod --\"\nraw_argv = true\n"
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)

		sockDir, err := os.MkdirTemp("", "axr32w-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "h.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Skipf("unix socket listen unavailable: %v", err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					dec := json.NewDecoder(c)
					enc := json.NewEncoder(c)
					var req struct {
						ID     string `json:"id"`
						Method string `json:"method"`
					}
					if err := dec.Decode(&req); err != nil {
						return
					}
					if req.Method == "pane.process_info" {
						_ = enc.Encode(map[string]any{
							"id": req.ID,
							"result": map[string]any{
								"process_info": map[string]any{
									"foreground_processes": []map[string]any{{
										"pid":  951,
										"name": "sh",
										"cwd":  dirA,
										"argv": []string{"/bin/sh", "-c", "exec env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1", restoreWrapperMarker("podbox/rem-1")},
									}},
								},
							},
						})
					}
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		snap := herdrSnapshot{
			Workspaces: []herdrWorkspace{{ID: "ws1", Label: "work"}},
			Tabs:       []herdrTab{{ID: "t1", Workspace: "ws1", Label: "k8s"}},
			Panes:      []herdrPane{{ID: "p-wrap-a", Workspace: "ws1", Tab: "t1", Cwd: dirA, Tokens: raw.Tokens}},
		}
		if _, liveNow, err := h.liveSessionPaneForRestore(snap, "podbox/rem-1", "claude", epB, dirB); err != nil || liveNow {
			t.Fatalf("expected dirA starting wrapper not to suppress dirB restore, got liveNow=%v err=%v", liveNow, err)
		}
	})

	t.Run("gnu-env-split-string-expands-vars-in-endpoint-and-foreground", func(t *testing.T) {
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })

		host := config.Host{Name: "podbox", Transport: "env -S 'kubectl --context=${CTX} exec -it pod --'", RawArgv: true}
		t.Setenv("CTX", "cluster-a")
		epA := RemoteEndpointTag(host)
		if !HostTransportUsesDynamicEnv(host) {
			t.Fatal("expected env -S with ${CTX} to report HostTransportUsesDynamicEnv=true")
		}
		fieldsA, _, err := host.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		if gotExec := UnwrapEnvFields(fieldsA); !slices.Equal(gotExec, []string{"kubectl", "--context=cluster-a", "exec", "-it", "pod", "--"}) {
			t.Fatalf("expected expanded UnwrapEnvFields for cluster-a, got %q", gotExec)
		}

		processArgvFn = func(pid int) []string {
			switch pid {
			case 960:
				return []string{"kubectl", "--context=cluster-a", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			case 961:
				return []string{"kubectl", "--context=cluster-b", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
			}
			return nil
		}

		pA := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA}
		specA, _, envUnvA := prepareTmuxForegroundWithSpecForConfig(&pA, map[string]bool{"claude": true}, nil, []config.Host{host})
		if envUnvA {
			t.Fatalf("expected pinned dynamic env -S pane to verify cleanly, spec=%+v", specA)
		}
		applyTmuxForegroundListingDetailWithSpecForConfig(&pA, "960 500 500 kubectl --context=cluster-a exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, specA)
		if pA.SessionID != "podbox/rem-1" {
			t.Fatalf("expected cluster-a foreground process to verify under CTX=cluster-a, got %+v", pA)
		}

		t.Setenv("CTX", "cluster-b")
		epB := RemoteEndpointTag(host)
		if epA == epB {
			t.Fatalf("expected CTX=cluster-a vs CTX=cluster-b to produce distinct RemoteEndpointTags, got %q", epA)
		}
		pWrong := Pane{ID: "%2", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epB}
		specB, _, _ := prepareTmuxForegroundWithSpecForConfig(&pWrong, map[string]bool{"claude": true}, nil, []config.Host{host})
		applyTmuxForegroundListingDetailWithSpecForConfig(&pWrong, "960 500 500 kubectl --context=cluster-a exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, specB)
		if pWrong.SessionID != "" {
			t.Fatalf("expected cluster-a process not to verify under CTX=cluster-b, got %+v", pWrong)
		}

		dynKubeHost := config.Host{Name: "podbox", Transport: "env -S 'KUBECONFIG=${KCFG} kubectl exec -it pod --'", RawArgv: true}
		t.Setenv("KCFG", "/etc/kube-a.yaml")
		pUnpinnedDyn := Pane{
			ID:    "%3",
			Cmd:   "kubectl",
			Tag:   "podbox/rem-1",
			Start: "env -S 'KUBECONFIG=${KCFG} kubectl exec -it pod --' ax attach rem-1",
		}
		_, _, unvDyn := prepareTmuxForegroundWithSpecForConfig(&pUnpinnedDyn, map[string]bool{"claude": true}, nil, []config.Host{dynKubeHost})
		if !unvDyn {
			t.Fatal("expected unpinned dynamic env -S KUBECONFIG=${KCFG} pane to fail closed as envUnverified")
		}

		if got := UnwrapEnvFields([]string{"FOO=bar", "env", "-S", "kubectl --context=${FOO} a\\_b '${FOO}'"}); !slices.Equal(got, []string{"kubectl", "--context=bar", "a", "b", "${FOO}"}) {
			t.Fatalf("unexpected GNU env -S expansion with outer assign, underscore split, and single quotes: %q", got)
		}
	})

	t.Run("env-argv0-nested-env-reset-and-real-exe-proof", func(t *testing.T) {
		if got := envArgv0Override([]string{"env", "--argv0=outer", "env", "kubectl", "exec", "-it", "pod", "--"}); got != "" {
			t.Fatalf("expected nested env to reset outer --argv0, got %q", got)
		}
		if got := envArgv0Override([]string{"env", "--argv0=outer", "env", "--argv0=inner", "kubectl", "exec", "-it", "pod", "--"}); got != "inner" {
			t.Fatalf("expected inner --argv0=inner to override outer, got %q", got)
		}
		if got := envArgv0Override([]string{"env", "FOO=1", "--argv0=fake", "kubectl", "exec", "-it", "pod", "--"}); got != "" {
			t.Fatalf("expected --argv0 after NAME=VALUE not to parse as env option, got %q", got)
		}

		oldArgv := processArgvFn
		oldExe := processExePathFn
		t.Cleanup(func() {
			processArgvFn = oldArgv
			processExePathFn = oldExe
		})
		host := config.Host{Name: "podbox", Transport: "env --argv0=cluster-client /opt/a/kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(host)
		processArgvFn = func(pid int) []string {
			return []string{"cluster-client", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
		}

		processExePathFn = func(int) string { return "/opt/b/kubectl" }
		pSpoof := Pane{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
		spec, _, _ := prepareTmuxForegroundWithSpecForConfig(&pSpoof, map[string]bool{"claude": true}, nil, []config.Host{host})
		_, unvSpoof, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pSpoof, "970 500 500 cluster-client exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, spec)
		if pSpoof.SessionID != "" || len(unvSpoof) != 0 {
			t.Fatalf("expected /opt/b/kubectl spoofing --argv0=cluster-client to be rejected on tmux, pane=%+v unv=%v", pSpoof, unvSpoof)
		}

		raw := herdrPane{
			ID: "p-spoof",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 970, Name: "kubectl", Argv: []string{"cluster-client", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		hSpoof := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{host}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hSpoof, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil); owns || unv {
			t.Fatalf("expected /opt/b/kubectl spoofing --argv0=cluster-client to be rejected on Herdr, got owns=%v unv=%v", owns, unv)
		}

		processExePathFn = func(int) string { return "" }
		pNoExe := Pane{ID: "%2", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: ep}
		specNoExe, _, _ := prepareTmuxForegroundWithSpecForConfig(&pNoExe, map[string]bool{"claude": true}, nil, []config.Host{host})
		_, unvNoExe, _ := applyTmuxForegroundListingDetailWithSpecForConfig(&pNoExe, "970 500 500 cluster-client exec -it pod -- ax attach rem-1\n", map[string]bool{"claude": true}, nil, specNoExe)
		if pNoExe.SessionID != "" || !slices.Contains(unvNoExe, "podbox/rem-1") {
			t.Fatalf("expected unavailable exe path on --argv0 to fail closed as unverified on tmux, pane=%+v unv=%v", pNoExe, unvNoExe)
		}
		hNoExe := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{host}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hNoExe, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil); owns || !unv {
			t.Fatalf("expected unavailable exe path on --argv0 to fail closed as unverified on Herdr, got owns=%v unv=%v", owns, unv)
		}
	})

	t.Run("ssh-attach-rejects-pwsh-splatting-and-posix-globs", func(t *testing.T) {
		pwshHost := config.Host{Name: "win", Transport: "ssh -t win", Shell: "pwsh"}
		for _, bad := range []string{
			`ax attach rem-1 @opts`,
			`ax attach rem-1 --args a,b`,
			`ax attach rem-1 --args *.txt`,
			`ax attach rem-1 --args ?a`,
			`ax attach rem-1 --args [ab]`,
			`ax attach rem-1 --args ~`,
		} {
			if RemoteAttachTailMatches([]string{bad}, pwshHost, "rem-1") {
				t.Fatalf("expected pwsh attach validation to reject %q", bad)
			}
		}
		if !RemoteAttachTailMatches([]string{`& 'ax' 'attach' 'rem-1' '--args' '@opts'`}, pwshHost, "rem-1") {
			t.Fatal("expected single-quoted pwsh '@opts' literal arg to verify")
		}

		posixHost := config.Host{Name: "lin", Transport: "ssh -t lin", Shell: "posix"}
		for _, bad := range []string{
			`ax attach rem-1 --args *.txt`,
			`ax attach rem-1 --args ?a`,
			`ax attach rem-1 --args [ab]`,
			`ax attach rem-1 --args ~/foo`,
			`ax attach rem-1 --args {a,b}`,
		} {
			if _, ok := shell.DirectLiteralCommand(bad); ok {
				t.Fatalf("expected DirectLiteralCommand to reject unquoted glob/tilde/brace %q", bad)
			}
			if RemoteAttachTailMatches([]string{bad}, posixHost, "rem-1") {
				t.Fatalf("expected posix attach validation to reject %q", bad)
			}
		}
		if !RemoteAttachTailMatches([]string{`'ax' 'attach' 'rem-1' '--args' '*.txt'`}, posixHost, "rem-1") {
			t.Fatal("expected single-quoted posix '*.txt' literal arg to verify")
		}
	})
}

func TestCodexRoundThirtyThreeHardeningMux(t *testing.T) {
	t.Run("resolve-host-transport-bakes-dynamic-env-s", func(t *testing.T) {
		h := config.Host{Name: "podbox", Transport: "env -S 'KUBECONFIG=${KCFG} kubectl exec -it pod --'", RawArgv: true}
		t.Setenv("KCFG", "/etc/kube-a.yaml")
		fields, ep, ok := ResolveHostTransport(h, "")
		if !ok {
			t.Fatal("expected ResolveHostTransport to succeed")
		}
		want := []string{"env", "KUBECONFIG=/etc/kube-a.yaml", "kubectl", "exec", "-it", "pod", "--"}
		if !slices.Equal(fields, want) {
			t.Fatalf("expected resolved fields %q, got %q", want, fields)
		}
		if wantEP := RemoteEndpointTag(h); ep != wantEP {
			t.Fatalf("expected endpoint %q, got %q", wantEP, ep)
		}
	})

	t.Run("session-pane-rejects-unverified-remote-tag-after-repoint", func(t *testing.T) {
		panes := []Pane{
			{ID: "%5", Locator: "work:1.0", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: "ep-a"},
		}
		if p, ok := SessionPane(panes, "podbox/rem-1"); ok {
			t.Fatalf("expected unverified remote tag pane not to match SessionPane, got %+v", p)
		}
		panes[0].SessionID = "podbox/rem-1"
		if p, ok := SessionPane(panes, "podbox/rem-1"); !ok || p.ID != "%5" {
			t.Fatalf("expected verified remote pane to match SessionPane, got pane=%+v ok=%v", p, ok)
		}
	})

	t.Run("herdr-desktop-endpoint-pin-and-open-with-endpoint", func(t *testing.T) {
		if _, ok := any(desktop{}).(EndpointOpener); !ok {
			t.Fatal("expected desktop to implement EndpointOpener")
		}
		if _, ok := any(&probedDesktop{}).(EndpointOpener); !ok {
			t.Fatal("expected probedDesktop to implement EndpointOpener")
		}
		hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(hostA)
		epB := RemoteEndpointTag(hostB)
		var term desktopTerminal
		rawJSON := `{"address":"t1a","state":"live","labels":{"ax.session":"podbox/rem-1","ax.endpoint":"` + epA + `","ax.foreground":"801"},"foreground":{"name":"kubectl","pid":801,"argv":["kubectl","exec","-it","pod","--","ax","attach","rem-1"]}}`
		if err := json.Unmarshal([]byte(rawJSON), &term); err != nil {
			t.Fatal(err)
		}
		loc := Location{Instance: "core-1", SessionID: "sp1", WindowID: "tb1"}
		pUnderB := term.paneWithHosts(loc, map[string]bool{"claude": true}, []config.Host{hostB})
		if pUnderB.SessionID != "" || pUnderB.foreignTag != "podbox/rem-1" {
			t.Fatalf("expected Desktop cluster-A terminal under cluster-B config to clear SessionID and set foreignTag, got %+v", pUnderB)
		}
		invB := Inventory{Panes: []Pane{pUnderB}}
		if _, ok := liveSessionPaneForEndpointHosts(invB, "podbox/rem-1", epB, false, []config.Host{hostB}); ok {
			t.Fatal("expected cluster-A Desktop terminal not to satisfy cluster-B open")
		}
		pUnderA := term.paneWithHosts(loc, map[string]bool{"claude": true}, []config.Host{hostA})
		if pUnderA.SessionID != "podbox/rem-1" {
			t.Fatalf("expected Desktop cluster-A terminal under cluster-A config to verify, got %+v", pUnderA)
		}
	})

	t.Run("dir-b-refresh-preserves-dir-a-live-restore-record", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		dirA := t.TempDir()
		dirB := t.TempDir()
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTagInDir(relHost, dirA)
		scope := "tmux:/tmp/r33-dirb.sock"
		loc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%5", Endpoint: epA, Cwd: dirA}, "podbox/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		if err := os.Chdir(dirB); err != nil {
			t.Fatal(err)
		}
		pLive := Pane{Location: loc, ID: "%5", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epA, Cwd: dirA}
		spec, _, envUnv := prepareTmuxForegroundWithSpecForConfig(&pLive, map[string]bool{"claude": true}, nil, []config.Host{relHost})
		if envUnv || spec.line != "" || pLive.SessionID != "" || pLive.foreignTag != "podbox/rem-1" {
			t.Fatalf("expected dirB refresh on dirA pane to mark foreignTag without blocking dirB, pane=%+v spec=%+v envUnv=%v", pLive, spec, envUnv)
		}
		invB := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes:    []Pane{pLive},
		}
		got, err := RememberLocations(invB)
		if err != nil {
			t.Fatalf("RememberLocations: %v", err)
		}
		if panes := got[loc.Key()].Panes; len(panes) != 1 || panes[0].SessionID != "podbox/rem-1" || panes[0].Endpoint != epA {
			t.Fatalf("expected dirB refresh to preserve dirA saved PaneRecord and endpoint pin, got %+v", panes)
		}
	})

	t.Run("moved-unverified-bsd-pane-survives-join-pane-refresh", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		scope := "tmux:/tmp/r33-move.sock"
		w1 := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "src"}
		w2 := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}

		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: w1, ID: "%5", PaneIndex: 0, Endpoint: "ep-ssh-1", Cwd: "/tmp"}, "peer/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		movedInv := Inventory{
			Scope:    scope,
			Complete: true,
			Windows: map[string]LocationRecord{
				w1.Key(): {Location: w1, WindowIndex: 1},
				w2.Key(): {Location: w2, WindowIndex: 2},
			},
			Panes: []Pane{
				{Location: w1, ID: "%1", PaneIndex: 0, Cmd: "zsh"},
				{Location: w2, ID: "%5", PaneIndex: 1, Cmd: "ssh", Tag: "peer/rem-1", Endpoint: "ep-ssh-1", paneUnverified: true},
			},
			unverifiedTags: map[string]bool{"peer/rem-1": true},
		}
		got, err := RememberLocations(movedInv)
		if err != nil {
			t.Fatalf("RememberLocations moved unverified pane: %v", err)
		}
		if len(got[w1.Key()].Panes) != 0 {
			t.Fatalf("expected source window @1 to clear moved pane, got %+v", got[w1.Key()].Panes)
		}
		if panes := got[w2.Key()].Panes; len(panes) != 1 || panes[0].PaneID != "%5" || panes[0].PaneIndex != 1 || panes[0].SessionID != "peer/rem-1" || panes[0].Endpoint != "ep-ssh-1" {
			t.Fatalf("expected destination window @2 to inherit moved unverified pane record, got %+v", panes)
		}
	})

	t.Run("herdr-legacy-wrapper-unverified-persists-across-refresh", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		scope := "herdr:/tmp/r33-legacy-wrap.sock"
		loc := Location{Instance: "/tmp/r33-legacy-wrap.sock", SessionID: "ws1", Session: "work", WindowID: "t1", Window: "k8s"}
		relHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		legacyEP := legacyRemoteEndpointTag(relHost)

		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "p1", Endpoint: legacyEP, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		refresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes: []Pane{{
				Location:       loc,
				ID:             "p1",
				Cmd:            "sh",
				Start:          `'/bin/sh' '-c' 'exec env KUBECONFIG=./config kubectl exec -it pod -- ax attach rem-1' '` + restoreWrapperMarker("podbox/rem-1") + `'`,
				Endpoint:       legacyEP,
				paneUnverified: true,
			}},
			unverifiedTags: map[string]bool{"podbox/rem-1": true},
		}
		got, err := RememberLocations(refresh)
		if err != nil {
			t.Fatalf("RememberLocations legacy Herdr wrapper: %v", err)
		}
		if panes := got[loc.Key()].Panes; len(panes) != 1 || panes[0].SessionID != "podbox/rem-1" || panes[0].Endpoint != legacyEP {
			t.Fatalf("expected Herdr legacy wrapper with empty Tag to preserve saved PaneRecord, got %+v", panes)
		}
	})

	t.Run("herdr-rejects-missing-argv0-override", func(t *testing.T) {
		oldArgv := processArgvFn
		oldExe := processExePathFn
		t.Cleanup(func() {
			processArgvFn = oldArgv
			processExePathFn = oldExe
		})
		host := config.Host{Name: "podbox", Transport: "env --argv0=cluster-client /opt/a/kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(host)
		processArgvFn = func(int) []string {
			return []string{"/opt/a/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}
		}
		processExePathFn = func(int) string { return "/opt/a/kubectl" }

		raw := herdrPane{
			ID: "p-no-alias",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		info := herdrProcessInfo{
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 980, Name: "kubectl", Argv: []string{"/opt/a/kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		hPane := herdrInventoryPane(raw, info, map[string]bool{"claude": true}, []config.Host{host}, nil)
		if owns, unv := herdrPaneOwnsSessionStatus(hPane, raw, "podbox/rem-1", map[string]bool{"claude": true}, nil, []config.Host{host}, nil); owns || unv {
			t.Fatalf("expected Herdr to reject kubectl missing required --argv0=cluster-client, got owns=%v unv=%v", owns, unv)
		}
		if flattenedRemoteTransportMatchesWithArgv0("/opt/a/kubectl exec -it pod -- ax attach rem-1", []string{"/opt/a/kubectl", "exec", "-it", "pod", "--"}, host, "rem-1", "cluster-client") {
			t.Fatal("expected flattened matcher to reject ordinary binary when argv0Override is required")
		}
	})

	t.Run("gnu-env-s-distinguishes-defined-empty-from-unset", func(t *testing.T) {
		host := config.Host{Name: "podbox", Transport: "/opt/homebrew/bin/genv -S 'kubectl --namespace ${AX_R33_NS} exec -it pod --'", RawArgv: true}
		fields, _, err := host.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_R33_NS", "")
		gotEmpty := UnwrapEnvFields(fields)
		wantEmpty := []string{"kubectl", "--namespace", "", "exec", "-it", "pod", "--"}
		if !slices.Equal(gotEmpty, wantEmpty) {
			t.Fatalf("expected GNU genv defined-empty ${AX_R33_NS} to keep empty arg %q, got %q", wantEmpty, gotEmpty)
		}
		epEmpty := RemoteEndpointTag(host)

		if err := os.Unsetenv("AX_R33_NS"); err != nil {
			t.Fatal(err)
		}
		gotUnset := UnwrapEnvFields(fields)
		wantUnset := []string{"kubectl", "--namespace", "exec", "-it", "pod", "--"}
		if !slices.Equal(gotUnset, wantUnset) {
			t.Fatalf("expected unset ${AX_R33_NS} to drop empty arg %q, got %q", wantUnset, gotUnset)
		}
		epUnset := RemoteEndpointTag(host)
		if epEmpty == epUnset {
			t.Fatalf("expected defined-empty vs unset ${AX_R33_NS} to produce distinct endpoint tags, got %q", epEmpty)
		}
	})

	t.Run("pwsh-attach-splits-unicode-whitespace-and-rejects-line-breaks", func(t *testing.T) {
		pwshHost := config.Host{Name: "win", Transport: "ssh -t win", Shell: "pwsh"}
		for _, bad := range []string{
			"ax attach rem-1 --args=foo\u00A0--host\u00A0other",
			"ax attach rem-1 --args=foo\u2003--host\u2003other",
			"ax attach rem-1\u2028other",
			"ax attach rem-1\u2029other",
			"ax attach rem-1\u0085other",
		} {
			if RemoteAttachTailMatches([]string{bad}, pwshHost, "rem-1") {
				t.Fatalf("expected pwsh attach validation to reject %q", bad)
			}
		}
	})

	t.Run("gnu-env-s-single-quote-escapes-and-failed-split-unverified", func(t *testing.T) {
		hQuote := config.Host{Name: "podbox", Transport: `env -S "kubectl --context='it\\'s' --user='a\\\\b' exec -it pod --"`, RawArgv: true}
		fieldsQ, _, err := hQuote.TransportFields(true)
		if err != nil {
			t.Fatal(err)
		}
		wantQ := []string{"kubectl", "--context=it's", `--user=a\b`, "exec", "-it", "pod", "--"}
		if gotQ := UnwrapEnvFields(fieldsQ); !slices.Equal(gotQ, wantQ) {
			t.Fatalf("expected GNU env -S single-quote escapes to parse %q, got %q", wantQ, gotQ)
		}

		hBad := config.Host{Name: "podbox", Transport: "env -S 'kubectl --context=$BAD exec -it pod --'", RawArgv: true}
		epBad := RemoteEndpointTag(hBad)
		ps := []Pane{{ID: "%1", Cmd: "kubectl", Tag: "podbox/rem-1", Endpoint: epBad}}
		unvTmux, _ := inspectTmuxForegroundBatchStatusForConfig(ps, []string{"/dev/ttys999"}, map[string]bool{"claude": true}, nil, []config.Host{hBad})
		if !unvTmux["podbox/rem-1"] || !ps[0].paneUnverified {
			t.Fatalf("expected failed env -S split with matching pin to stay unverified on tmux, unv=%+v pane=%+v", unvTmux, ps[0])
		}
		hPane := Pane{ID: "p1", PID: 990, Cmd: "kubectl", Endpoint: epBad, Start: "kubectl exec -it pod -- ax attach rem-1"}
		if matched, unv := herdrPaneMatchesRemoteTransportStatus(hPane, "podbox/rem-1", "podbox/rem-1", []config.Host{hBad}); matched || !unv {
			t.Fatalf("expected failed env -S split with matching pin to fail closed as unverified on Herdr, got matched=%v unv=%v", matched, unv)
		}
	})
}

func TestCodexRoundThirtyFourHardeningMux(t *testing.T) {
	t.Run("platform-env-s-empty-var-and-genv-endpoint-pinning", func(t *testing.T) {
		t.Setenv("AX_R34_OPT", "")
		sshEnv := config.Host{Name: "box", Transport: "/usr/bin/env -S 'ssh -t ${AX_R34_OPT} box'"}
		fields, _, ok := ResolveHostTransport(sshEnv, "")
		if !ok {
			t.Fatal("expected ResolveHostTransport to succeed for /usr/bin/env -S")
		}
		if runtime.GOOS == "linux" {
			want := []string{"/usr/bin/env", "ssh", "-t", "", "box"}
			if !slices.Equal(fields, want) {
				t.Fatalf("expected Linux env -S to keep defined-empty arg %q, got %q", want, fields)
			}
		} else {
			want := []string{"/usr/bin/env", "ssh", "-t", "box"}
			if !slices.Equal(fields, want) {
				t.Fatalf("expected BSD/macOS env -S to drop defined-empty arg %q, got %q", want, fields)
			}
		}

		genvHost := config.Host{Name: "podbox", Transport: "/opt/homebrew/bin/genv -S 'kubectl --context=${AX_R34_CTX} exec -it pod --'", RawArgv: true}
		if !HostTransportUsesDynamicEnv(genvHost) {
			t.Fatal("expected /opt/homebrew/bin/genv -S to report HostTransportUsesDynamicEnv=true")
		}
		t.Setenv("AX_R34_CTX", "cluster-a")
		fieldsA, epA, okA := ResolveHostTransport(genvHost, "")
		t.Setenv("AX_R34_CTX", "cluster-b")
		fieldsB, epB, okB := ResolveHostTransport(genvHost, "")
		if !okA || !okB || epA == epB {
			t.Fatalf("expected genv -S to produce distinct resolved endpoints across CTX changes, okA=%v okB=%v epA=%q epB=%q", okA, okB, epA, epB)
		}
		if !slices.Equal(fieldsA, []string{"/opt/homebrew/bin/genv", "kubectl", "--context=cluster-a", "exec", "-it", "pod", "--"}) ||
			!slices.Equal(fieldsB, []string{"/opt/homebrew/bin/genv", "kubectl", "--context=cluster-b", "exec", "-it", "pod", "--"}) {
			t.Fatalf("unexpected genv resolved fields: A=%q B=%q", fieldsA, fieldsB)
		}
	})

	t.Run("absent-host-vim-and-zellij-remote-tag-do-not-become-session-id", func(t *testing.T) {
		pTmux := Pane{ID: "%9", Locator: "work:1.0", Cmd: "vim", Start: "vim README.md", Tag: "removed/rem-1", Endpoint: "ep-old", SessionID: "removed/rem-1"}
		prepareTmuxForegroundWithSpecForConfig(&pTmux, map[string]bool{"claude": true}, nil, nil)
		if pTmux.SessionID != "" || pTmux.foreignTag != "" {
			t.Fatalf("expected absent-host vim pane to clear SessionID and leave foreignTag empty, got %+v", pTmux)
		}
		if _, ok := SessionPane([]Pane{pTmux}, "removed/rem-1"); ok {
			t.Fatal("expected absent-host vim pane not to match SessionPane")
		}

		zInv := Inventory{Windows: map[string]LocationRecord{}}
		zLoc := Location{SessionID: "dev", Session: "dev", WindowID: "1", Window: "main"}
		zInv.add(zLoc, "")
		zInv.Finalize([]Pane{{Location: zLoc, ID: "dev/terminal_7", Locator: "dev:main.7", Tag: "podbox/rem-1", Cmd: "vim", Start: "vim README.md"}}, map[string]bool{"claude": true}, nil)
		if zInv.Panes[0].SessionID != "" {
			t.Fatalf("expected Zellij remote tag on vim not to promote SessionID, got %+v", zInv.Panes[0])
		}
		if _, ok := SessionPane(zInv.Panes, "podbox/rem-1"); ok {
			t.Fatal("expected Zellij stale remote tag pane not to match SessionPane")
		}
	})

	t.Run("herdr-exited-remote-vim-under-same-host-not-retained", func(t *testing.T) {
		host := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		ep := RemoteEndpointTag(host)
		vimPane := Pane{ID: "p1", PID: 991, Cmd: "vim", Start: "'vim' 'notes.md'", Endpoint: ep}
		if paneLooksLikeForeignRemoteAttach(vimPane, "podbox/rem-1", []config.Host{host}) {
			t.Fatal("expected vim running under matching host endpoint not to look like a foreign remote attach")
		}
		otherHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
		if paneLooksLikeForeignRemoteAttach(vimPane, "podbox/rem-1", []config.Host{otherHost}) {
			t.Fatal("expected vim running without attach args/binary not to look like a foreign remote attach even under repointed host")
		}
		realForeign := Pane{ID: "p2", PID: 992, Cmd: "kubectl", Start: "'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'", Endpoint: ep}
		if !paneLooksLikeForeignRemoteAttach(realForeign, "podbox/rem-1", []config.Host{otherHost}) {
			t.Fatal("expected live cluster-A attach running under cluster-B config to be recognized as foreign remote attach")
		}
	})

	t.Run("two-endpoints-same-session-key-and-same-window-renumbering", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		scope := "tmux:/tmp/r34-dual.sock"
		loc := Location{Instance: "100:4", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		now := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)

		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%5", PaneIndex: 1, Endpoint: "ep-a", Cwd: "/tmp/a"}, "podbox/rem-1", "ssh", false, now)
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%6", PaneIndex: 2, Endpoint: "ep-b", Cwd: "/tmp/b"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		refresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes: []Pane{
				{Location: loc, ID: "%5", PaneIndex: 0, Cmd: "kubectl", Tag: "podbox/rem-1", foreignTag: "podbox/rem-1", Endpoint: "ep-a", Cwd: "/tmp/a"},
				{Location: loc, ID: "%6", PaneIndex: 1, Cmd: "kubectl", Tag: "podbox/rem-1", SessionID: "podbox/rem-1", Endpoint: "ep-b", Cwd: "/tmp/b"},
			},
		}
		refresh.RecordPaneBinding(refresh.Panes[1], "podbox/rem-1", "ssh", false, now.Add(time.Minute))
		got, err := RememberLocations(refresh)
		if err != nil {
			t.Fatalf("RememberLocations dual endpoints: %v", err)
		}
		panes := got[loc.Key()].Panes
		if len(panes) != 2 {
			t.Fatalf("expected both distinct-endpoint pane records to survive refresh, got %+v", panes)
		}
		foundA, foundB := false, false
		for _, pr := range panes {
			if pr.PaneID == "%5" && pr.Endpoint == "ep-a" && pr.PaneIndex == 0 {
				foundA = true
			}
			if pr.PaneID == "%6" && pr.Endpoint == "ep-b" && pr.PaneIndex == 1 {
				foundB = true
			}
		}
		if !foundA || !foundB {
			t.Fatalf("expected renumbered %%5(idx=0,ep-a) and %%6(idx=1,ep-b), got %+v", panes)
		}
	})

	t.Run("desktop-index-panes-preserves-verified-bindings-and-endpoints", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		scope := "herdr-app:core-r34"
		loc1 := Location{Instance: "core-r34", SessionID: "sp1", Session: "Agents", WindowID: "tb1", Window: "one"}
		inv := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		inv.add(loc1, "")
		inv.indexPanes([]Pane{
			{Location: loc1, ID: "t1a", PaneIndex: 0, SessionID: "podbox/rem-1", Endpoint: "ep-a", Agent: "ssh", Cwd: "/tmp"},
		})
		got, err := RememberLocations(inv)
		if err != nil {
			t.Fatalf("RememberLocations Desktop indexPanes: %v", err)
		}
		if panes := got[loc1.Key()].Panes; len(panes) != 1 || panes[0].PaneID != "t1a" || panes[0].SessionID != "podbox/rem-1" || panes[0].Endpoint != "ep-a" {
			t.Fatalf("expected Desktop indexPanes to persist verified pane binding and endpoint pin, got %+v", panes)
		}
	})
}

func TestCodexRoundThirtyFiveHardeningMux(t *testing.T) {
	t.Run("desktop-relocate-rejects-stale-remote-label-running-vim", func(t *testing.T) {
		snap := desktopSnapshot{
			Inventory: Inventory{
				Panes: []Pane{{ID: "t1a", Cmd: "vim", Tag: "podbox/rem-1", Endpoint: "ep-a"}},
			},
			terminals: map[string]desktopTerminal{
				"t1a": {
					Address: "t1a",
					State:   "live",
					Labels:  map[string]string{desktopAgent: "podbox/rem-1", desktopEndpoint: "ep-a", desktopPID: "501"},
					Foreground: &struct {
						PID       int
						Name, Cwd string
						Argv      []string
					}{PID: 502, Name: "vim", Argv: []string{"vim", "notes.md"}},
				},
			},
		}
		src := Location{Instance: "core-1", SessionID: "sp1", WindowID: "tb1"}
		dst := Location{Instance: "core-1", SessionID: "sp2", WindowID: "tb2"}
		err := (desktop{}).relocate(snap, "t1a", src, dst, AgentPlacement{Agent: "podbox/rem-1", Pane: "t1a", Endpoint: "ep-a"}, map[string]string{}, nil, "ep-a", false)
		if err == nil {
			t.Fatal("expected desktop.relocate to reject stale remote terminal now running vim")
		}
	})

	t.Run("stale-tag-vim-not-retained-and-vim-transcript-filename-not-foreign-attach", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		hostA := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		hostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTag(hostA)

		vimTranscript := Pane{ID: "%5", Cmd: "vim", Start: "'vim' '/tmp/rem-1.jsonl'", Tag: "podbox/rem-1", Endpoint: epA}
		if paneLooksLikeForeignRemoteAttach(vimTranscript, "podbox/rem-1", []config.Host{hostB}) {
			t.Fatal("expected vim opening a transcript filename containing rem-1 not to match foreign remote attach")
		}

		scope := "tmux:/tmp/r35-vim.sock"
		loc := Location{Instance: "100:5", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%5", Endpoint: epA, Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}

		refresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes:    []Pane{{Location: loc, ID: "%5", Cmd: "vim", Start: "'vim' '/tmp/rem-1.jsonl'", Tag: "podbox/rem-1", Endpoint: epA}},
		}
		got, err := RememberLocations(refresh)
		if err != nil {
			t.Fatalf("RememberLocations stale vim: %v", err)
		}
		if len(got[loc.Key()].Panes) != 0 {
			t.Fatalf("expected stale vim pane with empty foreignTag not to retain exited remote record, got %+v", got[loc.Key()].Panes)
		}
	})

	t.Run("zellij-verifies-matching-remote-transport-and-rejects-stale-vim", func(t *testing.T) {
		sshHost := config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"}
		kHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		kHostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}

		pSSH := Pane{ID: "s/terminal_1", Locator: "s:tab.1", Tag: "devbox/rem-1", Cmd: "ssh", Start: `/bin/sh -c "exec 'ssh' '-t' 'devbox' ''\''ax'\'' '\''attach'\'' '\''rem-1'\'''"`}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(pSSH, pSSH.Cmd, pSSH.Start, "devbox/rem-1", []config.Host{sshHost}); !matched || unv {
			t.Fatalf("expected live Zellij SSH attach pane to match devbox/rem-1, got matched=%v unv=%v", matched, unv)
		}

		pKube := Pane{ID: "s/terminal_2", Locator: "s:tab.2", Tag: "podbox/rem-1", Cmd: "kubectl", Start: `/bin/sh -c "exec 'env' 'KUBECONFIG=/etc/a.yaml' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'"`}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(pKube, pKube.Cmd, pKube.Start, "podbox/rem-1", []config.Host{kHost}); !matched || unv {
			t.Fatalf("expected live Zellij kubectl attach pane to match podbox/rem-1, got matched=%v unv=%v", matched, unv)
		}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(pKube, pKube.Cmd, pKube.Start, "podbox/rem-1", []config.Host{kHostB}); matched || unv {
			t.Fatalf("expected Zellij cluster-A pane not to match repointed cluster-B host, got matched=%v unv=%v", matched, unv)
		}

		pVim := Pane{ID: "s/terminal_3", Locator: "s:tab.3", Tag: "devbox/rem-1", Cmd: "vim", Start: `/bin/sh -c "exec 'ssh' '-t' 'devbox' ''\''ax'\'' '\''attach'\'' '\''rem-1'\'''"`}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(pVim, pVim.Cmd, pVim.Start, "devbox/rem-1", []config.Host{sshHost}); matched || unv {
			t.Fatalf("expected Zellij pane now running vim not to match devbox/rem-1, got matched=%v unv=%v", matched, unv)
		}
	})

	t.Run("bare-env-resolves-gnubin-on-path-for-empty-var-semantics", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		gnuDir := filepath.Join(t.TempDir(), "coreutils", "libexec", "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", gnuDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		t.Setenv("AX_R35_NS", "")
		h := config.Host{Name: "podbox", Transport: "env -S 'kubectl --namespace ${AX_R35_NS} exec -it pod --'", RawArgv: true}
		fields, _, ok := ResolveHostTransport(h, "")
		if !ok {
			t.Fatal("expected ResolveHostTransport to succeed with gnubin env on PATH")
		}
		want := []string{"env", "kubectl", "--namespace", "", "exec", "-it", "pod", "--"}
		if !slices.Equal(fields, want) {
			t.Fatalf("expected bare env resolved via gnubin PATH to preserve defined-empty arg %q, got %q", want, fields)
		}
	})

	t.Run("scrollback-rejects-genv-and-env-help-flags", func(t *testing.T) {
		for _, line := range []string{
			"genv --help codex resume 019ff8ea-876e-7941-8aa3-1316b0cd0017",
			"env --help codex resume 019ff8ea-876e-7941-8aa3-1316b0cd0017",
			"env --version codex resume 019ff8ea-876e-7941-8aa3-1316b0cd0017",
		} {
			cmds, _, _, err := shell.ScrollbackResumeCommands(line)
			if err == nil && len(cmds) > 0 {
				t.Fatalf("expected %q not to emit scrollback resume commands, got %q", line, cmds)
			}
		}
	})
}

func TestCodexRoundThirtySixHardeningMux(t *testing.T) {
	t.Run("ssh-multi-arg-foreign-attach-preserved-and-kubectl-pod-attach-rejected", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		hostA := config.Host{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}
		hostB := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		epA := RemoteEndpointTag(hostA)

		sshStart := `'ssh' '-t' 'host-a' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`
		if !paneLooksLikeForeignRemoteAttach(Pane{ID: "%1", Cmd: "ssh", Start: sshStart, Tag: "devbox/rem-1", Endpoint: epA}, "devbox/rem-1", []config.Host{hostB}) {
			t.Fatalf("expected multi-arg SSH attach %q to match foreign remote attach", sshStart)
		}
		pwshStart := `'ssh' '-t' 'host-a' '& '\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`
		if !paneLooksLikeForeignRemoteAttach(Pane{ID: "%2", Cmd: "ssh", Start: pwshStart, Tag: "devbox/rem-1", Endpoint: epA}, "devbox/rem-1", []config.Host{hostB}) {
			t.Fatalf("expected multi-arg pwsh SSH attach %q to match foreign remote attach", pwshStart)
		}
		if paneLooksLikeForeignRemoteAttach(Pane{ID: "%3", Cmd: "kubectl", Start: `'kubectl' '-n' 'team' 'attach' 'pod-a'`, Tag: "devbox/pod-a", Endpoint: epA}, "devbox/pod-a", []config.Host{hostB}) {
			t.Fatal("expected kubectl -n team attach pod-a not to match foreign remote attach")
		}
		if paneLooksLikeForeignRemoteAttach(Pane{ID: "%4", Cmd: "kubectl", Start: `'kubectl' '-n' 'ax' 'attach' 'pod-a'`, Tag: "devbox/pod-a", Endpoint: epA}, "devbox/pod-a", []config.Host{hostB}) {
			t.Fatal("expected kubectl -n ax attach pod-a not to match foreign remote attach")
		}
		if paneLooksLikeForeignRemoteAttach(Pane{ID: "%5", Cmd: "ssh", Start: `'ssh' 'host-a' 'echo' ''\''ax'\'' '\''attach'\'' '\''rem-1'\'''`, Tag: "devbox/rem-1", Endpoint: epA}, "devbox/rem-1", []config.Host{hostB}) {
			t.Fatal("expected ssh echo wrapper not to match foreign remote attach")
		}

		scope := "tmux:/tmp/r36-ssh-retain.sock"
		loc := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "ssh"}
		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: loc, ID: "%1", Endpoint: epA, Cwd: "/tmp"}, "devbox/rem-1", "ssh", false, time.Now().UTC())
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}
		refresh := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{loc.Key(): {Location: loc, WindowIndex: 1}},
			Panes:    []Pane{{Location: loc, ID: "%1", Cmd: "ssh", Start: sshStart, Tag: "devbox/rem-1", foreignTag: "devbox/rem-1", Endpoint: epA}},
		}
		got, err := RememberLocations(refresh)
		if err != nil {
			t.Fatalf("RememberLocations ssh foreign retain: %v", err)
		}
		if len(got[loc.Key()].Panes) != 1 || got[loc.Key()].Panes[0].Endpoint != epA {
			t.Fatalf("expected complete refresh to retain live SSH endpoint-A pin, got %+v", got[loc.Key()].Panes)
		}
	})

	t.Run("zellij-sh-c-launch-matches-and-diverged-pane-command-rejected", func(t *testing.T) {
		sshHost := config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"}
		kHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		realStart := `/bin/sh -c 'ssh' '-t' 'devbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`

		if matched, unv, bin := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_1", Tag: "devbox/rem-1"}, "", realStart, "devbox/rem-1", []config.Host{sshHost}); !matched || unv || bin != "ssh" {
			t.Fatalf("expected Zellij empty pane_command with /bin/sh -c launch to match, got matched=%v unv=%v bin=%q", matched, unv, bin)
		}
		if matched, unv, bin := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_1", Tag: "devbox/rem-1", Cmd: "sh"}, "/bin/sh", realStart, "devbox/rem-1", []config.Host{sshHost}); !matched || unv || bin != "ssh" {
			t.Fatalf("expected Zellij sh pane_command with /bin/sh -c launch to match, got matched=%v unv=%v bin=%q", matched, unv, bin)
		}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_1", Tag: "devbox/rem-1", Cmd: "sh"}, "/bin/sh", `'ssh' '-t' 'devbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`, "devbox/rem-1", []config.Host{sshHost}); matched || unv {
			t.Fatalf("expected idle sh without /bin/sh -c launch not to match, got matched=%v unv=%v", matched, unv)
		}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_2", Tag: "podbox/rem-1", Cmd: "kubectl"}, "kubectl logs pod", `/bin/sh -c 'env' 'KUBECONFIG=/etc/a.yaml' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'`, "podbox/rem-1", []config.Host{kHost}); matched || unv {
			t.Fatalf("expected Zellij pane running kubectl logs not to match attach rem-1, got matched=%v unv=%v", matched, unv)
		}
		if matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_3", Tag: "devbox/rem-1", Cmd: "ssh"}, `'ssh' '-t' 'devbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-2'\'''`, realStart, "devbox/rem-1", []config.Host{sshHost}); matched || unv {
			t.Fatalf("expected Zellij pane running ssh attach rem-2 not to match rem-1, got matched=%v unv=%v", matched, unv)
		}
		if matched, unv, bin := zellijPaneMatchesRemoteTransportStatus(Pane{ID: "s/terminal_4", Tag: "podbox/rem-1", Cmd: "kubectl"}, `'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'`, `/bin/sh -c 'env' 'KUBECONFIG=/etc/a.yaml' 'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'`, "podbox/rem-1", []config.Host{kHost}); !matched || unv || bin != "kubectl" {
			t.Fatalf("expected Zellij pane with matching foreground kubectl and env start to match, got matched=%v unv=%v bin=%q", matched, unv, bin)
		}
	})

	t.Run("desktop-place-fails-when-attach-exits-during-park", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r36-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		parkedFlag := filepath.Join(root, "parked")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		layoutBefore := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[{"pane":"p1","terminal":"t1a"}]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		layoutParked := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = terminal.park ]; then\n  touch " + shell.QuotePosix(parkedFlag) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  if [ -f " + shell.QuotePosix(parkedFlag) + " ]; then\n    printf '%s' " + shell.QuotePosix(layoutParked) + "\n  else\n    printf '%s' " + shell.QuotePosix(layoutBefore) + "\n  fi\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}

		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var mu sync.Mutex
		var appliedDstAgent bool
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r36"}}
					case "terminal.list":
						_, isParked := os.Stat(parkedFlag)
						if isParked == nil {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t1a",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{},
								"foreground": map[string]any{"pid": 502, "name": "zsh", "cwd": "/tmp", "argv": []string{"-zsh"}},
							}}}
						} else {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t1a",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1", desktopAgent: "devbox/rem-1", desktopEndpoint: ep, desktopPID: "501"},
								"foreground": map[string]any{"pid": 501, "name": "ssh", "cwd": "/tmp", "argv": []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}},
							}}}
						}
					case "terminal.label":
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							if lbls[desktopAgent] == "devbox/rem-1" && lbls["herdr.tab"] == "tb2" {
								mu.Lock()
								appliedDstAgent = true
								mu.Unlock()
							}
							if lbls["herdr.tab"] == "tb1" {
								_ = os.Remove(parkedFlag)
							}
						}
						res = map[string]any{}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		dst := Location{Instance: "core-r36", SessionID: "sp2", Session: "two", WindowID: "tb2", Window: "dst"}
		if _, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "t1a", Endpoint: ep}); err == nil {
			t.Fatal("expected PlaceAgent move to fail when remote attach exits to shell during terminal.park")
		}
		mu.Lock()
		badLabel := appliedDstAgent
		mu.Unlock()
		if badLabel {
			t.Fatal("expected relocate not to reapply stale ax.session label onto dst after attach exited during park")
		}
		recs, err := EditLocationHistory("herdr-app:core-r36", nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs[dst.Key()].Panes) != 0 {
			t.Fatalf("expected no dst pane binding persisted after failed move, got %+v", recs[dst.Key()].Panes)
		}
	})

	t.Run("nested-env-after-ignore-or-unset-path-uses-default-system-env", func(t *testing.T) {
		if runtime.GOOS == "linux" || runtime.GOOS == "windows" {
			t.Skip("BSD vs GNU env -S empty-arg difference applies on macOS/BSD")
		}
		gnuDir := filepath.Join(t.TempDir(), "coreutils", "libexec", "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", gnuDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		for _, tr := range []string{
			"/usr/bin/env -i OPT= env -S 'kubectl ${OPT} exec -it pod --'",
			"env -i OPT= env -S 'kubectl ${OPT} exec -it pod --'",
			"env -u PATH OPT= env -S 'kubectl ${OPT} exec -it pod --'",
		} {
			h := config.Host{Name: "podbox", Transport: tr, RawArgv: true}
			fields, _, ok := ResolveHostTransport(h, "")
			if !ok {
				t.Fatalf("ResolveHostTransport(%q) failed", tr)
			}
			for _, f := range fields {
				if f == "" {
					t.Fatalf("expected nested env without PATH (%q) to use BSD semantics and drop empty arg, got %q", tr, fields)
				}
			}
		}
	})

	t.Run("scrollback-genv-null-rejected-and-split-string-opaque", func(t *testing.T) {
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		for _, line := range []string{
			"genv -0 codex resume " + uuid,
			"genv --null codex resume " + uuid,
			"genv -i0 codex resume " + uuid,
		} {
			cmds, _, opaque, err := shell.ScrollbackResumeCommands(line)
			if err != nil || len(cmds) != 0 || opaque {
				t.Fatalf("expected %q to yield no commands and not opaque, got cmds=%q opaque=%v err=%v", line, cmds, opaque, err)
			}
		}
		for _, line := range []string{
			"genv -S 'codex resume " + uuid + "'",
			"env --split-string='codex resume " + uuid + "'",
			"exec genv -iS 'codex resume " + uuid + "'",
		} {
			_, _, opaque, err := shell.ScrollbackResumeCommands(line)
			if err != nil || !opaque {
				t.Fatalf("expected %q to set opaque=true, got opaque=%v err=%v", line, opaque, err)
			}
		}
	})
}

func TestCodexRoundThirtySevenHardeningMux(t *testing.T) {
	t.Run("zellij-env-wrapped-transport-empty-start-marks-unverified", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true}
		matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(
			Pane{ID: "s/terminal_1", Tag: "podbox/rem-1", Cmd: "kubectl"},
			`'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'`,
			"",
			"podbox/rem-1",
			[]config.Host{kHost},
		)
		if matched || !unv {
			t.Fatalf("expected missing terminal_command with matching env-wrapped foreground command to mark unverified, got matched=%v unv=%v", matched, unv)
		}
	})

	t.Run("unverified-pi-session-error-guard", func(t *testing.T) {
		inv := Inventory{unverifiedPi: true}
		if err := inv.UnverifiedSessionError("sess-b", "pi", nil); err == nil {
			t.Fatal("expected UnverifiedSessionError to block pi session when unverifiedPi is true")
		}
		if err := inv.UnverifiedSessionError("sess-b", "claude", nil); err != nil {
			t.Fatalf("expected non-pi session unaffected by unverifiedPi, got %v", err)
		}
	})

	t.Run("pane-endpoint-upgrade-clears-legacy-empty-agent-endpoint", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "tmux:/tmp/r37-upgrade-ep.sock"
		loc := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "k8s"}
		now := time.Now().UTC()

		seed1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed1.RecordPaneBinding(Pane{Location: loc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(seed1); err != nil {
			t.Fatal(err)
		}
		seed2 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed2.RecordPaneBinding(Pane{Location: loc, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "ep-a", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Second))
		recs, err := RememberLocations(seed2)
		if err != nil {
			t.Fatal(err)
		}
		eps := recs[loc.Key()].AgentEndpoints["podbox/rem-1"]
		if !slices.Equal(eps, []string{"ep-a"}) {
			t.Fatalf("expected upgraded pane to replace empty AgentEndpoints entry with [ep-a], got %q", eps)
		}
	})

	t.Run("foreign-attach-parses-ssh-post-dest-port-and-rejects-kubectl-vim", func(t *testing.T) {
		hostB := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		kHostB := config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --", RawArgv: true}

		if !startHasForeignRemoteAttach(`'ssh' 'host-a' '-p' '2222' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`, "ssh", "rem-1", []config.Host{hostB}, "devbox") {
			t.Fatal("expected ssh host -p 2222 ax attach rem-1 to match foreign remote attach")
		}
		if startHasForeignRemoteAttach(`'kubectl' 'exec' 'pod' '--' 'vim' 'ax' 'attach' 'rem-1'`, "kubectl", "rem-1", []config.Host{kHostB}, "podbox") {
			t.Fatal("expected kubectl exec pod -- vim ax attach rem-1 to be rejected")
		}
		if startHasForeignRemoteAttach(`'kubectl' 'exec' 'pod' 'vim' 'ax' 'attach' 'rem-1'`, "kubectl", "rem-1", []config.Host{kHostB}, "podbox") {
			t.Fatal("expected kubectl exec pod vim ax attach rem-1 to be rejected")
		}
		if startHasForeignRemoteAttach(`'docker' 'exec' '-it' 'c' 'vim' 'ax' 'attach' 'rem-1'`, "docker", "rem-1", []config.Host{kHostB}, "podbox") {
			t.Fatal("expected docker exec -it c vim ax attach rem-1 to be rejected")
		}
		if !startHasForeignRemoteAttach(`'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'`, "kubectl", "rem-1", []config.Host{kHostB}, "podbox") {
			t.Fatal("expected kubectl exec -it pod -- ax attach rem-1 to match")
		}
	})

	t.Run("desktop-launch-fails-when-attach-exits-during-tab-rename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r37-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		renamedFlag := filepath.Join(root, "renamed")
		launchedTabFile := filepath.Join(root, "tab")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = tab.rename ]; then\n  touch " + shell.QuotePosix(renamedFlag) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  if [ -f " + shell.QuotePosix(launchedTabFile) + " ]; then\n    tabid=$(cat " + shell.QuotePosix(launchedTabFile) + ")\n    tname=\"\"\n    if [ -f " + shell.QuotePosix(renamedFlag) + " ]; then tname=\"dev\"; fi\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[{\"id\":\"%s\",\"name\":\"%s\",\"terminals\":[{\"pane\":\"p1\",\"terminal\":\"t9a\"}]}]}]}' \"$tabid\" \"$tname\"\n  else\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[]}]}'\n  fi\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var mu sync.Mutex
		var tabID string
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r37"}}
					case "terminal.run":
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							if tid, ok := lbls["herdr.tab"].(string); ok {
								mu.Lock()
								tabID = tid
								mu.Unlock()
								_ = os.WriteFile(launchedTabFile, []byte(tid), 0o600)
							}
						}
						res = map[string]any{"address": "t9a", "state": "live"}
					case "terminal.list":
						mu.Lock()
						tid := tabID
						mu.Unlock()
						if tid == "" {
							res = map[string]any{"terminals": []any{}}
						} else if _, err := os.Stat(renamedFlag); err == nil {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9a",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid},
								"foreground": map[string]any{"pid": 602, "name": "zsh", "cwd": "/tmp", "argv": []string{"-zsh"}},
							}}}
						} else {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9a",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: ep, desktopPID: "601"},
								"foreground": map[string]any{"pid": 601, "name": "ssh", "cwd": "/tmp", "argv": []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}},
							}}}
						}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		dst := Location{Instance: "core-r37", SessionID: "sp1", Session: "work"}
		if _, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Title: "dev", Command: "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Endpoint: ep}); err == nil {
			t.Fatal("expected PlaceAgent launch to fail when attach exits to fallback shell during tab.rename")
		}
		recs, err := EditLocationHistory("herdr-app:core-r37", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range recs {
			if len(rec.Panes) > 0 {
				t.Fatalf("expected no pane binding persisted after failed launch during rename, got %+v", rec.Panes)
			}
		}
	})

	t.Run("nested-env-chdir-resolves-relative-path-for-inner-env", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		parent := filepath.Join(t.TempDir(), "coreutils", "libexec")
		gnuDir := filepath.Join(parent, "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		h := config.Host{
			Name:      "podbox",
			Transport: "genv -C " + shell.QuotePosix(parent) + " PATH=gnubin OPT= env -S 'kubectl ${OPT} exec -it pod --'",
			RawArgv:   true,
		}
		fields, _, ok := ResolveHostTransport(h, "")
		if !ok {
			t.Fatal("expected ResolveHostTransport with genv -C + relative PATH=gnubin to succeed")
		}
		if !slices.Contains(fields, "") {
			t.Fatalf("expected inner env resolved via -C + relative PATH=gnubin to preserve defined-empty arg, got %q", fields)
		}
	})

	t.Run("scrollback-rejects-bsd-P-on-genv", func(t *testing.T) {
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		for _, line := range []string{
			"genv -P /bin codex resume " + uuid,
			"genv -iP /bin codex resume " + uuid,
		} {
			cmds, _, opaque, err := shell.ScrollbackResumeCommands(line)
			if err != nil || len(cmds) != 0 || opaque {
				t.Fatalf("expected %q to emit no commands and not opaque, got cmds=%q opaque=%v err=%v", line, cmds, opaque, err)
			}
		}
		switch runtime.GOOS {
		case "darwin":
			cmds, _, _, err := shell.ScrollbackResumeCommands("/usr/bin/env -P /bin codex resume " + uuid)
			if err != nil || len(cmds) != 1 || cmds[0][0] != "codex" {
				t.Fatalf("expected BSD /usr/bin/env -P to unwrap codex resume, got cmds=%q err=%v", cmds, err)
			}
		case "linux":
			cmds, _, opaque, err := shell.ScrollbackResumeCommands("env -P /bin codex resume " + uuid)
			if err != nil || len(cmds) != 0 || opaque {
				t.Fatalf("expected Linux GNU env -P to emit no commands, got cmds=%q opaque=%v err=%v", cmds, opaque, err)
			}
		}
	})
}

func TestCodexRoundThirtyEightHardeningMux(t *testing.T) {
	t.Run("zellij-name-only-matching-foreground-with-empty-start-marks-unverified", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "kubectl exec -it pod --", RawArgv: true}
		matched, unv, _ := zellijPaneMatchesRemoteTransportStatus(
			Pane{ID: "s/terminal_1", Tag: "podbox/rem-1", Cmd: "kubectl"},
			"kubectl",
			"",
			"podbox/rem-1",
			[]config.Host{kHost},
		)
		if matched || !unv {
			t.Fatalf("expected name-only matching foreground with empty start to mark unverified, got matched=%v unv=%v", matched, unv)
		}
	})

	t.Run("session-pane-rejects-stale-tag-when-pane-unverified", func(t *testing.T) {
		panes := []Pane{{ID: "%1", Locator: "w:1.0", Cmd: "node", Tag: "pi-a", paneUnverifiedPi: true}}
		if p, ok := SessionPane(panes, "pi-a"); ok {
			t.Fatalf("expected SessionPane not to match stale tag on paneUnverifiedPi pane, got %+v", p)
		}
		inv := Inventory{unverifiedTags: map[string]bool{"pi-a": true}}
		if err := inv.UnverifiedSessionError("pi-a", "pi", nil); err == nil {
			t.Fatal("expected UnverifiedSessionError to reject unverified tag")
		}
	})

	t.Run("cross-target-pane-move-during-endpoint-upgrade-clears-source-wildcard", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "tmux:/tmp/r38-move-upgrade.sock"
		locX := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "x"}
		locY := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "y"}
		now := time.Now().UTC()

		seed1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(seed1); err != nil {
			t.Fatal(err)
		}
		seed2 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed2.RecordPaneBinding(Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "%9", Endpoint: "ep-a", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Second))
		recs, err := RememberLocations(seed2)
		if err != nil {
			t.Fatal(err)
		}
		if eps := recs[locX.Key()].AgentEndpoints["podbox/rem-1"]; !slices.Equal(eps, []string{"ep-a"}) {
			t.Fatalf("expected closed source Target X to clear empty wildcard after pane %%9 upgraded in Target Y, got %q", eps)
		}
	})

	t.Run("foreign-attach-rejects-rawargv-split-and-ssh-dash-N-and-handles-docker-dashdash-and-tool-prefix", func(t *testing.T) {
		kHost := config.Host{Name: "podbox", Transport: "kubectl exec -it pod-b --", RawArgv: true}
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		dHost := config.Host{Name: "cbox", Transport: "docker exec -it c-b", RawArgv: true}
		toolHost := config.Host{Name: "tbox", Transport: "mytool -- target-b", RawArgv: true}
		toolDashHost := config.Host{Name: "tbox2", Transport: "mytool --target b --", RawArgv: true}

		if startHasForeignRemoteAttach(`'kubectl' 'exec' 'pod-a' '--' 'ax' 'attach rem-1'`, "kubectl", "rem-1", []config.Host{kHost}, "podbox") {
			t.Fatal("expected kubectl exec pod -- ax 'attach rem-1' to be rejected")
		}
		if startHasForeignRemoteAttach(`'ssh' '-N' 'host-a' 'ax' 'attach' 'rem-1'`, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
			t.Fatal("expected ssh -N host ax attach rem-1 to be rejected")
		}
		if startHasForeignRemoteAttach(`'docker' 'exec' '-it' 'c-a' '--' 'ax' 'attach' 'rem-1'`, "docker", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected docker exec -it c-a -- ax attach rem-1 to be rejected")
		}
		if startHasForeignRemoteAttach(`'podman' 'exec' '-it' 'c-a' '--' 'ax' 'attach' 'rem-1'`, "podman", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected podman exec -it c-a -- ax attach rem-1 to be rejected")
		}
		if !startHasForeignRemoteAttach(`'nerdctl' 'exec' '-it' 'c-a' '--' 'ax' 'attach' 'rem-1'`, "nerdctl", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected nerdctl exec -it c-a -- ax attach rem-1 to match")
		}
		if !startHasForeignRemoteAttach(`'docker' 'exec' '-it' '--' 'c-a' 'ax' 'attach' 'rem-1'`, "docker", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected docker exec -it -- c-a ax attach rem-1 to match")
		}
		if !startHasForeignRemoteAttach(`'podman' 'exec' '-it' '--' 'c-a' 'ax' 'attach' 'rem-1'`, "podman", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected podman exec -it -- c-a ax attach rem-1 to match")
		}
		if !startHasForeignRemoteAttach(`'nerdctl' 'exec' '-it' '--' 'c-a' 'ax' 'attach' 'rem-1'`, "nerdctl", "rem-1", []config.Host{dHost}, "cbox") {
			t.Fatal("expected nerdctl exec -it -- c-a ax attach rem-1 to match")
		}
		if !startHasForeignRemoteAttach(`'mytool' '--' 'target-a' 'ax' 'attach' 'rem-1'`, "mytool", "rem-1", []config.Host{toolHost}, "tbox") {
			t.Fatal("expected custom tool -- target-a ax attach rem-1 to match after configured prefix")
		}
		if startHasForeignRemoteAttach(`'mytool' '--' 'target-a' 'vim' 'ax' 'attach' 'rem-1'`, "mytool", "rem-1", []config.Host{toolHost}, "tbox") {
			t.Fatal("expected custom tool -- target-a vim ax attach rem-1 to be rejected")
		}
		if !startHasForeignRemoteAttach(`'mytool' '--target' 'a' '--' 'ax' 'attach' 'rem-1'`, "mytool", "rem-1", []config.Host{toolDashHost}, "tbox2") {
			t.Fatal("expected custom tool ending with -- to match after --")
		}
	})

	t.Run("desktop-launch-rejects-hc-label-cleanup-foreground-during-rename", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r38-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		renamedFlag := filepath.Join(root, "renamed")
		launchedTabFile := filepath.Join(root, "tab")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = tab.rename ]; then\n  touch " + shell.QuotePosix(renamedFlag) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  if [ -f " + shell.QuotePosix(launchedTabFile) + " ]; then\n    tabid=$(cat " + shell.QuotePosix(launchedTabFile) + ")\n    tname=\"\"\n    if [ -f " + shell.QuotePosix(renamedFlag) + " ]; then tname=\"dev\"; fi\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[{\"id\":\"%s\",\"name\":\"%s\",\"terminals\":[{\"pane\":\"p1\",\"terminal\":\"t9b\"}]}]}]}' \"$tabid\" \"$tname\"\n  else\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[]}]}'\n  fi\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var mu sync.Mutex
		var tabID string
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r38"}}
					case "terminal.run":
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							if tid, ok := lbls["herdr.tab"].(string); ok {
								mu.Lock()
								tabID = tid
								mu.Unlock()
								_ = os.WriteFile(launchedTabFile, []byte(tid), 0o600)
							}
						}
						res = map[string]any{"address": "t9b", "state": "live"}
					case "terminal.list":
						mu.Lock()
						tid := tabID
						mu.Unlock()
						if tid == "" {
							res = map[string]any{"terminals": []any{}}
						} else if _, err := os.Stat(renamedFlag); err == nil {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9b",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: ep},
								"foreground": map[string]any{"pid": 603, "name": "hc", "cwd": "/tmp", "argv": []string{"hc", "label", "t9b", "ax.session="}},
							}}}
						} else {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9b",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: ep, desktopPID: "601"},
								"foreground": map[string]any{"pid": 601, "name": "ssh", "cwd": "/tmp", "argv": []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}},
							}}}
						}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		dst := Location{Instance: "core-r38", SessionID: "sp1", Session: "work"}
		if _, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Title: "dev", Command: "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Endpoint: ep}); err == nil {
			t.Fatal("expected PlaceAgent launch to reject hc label cleanup foreground during rename")
		}
	})

	t.Run("repeated-env-chdir-uses-last-directory-relative-to-origin", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		origWD, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		parent := filepath.Join(t.TempDir(), "coreutils", "libexec")
		gnuDir := filepath.Join(parent, "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(parent); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chdir(origWD) })

		h := config.Host{
			Name:      "podbox",
			Transport: "genv -C / -C . PATH=gnubin OPT= env -S 'kubectl ${OPT} exec -it pod --'",
			RawArgv:   true,
		}
		fields, _, ok := ResolveHostTransport(h, "")
		if !ok {
			t.Fatal("expected ResolveHostTransport with genv -C / -C . to succeed")
		}
		if !slices.Contains(fields, "") {
			t.Fatalf("expected repeated -C / -C . to stay in origin parent and find gnubin/env preserving empty arg, got %q", fields)
		}
	})

	t.Run("scrollback-rejects-dash-P-on-gnubin-env", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		gnuDir := filepath.Join(t.TempDir(), "coreutils", "libexec", "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		gnuEnv := filepath.Join(gnuDir, "env")
		if err := os.WriteFile(gnuEnv, []byte("#!/bin/sh\nexit 125\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmds, _, opaque, err := shell.ScrollbackResumeCommands(shell.QuotePosix(gnuEnv) + " -P /bin codex resume " + uuid)
		if err != nil || len(cmds) != 0 || opaque {
			t.Fatalf("expected explicit gnubin/env -P to emit no commands, got cmds=%q opaque=%v err=%v", cmds, opaque, err)
		}
		t.Setenv("PATH", gnuDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		cmds2, _, opaque2, err2 := shell.ScrollbackResumeCommands("env -P /bin codex resume " + uuid)
		if err2 != nil || len(cmds2) != 0 || opaque2 {
			t.Fatalf("expected bare env resolving to gnubin/env with -P to emit no commands, got cmds=%q opaque=%v err=%v", cmds2, opaque2, err2)
		}
	})
}

func TestCodexRoundThirtyNineHardeningMux(t *testing.T) {
	t.Run("move-pane-refuses-mismatched-endpoint-before-join", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell shim test")
		}
		dir := t.TempDir()
		logPath := filepath.Join(dir, "tmux.log")
		t.Setenv("AX_TMUX_LOG", logPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_TMUX_LOG"
printf '\n' >> "$AX_TMUX_LOG"
if [ "$1" = -u ]; then shift; fi
if [ "$1" = display-message ]; then
  printf '%%7\t2\tdevbox/rem-1\tep-b\t5001\t0\tssh\t/dev/ttys001\tok\n'
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		dst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a"}); err == nil {
			t.Fatal("expected movePaneToLocation to fail when pane endpoint changed from ep-a to ep-b")
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "join-pane") || strings.Contains(string(logged), "break-pane") {
			t.Fatalf("expected no join-pane or break-pane after endpoint mismatch, log=%s", logged)
		}
	})

	t.Run("desktop-launch-rejects-sh-c-wrapper-cleanup-after-ssh-exit", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r39-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		renamedFlag := filepath.Join(root, "renamed")
		launchedTabFile := filepath.Join(root, "tab")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = tab.rename ]; then\n  touch " + shell.QuotePosix(renamedFlag) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  if [ -f " + shell.QuotePosix(launchedTabFile) + " ]; then\n    tabid=$(cat " + shell.QuotePosix(launchedTabFile) + ")\n    tname=\"\"\n    if [ -f " + shell.QuotePosix(renamedFlag) + " ]; then tname=\"dev\"; fi\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[{\"id\":\"%s\",\"name\":\"%s\",\"terminals\":[{\"pane\":\"p1\",\"terminal\":\"t9c\"}]}]}]}' \"$tabid\" \"$tname\"\n  else\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[]}]}'\n  fi\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var mu sync.Mutex
		var tabID string
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r39"}}
					case "terminal.run":
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							if tid, ok := lbls["herdr.tab"].(string); ok {
								mu.Lock()
								tabID = tid
								mu.Unlock()
								_ = os.WriteFile(launchedTabFile, []byte(tid), 0o600)
							}
						}
						res = map[string]any{"address": "t9c", "state": "live"}
					case "terminal.list":
						mu.Lock()
						tid := tabID
						mu.Unlock()
						if tid == "" {
							res = map[string]any{"terminals": []any{}}
						} else if _, err := os.Stat(renamedFlag); err == nil {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9c",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: ep},
								"foreground": map[string]any{"pid": 604, "name": "sh", "cwd": "/tmp", "argv": []string{"sh", "-c", "hc label t9c ax.session=; exec /bin/zsh"}},
							}}}
						} else {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9c",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: ep, desktopPID: "601"},
								"foreground": map[string]any{"pid": 601, "name": "ssh", "cwd": "/tmp", "argv": []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}},
							}}}
						}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		dst := Location{Instance: "core-r39", SessionID: "sp1", Session: "work"}
		if _, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Title: "dev", Command: "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Endpoint: ep}); err == nil {
			t.Fatal("expected PlaceAgent launch to reject sh -c cleanup wrapper foreground during rename")
		}
		recs, err := EditLocationHistory("herdr-app:core-r39", nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range recs {
			if len(rec.Panes) > 0 {
				t.Fatalf("expected no pane binding persisted after failed launch, got %+v", rec.Panes)
			}
		}
	})

	t.Run("successive-move-then-upgrade-clears-source-wildcard", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "tmux:/tmp/r39-move-then-upgrade.sock"
		locX := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "x"}
		locY := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "y"}
		now := time.Now().UTC()

		seed1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(seed1); err != nil {
			t.Fatal(err)
		}
		seed2 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed2.RecordPaneBinding(Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Second))
		if _, err := RememberLocations(seed2); err != nil {
			t.Fatal(err)
		}
		seed3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed3.RecordPaneBinding(Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "%9", Endpoint: "ep-a", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(seed3)
		if err != nil {
			t.Fatal(err)
		}
		if eps := recs[locX.Key()].AgentEndpoints["podbox/rem-1"]; !slices.Equal(eps, []string{"ep-a"}) {
			t.Fatalf("expected closed Target X to clear wildcard after successive move+upgrade of %%9, got %q", eps)
		}
		if len(recs[locX.Key()].UnpinnedPanes) != 0 {
			t.Fatalf("expected Target X UnpinnedPanes cleared, got %+v", recs[locX.Key()].UnpinnedPanes)
		}
		if eps := recs[locY.Key()].AgentEndpoints["podbox/rem-1"]; !slices.Equal(eps, []string{"ep-a"}) {
			t.Fatalf("expected Target Y AgentEndpoints=[ep-a], got %q", eps)
		}

		scopeMulti := "tmux:/tmp/r39-move-multi.sock"
		m1 := Inventory{Scope: scopeMulti, Complete: true, Windows: map[string]LocationRecord{}}
		m1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		m1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 1, ID: "%10", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(m1); err != nil {
			t.Fatal(err)
		}
		m2 := Inventory{Scope: scopeMulti, Complete: true, Windows: map[string]LocationRecord{}}
		m2.RecordPaneBinding(Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "%9", Endpoint: "ep-a", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(time.Second))
		recsMulti, err := RememberLocations(m2)
		if err != nil {
			t.Fatal(err)
		}
		if eps := recsMulti[locX.Key()].AgentEndpoints["podbox/rem-1"]; !slices.Contains(eps, "") {
			t.Fatalf("expected Target X with second unpinned pane %%10 to retain empty wildcard, got %q", eps)
		}
	})

	t.Run("foreign-attach-rejects-ssh-sessiontype-and-unquoted-joined-args", func(t *testing.T) {
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		for _, start := range []string{
			`'ssh' '-o' 'SessionType=none' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-oSessionType=none' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType=subsystem' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' 'host-a' 'ax' 'attach' 'rem-1' '--args' '--host evil'`,
			`'ssh' 'host-a' 'ax' 'attach' 'rem-1' '--args' '; true'`,
		} {
			if startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to be rejected by startHasForeignRemoteAttach", start)
			}
		}
		if !startHasForeignRemoteAttach(`'ssh' '-t' 'host-a' 'ax' 'attach' 'rem-1'`, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
			t.Fatal("expected normal multi-arg ssh host-a ax attach rem-1 to match")
		}
	})

	t.Run("effective-transport-wd-ignores-env-option-operand-named-env", func(t *testing.T) {
		launchWD := filepath.Join(t.TempDir(), "origin")
		absOther := t.TempDir()
		got := effectiveTransportWD([]string{"genv", "-C", absOther, "--unset", "env", "-C", ".", "./kubectl", "exec", "-it", "pod", "--"}, nil, launchWD)
		if got != filepath.Clean(launchWD) {
			t.Fatalf("expected genv -C %s --unset env -C . to stay in launchWD %q, got %q", absOther, filepath.Clean(launchWD), got)
		}
		gotNested := effectiveTransportWD([]string{"genv", "-C", absOther, "env", "-C", ".", "./kubectl", "exec", "-it", "pod", "--"}, nil, launchWD)
		if gotNested != filepath.Clean(absOther) {
			t.Fatalf("expected nested genv -C %s env -C . to resolve to %q, got %q", absOther, filepath.Clean(absOther), gotNested)
		}
	})

	t.Run("scrollback-propagates-env-and-shell-path-to-inner-gnubin-env-dash-P", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		gnuDir := filepath.Join(t.TempDir(), "coreutils", "libexec", "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 125\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		qPath := shell.QuotePosix(gnuDir + ":/usr/bin:/bin")
		for _, line := range []string{
			"env PATH=" + qPath + " env -P /bin codex resume " + uuid,
			"PATH=" + qPath + " env -P /bin codex resume " + uuid,
			"env PATH=" + qPath + " sh -c 'env -P /bin codex resume " + uuid + "'",
			"export PATH=" + qPath + "; env -P /bin codex resume " + uuid,
		} {
			cmds, _, opaque, err := shell.ScrollbackResumeCommands(line)
			if err != nil || len(cmds) != 0 || opaque {
				t.Fatalf("expected %q to reject GNU env -P and emit no commands, got cmds=%q opaque=%v err=%v", line, cmds, opaque, err)
			}
		}
	})
}

func TestCodexRoundFortyHardeningMux(t *testing.T) {
	t.Run("move-pane-checks-empty-endpoint-session-mismatch-and-atomic-if-shell", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell shim test")
		}
		dir := t.TempDir()
		logPath := filepath.Join(dir, "tmux.log")
		t.Setenv("AX_TMUX_LOG", logPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_TMUX_LOG"
printf '\n' >> "$AX_TMUX_LOG"
if [ "$1" = -u ]; then shift; fi
if [ "$1" = display-message ]; then
  printf '%%7\t2\tdevbox/other\t\t5001\t0\tssh\t/dev/ttys001\tok\n'
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		dst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a"}); err == nil {
			t.Fatal("expected movePaneToLocation to fail when @ax_endpoint is empty and @ax_session belongs to another Session")
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "if-shell") || strings.Contains(string(logged), "join-pane") {
			t.Fatalf("expected move aborted before if-shell/join-pane, log=%s", logged)
		}

		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		scriptAtomic := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_TMUX_LOG"
printf '\n' >> "$AX_TMUX_LOG"
if [ "$1" = -u ]; then shift; fi
if [ "$1" = display-message ]; then
  printf '%%7\t2\tdevbox/rem-1\tep-a\t5001\t0\tssh\t/dev/ttys001\tok\n'
  exit 0
fi
if [ "$1" = list-panes ]; then
  printf '%%9\n'
  exit 0
fi
if [ "$1" = if-shell ]; then
  printf 'MISMATCH\n'
  exit 0
fi
exit 0
`
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(scriptAtomic), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a"}); err == nil {
			t.Fatal("expected movePaneToLocation to fail when atomic if-shell reports MISMATCH")
		}
		logged, _ = os.ReadFile(logPath)
		if !strings.Contains(string(logged), "<if-shell>") {
			t.Fatalf("expected movePaneToLocation to use atomic if-shell guard, log=%s", logged)
		}
	})

	t.Run("herdr-verify-move-pane-rejects-endpoint-and-owner-mismatch", func(t *testing.T) {
		snap := herdrSnapshot{
			Panes: []herdrPane{{
				ID: "p1", Workspace: "w1", Tab: "t1",
				Tokens: map[string]string{
					"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("devbox/rem-1")),
					"ax_endpoint":  "ep-b",
				},
			}},
		}
		inv := Inventory{
			Panes: []Pane{{ID: "p1", SessionID: "devbox/rem-1", Endpoint: "ep-b"}},
		}
		if _, _, err := verifyHerdrMovePane(snap, inv, "p1", AgentPlacement{Pane: "p1", Agent: "devbox/rem-1", Endpoint: "ep-a"}, false, 0, "", nil, config.Default(), nil); err == nil {
			t.Fatal("expected verifyHerdrMovePane to reject endpoint mismatch ep-a vs ep-b")
		}
		if _, _, err := verifyHerdrMovePane(snap, inv, "p1", AgentPlacement{Pane: "p1", Agent: "devbox/other", Endpoint: "ep-b"}, false, 0, "", nil, config.Default(), nil); err == nil {
			t.Fatal("expected verifyHerdrMovePane to reject session owner mismatch")
		}
		if _, _, err := verifyHerdrMovePane(snap, inv, "p1", AgentPlacement{Pane: "p1", Agent: "devbox/rem-1", Endpoint: "ep-b"}, false, 0, "", nil, config.Default(), nil); err != nil {
			t.Fatalf("expected matching pane/endpoint to pass verifyHerdrMovePane, got %v", err)
		}
	})

	t.Run("desktop-launch-refuses-changed-endpoint-before-run-and-confirms-mid-launch-change", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		cfgA := "[[host]]\nname = \"devbox\"\ntransport = \"ssh -t host-a\"\nshell = \"posix\"\n"
		cfgB := "[[host]]\nname = \"devbox\"\ntransport = \"ssh -t host-b\"\nshell = \"posix\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfgB), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		epA := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r40-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		launchedTabFile := filepath.Join(root, "tab")
		renamedFlag := filepath.Join(root, "renamed")
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = tab.rename ]; then\n  touch " + shell.QuotePosix(renamedFlag) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  if [ -f " + shell.QuotePosix(launchedTabFile) + " ]; then\n    tabid=$(cat " + shell.QuotePosix(launchedTabFile) + ")\n    tname=\"\"\n    if [ -f " + shell.QuotePosix(renamedFlag) + " ]; then tname=\"dev\"; fi\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[{\"id\":\"%s\",\"name\":\"%s\",\"terminals\":[{\"pane\":\"p1\",\"terminal\":\"t9d\"}]}]}]}' \"$tabid\" \"$tname\"\n  else\n    printf '{\"spaces\":[{\"id\":\"sp1\",\"name\":\"work\",\"tabs\":[]}]}'\n  fi\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		var runCalls atomic.Int32
		var flipToB atomic.Bool
		var mu sync.Mutex
		var tabID string
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r40"}}
					case "terminal.run":
						runCalls.Add(1)
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							if tid, ok := lbls["herdr.tab"].(string); ok {
								mu.Lock()
								tabID = tid
								mu.Unlock()
								_ = os.WriteFile(launchedTabFile, []byte(tid), 0o600)
							}
						}
						if flipToB.Load() {
							_ = os.WriteFile(cfgPath, []byte(cfgB), 0o600)
						}
						res = map[string]any{"address": "t9d", "state": "live"}
					case "terminal.list":
						mu.Lock()
						tid := tabID
						mu.Unlock()
						if tid == "" {
							res = map[string]any{"terminals": []any{}}
						} else {
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t9d",
								"state":      "live",
								"cwd":        "/tmp",
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": tid, desktopAgent: "devbox/rem-1", desktopEndpoint: epA, desktopPID: "601"},
								"foreground": map[string]any{"pid": 601, "name": "ssh", "cwd": "/tmp", "argv": []string{"ssh", "-t", "host-a", "'ax'", "'attach'", "'rem-1'"}},
							}}}
						}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		dst := Location{Instance: "core-r40", SessionID: "sp1", Session: "work"}
		specA := AgentPlacement{Agent: "devbox/rem-1", Title: "dev", Command: "'ssh' '-t' 'host-a' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Endpoint: epA}
		if _, err := (desktop{}).PlaceAgent(dst, specA); err == nil {
			t.Fatal("expected PlaceAgent to fail before launching when config already changed from A to B")
		}
		if runCalls.Load() != 0 {
			t.Fatalf("expected zero terminal.run calls when endpoint already changed before launch, got %d", runCalls.Load())
		}

		if err := os.WriteFile(cfgPath, []byte(cfgA), 0o600); err != nil {
			t.Fatal(err)
		}
		flipToB.Store(true)
		if _, err := (desktop{}).PlaceAgent(dst, specA); err != nil {
			t.Fatalf("expected PlaceAgent to confirm already-launched A terminal even if config flips to B mid-launch, got %v", err)
		}
		if runCalls.Load() != 1 {
			t.Fatalf("expected 1 terminal.run call, got %d", runCalls.Load())
		}
	})

	t.Run("pane-reuse-after-unpinned-shell-exit-preserves-wildcard", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "tmux:/tmp/r40-pane-reuse.sock"
		locX := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "x"}
		now := time.Now().UTC()

		snap1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(snap1); err != nil {
			t.Fatal(err)
		}

		snap2 := Inventory{
			Scope:    scope,
			Complete: true,
			Windows:  map[string]LocationRecord{locX.Key(): {Location: locX, WindowIndex: 1, Dirs: []string{"/tmp"}}},
			Panes:    []Pane{{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Cmd: "zsh", Cwd: "/tmp"}},
		}
		if _, err := RememberLocations(snap2); err != nil {
			t.Fatal(err)
		}

		snap3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap3.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "ep-b", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(snap3)
		if err != nil {
			t.Fatal(err)
		}
		eps := recs[locX.Key()].AgentEndpoints["podbox/rem-1"]
		if !slices.Contains(eps, "") || !slices.Contains(eps, "ep-b") {
			t.Fatalf("expected reused pane %%9 after shell exit to retain empty wildcard alongside ep-b, got %q", eps)
		}
	})

	t.Run("foreign-attach-rejects-ssh-W-and-quoted-sessiontype", func(t *testing.T) {
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		for _, start := range []string{
			`'ssh' '-W' 'example.com:22' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-Wexample.com:22' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType="none"' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType="subsystem"' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-oSessionType="none"' 'host-a' 'ax' 'attach' 'rem-1'`,
		} {
			if startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to be rejected by startHasForeignRemoteAttach", start)
			}
		}
	})

	t.Run("scrollback-dynamic-path-and-outer-env-dash-P-into-sh-c", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix env shim test")
		}
		uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0017"
		gnuDir := filepath.Join(t.TempDir(), "coreutils", "libexec", "gnubin")
		if err := os.MkdirAll(gnuDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gnuDir, "env"), []byte("#!/bin/sh\nexit 125\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, line := range []string{
			"PATH=" + shell.QuotePosix(gnuDir) + ":$PATH env -P /bin codex resume " + uuid,
			"export PATH=" + shell.QuotePosix(gnuDir) + ":$PATH; env -P /bin codex resume " + uuid,
		} {
			cmds, _, opaque, err := shell.ScrollbackResumeCommands(line)
			wantOpaque := runtime.GOOS != "linux"
			if err != nil || len(cmds) != 0 || opaque != wantOpaque {
				t.Fatalf("expected %q to emit no commands with opaque=%v, got cmds=%q opaque=%v err=%v", line, wantOpaque, cmds, opaque, err)
			}
		}
		cmds, _, opaque, err := shell.ScrollbackResumeCommands("/usr/bin/env -P /bin sh -c 'PATH=" + gnuDir + ":/bin env -P /bin codex resume " + uuid + "'")
		if err != nil || len(cmds) != 0 || opaque {
			t.Fatalf("expected outer env -P into sh -c with literal gnubin PATH to reject GNU env -P with opaque=false, got cmds=%q opaque=%v err=%v", cmds, opaque, err)
		}
	})
}

func TestCodexRoundFortyOneHardeningMux(t *testing.T) {
	t.Run("herdr-place-agent-moves-live-remote-cross-workspace-shared-tab-and-switched-thread", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket herdr fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r41-herdr-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "herdr.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		var moveTypes []string
		stateSnap := herdrSnapshot{
			Workspaces: []herdrWorkspace{{ID: "w1", Label: "one"}, {ID: "w2", Label: "two"}},
			Tabs:       []herdrTab{{ID: "t1", Workspace: "w1", Label: "src", Number: 1}, {ID: "t2", Workspace: "w2", Label: "dst", Number: 1}},
			Panes: []herdrPane{
				{
					ID: "p1", Workspace: "w1", Tab: "t1", Cwd: "/tmp",
					Tokens: map[string]string{
						"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("devbox/rem-1")),
						"ax_endpoint":  ep,
					},
				},
				{
					ID: "p-sib", Workspace: "w1", Tab: "t1", Cwd: "/tmp",
					Tokens: map[string]string{
						"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("pi-a")),
					},
				},
			},
		}
		procByPane := map[string]herdrProcessInfo{
			"p1": {
				Shell: 500,
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{PID: 601, Name: "ssh", Cmdline: "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Cwd: "/tmp", Argv: []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}}},
			},
			"p-sib": {
				Shell: 501,
				Processes: []struct {
					PID                int
					Name, Cmdline, Cwd string
					Argv               []string
				}{{PID: 702, Name: "codex", Cmdline: "codex resume pi-b", Cwd: "/tmp", Argv: []string{"codex", "resume", "pi-b"}}},
			},
		}

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					mu.Lock()
					var res any
					switch req.Method {
					case "session.snapshot":
						res = map[string]any{"snapshot": stateSnap}
					case "pane.process_info":
						pid, _ := req.Params["pane_id"].(string)
						res = map[string]any{"process_info": procByPane[pid]}
					case "pane.move":
						pid, _ := req.Params["pane_id"].(string)
						dest, _ := req.Params["destination"].(map[string]any)
						mtype, _ := dest["type"].(string)
						moveTypes = append(moveTypes, pid+":"+mtype)
						var moved herdrPane
						for i, p := range stateSnap.Panes {
							if p.ID != pid {
								continue
							}
							switch mtype {
							case "tab":
								tid, _ := dest["tab_id"].(string)
								newID := p.ID + "-moved"
								p.ID = newID
								p.Workspace = "w2"
								p.Tab = tid
								procByPane[newID] = procByPane[pid]
								stateSnap.Panes[i] = p
								moved = p
							case "new_tab":
								ws, _ := dest["workspace_id"].(string)
								newTab := "t-new"
								stateSnap.Tabs = append(stateSnap.Tabs, herdrTab{ID: newTab, Workspace: ws, Label: "moved", Number: 2})
								p.Workspace = ws
								p.Tab = newTab
								stateSnap.Panes[i] = p
								moved = p
							}
							break
						}
						res = map[string]any{"move_result": map[string]any{"pane": moved, "changed": true}}
					case "pane.report_metadata":
						res = map[string]any{"ok": true}
					default:
						res = map[string]any{}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		dstW2T2 := Location{Instance: sock, SessionID: "w2", Session: "two", WindowID: "t2", Window: "dst"}
		loc, err := h.PlaceAgent(dstW2T2, AgentPlacement{Agent: "devbox/rem-1", Pane: "p1", Title: "dev", Endpoint: ep, RequireEndpoint: true})
		if err != nil || loc.WindowID != "t2" {
			t.Fatalf("expected live remote cross-workspace Herdr move with new pane ID to succeed, got loc=%+v err=%v", loc, err)
		}

		mu.Lock()
		stateSnap.Panes = append(stateSnap.Panes, herdrPane{ID: "p-extra", Workspace: "w1", Tab: "t1", Cwd: "/tmp"})
		procByPane["p-extra"] = herdrProcessInfo{Shell: 502}
		mu.Unlock()

		dstW1Parent := Location{Instance: sock, SessionID: "w1", Session: "one"}
		if _, err := h.PlaceAgent(dstW1Parent, AgentPlacement{Agent: "", Pane: "p-sib", NativePID: 9999, Title: "unlinked"}); err == nil {
			t.Fatal("expected unlinked native Herdr move with mismatched NativePID to fail")
		}
		locSwitched, err := h.PlaceAgent(dstW1Parent, AgentPlacement{Agent: "pi-b", Pane: "p-sib", NativePID: 702, Title: "switched"})
		if err != nil || locSwitched.WindowID != "t-new" {
			t.Fatalf("expected shared-tab switched-thread Herdr move to create new_tab and succeed, got loc=%+v err=%v", locSwitched, err)
		}
		mu.Lock()
		gotMoves := slices.Clone(moveTypes)
		mu.Unlock()
		if !slices.Contains(gotMoves, "p-sib:new_tab") {
			t.Fatalf("expected shared-tab parent move to invoke new_tab, got moves=%q", gotMoves)
		}
	})

	t.Run("tmux-move-supports-switched-thread-enforces-native-pid-and-strict-endpoint", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell shim test")
		}
		dir := t.TempDir()
		logPath := filepath.Join(dir, "tmux.log")
		t.Setenv("AX_TMUX_LOG", logPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		dst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}

		writeTmux := func(displayOut string) {
			t.Helper()
			_ = os.WriteFile(logPath, nil, 0o600)
			script := "#!/bin/sh\nprintf '<%s>' \"$@\" >> \"$AX_TMUX_LOG\"\nprintf '\\n' >> \"$AX_TMUX_LOG\"\nif [ \"$1\" = -u ]; then shift; fi\nif [ \"$1\" = display-message ]; then\n  printf '" + displayOut + "\\n'\n  exit 0\nfi\nif [ \"$1\" = list-panes ]; then\n  printf '%%9\\n'\n  exit 0\nfi\nif [ \"$1\" = if-shell ]; then\n  printf 'MOVED\\n'\n  exit 0\nfi\nexit 0\n"
			if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
		}

		writeTmux("%%7\\t2\\tpi-a\\t\\t4242\\t0\\tnode\\t/dev/ttys001\\tok")
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "pi-b", Pane: "%7", NativePID: 4242}); err == nil {
			t.Fatal("expected mismatched @ax_session to be rejected unless AllowMismatchedTag is explicitly verified")
		}
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "pi-b", Pane: "%7", NativePID: 4242, AllowMismatchedTag: true}); err != nil {
			t.Fatalf("expected verified switched-thread local move with matching NativePID to succeed, got %v", err)
		}
		logged, _ := os.ReadFile(logPath)
		if !strings.Contains(string(logged), "#{==:#{@ax_session},pi-a}") || !strings.Contains(string(logged), "#{==:#{pane_pid},4242}") {
			t.Fatalf("expected atomic if-shell to lock observed @ax_session and pane_pid, log=%s", logged)
		}

		writeTmux("%%7\\t2\\t\\t\\t4242\\t0\\tclaude\\t/dev/ttys001\\tok")
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "", Pane: "%7", NativePID: 9999}); err == nil {
			t.Fatal("expected unlinked native move to fail when pane PID changed from 9999 to 4242")
		}
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "", Pane: "%7", NativePID: 4242}); err != nil {
			t.Fatalf("expected unlinked native move with matching NativePID to succeed, got %v", err)
		}
		logged, _ = os.ReadFile(logPath)
		if !strings.Contains(string(logged), "<if-shell>") || !strings.Contains(string(logged), "#{==:#{pane_pid},4242}") {
			t.Fatalf("expected unlinked native move to use atomic if-shell on pane_pid, log=%s", logged)
		}

		writeTmux("%%7\\t2\\tdevbox/rem-1\\tep-a\\t5001\\t0\\tssh\\t/dev/ttys001\\tok")
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a", RequireEndpoint: true}); err != nil {
			t.Fatalf("expected observed pinned remote move to succeed, got %v", err)
		}
		logged, _ = os.ReadFile(logPath)
		if strings.Contains(string(logged), "#{==:#{@ax_endpoint},}") || !strings.Contains(string(logged), "#{==:#{@ax_endpoint},ep-a}") {
			t.Fatalf("expected strict endpoint guard without empty fallback when pin observed, log=%s", logged)
		}

		writeTmux("%%7\\t2\\tdevbox/rem-1\\t\\t5001\\t0\\tssh\\t/dev/ttys001\\tok")
		if err := movePaneToLocation(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a", RequireEndpoint: true}); err == nil {
			t.Fatal("expected RequireEndpoint move to fail when @ax_endpoint vanished to empty")
		}
	})

	t.Run("unverified-pane-does-not-keep-different-stale-tagged-vim-pane-alive", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "tmux:/tmp/r41-stale-vim.sock"
		locA := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "a"}
		locB := Location{Instance: "200:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "b"}
		now := time.Now().UTC()

		snap1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap1.RecordPaneBinding(Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(snap1); err != nil {
			t.Fatal(err)
		}

		snap2 := Inventory{
			Scope:          scope,
			Complete:       true,
			unverifiedTags: map[string]bool{"podbox/rem-1": true},
			Windows: map[string]LocationRecord{
				locA.Key(): {Location: locA, WindowIndex: 1, Dirs: []string{"/tmp"}},
				locB.Key(): {Location: locB, WindowIndex: 2, Dirs: []string{"/tmp"}},
			},
			Panes: []Pane{
				{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%9", Cmd: "vim", Tag: "podbox/rem-1", paneUnverified: false, Cwd: "/tmp"},
				{Location: locB, WindowIndex: 2, PaneIndex: 0, ID: "%1", Cmd: "ssh", Tag: "podbox/rem-1", paneUnverified: true, Cwd: "/tmp"},
			},
		}
		if _, err := RememberLocations(snap2); err != nil {
			t.Fatal(err)
		}

		snap3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap3.RecordPaneBinding(Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%9", Endpoint: "ep-b", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(snap3)
		if err != nil {
			t.Fatal(err)
		}
		eps := recs[locA.Key()].AgentEndpoints["podbox/rem-1"]
		if !slices.Contains(eps, "") || !slices.Contains(eps, "ep-b") {
			t.Fatalf("expected stale-tagged vim pane %%9 not to be kept live by unrelated unverified %%1, got %q", eps)
		}
	})

	t.Run("foreign-attach-rejects-single-quoted-ssh-sessiontype", func(t *testing.T) {
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		for _, start := range []string{
			`'ssh' '-o' "SessionType='none'" 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' "SessionType='subsystem'" 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' "-oSessionType='none'" 'host-a' 'ax' 'attach' 'rem-1'`,
		} {
			if startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to be rejected by startHasForeignRemoteAttach", start)
			}
		}
	})
}

func TestCodexRoundFortyTwoHardeningMux(t *testing.T) {
	t.Run("herdr-verify-rejects-reallocated-endpoint-mismatch-cleared-pi-and-accepts-screen-verified-codex", func(t *testing.T) {
		hosts := []config.Host{{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}}
		epA := RemoteEndpointTag(hosts[0])
		snapWrongEP := herdrSnapshot{
			Panes: []herdrPane{{ID: "p2", Workspace: "w2", Tab: "t2", Tokens: map[string]string{"ax_endpoint": "ep-b"}}},
		}
		invRemote := Inventory{
			Panes: []Pane{{ID: "p2", PID: 601, Cmd: "ssh", Start: "'ssh' '-t' 'host-a' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Endpoint: "ep-b"}},
		}
		if _, _, err := verifyHerdrMovePane(snapWrongEP, invRemote, "p2", AgentPlacement{Pane: "p1", Agent: "devbox/rem-1", Endpoint: epA, RequireEndpoint: true}, true, 601, epA, nil, config.Default(), hosts); err == nil {
			t.Fatal("expected reallocated Herdr pane with mismatched ax_endpoint=ep-b to fail even when rawTag is empty")
		}

		snapCleared := herdrSnapshot{
			Panes: []herdrPane{{ID: "p2", Workspace: "w2", Tab: "t2", Tokens: map[string]string{}}},
		}
		invRemoteClean := Inventory{
			Panes: []Pane{{ID: "p2", PID: 601, Cmd: "ssh", Start: "'ssh' '-t' 'host-a' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''"}},
		}
		if _, _, err := verifyHerdrMovePane(snapCleared, invRemoteClean, "p2", AgentPlacement{Pane: "p1", Agent: "devbox/rem-1", Endpoint: epA, RequireEndpoint: true}, true, 601, epA, nil, config.Default(), hosts); err != nil {
			t.Fatalf("expected reallocated Herdr pane with cleared tokens and matching SSH transport to succeed, got %v", err)
		}

		snapPi := herdrSnapshot{
			Panes: []herdrPane{{ID: "p3", Workspace: "w1", Tab: "t1", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("pi-a"))}}},
		}
		invClearedPi := Inventory{
			Panes: []Pane{{ID: "p3", PID: 701, Cmd: "node", Agent: "pi", SessionID: ""}},
		}
		if _, _, err := verifyHerdrMovePane(snapPi, invClearedPi, "p3", AgentPlacement{Pane: "p3", Agent: "pi-a", NativePID: 701}, false, 0, "", nil, config.Default(), nil); err == nil {
			t.Fatal("expected cleared Pi /new pane with empty SessionID to fail verifyHerdrMovePane")
		}

		snapCodex := herdrSnapshot{
			Panes: []herdrPane{{ID: "p4", Workspace: "w1", Tab: "t1", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("codex-a"))}}},
		}
		invCodex := Inventory{
			Panes: []Pane{{ID: "p4", PID: 801, Cmd: "codex", Agent: "codex", SessionID: "codex-a", SessionVerified: false}},
		}
		readLive := func(string) (string, error) { return "thread codex-b", nil }
		if _, _, err := verifyHerdrMovePane(snapCodex, invCodex, "p4", AgentPlacement{
			Pane: "p4", Agent: "codex-b", NativePID: 801,
			VerifyScreen: func(text, _ string) bool { return strings.Contains(text, "codex-b") },
		}, false, 0, "", readLive, config.Default(), nil); err != nil {
			t.Fatalf("expected live screen-verified Codex thread switch to pass verifyHerdrMovePane, got %v", err)
		}
		readSwitchedToC := func(string) (string, error) { return "thread codex-c", nil }
		if _, _, err := verifyHerdrMovePane(snapCodex, invCodex, "p4", AgentPlacement{
			Pane: "p4", Agent: "codex-b", NativePID: 801,
			VerifyScreen: func(text, _ string) bool { return strings.Contains(text, "codex-b") },
		}, false, 0, "", readSwitchedToC, config.Default(), nil); err == nil {
			t.Fatal("expected stale Codex switch to fail when live screen now shows codex-c")
		}
	})

	t.Run("herdr-reallocated-pane-persists-restore-binding-and-rejects-concurrent-second-move", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket herdr fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		sockDir, err := os.MkdirTemp("", "r42-herdr-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "herdr.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		secondMove := false
		stateSnap := herdrSnapshot{
			Workspaces: []herdrWorkspace{{ID: "w1", Label: "one"}, {ID: "w2", Label: "two"}},
			Tabs: []herdrTab{
				{ID: "t1", Workspace: "w1", Label: "src", Number: 1},
				{ID: "t2", Workspace: "w2", Label: "dst", Number: 1},
				{ID: "t3", Workspace: "w2", Label: "other", Number: 2},
			},
			Panes: []herdrPane{{
				ID: "p1", Workspace: "w1", Tab: "t1", Cwd: "/tmp",
				Tokens: map[string]string{
					"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("devbox/rem-1")),
					"ax_endpoint":  ep,
				},
			}},
		}
		sshProc := herdrProcessInfo{
			Shell: 500,
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 601, Name: "ssh", Cmdline: "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", Cwd: "/tmp", Argv: []string{"ssh", "-t", "devbox", "'ax'", "'attach'", "'rem-1'"}}},
		}
		procByPane := map[string]herdrProcessInfo{"p1": sshProc}

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					mu.Lock()
					var res any
					switch req.Method {
					case "session.snapshot":
						res = map[string]any{"snapshot": stateSnap}
					case "pane.process_info":
						pid, _ := req.Params["pane_id"].(string)
						res = map[string]any{"process_info": procByPane[pid]}
					case "pane.move":
						pid, _ := req.Params["pane_id"].(string)
						dest, _ := req.Params["destination"].(map[string]any)
						tid, _ := dest["tab_id"].(string)
						var moved herdrPane
						for i, p := range stateSnap.Panes {
							if p.ID != pid {
								continue
							}
							newID := p.ID + "-re"
							p.ID = newID
							p.Workspace = "w2"
							p.Tab = tid
							p.Tokens = map[string]string{}
							moved = p
							if secondMove {
								p.Tab = "t3"
							}
							procByPane[newID] = sshProc
							stateSnap.Panes[i] = p
							break
						}
						res = map[string]any{"move_result": map[string]any{"pane": moved, "changed": true}}
					case "pane.report_metadata":
						res = map[string]any{"ok": true}
					default:
						res = map[string]any{}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		dst := Location{Instance: sock, SessionID: "w2", Session: "two", WindowID: "t2", Window: "dst"}
		loc, err := h.PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "p1", Title: "dev", Endpoint: ep, RequireEndpoint: true})
		if err != nil || loc.WindowID != "t2" {
			t.Fatalf("expected reallocated Herdr move with dropped tokens to succeed, got loc=%+v err=%v", loc, err)
		}
		recs, err := EditLocationHistory("herdr:"+sock, nil)
		if err != nil {
			t.Fatal(err)
		}
		panes := recs[loc.Key()].Panes
		if len(panes) != 1 || panes[0].PaneID != "p1-re" || panes[0].SessionID != "devbox/rem-1" || panes[0].Endpoint != ep {
			t.Fatalf("expected destination Panes to persist reallocated pane p1-re with endpoint %q, got %+v", ep, panes)
		}

		mu.Lock()
		secondMove = true
		stateSnap.Panes[0] = herdrPane{
			ID: "p1b", Workspace: "w1", Tab: "t1", Cwd: "/tmp",
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("devbox/rem-1")),
				"ax_endpoint":  ep,
			},
		}
		procByPane["p1b"] = sshProc
		mu.Unlock()
		if _, err := h.PlaceAgent(dst, AgentPlacement{Agent: "devbox/rem-1", Pane: "p1b", Title: "dev", Endpoint: ep, RequireEndpoint: true}); err == nil {
			t.Fatal("expected PlaceAgent to fail when post-move snapshot shows pane moved away to t3")
		}
	})

	t.Run("desktop-relocate-enforces-session-check-even-when-native-pid-set", func(t *testing.T) {
		s := desktopSnapshot{
			Inventory: Inventory{
				Panes: []Pane{{ID: "t1", PID: 601, Cmd: "node", Agent: "pi", SessionID: "pi-c"}},
			},
			terminals: map[string]desktopTerminal{
				"t1": {Address: "t1", State: "live", Foreground: &struct {
					PID       int
					Name, Cwd string
					Argv      []string
				}{PID: 601, Name: "node"}, Labels: map[string]string{desktopAgent: "pi-b"}},
			},
		}
		src := Location{Instance: "core", SessionID: "sp1", WindowID: "tb1"}
		dst := Location{Instance: "core", SessionID: "sp1", WindowID: "tb2"}
		err := (desktop{}).relocate(s, "t1", src, dst, AgentPlacement{Agent: "pi-b", Pane: "t1", NativePID: 601}, map[string]string{}, nil, "", false)
		if err == nil {
			t.Fatal("expected desktop relocate to reject same-PID Pi thread switch from pi-b to pi-c even when NativePID is set")
		}
	})

	t.Run("unverified-empty-tag-herdr-pane-keeps-source-unpinned-until-upgrade", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "herdr:/tmp/r42-empty-tag-unv.sock"
		locX := Location{Instance: "herdr-1", SessionID: "w1", Session: "one", WindowID: "t1", Window: "x"}
		locY := Location{Instance: "herdr-1", SessionID: "w1", Session: "one", WindowID: "t2", Window: "y"}
		now := time.Now().UTC()

		snap1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "p9", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now)
		if _, err := RememberLocations(snap1); err != nil {
			t.Fatal(err)
		}

		p9 := Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "p9", Cmd: "ssh", Tag: "", Cwd: "/tmp"}
		p9.markUnverified("podbox/rem-1")
		snap2 := Inventory{
			Scope:          scope,
			Complete:       true,
			unverifiedTags: map[string]bool{"podbox/rem-1": true},
			Windows: map[string]LocationRecord{
				locY.Key(): {Location: locY, WindowIndex: 2, Dirs: []string{"/tmp"}},
			},
			Panes: []Pane{p9},
		}
		if _, err := RememberLocations(snap2); err != nil {
			t.Fatal(err)
		}

		snap3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap3.RecordPaneBinding(Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "p9", Endpoint: "ep-a", Cwd: "/tmp"}, "podbox/rem-1", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(snap3)
		if err != nil {
			t.Fatal(err)
		}
		if eps := recs[locX.Key()].AgentEndpoints["podbox/rem-1"]; !slices.Equal(eps, []string{"ep-a"}) {
			t.Fatalf("expected empty-tag unverified moved pane p9 to keep tracking and clear wildcard on upgrade, got %q", eps)
		}
	})

	t.Run("scrollback-missing-env-on-path-rejected-and-ssh-inline-comment-rejected", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			uuid := "019ff8ea-876e-7941-8aa3-1316b0cd0042"
			cmds, _, opaque, err := shell.ScrollbackResumeCommands("PATH=/does-not-exist-ax-r42 env -P /opt/bin codex resume " + uuid)
			if err != nil || len(cmds) != 0 || opaque {
				t.Fatalf("expected missing env on PATH to emit no commands with opaque=false, got cmds=%q opaque=%v err=%v", cmds, opaque, err)
			}
		}
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		for _, start := range []string{
			`'ssh' '-o' 'SessionType=none # local option' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType="none" # comment' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' "SessionType='subsystem' # comment" 'host-a' 'ax' 'attach' 'rem-1'`,
		} {
			if startHasForeignRemoteAttach(start, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to be rejected by startHasForeignRemoteAttach", start)
			}
		}
	})
}

func TestCodexRoundFortyThreeHardeningMux(t *testing.T) {
	t.Run("session-pane-and-desktop-reject-cleared-opencode-and-vim-stale-tag", func(t *testing.T) {
		if p, ok := SessionPane([]Pane{{ID: "%1", Locator: "w:1.0", Cmd: "opencode", Agent: "opencode", Tag: "oc-1", SessionID: ""}}, "oc-1"); ok {
			t.Fatalf("expected SessionPane to reject cleared opencode home screen with stale tag, got %+v", p)
		}
		s := desktopSnapshot{
			Inventory: Inventory{
				Panes: []Pane{{ID: "t1", Locator: "s:t.1", PID: 601, Cmd: "opencode", Agent: "opencode", Tag: "oc-1", SessionID: ""}},
			},
			terminals: map[string]desktopTerminal{
				"t1": {Address: "t1", State: "live", Foreground: &struct {
					PID       int
					Name, Cwd string
					Argv      []string
				}{PID: 601, Name: "opencode"}, Labels: map[string]string{desktopAgent: "oc-1"}},
			},
		}
		src := Location{Instance: "core", SessionID: "sp1", WindowID: "tb1"}
		dst := Location{Instance: "core", SessionID: "sp1", WindowID: "tb2"}
		if err := (desktop{}).relocate(s, "t1", src, dst, AgentPlacement{Agent: "oc-1", Pane: "t1", NativePID: 601, Harness: "opencode"}, map[string]string{}, nil, "", false); err == nil {
			t.Fatal("expected desktop relocate to reject cleared opencode home screen with stale tag and matching PID")
		}
		snapVim := herdrSnapshot{
			Panes: []herdrPane{{ID: "p9", Workspace: "w1", Tab: "t1", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("claude-1"))}}},
		}
		invVim := Inventory{
			Panes: []Pane{{ID: "p9", PID: 901, Cmd: "vim", SessionID: "", Tag: "claude-1"}},
		}
		if _, _, err := verifyHerdrMovePane(snapVim, invVim, "p9", AgentPlacement{Pane: "p9", Agent: "claude-1", Harness: "claude"}, false, 0, "", nil, config.Default(), nil); err == nil {
			t.Fatal("expected verifyHerdrMovePane to reject vim running with stale claude tag")
		}
	})

	t.Run("tmux-move-rejects-replacement-foreground-command-carried-from-inventory", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix shell shim test")
		}
		dir := t.TempDir()
		logPath := filepath.Join(dir, "tmux.log")
		t.Setenv("AX_TMUX_LOG", logPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		script := "#!/bin/sh\nprintf '<%s>' \"$@\" >> \"$AX_TMUX_LOG\"\nprintf '\\n' >> \"$AX_TMUX_LOG\"\nif [ \"$1\" = -u ]; then shift; fi\nif [ \"$1\" = display-message ]; then\n  printf '%%7\\t2\\tdevbox/rem-1\\tep-a\\t5001\\t0\\tvim\\t/dev/ttys001\\tok\\n'\n  exit 0\nfi\nexit 0\n"
		if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		dst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
		if err := movePaneToLocation(dst, AgentPlacement{
			Agent: "devbox/rem-1", Pane: "%7", Endpoint: "ep-a", RequireEndpoint: true,
			expectedRootPID: 5001, expectedRawCmd: "ssh", expectedTag: "devbox/rem-1", hasExpectedTag: true,
		}); err == nil {
			t.Fatal("expected movePaneToLocation to reject replacement vim when inventory verified ssh")
		}
	})

	t.Run("herdr-reallocated-env-wrapped-transport-preserves-pin-and-sibling-close-does-not-abort", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket herdr fixture")
		}
		root := t.TempDir()
		workDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=./config kubectl exec -it pod --\"\nraw_argv = true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		hCfg := config.Host{Name: "podbox", Transport: "env KUBECONFIG=./config kubectl exec -it pod --", RawArgv: true}
		epA := RemoteEndpointTagInDir(hCfg, workDir)
		sockDir, err := os.MkdirTemp("", "r43-herdr-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "herdr.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		moveDuringSibling := false
		stateSnap := herdrSnapshot{
			Workspaces: []herdrWorkspace{{ID: "w1", Label: "one"}, {ID: "w2", Label: "two"}},
			Tabs: []herdrTab{
				{ID: "t1", Workspace: "w1", Label: "src", Number: 1},
				{ID: "t2", Workspace: "w2", Label: "dst", Number: 1},
				{ID: "t3", Workspace: "w2", Label: "away", Number: 2},
			},
			Panes: []herdrPane{
				{ID: "p-sib", Workspace: "w2", Tab: "t2", Cwd: workDir},
				{
					ID: "p1", Workspace: "w1", Tab: "t1", Cwd: workDir,
					Tokens: map[string]string{
						"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
						"ax_endpoint":  epA,
					},
				},
			},
		}
		kubeProc := herdrProcessInfo{
			Shell: 500,
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{PID: 601, Name: "kubectl", Cmdline: "'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'", Cwd: workDir, Argv: []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"}}},
		}
		procByPane := map[string]herdrProcessInfo{"p1": kubeProc}

		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					mu.Lock()
					var resp map[string]any
					switch req.Method {
					case "session.snapshot":
						resp = map[string]any{"id": req.ID, "result": map[string]any{"snapshot": stateSnap}}
					case "pane.process_info":
						pid, _ := req.Params["pane_id"].(string)
						if pid == "p-sib" {
							if moveDuringSibling {
								for i := range stateSnap.Panes {
									if stateSnap.Panes[i].ID == "p1b-re" {
										stateSnap.Panes[i].Tab = "t3"
									}
								}
							}
							resp = map[string]any{"id": req.ID, "error": map[string]any{"code": "not_found", "message": "sibling closed"}}
						} else {
							resp = map[string]any{"id": req.ID, "result": map[string]any{"process_info": procByPane[pid]}}
						}
					case "pane.move":
						pid, _ := req.Params["pane_id"].(string)
						dest, _ := req.Params["destination"].(map[string]any)
						tid, _ := dest["tab_id"].(string)
						var moved herdrPane
						for i, p := range stateSnap.Panes {
							if p.ID != pid {
								continue
							}
							newID := p.ID + "-re"
							p.ID = newID
							p.Workspace = "w2"
							p.Tab = tid
							p.Tokens = map[string]string{}
							moved = p
							procByPane[newID] = kubeProc
							stateSnap.Panes[i] = p
							break
						}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"move_result": map[string]any{"pane": moved, "changed": true}}}
					case "pane.report_metadata":
						resp = map[string]any{"id": req.ID, "result": map[string]any{"ok": true}}
					default:
						resp = map[string]any{"id": req.ID, "result": map[string]any{}}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(resp)
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		dst := Location{Instance: sock, SessionID: "w2", Session: "two", WindowID: "t2", Window: "dst"}
		loc, err := h.PlaceAgent(dst, AgentPlacement{Agent: "podbox/rem-1", Pane: "p1", Title: "k8s", Endpoint: epA, RequireEndpoint: true})
		if err != nil || loc.WindowID != "t2" {
			t.Fatalf("expected reallocated env-wrapped Herdr move to succeed despite sibling close, got loc=%+v err=%v", loc, err)
		}
		recs, err := EditLocationHistory("herdr:"+sock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if panes := recs[loc.Key()].Panes; len(panes) != 1 || panes[0].PaneID != "p1-re" || panes[0].Endpoint != epA {
			t.Fatalf("expected p1-re persisted with endpoint %q, got %+v", epA, panes)
		}

		mu.Lock()
		moveDuringSibling = true
		stateSnap.Panes[1] = herdrPane{
			ID: "p1b", Workspace: "w1", Tab: "t1", Cwd: workDir,
			Tokens: map[string]string{
				"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
				"ax_endpoint":  epA,
			},
		}
		procByPane["p1b"] = kubeProc
		mu.Unlock()
		if _, err := h.PlaceAgent(dst, AgentPlacement{Agent: "podbox/rem-1", Pane: "p1b", Title: "k8s", Endpoint: epA, RequireEndpoint: true}); err == nil {
			t.Fatal("expected target-last refresh to catch pane moving to t3 during sibling inspection")
		}
	})

	t.Run("per-pane-unverified-ids-prevent-cross-pane-wildcard-overwrite", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		scope := "herdr:/tmp/r43-cross-pane-unv.sock"
		locX := Location{Instance: "herdr-1", SessionID: "w1", Session: "one", WindowID: "t1", Window: "x"}
		locY := Location{Instance: "herdr-1", SessionID: "w1", Session: "one", WindowID: "t2", Window: "y"}
		now := time.Now().UTC()

		snap1 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap1.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "p1", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-a", "ssh", false, now)
		if _, err := RememberLocations(snap1); err != nil {
			t.Fatal(err)
		}

		p1 := Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "p1", Cmd: "ssh", Tag: "", Cwd: "/tmp"}
		p1.markUnverified("podbox/rem-b")
		p2 := Pane{Location: locY, WindowIndex: 2, PaneIndex: 0, ID: "p2", Cmd: "ssh", Tag: "", Cwd: "/tmp"}
		p2.markUnverified("podbox/rem-a")
		snap2 := Inventory{
			Scope:          scope,
			Complete:       true,
			unverifiedTags: map[string]bool{"podbox/rem-a": true, "podbox/rem-b": true},
			Windows: map[string]LocationRecord{
				locX.Key(): {Location: locX, WindowIndex: 1, Dirs: []string{"/tmp"}},
				locY.Key(): {Location: locY, WindowIndex: 2, Dirs: []string{"/tmp"}},
			},
			Panes: []Pane{p1, p2},
		}
		if _, err := RememberLocations(snap2); err != nil {
			t.Fatal(err)
		}

		snap3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap3.RecordPaneBinding(Pane{Location: locX, WindowIndex: 1, PaneIndex: 0, ID: "p1", Endpoint: "ep-b", Cwd: "/tmp"}, "podbox/rem-a", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(snap3)
		if err != nil {
			t.Fatal(err)
		}
		eps := recs[locX.Key()].AgentEndpoints["podbox/rem-a"]
		if !slices.Contains(eps, "") || !slices.Contains(eps, "ep-b") {
			t.Fatalf("expected p1 unverified only for rem-b not to preserve tracking for rem-a, got %q", eps)
		}
	})

	t.Run("ssh-sessiontype-first-option-wins", func(t *testing.T) {
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		if !startHasForeignRemoteAttach(`'ssh' '-o' 'SessionType=default' '-o' 'SessionType=none # fallback' 'host-a' 'ax' 'attach' 'rem-1'`, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
			t.Fatal("expected first-wins -o SessionType=default -o 'SessionType=none # fallback' to match")
		}
		if startHasForeignRemoteAttach(`'ssh' '-o' 'SessionType=none' '-o' 'SessionType=default' 'host-a' 'ax' 'attach' 'rem-1'`, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
			t.Fatal("expected first-wins -o SessionType=none -o SessionType=default to be rejected")
		}
	})
}

func TestCodexRoundFortyFourHardeningMux(t *testing.T) {
	t.Run("codex-verify-screen-not-bypassed-on-matching-or-empty-session-id", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		snap := herdrSnapshot{
			Panes: []herdrPane{{ID: "p1", Workspace: "w1", Tab: "t1", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("codex-a"))}}},
		}
		readB := func(string) (string, error) { return "thread codex-b", nil }
		verifyA := func(text, _ string) bool { return strings.Contains(text, "codex-a") }
		for _, tc := range []struct {
			name string
			sid  string
		}{
			{name: "matching-launch-id", sid: "codex-a"},
			{name: "empty-id", sid: ""},
		} {
			inv := Inventory{
				Panes: []Pane{{ID: "p1", PID: 811, Cmd: "codex", Agent: "codex", Tag: "codex-a", SessionID: tc.sid, SessionVerified: false}},
			}
			if _, _, err := verifyHerdrMovePane(snap, inv, "p1", AgentPlacement{
				Pane: "p1", Agent: "codex-a", NativePID: 811, Harness: "codex", VerifyScreen: verifyA,
			}, false, 0, "", readB, config.Default(), nil); err == nil {
				t.Fatalf("expected verifyHerdrMovePane (%s) to enforce VerifyScreen and reject switched screen", tc.name)
			}
			ds := desktopSnapshot{
				Inventory: Inventory{Panes: []Pane{{ID: "t1", Locator: "s:t.1", PID: 811, Cmd: "codex", Agent: "codex", Tag: "codex-a", SessionID: tc.sid, SessionVerified: false}}},
				terminals: map[string]desktopTerminal{
					"t1": {Address: "t1", State: "live", Foreground: &struct {
						PID       int
						Name, Cwd string
						Argv      []string
					}{PID: 811, Name: "codex"}, Labels: map[string]string{desktopAgent: "codex-a"}},
				},
			}
			src := Location{Instance: "core", SessionID: "sp1", WindowID: "tb1"}
			dst := Location{Instance: "core", SessionID: "sp1", WindowID: "tb2"}
			if err := (desktop{}).relocate(ds, "t1", src, dst, AgentPlacement{
				Agent: "codex-a", Pane: "t1", NativePID: 811, Harness: "codex", VerifyScreen: verifyA,
			}, map[string]string{}, nil, "", false); err == nil {
				t.Fatalf("expected desktop relocate (%s) to enforce VerifyScreen and reject switched screen", tc.name)
			}
		}

		if runtime.GOOS != "windows" {
			dir := t.TempDir()
			pid := os.Getpid()
			for _, tc := range []struct {
				name string
				tag  string
			}{
				{name: "matching-launch-id", tag: "codex-a"},
				{name: "empty-id", tag: ""},
			} {
				paneLine := "100:1\t$0\twork\t%5\t1\t@1\tsrc\t0\t" + tc.tag + "\t\tcodex\t" + dir + "\t" + strconv.Itoa(pid) + "\t0\t/dev/nonexistent-ax-tty\tcodex\t0\t0\n"
				dstLine := "100:1\t$0\twork\t%6\t2\t@2\tdst\t0\t\t\tzsh\t" + dir + "\t" + strconv.Itoa(pid+1) + "\t0\t/dev/nonexistent-ax-tty\tzsh\t0\t0\n"
				panesFile := filepath.Join(dir, "panes-"+tc.name+".txt")
				if err := os.WriteFile(panesFile, []byte(paneLine+dstLine), 0o600); err != nil {
					t.Fatal(err)
				}
				tmuxScript := "#!/bin/sh\ncase \"$1\" in\n-u) shift ;;\nesac\ncase \"$1\" in\nlist-panes)\n  cat " + shell.QuotePosix(panesFile) + "\n  exit 0\n  ;;\ncapture-pane)\n  printf 'thread codex-b\\n'\n  exit 0\n  ;;\n*)\n  exit 0\n  ;;\nesac\n"
				binDir := filepath.Join(dir, "bin-"+tc.name)
				if err := os.MkdirAll(binDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(tmuxScript), 0o755); err != nil {
					t.Fatal(err)
				}
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
				dst := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "dst"}
				if _, err := (tmux{}).PlaceAgent(dst, AgentPlacement{
					Agent: "codex-a", Pane: "%5", NativePID: pid, Harness: "codex", VerifyScreen: verifyA,
				}); err == nil {
					t.Fatalf("expected tmux PlaceAgent (%s) to enforce VerifyScreen and reject switched screen", tc.name)
				}
			}
		}
	})

	t.Run("untagged-local-and-mismatched-harness-and-reexec-rejected", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		cfg := config.Default()
		names := cfg.HarnessNames()
		if PaneCmdMayOwnHarnessForConfig(Pane{Cmd: "codex", Tag: "claude-1"}, "claude", names, cfg.Harnesses) {
			t.Fatal("expected PaneCmdMayOwnHarnessForConfig to reject bare codex for expected harness claude")
		}
		if PaneCmdMayOwnHarnessForConfig(Pane{Cmd: "2.1.76", Tag: "codex-1"}, "codex", names, cfg.Harnesses) {
			t.Fatal("expected PaneCmdMayOwnHarnessForConfig to reject claude semver binary for expected harness codex")
		}
		if !PaneCmdMayOwnHarnessForConfig(Pane{Cmd: "2.1.76", Tag: "claude-1"}, "claude", names, cfg.Harnesses) {
			t.Fatal("expected PaneCmdMayOwnHarnessForConfig to accept claude semver binary for expected harness claude")
		}

		snapUntagged := herdrSnapshot{Panes: []herdrPane{{ID: "p1", Workspace: "w1", Tab: "t1"}}}
		invUntagged := Inventory{Panes: []Pane{{ID: "p1", PID: 901, Cmd: "claude", Agent: "claude", SessionID: ""}}}
		if _, _, err := verifyHerdrMovePane(snapUntagged, invUntagged, "p1", AgentPlacement{
			Pane: "p1", Agent: "claude-1", NativePID: 901, Harness: "claude",
		}, false, 0, "", nil, cfg, nil); err == nil {
			t.Fatal("expected verifyHerdrMovePane to reject untagged local Claude pane with empty SessionID")
		}

		if err := live.StartDirect("claude-exec-1", pid, "/usr/bin/claude"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(p int) []string {
			if p == pid {
				return []string{"/usr/bin/codex"}
			}
			return nil
		}
		snapStale := herdrSnapshot{Panes: []herdrPane{{ID: "p2", Workspace: "w1", Tab: "t1", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("claude-exec-1"))}}}}
		invStale := Inventory{Panes: []Pane{{ID: "p2", PID: pid, Cmd: "codex", Agent: "codex", Tag: "claude-exec-1", SessionID: ""}}}
		if _, _, err := verifyHerdrMovePane(snapStale, invStale, "p2", AgentPlacement{
			Pane: "p2", Agent: "claude-exec-1", NativePID: pid, Harness: "claude",
		}, false, 0, "", nil, cfg, nil); err == nil {
			t.Fatal("expected verifyHerdrMovePane to reject stale claude tag on pane running codex even with registered PID")
		}
		if PaneMatchesRegisteredEntry(invStale.Panes[0], live.Snapshot()["claude-exec-1"], "claude", names, cfg.Harnesses) {
			t.Fatal("expected PaneMatchesRegisteredEntry to reject re-exec'd registered PID")
		}
	})

	t.Run("desktop-snapshot-does-not-refill-cleared-opencode-route-from-registered-pid", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		t.Setenv("XDG_STATE_HOME", stateDir)
		cfgPath := filepath.Join(root, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[harness]]\nname = \"oc\"\nformat = \"opencode\"\nlaunch = \"oc\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("ses_r44_home", pid, "oc"); err != nil {
			t.Fatal(err)
		}
		ocDir := filepath.Join(stateDir, "ax", "opencode-tui")
		if err := os.MkdirAll(ocDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ocDir, strconv.Itoa(pid)), []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		sockDir, err := os.MkdirTemp("", "r44oc-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		layout := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[{"pane":"p1","terminal":"t1a"}]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		appScript := "#!/bin/sh\nif [ \"$1\" = ls ]; then\n  printf '%s' " + shell.QuotePosix(layout) + "\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r44"}}
					case "terminal.list":
						res = map[string]any{"terminals": []any{map[string]any{
							"address":    "t1a",
							"state":      "live",
							"cwd":        root,
							"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1", desktopAgent: "ses_r44_home", desktopPID: strconv.Itoa(pid)},
							"foreground": map[string]any{"pid": pid, "name": "oc", "cwd": root, "argv": []string{"oc"}},
						}}}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()
		snap, err := (desktop{}).snapshot()
		if err != nil {
			t.Fatalf("desktop.snapshot: %v", err)
		}
		if len(snap.Panes) != 1 || snap.Panes[0].SessionID != "" {
			t.Fatalf("expected desktop.snapshot not to refill cleared OpenCode home-screen SessionID from registered PID, got %+v", snap.Panes)
		}
		dst := Location{Instance: "core-r44", SessionID: "sp2", Session: "two", WindowID: "tb2", Window: "dst"}
		if _, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: "ses_r44_home", Pane: "t1a", NativePID: pid, Harness: "oc"}); err == nil {
			t.Fatal("expected desktop PlaceAgent to refuse moving cleared OpenCode home-screen terminal")
		}
	})

	t.Run("session-pane-rejects-opencode-and-pi-aliases-and-interpreters", func(t *testing.T) {
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		cfgText := "[[harness]]\nname = \"oc\"\nformat = \"opencode\"\nlaunch = \"oc\"\n[[harness]]\nname = \"ocjs\"\nformat = \"opencode\"\nlaunch = \"bun /opt/custom/oc.ts\"\n[[harness]]\nname = \"mypi\"\nformat = \"pi\"\nlaunch = \"mypi\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfgText), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		for _, p := range []Pane{
			{ID: "z1", Locator: "tab:1", Cmd: "oc", PID: 0, Tag: "ses_a", SessionID: ""},
			{ID: "z2", Locator: "tab:2", Cmd: "bun", Start: "bun /opt/custom/oc.ts", PID: 0, Tag: "ses_a", SessionID: ""},
			{ID: "z3", Locator: "tab:3", Cmd: "bun", Start: "bun /usr/local/bin/opencode", PID: 0, Tag: "ses_a", SessionID: ""},
			{ID: "z4", Locator: "tab:4", Cmd: "mypi", PID: 0, Tag: "ses_a", SessionID: ""},
		} {
			if got, ok := SessionPane([]Pane{p}, "ses_a"); ok {
				t.Fatalf("expected SessionPane to reject stale tag on %+v, got %+v", p, got)
			}
		}
	})

	t.Run("untagged-failed-ps-pane-does-not-borrow-sibling-unverified-session", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		ps := []Pane{{ID: "%1", Cmd: "node", Tag: ""}}
		unv, _ := inspectTmuxForegroundBatchStatusForConfig(ps, []string{"/dev/nonexistent-ax-tty"}, map[string]bool{"claude": true}, nil, nil)
		if len(unv) != 0 || ps[0].paneUnverified || ps[0].paneUnverifiedIDs != "" {
			t.Fatalf("expected failed ps on untagged interpreter not to set paneUnverified or borrow IDs, unv=%+v pane=%+v", unv, ps[0])
		}
		scope := "tmux:/tmp/r44-empty-candidate.sock"
		locA := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@1", Window: "a"}
		locB := Location{Instance: "100:1", SessionID: "$0", Session: "work", WindowID: "@2", Window: "b"}
		now := time.Now().UTC()
		seed := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		seed.RecordPaneBinding(Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: "", Cwd: "/tmp"}, "podbox/rem-a", "ssh", false, now)
		if _, err := RememberLocations(seed); err != nil {
			t.Fatal(err)
		}
		pSibling := Pane{Location: locB, WindowIndex: 2, PaneIndex: 0, ID: "%2", Cmd: "ssh", Tag: "podbox/rem-a", Cwd: "/tmp"}
		pSibling.markUnverified("podbox/rem-a")
		pUntagged := Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cmd: "node", Tag: "", paneUnverified: true, Cwd: "/tmp"}
		if paneMatchesUnverifiedSession(pUntagged, "podbox/rem-a", map[string]bool{"podbox/rem-a": true}, true) {
			t.Fatal("expected untagged pane with empty paneUnverifiedIDs not to match sibling unverified session")
		}
		snap2 := Inventory{
			Scope:          scope,
			Complete:       true,
			unverifiedTags: map[string]bool{"podbox/rem-a": true},
			Windows: map[string]LocationRecord{
				locA.Key(): {Location: locA, WindowIndex: 1, Dirs: []string{"/tmp"}},
				locB.Key(): {Location: locB, WindowIndex: 2, Dirs: []string{"/tmp"}},
			},
			Panes: []Pane{pUntagged, pSibling},
		}
		if _, err := RememberLocations(snap2); err != nil {
			t.Fatal(err)
		}
		snap3 := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		snap3.RecordPaneBinding(Pane{Location: locA, WindowIndex: 1, PaneIndex: 0, ID: "%1", Endpoint: "ep-b", Cwd: "/tmp"}, "podbox/rem-a", "ssh", false, now.Add(2*time.Second))
		recs, err := RememberLocations(snap3)
		if err != nil {
			t.Fatal(err)
		}
		eps := recs[locA.Key()].AgentEndpoints["podbox/rem-a"]
		if !slices.Contains(eps, "") || !slices.Contains(eps, "ep-b") {
			t.Fatalf("expected untagged pane without candidate IDs not to preserve unpinned tracking or erase wildcard, got %q", eps)
		}
	})

	t.Run("herdr-host-repoint-during-reallocated-move-preserves-original-endpoint", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket herdr fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		cfgPath := filepath.Join(root, "config.toml")
		cfgA := "[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --\"\nraw_argv = true\n"
		cfgB := "[[host]]\nname = \"podbox\"\ntransport = \"env KUBECONFIG=/etc/b.yaml kubectl exec -it pod --\"\nraw_argv = true\n"
		if err := os.WriteFile(cfgPath, []byte(cfgA), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		epA := RemoteEndpointTag(config.Host{Name: "podbox", Transport: "env KUBECONFIG=/etc/a.yaml kubectl exec -it pod --", RawArgv: true})

		sockDir, err := os.MkdirTemp("", "r44h-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "herdr.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		stateSnap := herdrSnapshot{
			Workspaces: []herdrWorkspace{
				{ID: "w1", Label: "one"},
				{ID: "w2", Label: "two"},
			},
			Tabs: []herdrTab{
				{ID: "t1", Workspace: "w1", Label: "src"},
				{ID: "t2", Workspace: "w2", Label: "dst"},
			},
			Panes: []herdrPane{{
				ID: "p1", Workspace: "w1", Tab: "t1", Cwd: root,
				Tokens: map[string]string{
					"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("podbox/rem-1")),
					"ax_endpoint":  epA,
				},
			}},
		}
		tagged := map[string]map[string]string{}
		proc := herdrProcessInfo{
			Shell: 500,
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     611,
				Name:    "kubectl",
				Cmdline: "'kubectl' 'exec' '-it' 'pod' '--' 'ax' 'attach' 'rem-1'",
				Cwd:     root,
				Argv:    []string{"kubectl", "exec", "-it", "pod", "--", "ax", "attach", "rem-1"},
			}},
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var resp map[string]any
					mu.Lock()
					switch req.Method {
					case "session.snapshot":
						resp = map[string]any{"id": req.ID, "result": map[string]any{"snapshot": stateSnap}}
					case "pane.process_info":
						resp = map[string]any{"id": req.ID, "result": map[string]any{"process_info": proc}}
					case "pane.move":
						_ = os.WriteFile(cfgPath, []byte(cfgB), 0o600)
						moved := herdrPane{ID: "p1b", Workspace: "w2", Tab: "t2", Cwd: root, Tokens: map[string]string{}}
						stateSnap.Panes = []herdrPane{moved}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"move_result": map[string]any{"pane": moved, "changed": true}}}
					case "pane.report_metadata":
						pidStr, _ := req.Params["pane_id"].(string)
						if tagged[pidStr] == nil {
							tagged[pidStr] = map[string]string{}
						}
						if toks, ok := req.Params["tokens"].(map[string]any); ok {
							for k, v := range toks {
								if s, okS := v.(string); okS {
									tagged[pidStr][k] = s
								}
							}
						}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"ok": true}}
					default:
						resp = map[string]any{"id": req.ID, "result": map[string]any{}}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(resp)
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		dst := Location{Instance: sock, SessionID: "w2", Session: "two", WindowID: "t2", Window: "dst"}
		loc, err := h.PlaceAgent(dst, AgentPlacement{Agent: "podbox/rem-1", Pane: "p1", Title: "k8s", Endpoint: epA, RequireEndpoint: true})
		if err != nil {
			t.Fatalf("expected Herdr move to succeed and preserve epA when host repoints mid-move, got %v", err)
		}
		if loc.WindowID != "t2" {
			t.Fatalf("unexpected destination: %+v", loc)
		}
		mu.Lock()
		gotToks := tagged["p1b"]
		mu.Unlock()
		if gotToks["ax_endpoint"] != epA || herdrSession(gotToks) != "podbox/rem-1" {
			t.Fatalf("expected moved reallocated pane p1b to be retagged with podbox/rem-1 and epA, got %+v", gotToks)
		}
		recs, err := EditLocationHistory("herdr:"+sock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ps := recs[dst.Key()].Panes; len(ps) != 1 || ps[0].PaneID != "p1b" || ps[0].Endpoint != epA {
			t.Fatalf("expected persisted restore binding for p1b with epA, got %+v", ps)
		}
	})

	t.Run("ssh-sessiontype-concatenated-quotes-and-invalid-option", func(t *testing.T) {
		sHost := config.Host{Name: "devbox", Transport: "ssh -t host-b", Shell: "posix"}
		for _, valid := range []string{
			`'ssh' '-o' 'SessionType=def"au"lt' '-o' 'SessionType=none' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' "SessionType=def'au'lt" '-o' 'SessionType=none' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType="def"au"lt"' '-o' 'SessionType=none' 'host-a' 'ax' 'attach' 'rem-1'`,
		} {
			if !startHasForeignRemoteAttach(valid, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to resolve first-wins SessionType=default and match foreign attach", valid)
			}
		}
		for _, rejected := range []string{
			`'ssh' '-o' 'SessionType=n"on"e' '-o' 'SessionType=default' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType=default' '-o' 'SessionType=bogus' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType="default "' 'host-a' 'ax' 'attach' 'rem-1'`,
			`'ssh' '-o' 'SessionType=def"au"lt#comment' 'host-a' 'ax' 'attach' 'rem-1'`,
		} {
			if startHasForeignRemoteAttach(rejected, "ssh", "rem-1", []config.Host{sHost}, "devbox") {
				t.Fatalf("expected %q to be rejected by startHasForeignRemoteAttach", rejected)
			}
		}
	})
}

func TestCodexRoundFortyFiveHardeningMux(t *testing.T) {
	t.Run("registered-entry-does-not-fall-back-to-historical-start", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("claude-a", pid, "claude"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(int) []string { return nil }
		cfg := config.Default()
		p := Pane{ID: "%1", PID: pid, Cmd: "claude", Start: "claude"}
		if PaneMatchesRegisteredEntry(p, live.Snapshot()["claude-a"], "claude", cfg.HarnessNames(), cfg.Harnesses) {
			t.Fatal("expected PaneMatchesRegisteredEntry to fail closed when live argv is unavailable instead of comparing historical p.Start")
		}
	})

	t.Run("desktop-foreground-argv-overrides-stale-session-label", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		cfg := config.Default()
		term := desktopTerminal{
			Address: "t1",
			State:   "live",
			Cwd:     "/tmp",
			Labels:  map[string]string{desktopAgent: "sess-a", desktopPID: "501"},
			Foreground: &struct {
				PID       int
				Name, Cwd string
				Argv      []string
			}{PID: 501, Name: "claude", Cwd: "/tmp", Argv: []string{"claude", "--resume", "sess-b"}},
		}
		loc := Location{Instance: "core", SessionID: "sp1", WindowID: "tb1"}
		p := term.paneWithConfigAndHosts(loc, cfg.HarnessNames(), cfg.Harnesses, nil)
		if p.SessionID != "sess-b" {
			t.Fatalf("expected desktop live foreground argv claude --resume sess-b to override stale label sess-a, got %q", p.SessionID)
		}
		ds := desktopSnapshot{
			Inventory: Inventory{Panes: []Pane{p}},
			terminals: map[string]desktopTerminal{"t1": term},
		}
		dst := Location{Instance: "core", SessionID: "sp1", WindowID: "tb2"}
		if err := (desktop{}).relocate(ds, "t1", loc, dst, AgentPlacement{Agent: "sess-a", Pane: "t1", NativePID: 501, Harness: "claude"}, map[string]string{}, nil, "", false); err == nil {
			t.Fatal("expected desktop relocate to reject moving pane running claude --resume sess-b as sess-a")
		}
	})

	t.Run("desktop-cleared-pi-route-without-agent-clears-session-id", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		const piA = "12345678-1234-4321-9876-000000000091"
		if err := live.StartDirect(piA, pid, "pi --extension /state/ax/pi-tui/route.ts --session-id "+piA); err != nil {
			t.Fatal(err)
		}
		piDir := filepath.Join(stateDir, "ax", "pi-tui")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piDir, strconv.Itoa(pid)), []byte(piA+"\t"), 0o600); err != nil {
			t.Fatal(err)
		}
		sockDir, err := os.MkdirTemp("", "r45pi-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		layout := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[{"pane":"p1","terminal":"t1a"}]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		appScript := "#!/bin/sh\nif [ \"$1\" = ls ]; then\n  printf '%s' " + shell.QuotePosix(layout) + "\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r45"}}
					case "terminal.list":
						res = map[string]any{"terminals": []any{map[string]any{
							"address":    "t1a",
							"state":      "live",
							"cwd":        root,
							"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1", desktopAgent: piA, desktopPID: strconv.Itoa(pid)},
							"foreground": map[string]any{"pid": pid, "name": "pi", "cwd": root, "argv": []string{"pi"}},
						}}}
					default:
						res = map[string]any{}
					}
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()
		snap, err := (desktop{}).snapshot()
		if err != nil {
			t.Fatalf("desktop.snapshot: %v", err)
		}
		if len(snap.Panes) != 1 || snap.Panes[0].SessionID != "" {
			t.Fatalf("expected cleared Desktop Pi terminal without Agent to have empty SessionID, got %+v", snap.Panes)
		}
		if p, ok := liveSessionPaneForEndpointHosts(snap.Inventory, piA, "", false, nil); ok {
			t.Fatalf("expected cleared Desktop Pi terminal not to match liveSessionPaneForEndpointHosts, got %+v", p)
		}
	})

	t.Run("session-pane-rejects-fg-rejected-opencode-and-screen-mismatched-codex", func(t *testing.T) {
		pOC := Pane{ID: "%1", Locator: "w:1.0", Cmd: "opencode", Tag: "ses_a", SessionID: "", fgRejected: true}
		if got, ok := SessionPane([]Pane{pOC}, "ses_a"); ok {
			t.Fatalf("expected SessionPane to reject fgRejected opencode pane, got %+v", got)
		}
		pCodex := Pane{ID: "%2", Locator: "w:1.1", Cmd: "codex", Agent: "codex", Tag: "codex-a", SessionID: "", ScreenObserved: true, ScreenThreadID: "codex-unindexed"}
		if got, ok := SessionPane([]Pane{pCodex}, "codex-a"); ok {
			t.Fatalf("expected SessionPane to reject Codex pane whose observed screen shows another thread, got %+v", got)
		}
	})

	t.Run("herdr-single-hostreg-read-survives-repoint-during-pre-move-inspection", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket herdr fixture")
		}
		root := t.TempDir()
		t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
		t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
		hostA := config.Host{Name: "dynbox", Transport: "ssh -t host-a", Shell: "posix"}
		epA := RemoteEndpointTag(hostA)
		if err := hostreg.Register(hostreg.Record{Name: "dynbox", Transport: "ssh -t host-a", Shell: "posix"}); err != nil {
			t.Fatal(err)
		}

		sockDir, err := os.MkdirTemp("", "r45h-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "herdr.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		var mu sync.Mutex
		repointed := false
		stateSnap := herdrSnapshot{
			Workspaces: []herdrWorkspace{{ID: "w1", Label: "one"}, {ID: "w2", Label: "two"}},
			Tabs:       []herdrTab{{ID: "t1", Workspace: "w1", Label: "src"}, {ID: "t2", Workspace: "w2", Label: "dst"}},
			Panes: []herdrPane{{
				ID: "p1", Workspace: "w1", Tab: "t1", Cwd: root,
				Tokens: map[string]string{
					"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte("dynbox/rem-1")),
					"ax_endpoint":  epA,
				},
			}},
		}
		tagged := map[string]map[string]string{}
		proc := herdrProcessInfo{
			Shell: 500,
			Processes: []struct {
				PID                int
				Name, Cmdline, Cwd string
				Argv               []string
			}{{
				PID:     622,
				Name:    "ssh",
				Cmdline: "'ssh' '-t' 'host-a' 'ax' 'attach' 'rem-1'",
				Cwd:     root,
				Argv:    []string{"ssh", "-t", "host-a", "ax", "attach", "rem-1"},
			}},
		}
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     string         `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var resp map[string]any
					mu.Lock()
					switch req.Method {
					case "session.snapshot":
						resp = map[string]any{"id": req.ID, "result": map[string]any{"snapshot": stateSnap}}
					case "pane.process_info":
						if !repointed {
							repointed = true
							_ = hostreg.Register(hostreg.Record{Name: "dynbox", Transport: "ssh -t host-b", Shell: "posix"})
						}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"process_info": proc}}
					case "pane.move":
						moved := herdrPane{ID: "p1b", Workspace: "w2", Tab: "t2", Cwd: root, Tokens: map[string]string{}}
						stateSnap.Panes = []herdrPane{moved}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"move_result": map[string]any{"pane": moved, "changed": true}}}
					case "pane.report_metadata":
						pidStr, _ := req.Params["pane_id"].(string)
						if tagged[pidStr] == nil {
							tagged[pidStr] = map[string]string{}
						}
						if toks, ok := req.Params["tokens"].(map[string]any); ok {
							for k, v := range toks {
								if s, okS := v.(string); okS {
									tagged[pidStr][k] = s
								}
							}
						}
						resp = map[string]any{"id": req.ID, "result": map[string]any{"ok": true}}
					default:
						resp = map[string]any{"id": req.ID, "result": map[string]any{}}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(resp)
				}(conn)
			}
		}()

		h := herdr{socket: sock}
		dst := Location{Instance: sock, SessionID: "w2", Session: "two", WindowID: "t2", Window: "dst"}
		loc, err := h.PlaceAgent(dst, AgentPlacement{Agent: "dynbox/rem-1", Pane: "p1", Title: "ssh", Endpoint: epA, RequireEndpoint: true})
		if err != nil {
			t.Fatalf("expected Herdr move to use single pre-move hostreg snapshot and succeed, got %v", err)
		}
		if loc.WindowID != "t2" {
			t.Fatalf("unexpected destination: %+v", loc)
		}
		mu.Lock()
		gotToks := tagged["p1b"]
		mu.Unlock()
		if gotToks["ax_endpoint"] != epA || herdrSession(gotToks) != "dynbox/rem-1" {
			t.Fatalf("expected moved reallocated pane p1b to keep epA, got %+v", gotToks)
		}
		recs, err := EditLocationHistory("herdr:"+sock, nil)
		if err != nil {
			t.Fatal(err)
		}
		if ps := recs[dst.Key()].Panes; len(ps) != 1 || ps[0].PaneID != "p1b" || ps[0].Endpoint != epA {
			t.Fatalf("expected persisted restore binding for p1b with epA, got %+v", ps)
		}
	})
}

func TestCodexRoundFortySixHardeningMux(t *testing.T) {
	t.Run("desktop-non-claude-semver-and-opencode-argv-and-omitted-argv", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		cfg := config.Default()
		names := cfg.HarnessNames()
		loc := Location{Instance: "core", SessionID: "sp1", WindowID: "tb1"}

		nonClaude := desktopTerminal{
			Address: "t1",
			State:   "live",
			Cwd:     "/tmp",
			Foreground: &struct {
				PID       int
				Name, Cwd string
				Argv      []string
			}{PID: 999999, Name: "2.1.42", Cwd: "/tmp", Argv: []string{"/opt/tool/2.1.42", "--resume", "sess-a"}},
		}
		processArgvFn = func(int) []string { return []string{"/opt/tool/2.1.42", "--resume", "sess-a"} }
		if p := nonClaude.paneWithConfigAndHosts(loc, names, cfg.Harnesses, nil); p.SessionID != "" {
			t.Fatalf("expected unrelated /opt/tool/2.1.42 --resume sess-a not to claim sess-a, got %q", p.SessionID)
		}

		ocNoPlugin := desktopTerminal{
			Address: "t2",
			State:   "live",
			Cwd:     "/tmp",
			Labels:  map[string]string{desktopAgent: "ses_a", desktopPID: "502"},
			Foreground: &struct {
				PID       int
				Name, Cwd string
				Argv      []string
			}{PID: 502, Name: "opencode", Cwd: "/tmp", Argv: []string{"opencode", "-s", "ses_b"}},
		}
		if p := ocNoPlugin.paneWithConfigAndHosts(loc, names, cfg.Harnesses, nil); p.SessionID != "ses_b" {
			t.Fatalf("expected desktop opencode -s ses_b without plugin route to resolve ses_b instead of stale label ses_a, got %q", p.SessionID)
		}

		pAmbigNode := Pane{ID: "%9", Locator: "w:1.0", Cmd: "node", Start: "sh /tmp/ax-restore-123.sh", Tag: "ses_a", SessionID: "", paneUnverified: true}
		if got, ok := SessionPane([]Pane{pAmbigNode}, "ses_a"); ok {
			t.Fatalf("expected SessionPane to reject ambiguous generic node pane with restore spill script, got %+v", got)
		}
	})

	t.Run("desktop-omitted-argv-does-not-reassign-registered-pid-and-switched-pi-move-succeeds", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket desktop fixture")
		}
		oldArgv := processArgvFn
		t.Cleanup(func() { processArgvFn = oldArgv })
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		t.Setenv("XDG_STATE_HOME", stateDir)
		t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
		pid := os.Getpid()
		if live.ProcessStartedAt(pid).IsZero() {
			t.Skip("cannot read process start time")
		}
		if err := live.StartDirect("claude-reg-a", pid, "claude --resume claude-reg-a"); err != nil {
			t.Fatal(err)
		}
		processArgvFn = func(int) []string { return nil }

		sockDir, err := os.MkdirTemp("", "r46d-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		sock := filepath.Join(sockDir, "hc.sock")
		t.Setenv("HC_SOCKET", sock)
		binDir := filepath.Join(root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

		var mu sync.Mutex
		mode := "omitted-argv"
		parked := false
		movedToDst := false
		piA := "12345678-1234-4321-9876-000000000081"
		piB := "12345678-1234-4321-9876-000000000082"
		codexA := "019aa999-1111-7222-8333-444444444481"
		codexB := "019bb999-1111-7222-8333-444444444482"
		t1Labels := map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1"}
		launchedNew := false
		layoutFile := filepath.Join(root, "layout.json")
		writeLayout := func(v string) {
			_ = os.WriteFile(layoutFile, []byte(v), 0o600)
		}
		layoutSrc := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[{"pane":"p1","terminal":"t1a"}]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		layoutParked := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[]}]}]}`
		layoutDst := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[{"pane":"p1","terminal":"t1a"}]}]}]}`
		layoutBoth := `{"spaces":[{"id":"sp1","name":"one","tabs":[{"id":"tb1","name":"src","terminals":[{"pane":"p1","terminal":"t1a"}]}]},{"id":"sp2","name":"two","tabs":[{"id":"tb2","name":"dst","terminals":[{"pane":"p2","terminal":"t2a"}]}]}]}`
		writeLayout(layoutSrc)

		parkFlag := filepath.Join(root, "park.flag")
		appScript := "#!/bin/sh\nif [ \"$1\" = do ] && [ \"$2\" = terminal.park ]; then\n  touch " + shell.QuotePosix(parkFlag) + "\n  printf '%s' " + shell.QuotePosix(layoutParked) + " > " + shell.QuotePosix(layoutFile) + "\n  printf '{}'\n  exit 0\nfi\nif [ \"$1\" = ls ]; then\n  cat " + shell.QuotePosix(layoutFile) + "\n  exit 0\nfi\nprintf '{}'\n"
		if err := os.WriteFile(filepath.Join(binDir, "herdr-app"), []byte(appScript), 0o755); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req struct {
						ID     int            `json:"id"`
						Method string         `json:"method"`
						Params map[string]any `json:"params"`
					}
					if err := json.NewDecoder(c).Decode(&req); err != nil {
						return
					}
					var res any
					mu.Lock()
					if _, err := os.Stat(parkFlag); err == nil && !parked {
						parked = true
						delete(t1Labels, "herdr.space")
						delete(t1Labels, "herdr.tab")
					}
					switch req.Method {
					case "hello":
						res = map[string]any{"generation": 1, "core": map[string]any{"id": "core-r46"}}
					case "terminal.list":
						switch mode {
						case "omitted-argv":
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t1a",
								"state":      "live",
								"cwd":        root,
								"labels":     t1Labels,
								"foreground": map[string]any{"pid": pid, "name": "claude", "cwd": root},
							}}}
						case "switched-pi":
							res = map[string]any{"terminals": []any{map[string]any{
								"address":    "t1a",
								"state":      "live",
								"cwd":        root,
								"labels":     t1Labels,
								"foreground": map[string]any{"pid": pid, "name": "pi", "cwd": root, "argv": []string{"pi"}},
							}}}
						case "codex-cold-launch":
							terms := []any{map[string]any{
								"address":    "t1a",
								"state":      "live",
								"cwd":        root,
								"labels":     map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1", desktopAgent: codexA, desktopPID: strconv.Itoa(pid)},
								"foreground": map[string]any{"pid": pid, "name": "codex", "cwd": root, "argv": []string{"codex", "resume", codexA}},
							}}
							if launchedNew {
								terms = append(terms, map[string]any{
									"address":    "t2a",
									"state":      "live",
									"cwd":        root,
									"labels":     map[string]string{"herdr.space": "sp2", "herdr.tab": "tb2", desktopAgent: codexA, desktopPID: strconv.Itoa(pid + 1)},
									"foreground": map[string]any{"pid": pid + 1, "name": "codex", "cwd": root, "argv": []string{"codex", "resume", codexA}},
								})
							}
							res = map[string]any{"terminals": terms}
						}
					case "terminal.label":
						if lbls, ok := req.Params["labels"].(map[string]any); ok {
							for k, v := range lbls {
								if s, okS := v.(string); okS {
									t1Labels[k] = s
								}
							}
							if t1Labels["herdr.tab"] == "tb2" {
								movedToDst = true
								writeLayout(layoutDst)
							}
						}
						res = map[string]any{}
					case "terminal.run":
						launchedNew = true
						writeLayout(layoutBoth)
						res = map[string]any{"address": "t2a", "state": "live"}
					case "terminal.read":
						res = map[string]any{"text": "thread " + codexB}
					default:
						res = map[string]any{}
					}
					mu.Unlock()
					_ = json.NewEncoder(c).Encode(map[string]any{"id": req.ID, "result": res})
				}(conn)
			}
		}()

		snap, err := (desktop{}).snapshot()
		if err != nil {
			t.Fatalf("desktop.snapshot omitted argv: %v", err)
		}
		if len(snap.Panes) != 1 || snap.Panes[0].SessionID != "" {
			t.Fatalf("expected desktop.snapshot to skip registered PID assignment when live argv is unavailable, got %+v", snap.Panes)
		}

		live.Remove("claude-reg-a")
		if err := live.StartDirect(piA, pid, "pi --extension /state/ax/pi-tui/route.ts --session-id "+piA); err != nil {
			t.Fatal(err)
		}
		piDir := filepath.Join(stateDir, "ax", "pi-tui")
		if err := os.MkdirAll(piDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(piDir, strconv.Itoa(pid)), []byte(piA+"\t"+piB), 0o600); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		mode = "switched-pi"
		t1Labels = map[string]string{"herdr.space": "sp1", "herdr.tab": "tb1", desktopAgent: piA, desktopPID: strconv.Itoa(pid)}
		mu.Unlock()
		dst := Location{Instance: "core-r46", SessionID: "sp2", Session: "two", WindowID: "tb2", Window: "dst"}
		loc, err := (desktop{}).PlaceAgent(dst, AgentPlacement{Agent: piB, Pane: "t1a", NativePID: pid, Harness: "pi"})
		if err != nil || loc.WindowID != "tb2" || !movedToDst {
			t.Fatalf("expected switched Pi session move (launch=%s active=%s) to succeed across relabel+park, loc=%+v err=%v", piA, piB, loc, err)
		}

		mu.Lock()
		mode = "codex-cold-launch"
		writeLayout(layoutSrc)
		mu.Unlock()
		locCodex, err := (desktop{}).PlaceAgent(dst, AgentPlacement{
			Agent:        codexA,
			Pane:         "",
			Command:      "codex resume " + codexA,
			Harness:      "codex",
			VerifyScreen: func(text, _ string) bool { return strings.Contains(text, codexA) },
		})
		if err != nil || locCodex.WindowID != "tb2" {
			t.Fatalf("expected cold Codex launch not to hijack switched terminal t1a displaying codexB, loc=%+v err=%v", locCodex, err)
		}
		mu.Lock()
		didLaunch := launchedNew
		mu.Unlock()
		if !didLaunch {
			t.Fatal("expected Desktop to launch new terminal t2a instead of relocating switched terminal t1a")
		}
	})
}
