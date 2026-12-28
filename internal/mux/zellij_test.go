//go:build unix

package mux

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func fakeZellij(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	log, inventory := filepath.Join(dir, "commands"), filepath.Join(dir, "panes.json")
	t.Setenv("AX_CONFIG", filepath.Join(dir, "absent.toml"))
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
	t.Setenv("ZELLIJ_PANE_ID", "1")
	t.Setenv("AX_ZELLIJ_LOG", log)
	t.Setenv("AX_ZELLIJ_PANES", inventory)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_ZELLIJ_LOG"
printf '\n' >> "$AX_ZELLIJ_LOG"
if [ "$1" = --session ]; then shift 2; fi
if [ "$2" = "$AX_ZELLIJ_FAIL" ]; then printf 'fixture failure\n' >&2; exit 7; fi
case "$1:$2" in
 list-sessions:--short) printf 'fixture\nexited\n' ;;
 list-sessions:*) printf 'fixture [Created 1s ago]\nexited [Created 2s ago] (EXITED - attach to resurrect)\n' ;;
 action:list-panes) cat "$AX_ZELLIJ_PANES" ;;
 action:new-tab) printf 'fixture warning\n' >&2; printf '%s\n' "${AX_ZELLIJ_TAB-3}" ;;
 action:new-pane)
  if [ "$3" = --help ]; then
   if [ "$AX_ZELLIJ_OLD" != 1 ]; then printf '%s\n' '--pane-id --no-focus'; fi
  else printf 'terminal_9\n'; fi ;;
 action:dump-screen) printf 'old\nrecent\nlatest\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "zellij"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	writeZellijPanes(t, inventory, []zellijPane{{ID: 7, TabID: 3, TabName: "renamed tab", Title: "renamed pane", Command: "claude --resume chat", Start: "claude --resume chat"}})
	return log, inventory
}

func writeZellijPanes(t *testing.T, path string, panes []zellijPane) {
	t.Helper()
	data, err := json.Marshal(panes)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestZellijSessionOperations(t *testing.T) {
	log, _ := fakeZellij(t)
	z := zellij{}
	for _, tc := range []struct {
		name string
		run  func(string) error
		want string
	}{
		{"send", func(id string) error { return z.Send(id, "-literal ; $(false)", true) }, "<action><write-chars><--pane-id><terminal_7><--><-literal ; $(false)>"},
		{"paste", func(id string) error { return z.Send(id, "first\nsecond", true) }, "<action><paste><--pane-id><terminal_7><--><first\nsecond>"},
		{"interrupt", z.Interrupt, "<action><send-keys><--pane-id><terminal_7><Ctrl c>"},
		{"close", z.CloseWindow, "<action><close-pane><--pane-id><terminal_7>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, id := range []string{"chat", "missing"} {
				if err := os.WriteFile(log, nil, 0600); err != nil {
					t.Fatal(err)
				}
				err := tc.run(id)
				if (err == nil) != (id == "chat") {
					t.Fatalf("%s: %v", id, err)
				}
				data, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(data), tc.want) != (id == "chat") || strings.Contains(string(data), "focus-pane") || strings.Contains(string(data), "close-tab") || strings.Contains(string(data), "<--session><exited>") {
					t.Fatalf("unsafe or missing pane operation: %s", data)
				}
				if id == "chat" && (tc.name == "send" || tc.name == "paste") && !strings.Contains(string(data), "<send-keys><--pane-id><terminal_7><Enter>") {
					t.Fatalf("missing targeted submission: %s", data)
				}
			}
		})
	}
	if got := z.PaneTail("chat", 2); got != "recent\nlatest" {
		t.Fatalf("pane tail = %q", got)
	}
	t.Setenv("AX_ZELLIJ_FAIL", "write-chars")
	if err := z.Send("chat", "text", true); err == nil || !strings.Contains(err.Error(), "fixture failure") {
		t.Fatalf("write failure lost: %v", err)
	}
}

func TestZellijPanesRejectStaleIdentity(t *testing.T) {
	_, file := fakeZellij(t)
	base := zellijPane{ID: 7, Title: "ax-session:chat", Command: "/bin/cat", Start: "/bin/cat", TabName: "same name"}
	for _, kind := range []string{"tag", "shell", "exited", "held", "suppressed", "plugin", "renamed"} {
		p := base
		switch kind {
		case "shell":
			p.Command = "/bin/bash"
		case "exited":
			p.Exited = true
		case "held":
			p.Held = true
		case "suppressed":
			p.Suppressed = true
		case "plugin":
			p.Plugin = true
		case "renamed":
			p.Title, p.Command, p.Start = "my pane", "claude", `claude --resume chat`
		}
		writeZellijPanes(t, file, []zellijPane{p})
		pane, ok := SessionPane((zellij{}).Panes(), "chat")
		if want := kind == "tag" || kind == "renamed"; ok != want || ok && pane.Target() != "fixture/terminal_7" {
			t.Fatalf("%s: pane=%+v found=%t", kind, pane, ok)
		}
	}
}

func TestZellijRenamedExecRequiresRunningCommand(t *testing.T) {
	_, file := fakeZellij(t)
	const start = `/bin/sh -c exec '/bin/claude' '--resume' 'chat'`
	for _, tc := range []struct {
		command, start string
		match          bool
	}{
		{"/bin/claude --resume chat", start, true},
		{"/bin/claude --resume other", start, false},
		{"/bin/cat", start, false},
		{"/bin/claude --resume chat", start + "; exit", false},
	} {
		writeZellijPanes(t, file, []zellijPane{{ID: 7, Title: "renamed", Command: tc.command, Start: tc.start}})
		if _, ok := SessionPane((zellij{}).Panes(), "chat"); ok != tc.match {
			t.Fatalf("command=%q start=%q: matched=%t", tc.command, tc.start, ok)
		}
	}
}

func TestZellijFocusUsesSessionAndPane(t *testing.T) {
	log, _ := fakeZellij(t)
	for _, target := range []string{"fixture/terminal_7", "other session/terminal_7"} {
		if err := (zellij{}).Focus(target); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := os.ReadFile(log)
	for _, want := range []string{"<--session><fixture><action><focus-pane-id><terminal_7>", "<--session><fixture><action><switch-session><--pane-id><terminal_7><--><other session>"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %s in %s", want, data)
		}
	}
	for _, target := range []string{"", "tab name", "fixture/terminal_-1", "fixture/terminal_7;kill"} {
		if err := (zellij{}).Focus(target); err == nil {
			t.Fatalf("invalid target accepted: %q", target)
		}
	}
}

func TestZellijOpenTargetsNewShellAndRollsBackFailures(t *testing.T) {
	log, inventory := fakeZellij(t)
	writeZellijPanes(t, inventory, []zellijPane{{ID: 1, TabID: 0, Command: "bash"}, {ID: 7, TabID: 3, Command: "bash"}})
	z := zellij{}
	if err := z.Open("/project with spaces", "project", "exec cat", "chat", "", false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	calls := string(data)
	for _, want := range []string{"<new-tab><--no-focus><--name><ax:project><--cwd></project with spaces>", "<new-pane><--in-place><--pane-id><7><--no-focus><--close-on-exit><--name><ax-session:chat>", "<--></bin/sh><-c><exec cat>"} {
		if !strings.Contains(calls, want) {
			t.Fatalf("missing %s in %s", want, calls)
		}
	}
	if strings.Contains(calls, "focus-pane-id") || strings.Contains(calls, "close-tab") {
		t.Fatalf("background open changed focus or closed a tab: %s", calls)
	}
	t.Setenv("AX_ZELLIJ_TAB", "unavailable")
	if err := z.Open("", "project", "cat", "chat", "", false); err == nil {
		t.Fatal("accepted invalid tab ID")
	}
	data, _ = os.ReadFile(log)
	if strings.Contains(string(data), "<close-tab-by-id>") {
		t.Fatal("closed a tab without receiving its ID")
	}
	t.Setenv("AX_ZELLIJ_TAB", "3")
	t.Setenv("AX_ZELLIJ_FAIL", "list-panes")
	if err := z.Open("", "project", "cat", "chat", "", false); err == nil {
		t.Fatal("inventory failure accepted")
	}
	data, _ = os.ReadFile(log)
	if !strings.Contains(string(data), "<--session><fixture><action><close-tab-by-id><3>") {
		t.Fatalf("new tab not rolled back: %s", data)
	}
	t.Setenv("AX_ZELLIJ_FAIL", "")
	t.Setenv("AX_ZELLIJ_OLD", "1")
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := z.Open("", "project", "cat", "chat", "", false); err == nil || !strings.Contains(err.Error(), "0.46") {
		t.Fatalf("old CLI: %v", err)
	}
	data, _ = os.ReadFile(log)
	if strings.Contains(string(data), "<new-tab>") {
		t.Fatalf("old CLI created a tab: %s", data)
	}
	if err := z.Open("", "project", " \n", "chat", "", false); err == nil {
		t.Fatal("empty command accepted")
	}
}

func TestZellijPreservesSavedSession(t *testing.T) {
	log, _ := fakeZellij(t)
	z := zellij{}
	if err := z.open("", "test", "cat", "chat", "exited", true, false); err == nil {
		t.Fatal("accepted an exited session")
	}
	if _, err := z.createLocation(Location{}, "exited"); err == nil {
		t.Fatal("recreated a saved session")
	}
	calls := readFile(t, log)
	for _, cmd := range []string{"<attach>", "<rename-tab-by-id>", "<--in-place>", "<kill-session>"} {
		if strings.Contains(calls, cmd) {
			t.Fatal(calls)
		}
	}
	t.Setenv("AX_ZELLIJ_FAIL", "list-panes")
	if _, err := z.createLocation(Location{SessionID: "fixture", Session: "fixture"}, "new"); err == nil {
		t.Fatal("ignored failed inventory")
	}
	if calls = readFile(t, log); !strings.Contains(calls, "<close-tab-by-id><3>") {
		t.Fatal(calls)
	}
}

func TestClosedLaunchZellijRefusesDuplicateTab(t *testing.T) {
	log, _ := fakeZellij(t)
	parent := Location{SessionID: "fixture", Session: "fixture"}
	for _, command := range []string{"", "fixture"} {
		err := (zellij{}).LaunchInParent(parent, AgentPlacement{Title: "renamed tab", Command: command, ExactTitle: true, CreateOnly: true})
		if err != errClosedChanged {
			t.Fatalf("duplicate tab for %q: %v", command, err)
		}
	}
	if calls := readFile(t, log); strings.Contains(calls, "<new-tab>") {
		t.Fatalf("created duplicate tab: %s", calls)
	}
}

func TestZellijLaunchInParentUsesExactNativeName(t *testing.T) {
	log, _ := fakeZellij(t)
	t.Setenv("ZELLIJ_SESSION_NAME", "caller")
	z := zellij{}
	launch := AgentPlacement{Agent: "chat", Title: "review", ExactTitle: true, Command: "cat"}
	if err := z.LaunchInParent(Location{SessionID: "fixture", Session: "fixture"}, launch); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(log)
	for _, want := range []string{"<--session><fixture><action><new-tab><--no-focus><--name><review>", "<--session><fixture><action><new-pane><--in-place><--pane-id><7>", "<--session><caller><action><switch-session><--pane-id><terminal_7><--><fixture>"} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("missing %s in %s", want, data)
		}
	}
	if err := os.WriteFile(log, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := z.LaunchInParent(Location{SessionID: "gone", Session: "gone"}, launch); err == nil {
		t.Fatal("accepted stale parent")
	}
	data, _ = os.ReadFile(log)
	if strings.Contains(string(data), "<new-tab>") || strings.Contains(string(data), "<attach>") {
		t.Fatalf("created a target after the parent disappeared: %s", data)
	}
}

func TestTailLines(t *testing.T) {
	if got := tailLines("a\nb\nc\nd\n", 2); got != "c\nd" {
		t.Errorf("tailLines = %q", got)
	}
	if got := tailLines("a\nb", 5); got != "a\nb" {
		t.Errorf("tailLines fewer-than-n = %q", got)
	}
}

func TestZellijHarnessProcess(t *testing.T) {
	if os.Getenv("AX_TEST_ZELLIJ_HARNESS") != "1" {
		return
	}
	if _, err := term.MakeRaw(int(os.Stdin.Fd())); err != nil {
		panic(err)
	}
	fmt.Print("\x1b[?2004hREADY\r\n")
	buf := make([]byte, 4096)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			panic(err)
		}
		if n == 1 {
			switch buf[0] {
			case 3:
				os.Exit(130)
			case 'q':
				os.Exit(0)
			case 'f':
				os.Exit(7)
			}
		}
		fmt.Printf("INPUT:%s\r\n", hex.EncodeToString(buf[:n]))
	}
}

func TestZellijNativeIntegration(t *testing.T) {
	if os.Getenv("AX_TEST_ZELLIJ") != "1" {
		t.Skip("AX_TEST_ZELLIJ=1 enables isolated native sessions")
	}
	clearMuxHost(t)
	binary, err := exec.LookPath("zellij")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("/tmp", "ax-z-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for key, value := range map[string]string{
		"HOME": root, "XDG_CONFIG_HOME": root + "/config", "XDG_CACHE_HOME": root + "/cache", "XDG_STATE_HOME": root + "/state",
		"ZELLIJ_SOCKET_DIR": root + "/s", "ZELLIJ_CONFIG_FILE": root + "/zellij.kdl", "AX_CONFIG": root + "/ax.toml",
		"ZELLIJ": "", "ZELLIJ_SESSION_NAME": "", "ZELLIJ_PANE_ID": "", "TMUX": "", "AX_TEST_ZELLIJ_HARNESS": "1",
	} {
		t.Setenv(key, value)
	}
	files := map[string]string{
		"zellij.kdl": "web_server false\nsession_serialization false\nshow_release_notes false\nshow_startup_tips false\nshow_setup_screen false\ndefault_shell \"/bin/bash\"\n",
		"layout.kdl": "layout {\n pane command=\"/bin/bash\" {\n args \"--noprofile\" \"--norc\"\n }\n}\n",
		"ax.toml":    fmt.Sprintf("offline=true\nauto_stores=false\ndefault_location='all'\nmux_prefix='off'\n[[harness]]\nname=%q\n", filepath.Base(os.Args[0])),
	}
	candidate := os.Getenv("AX_TEST_BINARY")
	const chatID = "11111111-2222-4333-8444-555555555555"
	if candidate != "" {
		files["zellij.kdl"] += fmt.Sprintf("keybinds {\n shared_except \"locked\" {\n bind \"Alt a\" {\n Run %q \"pick\" { floating true; close_on_exit true; }\n }\n bind \"Alt A\" {\n Run %q \"new\" { floating true; close_on_exit true; }\n }\n }\n}\n", candidate, candidate)
		files["ax.toml"] += fmt.Sprintf("[[harness]]\nname='claude'\nresume_argv=%s\n", fixtureArgv(t, os.Args[0], "-test.run=^TestZellijHarnessProcess$", "resume", "{id}"))
		store := filepath.Join(root, ".claude", "projects", "fixture")
		if err := os.MkdirAll(store, 0700); err != nil {
			t.Fatal(err)
		}
		transcript := fmt.Sprintf("{\"type\":\"user\",\"timestamp\":\"2026-12-10T12:00:00Z\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"content\":\"native picker fixture\"}}\n", chatID, root)
		if err := os.WriteFile(filepath.Join(store, chatID+".jsonl"), []byte(transcript), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	client := exec.Command(binary, "--new-session-with-layout", root+"/layout.kdl", "--session", "fixture")
	client.Env = append(os.Environ(), "TERM=xterm-256color")
	// Zellij's floating picker gets only half the terminal width; leave
	// enough room for the Session count as well as the Locations sidebar.
	terminal, err := pty.StartWithSize(client, &pty.Winsize{Rows: 40, Cols: 260})
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.Create(filepath.Join(root, "terminal-output"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { output.Close() })
	go func() { io.Copy(output, terminal) }()
	t.Cleanup(func() {
		for _, name := range []string{"fixture", "other", "sidebar"} {
			exec.Command(binary, "kill-session", name).Run()
		}
		terminal.Close()
		client.Process.Kill()
		client.Wait()
	})
	await := func(check func() bool) {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for !check() {
			if time.Now().After(deadline) {
				frame, _ := os.ReadFile(output.Name())
				t.Fatalf("native Zellij condition not met: %s", frame[max(0, len(frame)-4000):])
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	await(func() bool { p, err := zellijPanes("fixture"); return err == nil && len(p) > 0 })
	t.Setenv("ZELLIJ", "1")
	t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
	t.Setenv("ZELLIJ_PANE_ID", "0")
	if _, err := terminal.Write([]byte("\r")); err != nil {
		t.Fatal(err)
	}
	z := zellij{}
	// A custom harness (unlike Codex) uses an explicit resume flag. The
	// positional argument ends Go's own test flag parsing.
	command := "exec " + shell.QuotePosix(os.Args[0]) + " '-test.run=^TestZellijHarnessProcess$' fixture --resume chat"
	run := func(owner string, args ...string) string {
		t.Helper()
		out, err := zellijOutput(owner, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	activeTab := func() int {
		var tabs []struct {
			ID     int  `json:"tab_id"`
			Active bool `json:"active"`
		}
		if err := json.Unmarshal([]byte(run("fixture", "action", "list-tabs", "--json")), &tabs); err != nil {
			t.Fatal(err)
		}
		for _, tab := range tabs {
			if tab.Active {
				return tab.ID
			}
		}
		return -1
	}
	project := root + "/project with spaces"
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	await(func() bool { return activeTab() >= 0 })
	tab := run("fixture", "action", "new-tab", "--name", "locations-test", "--no-focus")
	if _, err := strconv.Atoi(tab); err != nil {
		t.Fatalf("test tab creation returned %q: %v", tab, err)
	}
	loc := Location{Session: "fixture", SessionID: "fixture", WindowID: tab}
	for _, action := range []string{"rename", "left", "close"} {
		if err := ChangeLocation(zellij{}, loc, action, "locations-renamed", Location{}); err != nil {
			t.Fatal(err)
		}
		if action == "rename" {
			await(func() bool {
				return strings.Contains(run("fixture", "action", "list-tabs", "--json"), "locations-renamed")
			})
		}
	}

	before := activeTab()
	for _, exit := range []string{"q", "f", "Ctrl c", "close"} {
		t.Run(exit, func(t *testing.T) {
			if err := z.Open(project, "agent", command, "chat", "", false); err != nil {
				t.Fatal(err)
			}
			await(func() bool { return strings.Contains(z.PaneTail("chat", 20), "READY") })
			p, ok := SessionPane(z.Panes(), "chat")
			if !ok {
				t.Fatal("opened pane not identified")
			}
			owner, id, err := splitZellijTarget(p.Target())
			if err != nil {
				t.Fatal(err)
			}
			if activeTab() != before {
				t.Fatal("background open changed the active tab")
			}
			_, tab, _ := strings.Cut(p.Window, "/")
			rows, err := zellijPanes(owner)
			if err != nil {
				t.Fatal(err)
			}
			anchor := -1
			for _, row := range rows {
				if strconv.Itoa(row.TabID) == tab && !row.Plugin && row.Suppressed {
					anchor = row.ID
				}
			}
			if anchor < 0 {
				t.Fatal("underlying shell is not suspended")
			}
			sibling := run(owner, "action", "new-pane", "--tab-id", tab, "--no-focus", "--", "/bin/cat")
			if err := z.Send("chat", "literal ; $(false)\nsecond", true); err != nil {
				t.Fatal(err)
			}
			await(func() bool {
				return strings.Contains(z.PaneTail("chat", 20), hex.EncodeToString([]byte("literal ; $(false)\nsecond")))
			})
			if got := run(owner, "action", "dump-screen", "--pane-id", sibling); got != "" {
				t.Fatalf("input reached sibling: %q", got)
			}
			if activeTab() != before {
				t.Fatal("send or preview changed focus")
			}
			run(owner, "action", "rename-pane", "--pane-id", id, "renamed pane")
			run(owner, "action", "rename-tab-by-id", tab, "renamed tab")
			if got, ok := SessionPane(z.Panes(), "chat"); !ok || got.Target() != p.Target() {
				rows, _ := zellijPanes(owner)
				t.Fatalf("renaming lost native identity: %+v %t; native=%+v; matched=%+v", got, ok, rows, z.Panes())
			}
			if err := z.Focus(p.Target()); err != nil {
				t.Fatal(err)
			}
			if strconv.Itoa(activeTab()) != tab {
				t.Fatal("focus did not select target tab")
			}
			if exit == "close" {
				err = z.CloseWindow("chat")
			} else {
				_, err = zellijOutput(owner, "action", "send-keys", "--pane-id", id, exit)
			}
			if err != nil {
				t.Fatal(err)
			}
			await(func() bool {
				rows, err := zellijPanes(owner)
				if err != nil {
					return false
				}
				for _, p := range rows {
					if p.ID == anchor && strconv.Itoa(p.TabID) == tab && !p.Plugin && !p.Suppressed && strings.Contains(p.Command, "bash") && p.TabName == "renamed tab" {
						return true
					}
				}
				return false
			})
			if _, ok := SessionPane(z.Panes(), "chat"); ok {
				t.Fatal("returned shell still identified as harness")
			}
			if err := z.Send("chat", "must not execute", true); err == nil {
				t.Fatal("stale send entered shell")
			}
			rows, err = zellijPanes(owner)
			if err != nil {
				t.Fatal(err)
			}
			foundSibling := false
			for _, row := range rows {
				foundSibling = foundSibling || !row.Plugin && "terminal_"+strconv.Itoa(row.ID) == sibling
			}
			if !foundSibling {
				t.Fatal("sibling was closed")
			}
			if _, err := zellijOutput(owner, "action", "write-chars", "--pane-id", strconv.Itoa(anchor), "printf 'SHELL_%s\\n' READY\n"); err != nil {
				t.Fatal(err)
			}
			await(func() bool {
				return strings.Contains(run(owner, "action", "dump-screen", "--pane-id", strconv.Itoa(anchor)), "SHELL_READY")
			})
			run(owner, "action", "close-tab-by-id", tab)
		})
	}
	if err := z.Open(project, "instant", "exit 0", "instant", "", true); err != nil {
		t.Fatal(err)
	}
	instantTab := activeTab()
	if instantTab == before {
		t.Fatal("instant exit lost requested focus")
	}
	await(func() bool {
		rows, err := zellijPanes("fixture")
		if err != nil {
			return false
		}
		for _, p := range rows {
			if p.TabID == instantTab && !p.Plugin && !p.Suppressed && strings.Contains(p.Command, "bash") {
				return true
			}
		}
		return false
	})
	run("fixture", "action", "close-tab-by-id", strconv.Itoa(instantTab))
	if err := os.WriteFile(filepath.Join(root, "ax.toml"), []byte("mux_close_on_exit=true\n"+files["ax.toml"]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := z.Open(project, "closing", command, "chat", "", false); err != nil {
		t.Fatal(err)
	}
	await(func() bool { return strings.Contains(z.PaneTail("chat", 10), "READY") })
	closing, _ := SessionPane(z.Panes(), "chat")
	_, closingTab, _ := strings.Cut(closing.Window, "/")
	if err := z.Send("chat", "q", false); err != nil {
		t.Fatal(err)
	}
	await(func() bool {
		rows, err := zellijPanes("fixture")
		if err != nil {
			return false
		}
		for _, p := range rows {
			if strconv.Itoa(p.TabID) == closingTab {
				return false
			}
		}
		return true
	})
	if err := os.WriteFile(filepath.Join(root, "ax.toml"), []byte(files["ax.toml"]), 0600); err != nil {
		t.Fatal(err)
	}
	if candidate != "" {
		openShortcut := func(key, verb, want string) string {
			t.Helper()
			if _, err := terminal.Write([]byte("\x1b" + key)); err != nil {
				t.Fatal(err)
			}
			picker := ""
			await(func() bool {
				rows, err := zellijPanes("fixture")
				if err != nil {
					return false
				}
				for _, p := range rows {
					if !p.Plugin && strings.Contains(p.Command, candidate+" "+verb) {
						picker = "terminal_" + strconv.Itoa(p.ID)
						return true
					}
				}
				return false
			})
			await(func() bool {
				return strings.Contains(run("fixture", "action", "dump-screen", "--pane-id", picker), want)
			})
			return picker
		}
		var target string
		var first broker.Info
		var initialTab int
		for i := 0; i < 2; i++ {
			picker := openShortcut("a", "pick", "native picker fixture")
			if i == 0 {
				frame := run("fixture", "action", "dump-screen", "--pane-id", picker)
				if !strings.Contains(frame, "› All Locations") {
					t.Fatal("Locations missing from Zellij picker")
				}
				keys := func(args ...string) {
					run("fixture", append([]string{"action", "send-keys", "--pane-id", picker}, args...)...)
				}
				frameContains := func(want string) {
					await(func() bool {
						return strings.Contains(run("fixture", "action", "dump-screen", "--pane-id", picker), want)
					})
				}
				initialTab = activeTab()
				keys("p", "H") // Exclude background shells from the Live Locations filter.
				frameContains("t new Zellij session")
				keys("t")
				frameContains("New Zellij session ")
				run("fixture", "action", "write-chars", "--pane-id", picker, "sidebar")
				keys("Enter")
				await(func() bool {
					frame := run("fixture", "action", "dump-screen", "--pane-id", picker)
					return strings.Contains(frame, "› ▾ sidebar") || strings.Contains(frame, "› ▦ sidebar")
				})
				keys("i", "f", "i", "x", "t", "u", "r", "e", "Enter", "H", "Esc")
				frameContains("t new tab in fixture")
				keys("t")
				frameContains("New tab ")
				run("fixture", "action", "write-chars", "--pane-id", picker, "sidebar-tab")
				keys("Enter")
				await(func() bool {
					frame := run("fixture", "action", "dump-screen", "--pane-id", picker)
					return strings.Contains(frame, "›  └─ sidebar-tab") || strings.Contains(frame, "›  ├─ sidebar-tab")
				})
				if !strings.Contains(run("fixture", "action", "list-tabs", "--json"), "sidebar-tab") {
					t.Fatal("new tab missing from selected Zellij session")
				}
				if activeTab() != initialTab {
					t.Fatal("creating a location changed the active tab")
				}
				keys("g", "Enter")

				run("fixture", "action", "send-keys", "--pane-id", picker, "H", "Down")
				await(func() bool {
					frame := run("fixture", "action", "dump-screen", "--pane-id", picker)
					return strings.Contains(frame, "› Live Locations") && strings.Contains(frame, "0/1 sessions") && !strings.Contains(frame, "native picker fixture")
				})
				run("fixture", "action", "send-keys", "--pane-id", picker, "Up", "Enter")
				frameContains("native picker fixture")
			}
			run("fixture", "action", "send-keys", "--pane-id", picker, "Down", "Enter")
			if i == 0 {
				await(func() bool {
					p, ok := SessionPane(z.Panes(), chatID)
					if !ok || !p.Managed || !p.SessionVerified {
						return false
					}
					info, ok := broker.Lookup(chatID)
					if !ok || len(info.Clients) != 1 {
						return false
					}
					target = p.Target()
					first = info
					return strings.Contains(z.PaneTail(chatID, 20), "READY")
				})
			} else {
				// Selecting an already-open managed Session from a Zellij floating
				// popup focuses the existing active pane/tab with zero duplicate viewers.
				await(func() bool {
					cur, ok := broker.Lookup(chatID)
					if !ok || !sameViewerRun(first, cur) || !slices.Equal(cur.Clients, first.Clients) {
						return false
					}
					p, ok := SessionPane(z.Panes(), chatID)
					if !ok || !p.Managed || !p.SessionVerified {
						return false
					}
					return p.Target() == target
				})
			}
			await(func() bool {
				rows, err := zellijPanes("fixture")
				if err != nil {
					return false
				}
				_, targetPane, _ := splitZellijTarget(target)
				focused := false
				for _, p := range rows {
					if p.Plugin {
						continue
					}
					if "terminal_"+strconv.Itoa(p.ID) == picker {
						return false
					}
					focused = focused || p.Focused && "terminal_"+strconv.Itoa(p.ID) == targetPane
				}
				return focused
			})
			await(func() bool {
				cur, ok := broker.Lookup(chatID)
				return ok && sameViewerRun(first, cur) && slices.Equal(cur.Clients, first.Clients)
			})
			count := 0
			for _, p := range z.Panes() {
				if p.SessionID == chatID {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("picker created %d harness panes for one session", count)
			}
		}
		// Direct inline `ax pick` from a fresh tiled split in another tab MUST also
		// focus the already-open target pane with zero duplicate viewers.
		run("fixture", "action", "go-to-tab-by-id", strconv.Itoa(initialTab))
		splitPane := run("fixture", "action", "new-pane", "--direction", "right", "--", "/bin/bash", "--noprofile", "--norc")
		run("fixture", "action", "write-chars", "--pane-id", splitPane, shell.Quote(candidate)+" pick\n")
		await(func() bool {
			return strings.Contains(run("fixture", "action", "dump-screen", "--pane-id", splitPane), "native picker fixture")
		})
		run("fixture", "action", "send-keys", "--pane-id", splitPane, "Down", "Enter")
		await(func() bool {
			rows, err := zellijPanes("fixture")
			if err != nil {
				return false
			}
			_, targetPane, _ := splitZellijTarget(target)
			for _, p := range rows {
				if !p.Plugin && p.Focused && "terminal_"+strconv.Itoa(p.ID) == targetPane {
					return true
				}
			}
			return false
		})
		if cur, ok := broker.Lookup(chatID); !ok || !sameViewerRun(first, cur) || !slices.Equal(cur.Clients, first.Clients) {
			t.Fatalf("tiled split direct pick duplicated viewer: want %+v got %+v", first.Clients, cur)
		}
		chooser := openShortcut("A", "new", "Harness ❯")
		run("fixture", "action", "send-keys", "--pane-id", chooser, "i")
		await(func() bool {
			return strings.Contains(run("fixture", "action", "dump-screen", "--pane-id", chooser), "INSERT")
		})
		run("fixture", "action", "send-keys", "--pane-id", chooser, "Esc")
		await(func() bool {
			return strings.Contains(run("fixture", "action", "dump-screen", "--pane-id", chooser), "NORMAL")
		})
		run("fixture", "action", "send-keys", "--pane-id", chooser, "Esc")
		_, pane, _ := splitZellijTarget(target)
		await(func() bool {
			rows, err := zellijPanes("fixture")
			if err != nil {
				return false
			}
			focused := false
			for _, p := range rows {
				if p.Plugin {
					continue
				}
				if "terminal_"+strconv.Itoa(p.ID) == chooser {
					return false
				}
				focused = focused || p.Focused && "terminal_"+strconv.Itoa(p.ID) == pane
			}
			return focused
		})
		if err := z.Interrupt(chatID); err != nil {
			t.Fatal(err)
		}
		await(func() bool { _, ok := SessionPane(z.Panes(), chatID); return !ok })
		t.Log("native bindings opened both choosers; cold selection resumed one harness, warm selection joined in place and detached cleanly, and cancel returned focus")
	}
	if err := z.Open(project, "agent", command, "chat", "other", false); err != nil {
		rows, _ := zellijPanes("other")
		t.Fatalf("%v; native=%+v; tabs=%s", err, rows, run("other", "action", "list-tabs", "--json"))
	}
	await(func() bool {
		p, ok := SessionPane(z.Panes(), "chat")
		return ok && strings.HasPrefix(p.Target(), "other/") && strings.Contains(z.PaneTail("chat", 10), "READY")
	})
	p, _ := SessionPane(z.Panes(), "chat")
	if err := z.Focus(p.Target()); err != nil {
		t.Fatal(err)
	}
	clients := ""
	await(func() bool {
		clients = run("other", "action", "list-clients")
		return len(strings.Split(clients, "\n")) > 1
	})
	_, focusedPane, _ := splitZellijTarget(p.Target())
	if !strings.Contains(clients, focusedPane) {
		t.Fatalf("client did not focus %s: %s", focusedPane, clients)
	}
	if err := z.Interrupt("chat"); err != nil {
		t.Fatal(err)
	}
	await(func() bool { _, ok := SessionPane(z.Panes(), "chat"); return !ok })
	// From the original caller, launch into the selected (different) native
	// parent. The agent must get its own new tab, not the previously used tab.
	parent := Location{SessionID: "other", Session: "other"}
	if err := z.LaunchInParent(parent, AgentPlacement{Dir: project, Title: "placed", Command: command, Agent: "chat"}); err != nil {
		t.Fatal(err)
	}
	await(func() bool {
		got, ok := SessionPane(z.Panes(), "chat")
		return ok && got.Location.IsTarget() && got.Location.ParentKey() == parent.ParentKey() && got.Location.Window == "placed" && got.Location.WindowID != p.Location.WindowID && strings.Contains(z.PaneTail("chat", 10), "READY")
	})
	t.Setenv("ZELLIJ_SESSION_NAME", "other") // the client just switched here
	t.Cleanup(func() { exec.Command(binary, "kill-session", "design").Run() })
	newPath := Location{Session: "design"}
	spec := AgentPlacement{Title: "review", ExactTitle: true, Command: command, Dir: project, Agent: "design-chat"}
	if err := z.LaunchInParent(newPath, spec); err != nil {
		panes, invErr := zellijPanes(newPath.Session)
		list, _ := zellijSessions()
		t.Fatalf("%v; sessions=%v inventory=%+v (%v)", err, list, panes, invErr)
	}
	await(func() bool {
		got, ok := SessionPane(z.Panes(), "design-chat")
		return ok && got.Location.Session == "design" && got.Location.Window == "review" && strings.Contains(z.PaneTail("design-chat", 10), "READY")
	})
	if err := z.LaunchInParent(newPath, spec); err == nil {
		t.Fatal("accepted an already existing Zellij session")
	}
	t.Log("verified launch in a newly named session and tab as well as existing destinations")
}

func TestCompositeZellijPlacesOnlyNewSessionsInExactTarget(t *testing.T) {
	log, file := fakeZellij(t)
	writeZellijPanes(t, file, []zellijPane{{ID: 7, TabID: 3, TabName: "work", Focused: true, Cwd: "/work"}})
	c := NewComposite([]string{"tmux", "zellij"}).(AgentPlacer)
	dst := Location{Instance: "zellij::", Session: "fixture", SessionID: "fixture", WindowID: "3", Window: "work"}
	req := AgentPlacement{Agent: "new", Dir: "/work/a b", Command: "exec fixture"}
	if got, err := c.PlaceAgent(dst, req); err != nil || got != dst {
		t.Fatal(got, err)
	}
	req.Pane = "tmux::%3"
	if _, err := c.PlaceAgent(dst, req); err == nil {
		t.Fatal("moved a live pane across muxes")
	}
	req.Pane = ""
	dst.WindowID = ""
	if _, err := c.PlaceAgent(dst, req); err == nil {
		t.Fatal("split a parent")
	}
	calls := readFile(t, log)
	if strings.Count(calls, "<action><new-pane>") != 1 || !strings.Contains(calls, "<--session><fixture><action><new-pane><--tab-id><3>") || !strings.Contains(calls, "cd '/work/a b'") || !strings.Contains(calls, "exec fixture") {
		t.Fatal(calls)
	}
}

func TestCompositeZellijLaunchInParentAndRejectsForeignInstance(t *testing.T) {
	log, file := fakeZellij(t)
	writeZellijPanes(t, file, []zellijPane{{ID: 7, TabID: 3, TabName: "work", Focused: true, Cwd: "/work"}})

	// Direct Zellij operations must reject foreign/peer instances before invoking zellij.
	var z zellij
	foreignTarget := Location{Instance: "peer::mux", Session: "fixture", SessionID: "fixture", WindowID: "3", Window: "work"}
	foreignParent := Location{Instance: "peer::mux", Session: "fixture", SessionID: "fixture"}
	if err := z.NewPane(foreignTarget, "exec fixture"); err == nil {
		t.Fatal("zellij.NewPane accepted foreign instance")
	}
	if _, err := z.FocusLocation(foreignTarget); err == nil {
		t.Fatal("zellij.FocusLocation accepted foreign instance")
	}
	if err := z.LaunchInParent(foreignParent, AgentPlacement{Title: "feat", ExactTitle: true, Dir: "/work", Command: "exec fixture"}); err == nil {
		t.Fatal("zellij.LaunchInParent accepted foreign instance")
	}
	if _, err := CreateLocation(z, foreignParent, "feat"); err == nil {
		t.Fatal("zellij.CreateLocation accepted foreign instance")
	}
	if err := ChangeLocation(z, foreignTarget, "rename", "other", Location{}); err == nil {
		t.Fatal("zellij.ChangeLocation accepted foreign instance")
	}
	if raw, err := os.ReadFile(log); err == nil && len(raw) > 0 {
		t.Fatalf("foreign instance triggered zellij commands:\n%s", string(raw))
	}

	// Composite LaunchInParent routes named new child launches to Zellij's ParentLauncher.
	c := NewComposite([]string{"tmux", "zellij"})
	parent := Location{Instance: "zellij::", Session: "fixture", SessionID: "fixture"}
	handled, err := LaunchInParent(c, parent, AgentPlacement{
		Agent:      "sess-parent",
		Dir:        "/work",
		Title:      "feat",
		ExactTitle: true,
		Command:    "exec fixture",
	})
	if !handled || err != nil {
		t.Fatalf("LaunchInParent(composite zellij) = (%v, %v), want (true, nil)", handled, err)
	}
	calls := readFile(t, log)
	if !strings.Contains(calls, "<--session><fixture><action><new-tab><--no-focus><--name><feat>") {
		t.Fatalf("expected zellij new-tab call in composite parent launch:\n%s", calls)
	}
	if !strings.Contains(calls, "<--name><ax-session:sess-parent>") {
		t.Fatalf("expected zellij new-pane agent launch in composite parent launch:\n%s", calls)
	}
}

func TestCodexZellijHardeningUnix(t *testing.T) {
	t.Run("zellij-open-blocks-duplicate-when-relative-pane-unverified", func(t *testing.T) {
		logPath, invPath := fakeZellij(t)
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		cfgBody := "[[host]]\nname = \"relbox\"\ntransport = \"./bin/ssh -t relbox\"\nshell = \"posix\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		writeZellijPanes(t, invPath, []zellijPane{{
			ID:      7,
			TabID:   3,
			TabName: "rel",
			Title:   "ax-session:relbox/rem-1",
			Command: "",
			Start:   `/bin/sh -c './bin/ssh' '-t' 'relbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
			Cwd:     "",
		}})
		inv, err := (zellij{}).Inventory()
		if err != nil {
			t.Fatalf("zellij.Inventory: %v", err)
		}
		if !inv.HasUnverifiedTag("relbox/rem-1") {
			t.Fatalf("expected unverified tag for relative Zellij pane without cwd, got inv=%+v", inv)
		}
		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := (zellij{}).Open("", "rel", "echo launch", "relbox/rem-1", "", true); err == nil {
			t.Fatal("expected zellij.Open to refuse duplicate launch while pane is unverified")
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "new-tab") || strings.Contains(string(logged), "--in-place") {
			t.Fatalf("expected no Zellij tab/pane created for unverified session, log=%s", logged)
		}
	})

	t.Run("zellij-open-with-endpoint-refuses-repointed-host-focus", func(t *testing.T) {
		logPath, invPath := fakeZellij(t)
		cfgPath := filepath.Join(t.TempDir(), "config.toml")
		hostA := config.Host{Name: "devbox", Transport: "ssh -t host-a", Shell: "posix"}
		epA := RemoteEndpointTag(hostA)
		cfgBody := "[[host]]\nname = \"devbox\"\ntransport = \"ssh -t host-b\"\nshell = \"posix\"\n"
		if err := os.WriteFile(cfgPath, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		writeZellijPanes(t, invPath, []zellijPane{{
			ID:      7,
			TabID:   3,
			TabName: "b",
			Title:   "ax-session:devbox/rem-1",
			Command: "",
			Start:   `/bin/sh -c 'ssh' '-t' 'host-b' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`,
		}})
		if err := os.WriteFile(logPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := (zellij{}).OpenWithEndpoint("", "a", "echo launch", "devbox/rem-1", "", epA, true); err == nil {
			t.Fatal("expected OpenWithEndpoint to refuse focusing endpoint B when launched for endpoint A")
		}
		logged, _ := os.ReadFile(logPath)
		if strings.Contains(string(logged), "focus-pane-id") || strings.Contains(string(logged), "new-tab") {
			t.Fatalf("expected neither focus nor new-tab on endpoint change, log=%s", logged)
		}
	})

	t.Run("zellij-concurrent-opens-serialize-and-launch-once", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("XDG_STATE_HOME", dir)
		cfgPath := filepath.Join(dir, "config.toml")
		if err := os.WriteFile(cfgPath, []byte("[[host]]\nname = \"devbox\"\ntransport = \"ssh -t devbox\"\nshell = \"posix\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AX_CONFIG", cfgPath)
		t.Setenv("ZELLIJ", "1")
		t.Setenv("ZELLIJ_SESSION_NAME", "fixture")
		t.Setenv("ZELLIJ_PANE_ID", "1")
		logPath := filepath.Join(dir, "zellij.log")
		panesPath := filepath.Join(dir, "panes.json")
		panesAnchorPath := filepath.Join(dir, "panes_anchor.json")
		panesAfterPath := filepath.Join(dir, "panes_after.json")
		writeZellijPanes(t, panesAnchorPath, []zellijPane{{ID: 9, TabID: 3, TabName: "t", Title: "anchor", Command: "zsh", Start: "zsh"}})
		writeZellijPanes(t, panesAfterPath, []zellijPane{{ID: 9, TabID: 3, TabName: "t", Title: "ax-session:devbox/rem-1", Command: "", Start: `/bin/sh -c 'ssh' '-t' 'devbox' ''\''ax'\''' ''\''attach'\''' ''\''rem-1'\'''`}})
		t.Setenv("AX_ZELLIJ_LOG", logPath)
		t.Setenv("AX_ZELLIJ_PANES", panesPath)
		t.Setenv("AX_ZELLIJ_PANES_ANCHOR", panesAnchorPath)
		t.Setenv("AX_ZELLIJ_PANES_AFTER", panesAfterPath)
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		script := `#!/bin/sh
printf '<%s>' "$@" >> "$AX_ZELLIJ_LOG"
printf '\n' >> "$AX_ZELLIJ_LOG"
if [ "$1" = --session ]; then shift 2; fi
case "$1:$2" in
 list-sessions:*) printf 'fixture [Created 1s ago]\n' ;;
 action:list-panes) cat "$AX_ZELLIJ_PANES" ;;
 action:new-tab)
   sleep 0.1
   cp "$AX_ZELLIJ_PANES_ANCHOR" "$AX_ZELLIJ_PANES"
   printf '3\n' ;;
 action:new-pane)
   if [ "$3" = --help ]; then
     printf '%s\n' '--pane-id --no-focus'
   else
     cp "$AX_ZELLIJ_PANES_AFTER" "$AX_ZELLIJ_PANES"
     printf 'terminal_9\n'
   fi ;;
esac
`
		if err := os.WriteFile(filepath.Join(dir, "zellij"), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(panesPath, []byte("[]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ep := RemoteEndpointTag(config.Host{Name: "devbox", Transport: "ssh -t devbox", Shell: "posix"})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs[idx] = (zellij{}).OpenWithEndpoint("", "dev", "'ssh' '-t' 'devbox' ''\\''ax'\\''' ''\\''attach'\\''' ''\\''rem-1'\\'''", "devbox/rem-1", "", ep, false)
			}(i)
		}
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("concurrent open %d failed: %v", i, err)
			}
		}
		logged, _ := os.ReadFile(logPath)
		if got := strings.Count(string(logged), "<new-tab>"); got != 1 {
			t.Fatalf("expected concurrent Zellij opens to create exactly 1 tab, got %d; log=%s", got, logged)
		}
	})
}
