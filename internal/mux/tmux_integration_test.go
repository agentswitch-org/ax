//go:build unix

package mux

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestTmuxSplitPaneIntegration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("ax-test-%d-%d", os.Getpid(), time.Now().UnixNano())
	tmuxCmd := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = exec.Command(binary, "-L", socket, "kill-server").Run() })
	first := tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "-x", "120", "-y", "40", "-P", "-F", "#{pane_id}", "cat")
	second := tmuxCmd("split-window", "-h", "-t", first, "-P", "-F", "#{pane_id}", "cat")
	tmuxCmd("set-option", "-p", "-t", first, "@ax_session", "first")
	tmuxCmd("set-option", "-p", "-t", second, "@ax_session", "second")
	binDir := t.TempDir()
	tmuxErrors := filepath.Join(binDir, "tmux-errors")
	proxy := fmt.Sprintf("#!/bin/sh\nexec %q -L %q \"$@\" 2>>%q\n", binary, socket, tmuxErrors)
	if err := os.WriteFile(filepath.Join(binDir, "tmux"), []byte(proxy), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "absent.toml"))
	t.Setenv("TMUX", "")
	m := tmux{}
	if got, ok := SessionPane(m.Panes(), "second"); !ok || got.Target() != second {
		t.Fatalf("target = %q, %v; want %q", got.Target(), ok, second)
	}
	tmuxCmd("select-pane", "-t", first)
	if err := m.Send("second", "only the second pane", true); err != nil {
		t.Fatal(err)
	}
	if got := m.PaneTail("second", 20); !strings.Contains(got, "only the second pane") {
		t.Fatalf("second pane missing input: %q", got)
	}
	if got := tmuxCmd("capture-pane", "-p", "-t", first); strings.Contains(got, "only the second pane") {
		t.Fatal("input leaked to the active sibling")
	}
	for iteration := range 20 {
		sent := make(chan error, 2)
		for _, id := range []string{"first", "second"} {
			go func() {
				sent <- m.Send(id, fmt.Sprintf("%s multiline %d\n%s tail %d", id, iteration, id, iteration), true)
			}()
		}
		for range 2 {
			if err := <-sent; err != nil {
				detail, _ := os.ReadFile(tmuxErrors)
				t.Fatalf("concurrent send %d: %v: %s", iteration, err, detail)
			}
		}
		for _, id := range []string{"first", "second"} {
			got := m.PaneTail(id, 30)
			if !strings.Contains(got, fmt.Sprintf("%s multiline %d", id, iteration)) || !strings.Contains(got, fmt.Sprintf("%s tail %d", id, iteration)) {
				t.Fatalf("concurrent send %d to %s was lost: %q", iteration, id, got)
			}
		}
	}
	if err := m.Focus(second); err != nil {
		t.Fatal(err)
	}
	if got := tmuxCmd("display-message", "-p", "-t", "fixture", "#{pane_id}"); got != second {
		t.Fatalf("focus = %q, want %q", got, second)
	}
	t.Setenv("TMUX", tmuxCmd("display-message", "-p", "#{socket_path},#{pid},0"))
	t.Setenv("TMUX_PANE", "")
	t.Setenv("AX_ORIGIN_TMUX_PANE", "")
	inv, err := m.Inventory()
	if err != nil || inv.OriginPane != second || inv.Origin.Session != "fixture" {
		t.Fatalf("legacy popup origin %+v pane %q, error %v", inv.Origin, inv.OriginPane, err)
	}
	t.Setenv("TMUX_PANE", second)
	tmuxCmd("set-option", "-p", "-t", second, "@ax_session", "renamed")
	if got := tmuxCmd("show-options", "-pv", "-t", first, "@ax_session"); got != "first" {
		t.Fatalf("retag changed sibling: %q", got)
	}
	client := exec.Command(binary, "-L", socket, "attach-session", "-t", "fixture")
	client.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
	terminal, err := pty.StartWithSize(client, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { terminal.Close(); _ = client.Process.Kill(); _ = client.Wait() })
	output, err := os.CreateTemp(t.TempDir(), "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { output.Close() })
	go func() { _, _ = io.Copy(output, terminal) }()
	deadline := time.Now().Add(3 * time.Second)
	for tmuxCmd("list-clients", "-F", "#{client_name}") == "" {
		if time.Now().After(deadline) {
			t.Fatal("tmux client did not attach")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if candidate := os.Getenv("AX_TEST_BINARY"); candidate != "" {
		home := t.TempDir()
		project := filepath.Join(home, ".claude", "projects", "fixture")
		state := filepath.Join(home, "state", "ax")
		for _, dir := range []string{project, state} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		files := map[string]string{
			filepath.Join(home, "config.toml"):                                   "offline = true\nauto_stores = false\ndefault_location = 'all'\n",
			filepath.Join(state, "ui.json"):                                      `{"scope":1,"groupBy":"dir"}`,
			filepath.Join(project, "00000000-0000-0000-0000-000000000001.jsonl"): fmt.Sprintf(`{"type":"user","timestamp":%q,"cwd":%q,"message":{"content":"recent popup session"}}`+"\n", time.Now().UTC().Format(time.RFC3339), home),
		}
		for path, data := range files {
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		popup := exec.Command(binary, "-L", socket, "display-popup", "-E", "-w", "100%", "-h", "100%",
			"-e", "HOME="+home, "-e", "XDG_STATE_HOME="+filepath.Join(home, "state"), "-e", "AX_CONFIG="+filepath.Join(home, "config.toml"), shell.Quote(candidate)+" pick")
		waitOutput := func(want string) {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				tmuxCmd("refresh-client")
				data, _ := os.ReadFile(output.Name())
				if strings.Contains(view.StripANSI(string(data)), want) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("popup did not render %q; terminal tail: %q", want, string(data[max(0, len(data)-4000):]))
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		waitOutput("[fixture]")
		started := time.Now()
		if err := popup.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = popup.Process.Kill() })
		waitOutput("Updated")
		waitOutput("Session")
		waitOutput("recent popup session")
		waitOutput("State: ↻ Top-level")
		waitOutput("Group: ↻ Directory")
		t.Logf("popup rows ready in %s", time.Since(started))
		if _, err := terminal.Write([]byte{18}); err != nil {
			t.Fatal(err)
		}
		waitOutput("view reset:")
		mouse := func(code, x, y int, release bool) {
			t.Helper()
			final := "M"
			if release {
				final = "m"
			}
			if _, err := fmt.Fprintf(terminal, "\x1b[<%d;%d;%d%s", code, x, y, final); err != nil {
				t.Fatal(err)
			}
		}
		waitPrefs := func(desc string, check func(map[string]any) bool) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for {
				data, err := os.ReadFile(filepath.Join(state, "ui.json"))
				var prefs map[string]any
				if err == nil && json.Unmarshal(data, &prefs) == nil && check(prefs) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("mouse did not update %s: %s", desc, data)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		hasPrefEntry := func(v any, want string) bool {
			items, _ := v.([]any)
			return slices.Contains(items, any(want))
		}
		mouse(0, 37, 21, false)
		mouse(32, 37, 17, false)
		mouse(0, 37, 17, true)
		waitPrefs("stackedPreviewPercent", func(p map[string]any) bool { return p["stackedPreviewPercent"] == float64(67) })
		mouse(0, 37, 5, false)
		mouse(0, 37, 5, true)
		waitPrefs("collapsed", func(p map[string]any) bool {
			return hasPrefEntry(p["collapsed"], home) && !hasPrefEntry(p["expanded"], home)
		})
		mouse(0, 37, 5, false)
		mouse(0, 37, 5, true)
		waitPrefs("expanded", func(p map[string]any) bool {
			collapsed, _ := p["collapsed"].([]any)
			return len(collapsed) == 0 && hasPrefEntry(p["expanded"], home)
		})
		tmuxCmd("set-option", "mouse", "on")
		if _, err := terminal.Write([]byte("|")); err != nil {
			t.Fatal(err)
		}
		mouse(0, 79, 8, false)
		mouse(32, 72, 8, false)
		mouse(0, 72, 8, true)
		waitPrefs("sidePreviewPercent", func(p map[string]any) bool { return p["sidePreviewPercent"] == float64(53) })
		t.Log("tmux popup accepted divider drags in both layouts and group clicks with mouse off/on")
		if _, err := terminal.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		if err := popup.Wait(); err != nil {
			t.Fatal(err)
		}
		configFile := filepath.Join(home, "config.toml")
		data, err := os.ReadFile(configFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configFile, append([]byte("layout = 'side-by-side'\n"), data...), 0600); err != nil {
			t.Fatal(err)
		}
		var records strings.Builder
		for turn := 0; turn < 20; turn++ {
			var transcript strings.Builder
			for line := 0; line < 5; line++ {
				fmt.Fprintf(&transcript, "preview line %02d\n", turn*5+line)
			}
			record, err := json.Marshal(map[string]any{"type": "assistant", "timestamp": time.Now().UTC().Format(time.RFC3339), "message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": transcript.String()}}}})
			if err != nil {
				t.Fatal(err)
			}
			records.Write(record)
			records.WriteByte('\n')
		}
		logFile, err := os.OpenFile(filepath.Join(project, "00000000-0000-0000-0000-000000000001.jsonl"), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = logFile.WriteString(records.String())
		logFile.Close()
		if err != nil {
			t.Fatal(err)
		}
		command := "env HOME=" + shell.Quote(home) + " XDG_STATE_HOME=" + shell.Quote(filepath.Join(home, "state")) + " AX_CONFIG=" + shell.Quote(configFile) + " " + shell.Quote(candidate) + " pick"
		pickerPane := tmuxCmd("new-window", "-t", "fixture", "-P", "-F", "#{pane_id}", command)
		waitPane := func(check func(string) bool) string {
			t.Helper()
			deadline := time.Now().Add(5 * time.Second)
			for {
				frame := tmuxCmd("capture-pane", "-p", "-t", pickerPane)
				if check(frame) {
					return frame
				}
				if time.Now().After(deadline) {
					t.Fatalf("picker pane condition not met:\n%s", frame)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		waitPane(func(s string) bool {
			return strings.Contains(s, "Session") && strings.Contains(s, "claude      recent popup session")
		})
		mouse(0, 32, 5, false)
		mouse(0, 32, 5, true)
		frame := waitPane(func(s string) bool { return strings.Contains(s, "preview line 99") })
		t.Logf("side-by-side rendered frame:\n%s", frame)
		tmuxCmd("bind-key", "-n", "C-l", "select-pane", "-R")
		if _, err := terminal.Write([]byte("|")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│"+strings.Repeat("─", 93)) })
		if _, err := terminal.Write([]byte("|")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│ preview line 99") })
		t.Log("plain pipe toggled both layouts with Ctrl-L reserved for tmux navigation")
		if _, err := terminal.Write([]byte("?")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "esc close") })
		tmuxCmd("send-keys", "-t", pickerPane, "Escape")
		waitPane(func(s string) bool {
			return strings.Contains(s, "│ preview line 99") && !strings.Contains(s, "esc close")
		})
		mouse(64, 85, 10, false)
		waitPane(func(s string) bool {
			return strings.Contains(s, "preview line 96") && !strings.Contains(s, "preview line 99")
		})
		mouse(0, 85, 15, false)
		mouse(32, 85, 18, false)
		mouse(0, 85, 18, true)
		waitPane(func(s string) bool {
			return strings.Contains(s, "preview line 93") && !strings.Contains(s, "preview line 96")
		})
		if err := pty.Setsize(terminal, &pty.Winsize{Rows: 30, Cols: 80}); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│"+strings.Repeat("─", 54)) })
		if err := pty.Setsize(terminal, &pty.Winsize{Rows: 40, Cols: 120}); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│ preview line") })
		if _, err := terminal.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		t.Log("mouse selected the session, scrolled and dragged the preview, and survived narrow/wide terminal resizing")
	}
	if err := m.Open("", "other", "cat", "third", "other", true); err != nil {
		t.Fatal(err)
	}
	if got := tmuxCmd("list-clients", "-F", "#{session_name}:#{window_name}"); got != "ax-other:other" {
		t.Fatalf("client did not follow the named grouped window: %q", got)
	}
	if err := m.Focus(second); err != nil {
		t.Fatal(err)
	}
	if got := tmuxCmd("list-clients", "-F", "#{session_name}:#{pane_id}"); got != "fixture:"+second {
		t.Fatalf("client did not return to selected split: %q", got)
	}
	if err := m.CloseWindow("renamed"); err != nil {
		t.Fatal(err)
	}
	if got := tmuxCmd("list-panes", "-t", "fixture", "-F", "#{pane_id}"); got != first {
		t.Fatalf("closing selected pane affected sibling: %q", got)
	}
	tmuxCmd("set-option", "-p", "-t", first, "remain-on-exit", "on")
	tmuxCmd("respawn-pane", "-k", "-t", first, "exit 0")
	deadline = time.Now().Add(3 * time.Second)
	for tmuxCmd("display-message", "-p", "-t", first, "#{pane_dead}") != "1" {
		if time.Now().After(deadline) {
			t.Fatal("fixture pane did not exit")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, pane := range m.Panes() {
		if pane.ID == first {
			t.Fatal("exited pane reported as live")
		}
	}
	if pane, ok := SessionPane(m.Panes(), "first"); ok {
		t.Fatalf("exited session resolved to pane %s", pane.Target())
	}
	if err := m.Send("first", "must not enter an exited pane", true); err == nil {
		t.Fatal("send accepted an exited pane")
	}
	harness := filepath.Join(binDir, "fixture harness")
	if err := os.WriteFile(harness, []byte("#!/bin/sh\nexec cat\n"), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(binDir, "config.toml")
	if err := os.WriteFile(cfg, []byte(fmt.Sprintf("offline=true\nauto_stores=false\n[[harness]]\nname='fixture'\nresume_argv=[%q,'--resume','{id}']\n", harness)), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfg)
	other := tmuxCmd("new-window", "-d", "-t", "fixture", "-P", "-F", "#{pane_id}", shell.QuotePosix(harness)+" --resume wanted-other 'mentions wanted'")
	wanted := tmuxCmd("new-window", "-d", "-t", "fixture", "-P", "-F", "#{pane_id}", shell.QuotePosix(harness)+" --resume wanted")
	deadline = time.Now().Add(3 * time.Second)
	for {
		pane, ok := SessionPane(m.Panes(), "wanted")
		if ok && pane.Target() == wanted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("exact untagged identity: %q, %v; want %s; panes: %+v", pane.Target(), ok, wanted, m.Panes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if pane, ok := SessionPane(m.Panes(), "want"); ok {
		t.Fatalf("session prefix matched unrelated pane %s", pane.Target())
	}
	if err := m.Send("wanted", "exact session only", true); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(m.PaneTail("wanted", 10), "exact session only") {
		t.Fatal("exact session did not receive input")
	}
	if strings.Contains(tmuxCmd("capture-pane", "-p", "-t", other), "exact session only") {
		t.Fatal("input reached the session mentioned in another command")
	}
}

func TestTmuxNativeResumeIntegration(t *testing.T) {
	for _, harness := range []string{"codex", "antigravity"} {
		t.Run(harness, func(t *testing.T) { testTmuxNativeResume(t, harness) })
	}
}

func TestTmuxHarnessExitReturnsShell(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"exit", "failure", "interrupt", "instant", "zsh", "pwsh", "close", "mux-close"} {
		t.Run(mode, func(t *testing.T) {
			loginShell := "/bin/bash"
			if mode == "zsh" || mode == "pwsh" {
				var err error
				loginShell, err = exec.LookPath(mode)
				if err != nil {
					t.Skip(mode + " is not installed")
				}
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			socket := fmt.Sprintf("ax-exit-%d-%d", os.Getpid(), time.Now().UnixNano())
			run := func(args ...string) string {
				t.Helper()
				out, err := exec.Command(binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
				if err != nil {
					t.Fatalf("tmux %v: %v: %s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			t.Setenv("HOME", root)
			t.Setenv("TMUX", "")
			t.Cleanup(func() { exec.Command(binary, "-L", socket, "kill-server").Run() })
			anchor := run("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "-P", "-F", "#{pane_id}", "cat")
			run("set-option", "-g", "default-shell", loginShell)
			cfg := filepath.Join(root, "config.toml")
			if err := os.WriteFile(cfg, []byte(fmt.Sprintf("mux_prefix='off'\ntmux_close_on_exit=%t\nmux_close_on_exit=%t\n", mode == "close", mode == "mux-close")), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("AX_CONFIG", cfg)
			proxy := filepath.Join(root, "tmux")
			if err := os.WriteFile(proxy, []byte("#!/bin/sh\nexec "+shell.QuotePosix(binary)+" -L "+shell.QuotePosix(socket)+" \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
			code := "0"
			if mode == "failure" {
				code = "7"
			}
			cmd := "exec /bin/sh -c " + shell.QuotePosix("printf 'HARNESS_READY\\n'; read answer; exit "+code)
			if mode == "instant" {
				cmd = "exit 0"
			}
			if err := (tmux{}).Open(root, "agent", cmd, "fixture-session", "", false); err != nil {
				t.Fatal(err)
			}
			pane := run("display-message", "-p", "-t", "fixture:agent", "#{pane_id}")
			await := func(check func() bool) {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for !check() {
					if time.Now().After(deadline) {
						t.Fatalf("pane did not reach the expected state: %s", run("capture-pane", "-p", "-t", pane))
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if mode != "instant" {
				await(func() bool { return strings.Contains(run("capture-pane", "-p", "-t", pane), "HARNESS_READY") })
			}
			sibling := run("split-window", "-d", "-h", "-t", pane, "-P", "-F", "#{pane_id}", "cat")
			run("rename-window", "-t", pane, "my workspace")
			key := "Enter"
			if mode == "interrupt" {
				key = "C-c"
			}
			if mode != "instant" {
				run("send-keys", "-t", pane, key)
			}
			if mode != "close" && mode != "mux-close" {
				await(func() bool {
					return run("display-message", "-p", "-t", pane, "#{pane_current_command}:#{pane_dead}:#{@ax_session}:#{remain-on-exit}") == filepath.Base(loginShell)+":0::off"
				})
				if got := run("display-message", "-p", "-t", pane, "#{window_name}\t#{pane_current_path}"); got != "my workspace\t"+root {
					t.Fatalf("workspace changed: %q", got)
				}
				if _, ok := SessionPane((tmux{}).Panes(), "fixture-session"); ok {
					t.Fatal("returned shell still identified as the exited harness")
				}
				if mode == "pwsh" {
					await(func() bool {
						frame := run("capture-pane", "-p", "-t", pane)
						return strings.Contains(frame, "PS ") && strings.Contains(frame, ">")
					})
				}
				run("send-keys", "-t", pane, "printf 'SHELL_%s\\n' READY", "Enter")
				await(func() bool { return strings.Contains(run("capture-pane", "-p", "-t", pane), "SHELL_READY") })
				run("send-keys", "-t", pane, "exit", "Enter")
			}
			await(func() bool { return run("list-panes", "-a", "-F", "#{pane_id}") == anchor+"\n"+sibling })
		})
	}
}

func testTmuxNativeResume(t *testing.T, harness string) {
	candidate := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_TMUX") != "1" || candidate == "" {
		t.Skip("requires AX_TEST_TMUX=1 and AX_TEST_BINARY")
	}
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("ax-native-%d-%d", os.Getpid(), time.Now().UnixNano())
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	id := "11111111-2222-4333-8444-555555555555"
	clearMuxHost(t)
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Cleanup(func() { _ = exec.Command(binary, "-L", socket, "kill-server").Run() })
	script := filepath.Join(root, "harness")
	transcript := filepath.Join(root, "rollout-fixture.jsonl")
	cfg := filepath.Join(root, "config.toml")
	scriptText := fmt.Sprintf(`#!/bin/sh
printf 'NATIVE_READY %%s %%s\n' "$$" "$2"
exec %s
`, quoteShellArgv(ownedHarness(t, "/bin/sh", "-c", `while IFS= read -r line; do printf "RECEIVED %s\n" "$line"; done`)))
	cfgText := "offline=true\nauto_stores=false\ndefault_location='all'\n"
	for _, name := range []string{"claude", "codex", "pi", "opencode", "antigravity"} {
		cfgText += fmt.Sprintf("[[harness]]\nname=%q\nglob=[]\ndb=[]\n", name)
	}
	data := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q},"timestamp":"2026-12-08T00:00:00Z"}`+"\n", id, root)
	store := fmt.Sprintf("glob=[%q]", transcript)
	if harness == "antigravity" {
		path := filepath.Join(root, "conversation_summaries.db")
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE conversation_summaries (conversation_id TEXT, title TEXT, preview TEXT, workspace_uris TEXT, last_modified_time DATETIME, parent_conversation_id TEXT)`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		workspace, _ := json.Marshal([]string{(&url.URL{Scheme: "file", Path: root}).String()})
		_, err = db.Exec("INSERT INTO conversation_summaries VALUES (?, '', '', ?, '2026-12-08T00:00:00Z', '')", id, string(workspace))
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
		transcript = filepath.Join(root, "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
		if err := os.MkdirAll(filepath.Dir(transcript), 0700); err != nil {
			t.Fatal(err)
		}
		store = fmt.Sprintf("db=[%q]", path)
		data = "{\"type\":\"USER_INPUT\",\"created_at\":\"2026-12-08T00:00:00Z\"}\n"
	}
	// Launch a real executable so Codex's injected -c options cannot be
	// interpreted as a shell command by /bin/sh.
	flag := "resume"
	if harness == "antigravity" {
		flag = "--conversation"
	}
	cfgText += fmt.Sprintf("[[harness]]\nname=%q\n%s\nresume_argv=[%q,%q,'{id}']\n", harness, store, script, flag)
	if err := os.WriteFile(script, []byte(scriptText), 0700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{cfg: cfgText, transcript: data}
	for file, data := range files {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	run("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "cat")
	run("set-option", "-g", "remain-on-exit", "on")
	client := exec.Command(binary, "-L", socket, "attach-session", "-t", "fixture")
	client.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
	tty, err := pty.StartWithSize(client, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	output, err := os.CreateTemp(root, "terminal")
	if err != nil {
		t.Fatal(err)
	}
	copyDone := make(chan struct{})
	go func() {
		defer close(copyDone)
		_, _ = io.Copy(output, tty)
	}()
	t.Cleanup(func() {
		tty.Close()
		_ = client.Process.Kill()
		_ = client.Wait()
		<-copyDone
		output.Close()
	})
	deadlineClient := time.Now().Add(3 * time.Second)
	for run("list-clients", "-F", "#{client_name}") == "" {
		if time.Now().After(deadlineClient) {
			t.Fatal("tmux client did not attach")
		}
		time.Sleep(10 * time.Millisecond)
	}

	env := []string{"HOME=" + root, "XDG_STATE_HOME=" + stateDir, "AX_CONFIG=" + cfg}
	command := "env"
	for _, e := range env {
		command += " " + shell.Quote(e)
	}
	ax := command + " " + shell.Quote(candidate)
	command = ax + " pick"
	pickerPane := run("new-window", "-t", "fixture", "-P", "-F", "#{pane_id}", command)
	deadlinePicker := time.Now().Add(5 * time.Second)
	for !strings.Contains(run("capture-pane", "-p", "-t", pickerPane), "(no title)") {
		if time.Now().After(deadlinePicker) {
			t.Fatal("picker did not show session:", run("capture-pane", "-p", "-t", pickerPane))
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, cols := range []uint16{220, 100, 220, 120} {
		if err := pty.Setsize(tty, &pty.Winsize{Rows: 40, Cols: cols}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			frame := run("capture-pane", "-p", "-t", pickerPane)
			hintRows := 0
			joined := false
			for _, line := range strings.Split(frame, "\n") {
				if strings.Contains(line, "? help") {
					hintRows++
				}
				joined = joined || (strings.Contains(line, "| layout") && strings.Contains(line, "\\ columns") && strings.Contains(line, "? help"))
			}
			if run("display-message", "-p", "-t", pickerPane, "#{pane_width}") == fmt.Sprint(cols) && joined && hintRows == 1 && (cols != 220 || strings.Contains(frame, "D archive")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("help bar did not adapt to %d columns: %s", cols, frame)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if cols == 220 {
			run("send-keys", "-t", pickerPane, "|")
		}
	}
	columnKeys := []string{"send-keys", "-t", pickerPane, "\\", "i", "cost", "Escape", "Space"}
	for range 30 {
		columnKeys = append(columnKeys, "Left")
	}
	run(append(columnKeys, "Enter")...)
	waitColumns := func(visible bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			frame := run("capture-pane", "-p", "-t", pickerPane)
			cost, harness := strings.Index(frame, "Cost"), strings.Index(frame, "Harness")
			if !strings.Contains(frame, "search ❯") && harness >= 0 && ((visible && cost >= 0 && cost < harness) || (!visible && cost < 0)) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("column popup visible=%v: %s", visible, frame)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitColumns(true)
	run("send-keys", "-t", pickerPane, "\\", "i", "cost", "Escape", "Space", "Escape")
	waitColumns(true)
	run("send-keys", "-t", pickerPane, "\\", "i", "cost", "Escape", "Space", "Enter")
	waitColumns(false)
	deadlinePicker = time.Now().Add(5 * time.Second)
	rowLabel := "(no title)"
	wantWindow := filepath.Base(root) + "-" + harness
	// Hide the non-agent anchor before moving from the group to its Session.
	run("send-keys", "-t", pickerPane, "p", "j")
	if harness == "antigravity" {
		rowLabel, wantWindow = "ship_#{pid}", "ship_#{pid}"
		run("send-keys", "-t", pickerPane, "R", wantWindow, "Enter")
	}
	run("send-keys", "-t", pickerPane, "Enter")
	pane := ""
	for pane == "" {
		for _, row := range strings.Split(run("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}"), "\n") {
			fields := strings.Fields(row)
			if len(fields) == 2 && fields[1] == id {
				pane = fields[0]
			}
		}
		if time.Now().After(deadlinePicker) {
			t.Fatalf("Enter did not open a session pane: %s", run("capture-pane", "-p", "-t", pickerPane))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := run("display-message", "-p", "-t", pane, "#{window_name}"); got != wantWindow {
		t.Fatalf("picker opened window %q, want %q", got, wantWindow)
	}
	var frame string
	deadline := time.Now().Add(5 * time.Second)
	for {
		frame = run("capture-pane", "-p", "-t", pane)
		if strings.Contains(frame, "NATIVE_READY") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("native resume failed: %s", frame)
		}
		time.Sleep(10 * time.Millisecond)
	}
	info, ok := broker.Lookup(id)
	if !ok || info.Format != harness || !strings.Contains(frame, fmt.Sprintf("NATIVE_READY %d %s", info.PID, id)) {
		t.Fatalf("wrong supervised harness: %+v, frame %s", info, frame)
	}
	viewerPID := func(pane string) int {
		t.Helper()
		pid, err := strconv.Atoi(run("display-message", "-p", "-t", pane, "#{pane_pid}"))
		if err != nil || pid == info.PID {
			t.Fatalf("invalid terminal viewer PID %d: %v", pid, err)
		}
		return pid
	}
	pid := viewerPID(pane)
	if !slices.Equal(info.Clients, []int{pid}) {
		t.Fatalf("unexpected physical viewers: %+v", info)
	}
	entries, err := os.ReadDir(filepath.Join(stateDir, "ax", "run"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if len(entries) > 0 {
		t.Fatalf("native resume created holder endpoints: %v", entries)
	}
	run("send-keys", "-t", pane, "literal native input", "Enter")
	deadline = time.Now().Add(time.Second)
	for !strings.Contains(run("capture-pane", "-p", "-t", pane), "RECEIVED literal native input") {
		if time.Now().After(deadline) {
			t.Fatal("harness did not receive tmux input")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Explicit attach stays in its requesting terminal. The native shortcut
	// below should return to this run's original pane.
	attached := run("new-window", "-d", "-t", "fixture:", "-P", "-F", "#{pane_id}", ax+" attach "+id)
	attachedPID := viewerPID(attached)
	awaitClients := func(want ...int) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for {
			fresh, ok := broker.Lookup(id)
			if !ok || fresh.RunID != info.RunID || fresh.PID != info.PID {
				t.Fatalf("managed owner changed: %+v", fresh)
			}
			if len(fresh.Clients) == len(want) && !slices.ContainsFunc(want, func(p int) bool { return !slices.Contains(fresh.Clients, p) }) {
				return
			}
			if time.Now().After(until) {
				t.Fatalf("viewer PIDs %v, want %v", fresh.Clients, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	awaitClients(pid, attachedPID)
	run("send-keys", "-t", attached, "C-]")
	awaitClients(pid)
	run("kill-window", "-t", attached)
	if got := run("display-message", "-p", "-t", "fixture", "#{pane_id}"); got != pane {
		t.Fatalf("attach changed native focus to %s, want %s", got, pane)
	}
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	invocation := filepath.Join(root, "shortcut-invocation")
	shortcut := "#!/bin/sh\nprintf '%s\\n' \"$PWD\" \"$@\" > " + shell.Quote(invocation) + "\nexec " + shell.Quote(candidate) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "ax"), []byte(shortcut), 0700); err != nil {
		t.Fatal(err)
	}
	for _, entry := range append(env, "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH")) {
		key, value, _ := strings.Cut(entry, "=")
		run("set-environment", "-t", "fixture", key, value)
	}
	bindings, err := filepath.Abs(filepath.Join("..", "..", "integrations", "tmux", "ax.tmux"))
	if err != nil {
		t.Fatal(err)
	}
	run("source-file", bindings)
	openShortcut := func(key byte, want, verb string) {
		t.Helper()
		before, err := os.Stat(output.Name())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tty.Write([]byte{2, key}); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			data, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			frame := view.StripANSI(string(data[before.Size():]))
			if strings.Contains(frame, want) && (verb != "pick" || strings.Contains(frame, "1 sessions")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("prefix %c did not open %s: %s", key, verb, data[before.Size():])
			}
			time.Sleep(10 * time.Millisecond)
		}
		data, err := os.ReadFile(invocation)
		if err != nil {
			t.Fatal(err)
		}
		cwd := run("display-message", "-p", "-t", pane, "#{pane_current_path}")
		if got, want := string(data), cwd+"\n"+verb+"\n"; got != want {
			t.Fatalf("shortcut context = %q, want %q", got, want)
		}
	}
	openShortcut('a', rowLabel, "pick")
	if _, err := tty.Write([]byte("q")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if _, err := tty.Write([]byte("after shortcut cancel\n")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if strings.Contains(run("capture-pane", "-p", "-t", pane), "RECEIVED after shortcut cancel") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("closing the picker popup did not return input to the harness")
		}
	}
	panesBefore := run("list-panes", "-a", "-F", "#{pane_id}:#{pane_pid}")
	openShortcut('a', rowLabel, "pick")
	if _, err := tty.Write([]byte("j\r")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if !strings.Contains(run("show-messages", "-J"), "ax pick") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("popup did not return to the original pane")
		}
		time.Sleep(20 * time.Millisecond)
	}
	awaitClients(pid)
	if got := run("display-message", "-p", "-t", "fixture", "#{pane_id}"); got != pane {
		t.Fatalf("reopening the current Session focused %s, want %s", got, pane)
	}
	if _, err := tty.WriteString("through popup\n"); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(run("capture-pane", "-p", "-t", pane), "RECEIVED through popup") {
		if time.Now().After(deadline) {
			t.Fatal("popup lost terminal input")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if after := run("list-panes", "-a", "-F", "#{pane_id}:#{pane_pid}"); after != panesBefore {
		t.Fatalf("shortcut duplicated or replaced a pane: before %s, after %s", panesBefore, after)
	}
	t.Log("tmux popup returned to the active Session without adding a connection")
	if harness != "codex" {
		return
	}
	run("rename-window", "-t", pane, "demo_config")
	window := run("display-message", "-p", "-t", pane, "#{window_id}")
	search := func() string {
		t.Helper()
		ui := run("new-window", "-t", "fixture:", "-P", "-F", "#{pane_id}", command)
		deadline := time.Now().Add(6 * time.Second)
		for !strings.Contains(run("capture-pane", "-p", "-t", ui), "(no title)") {
			if time.Now().After(deadline) {
				t.Fatal("recovery picker did not load")
			}
			time.Sleep(20 * time.Millisecond)
		}
		return ui
	}
	// Closing the last viewer leaves the Session running. Stop that
	// generation explicitly before exercising cold Target recovery.
	stopDetached := func(id string) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for {
			fresh, ok := broker.Lookup(id)
			if !ok {
				t.Fatal("closing the last viewer stopped the harness")
			}
			if len(fresh.Clients) == 0 {
				if err := broker.Stop(context.Background(), id, fresh.RunID); err != nil {
					t.Fatal(err)
				}
				for {
					if _, ok := broker.Lookup(id); !ok {
						return
					}
					if time.Now().After(until) {
						t.Fatalf("Session %q did not stop", id)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			if time.Now().After(until) {
				t.Fatalf("viewer remained registered: %+v", fresh)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	ui := search()
	run("send-keys", "-t", ui, "q")
	run("kill-window", "-t", window)
	awaitClients()
	stopDetached(id)
	resume := func(ui string) string {
		t.Helper()
		run("send-keys", "-t", ui, "i", "codex", "Enter", "Enter")
		deadline := time.Now().Add(5 * time.Second)
		for {
			panes := run("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}")
			for _, line := range strings.Split(panes, "\n") {
				target, agent, _ := strings.Cut(line, " ")
				if agent == id && strings.Contains(run("capture-pane", "-p", "-t", target), "NATIVE_READY") {
					return target
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("search did not resume the saved conversation: %s; picker: %s", panes, run("capture-pane", "-p", "-t", ui))
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	// The previous picker observed a live, generation-pinned Session. Cold
	// recovery must start from a fresh observation of its stopped transcript.
	restored := resume(search())
	if got := run("display-message", "-p", "-t", restored, "#{session_name}:#{window_name}"); got != "fixture:demo_config" {
		t.Fatalf("search resumed into %q; want the original fixture:demo_config", got)
	}
	sibling := run("split-window", "-d", "-t", restored, "-P", "-F", "#{pane_id}", "cat")
	window = run("display-message", "-p", "-t", sibling, "#{window_id}")
	run("kill-pane", "-t", restored)
	stopDetached(id)
	restored = resume(search())
	if got := run("display-message", "-p", "-t", restored, "#{window_id}"); got != window ||
		run("list-clients", "-F", "#{pane_id}") != restored ||
		run("display-message", "-p", "-t", sibling, "#{pane_current_command}") != "cat" {
		t.Fatalf("recovery missed the surviving window, its sibling or native focus: %s", got)
	}

	const unknownID = "22222222-2222-4222-8222-222222222222"
	// Plain shells deliberately leave no closed Target history. Record a
	// real viewer in the same directory, unrelated to the upcoming ID.
	manual := run("new-window", "-d", "-t", "fixture:", "-n", "manual_config", "-c", root, "-P", "-F", "#{pane_id}", ax+" attach "+id)
	deadline = time.Now().Add(5 * time.Second)
	for !strings.Contains(run("capture-pane", "-p", "-t", manual), "NATIVE_READY") {
		if time.Now().After(deadline) {
			t.Fatalf("manual attach failed: %s", run("capture-pane", "-p", "-t", manual))
		}
		time.Sleep(20 * time.Millisecond)
	}
	ui = search()
	run("kill-window", "-t", manual)
	run("send-keys", "-t", ui, "q")
	if err := os.WriteFile(transcript, []byte(strings.ReplaceAll(data, id, unknownID)), 0600); err != nil {
		t.Fatal(err)
	}
	ui = search()
	pickUnknown := func() {
		t.Helper()
		run("send-keys", "-t", ui, "Enter")
		deadline := time.Now().Add(5 * time.Second)
		for {
			frame := run("capture-pane", "-p", "-t", ui)
			if strings.Contains(frame, "Resume in") && strings.Contains(frame, "fixture / manual_config · closed") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing directory-based recovery choice: %s", frame)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	run("send-keys", "-t", ui, "i", "codex", "Enter")
	pickUnknown()
	before := run("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}")
	run("send-keys", "-t", ui, "Escape")
	if got := run("list-panes", "-a", "-F", "#{pane_id} #{@ax_session}"); got != before {
		t.Fatal("cancelling an ambiguous recovery changed tmux")
	}
	pickUnknown()
	run("send-keys", "-t", ui, "i", "manual_config", "Enter")
	deadline = time.Now().Add(5 * time.Second)
	for {
		active := run("list-clients", "-F", "#{pane_id}")
		if run("display-message", "-p", "-t", active, "#{session_name}:#{window_name} #{@ax_session}") == "fixture:manual_config "+unknownID &&
			strings.Contains(run("capture-pane", "-p", "-t", active), unknownID) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("manual recovery missed the chosen window or conversation ID")
		}
		time.Sleep(20 * time.Millisecond)
	}

	native := run("list-clients", "-F", "#{pane_id}")
	run("new-session", "-d", "-s", "original-owner", "-n", "anchor", "cat")
	run("move-window", "-d", "-s", native, "-t", "original-owner:")
	ui = search()
	run("send-keys", "-t", ui, "q")
	run("kill-session", "-t", "=original-owner")
	stopDetached(unknownID)
	ui = search()
	run("send-keys", "-t", ui, "i", "codex", "Enter", "Enter")
	deadline = time.Now().Add(5 * time.Second)
	for {
		active := run("list-clients", "-F", "#{pane_id}")
		if run("display-message", "-p", "-t", active, "#{session_name}:#{window_name} #{@ax_session}") == "original-owner:manual_config "+unknownID &&
			strings.Contains(run("capture-pane", "-p", "-t", active), "NATIVE_READY") &&
			run("display-message", "-p", "-t", ui, "#{pane_dead}") == "1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("search recovery did not recreate the missing parent and focus its window")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestTmuxPickerClient runs as an offline foreground client in picker tests.
func TestTmuxPickerClient(t *testing.T) {
	switch filepath.Base(os.Args[0]) {
	case "pi":
		// Keep the copied Pi executable itself as the PTY leader.
		if err := testcmd.RunHarness(func(ctx context.Context) error {
			fmt.Println("PI_READY", os.Args[len(os.Args)-1])
			go io.Copy(io.Discard, os.Stdin)
			<-ctx.Done()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return
	case "claude", "omp":
	default:
		return
	}
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestTmuxLocationsPicker(t *testing.T) {
	candidate := os.Getenv("AX_TEST_BINARY")
	if candidate == "" || os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("requires AX_TEST_TMUX=1 and AX_TEST_BINARY")
	}
	clearMuxHost(t)
	root := t.TempDir()
	dir := filepath.Join(root, ".claude", "projects", "demo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		name := fmt.Sprintf("00000000-0000-0000-0000-%012d", i)
		line := fmt.Sprintf(`{"type":"user","timestamp":"2026-01-01T12:00:00Z","cwd":%q,"sessionId":%q,"message":{"content":"Sample conversation %d"}}`, root, name, i)
		if err := os.WriteFile(filepath.Join(dir, name+".jsonl"), []byte(line+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for k, v := range map[string]string{"HOME": root, "XDG_STATE_HOME": root + "/state", "AX_CONFIG": root + "/ax.toml", "TMUX": "", "ZELLIJ": "", "CLAUDE_CONFIG_DIR": ""} {
		t.Setenv(k, v)
	}
	if err := os.WriteFile(root+"/ax.toml", []byte("offline=true\nauto_stores=false\ndefault_location='all'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("ax-locations-%d-%d", os.Getpid(), time.Now().UnixNano())
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { exec.Command("tmux", "-L", socket, "kill-server").Run() })
	// A tagged cat process is not a live Session. Give each fixture its own
	// executable name (not a symlink) and register the active Claude UUID.
	clientBin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"claude", "pi"} {
		if err := os.WriteFile(filepath.Join(root, name), clientBin, 0700); err != nil {
			t.Fatal(err)
		}
	}
	command := "exec " + shell.QuotePosix(root+"/claude") + " -test.run=^TestTmuxPickerClient$"
	pane := run("-f", "/dev/null", "new-session", "-d", "-s", "work", "-n", "projects", "-P", "-F", "#{pane_id}", "-x", "160", "-y", "35", command)
	run("set", "-g", "default-shell", "/bin/sh")
	pid := run("display-message", "-p", "-t", pane, "#{pane_pid}")
	started := time.Now().UnixMilli()
	registration := filepath.Join(root, ".claude", "sessions", pid+".json")
	if err := os.MkdirAll(filepath.Dir(registration), 0700); err != nil {
		t.Fatal(err)
	}
	register := func(id string) {
		t.Helper()
		data := fmt.Appendf(nil, `{"pid":%s,"startedAt":%d,"sessionId":%q}`, pid, started, id)
		if err := os.WriteFile(registration, data, 0600); err != nil {
			t.Fatal(err)
		}
		run("set-option", "-p", "-t", pane, "@ax_session", id)
	}
	const agent = "00000000-0000-0000-0000-000000000001"
	register(agent)
	run("new-session", "-d", "-s", "other", "-n", "anchor", "-x", "160", "-y", "35", "cat")
	addr := run("display-message", "-p", "-t", pane, "#{socket_path},#{pid},#{session_id}")
	t.Run("popup origin", func(t *testing.T) {
		// A popup has TMUX but no TMUX_PANE. Resolve the active pane in
		// the invoking parent only, even when another parent is active too.
		t.Setenv("TMUX", strings.Replace(addr, ",$", ",", 1))
		t.Setenv("TMUX_PANE", "")
		for _, tc := range []struct{ override, want string }{
			{"", pane}, {"#{pane_id}", pane}, {pane, pane}, {"%999999", ""},
		} {
			t.Setenv("AX_ORIGIN_TMUX_PANE", tc.override)
			inv, err := (tmux{}).Inventory()
			if err != nil || inv.OriginPane != tc.want {
				t.Fatalf("origin override %q: got %q, want %q, err %v", tc.override, inv.OriginPane, tc.want, err)
			}
		}
	})
	open := func(parent string) string {
		return run("new-window", "-t", parent+":", "-n", "picker", "-P", "-F", "#{pane_id}", "exec "+shell.QuotePosix(candidate)+" pick")
	}
	ui := open("other")
	waitFrame := func(desc string, matches func(string) bool) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			frame := run("capture-pane", "-p", "-t", ui)
			if matches(frame) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("waiting for %s:\n%s", desc, frame)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait := func(want ...string) {
		t.Helper()
		waitFrame(strings.Join(want, " or "), func(frame string) bool {
			return slices.ContainsFunc(want, func(w string) bool { return strings.Contains(frame, w) })
		})
	}
	send := func(keys ...string) { run(append([]string{"send-keys", "-t", ui}, keys...)...) }
	find := func(label string) { send("i"); send(label); send("Right", "H", "Escape") }
	wait("› All Locations")
	wait("← other / picker")
	if strings.Contains(run("capture-pane", "-p", "-t", ui), "Live Sessions") {
		t.Fatal("session filter rendered in the Locations sidebar")
	}
	send("t")
	wait("Live")
	send("i", "live", "Enter")
	wait("1/3 sessions")
	send("t", "i", "all", "Enter")
	wait("Sample conversation 3")
	if err := state.WriteHook(agent, "blocked"); err != nil {
		t.Fatal(err)
	}
	wait(view.Pad("  ▾ work", 23) + " • │")
	wait(view.Pad("   └─ projects", 23) + " • │")
	if err := state.WriteHook(agent, state.Working); err != nil {
		t.Fatal(err)
	}
	wait(view.Pad("   └─ projects", 26) + "│")
	if err := state.WriteHook(agent, "done"); err != nil {
		t.Fatal(err)
	}
	wait(view.Pad("   └─ projects", 23) + " • │")
	if err := state.WriteHook(agent, state.Working); err != nil {
		t.Fatal(err)
	}
	wait(view.Pad("   └─ projects", 26) + "│")
	send("H", "]")
	wait(view.Pad("› All Locations", 28) + "│")
	run("send-keys", "-t", ui, "-l", "\x1b[<0;29;3M\x1b[<32;42;3M\x1b[<0;42;3m")
	wait(view.Pad("› All Locations", 41) + "│")
	send("q")
	ui = open("other")
	wait(view.Pad("› All Locations", 41) + "│")
	run("send-keys", "-t", ui, "-l", "\x1b[<0;42;3M\x1b[<32;29;3M\x1b[<0;29;3m")
	wait(view.Pad("› All Locations", 28) + "│")
	send("H", "[")
	wait(view.Pad("› All Locations", 26) + "│")
	wait("t new tmux session")
	// Moving over work must leave the cursor on All, so Down selects Live.
	// Only a click should select work and filter the Sessions.
	frame := strings.Split(run("capture-pane", "-p", "-t", ui), "\n")
	y := slices.IndexFunc(frame, func(line string) bool { return strings.Contains(line, "▾ work") })
	if y < 0 {
		t.Fatal("missing work row")
	}
	run("send-keys", "-t", ui, "-l", fmt.Sprintf("\x1b[<35;4;%dM", y+1))
	send("Down")
	wait("› Live Locations")
	run("send-keys", "-t", ui, "-l", fmt.Sprintf("\x1b[<0;4;%dM\x1b[<0;4;%dm", y+1, y+1))
	wait("t new window in work")
	wait("1/3 sessions")
	send("t")
	wait("New window ")
	send("click-test", "Enter")
	wait("›  ├─ click-test", "›  └─ click-test")
	if got := run("list-windows", "-t", "=work", "-F", "#{window_name}"); !slices.Contains(strings.Split(got, "\n"), "click-test") {
		t.Fatal("click created outside work:", got)
	}
	send("g")
	wait("t new tmux session")
	send("t")
	wait("New tmux session ")
	send("review", "Enter")
	wait("› ▾ review")
	wait("t new window in review")
	send("t")
	wait("New window ")
	send("desk", "Enter")
	wait("›  ├─ desk", "›  └─ desk")
	wait("t new window in review")
	panesBeforeCancel := run("list-panes", "-a", "-F", "#{pane_id}")
	cancelAtDesk := func(heading string) {
		t.Helper()
		wait(heading)
		send("Escape")
		for deadline := time.Now().Add(5 * time.Second); ; {
			frame := run("capture-pane", "-p", "-t", ui)
			if !strings.Contains(frame, heading) && strings.Contains(frame, "t new window in review") && (strings.Contains(frame, "›  ├─ desk") || strings.Contains(frame, "›  └─ desk")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("Esc did not return to the selected Location:\n%s", frame)
			}
			time.Sleep(50 * time.Millisecond)
		}
		if got := run("list-panes", "-a", "-F", "#{pane_id}"); got != panesBeforeCancel {
			t.Fatal("cancel changed mux panes:", got)
		}
	}
	send("c")
	cancelAtDesk("New session in review / desk")
	send("c")
	wait("New session in review / desk")
	send("New Location", "Enter")
	cancelAtDesk("tmux session name")
	send("t")
	cancelAtDesk("New window ")
	send("t")
	wait("New window ")
	send("sibling", "Enter")
	wait("›  ├─ sibling", "›  └─ sibling")
	windowsAfterCreate := strings.Split(run("list-windows", "-t", "=review", "-F", "#{window_name} #{window_panes}"), "\n")
	if !slices.Contains(windowsAfterCreate, "desk 1") || !slices.Contains(windowsAfterCreate, "sibling 1") {
		t.Fatal("t on desk should create a sibling, not split the window:", windowsAfterCreate)
	}
	if got := run("display-message", "-p", "-t", "other:", "#{pane_id}"); got != ui {
		t.Fatal("creation switched focus to", got)
	}
	send("g", "Right")
	wait("› All Locations")
	send("H", "G")
	wait("› No Location")
	wait("2/3 sessions")
	send("k")
	wait("›  └─ projects")
	send("g")
	wait("› All Locations")
	send("Right", "H")
	find("anchor")
	// Non-agent panes are visible by default but never count as Sessions.
	waitFrame("only the cat pane in anchor", func(frame string) bool {
		return strings.Contains(frame, "0/3 sessions · 1 pane") && strings.Contains(frame, " cat ")
	})
	send("Right", "p")
	wait("No sessions in this location")
	send("p", "H")
	wait("0/3 sessions · 1 pane")
	find("projects")
	wait("1/3 sessions")
	// A native, unmanaged Session moves its actual pane. Keep the source
	// window alive for the return trip and exclude its spare pane from G.
	spare := run("split-window", "-d", "-t", pane, "-P", "-F", "#{pane_id}", "cat")
	send("Right", "p", "G")
	for _, dst := range []string{"review / desk", "work / projects"} {
		send("M")
		wait("Move to Location")
		send(dst, "Enter")
		_, window, _ := strings.Cut(dst, " / ")
		wait("›  ├─ "+window, "›  └─ "+window)
		if got := run("display-message", "-p", "-t", pane, "#{session_name} / #{window_name} #{pane_pid} #{@ax_session}"); got != dst+" "+pid+" "+agent {
			t.Fatal("native Move changed the process or missed the selected window:", got)
		}
	}
	run("kill-pane", "-t", spare)
	send("p", "H")
	register("00000000-0000-0000-0000-000000000002")
	wait("2/3 sessions")
	// One live conversation and one stopped conversation remembered here.
	// Toggle history from Sessions as well as from the Locations sidebar.
	send("Right", "o")
	wait("1/3 sessions")
	send("o")
	wait("2/3 sessions")
	send("H")
	if got := run("display-message", "-p", "-t", "other:", "#{pane_id}"); got != ui {
		t.Fatal("filter switched tmux focus")
	}
	send("R")
	wait("Name ")
	send("--", "-new", "Enter")
	wait("›  └─ projects-new")
	if got := run("display-message", "-p", "-t", pane, "#{window_name}"); got != "projects-new" {
		t.Fatalf("rename = %q", got)
	}
	send("q")
	run("kill-pane", "-t", pane)
	ui = open("other")
	wait("projects-ne… · closed", "projects-n… · closed")
	send("H", "o")
	wait("Live Locations")
	if strings.Contains(run("capture-pane", "-p", "-t", ui), "projects-n") {
		t.Fatal("closed window still visible")
	}
	send("q")
	ui = open("other")
	wait("› All Locations")
	send("H")
	wait("Live Locations")
	if strings.Contains(run("capture-pane", "-p", "-t", ui), "projects-n") {
		t.Fatal("closed window visibility preference was lost")
	}
	send("o")
	wait("projects-ne… · closed", "projects-n… · closed")

	// Empty plain-shell Targets appear while live and auto-prune once closed,
	// without disturbing closed Locations that still hold recorded Sessions.
	var unused []string
	for _, name := range []string{"dust-a", "dust-b", "dust-c"} {
		unused = append(unused, run("new-window", "-d", "-t", "other:", "-n", name, "-P", "-F", "#{window_id}", "cat"))
	}
	wait("dust-c")
	for _, id := range unused {
		run("kill-window", "-t", id)
	}
	waitFrame("empty closed targets auto-pruned while session history retained", func(frame string) bool {
		return !strings.Contains(frame, "dust-") && strings.Contains(frame, "projects-n")
	})
	send("G")
	wait("› No Location")
	wait("1/3 sessions")
	send("H")
	find("projects-new")
	wait("2/3 sessions")
	send("x")
	wait("Forget ")
	send("y")
	// Removal keeps the cursor at the vacated row, now No Location.
	// Conversation 1 still has history in review / desk.
	waitFrame("forgotten Target gone and conversation 2 unlocated", func(frame string) bool {
		return strings.Contains(frame, "› No Location") && strings.Contains(frame, "2/3 sessions") &&
			strings.Contains(frame, "Sample conversation 2") && !strings.Contains(frame, "projects-n")
	})
	send("g", "B", "q")
	ui = open("other")
	wait("Sample conversation 3")
	if frame := run("capture-pane", "-p", "-t", ui); strings.Contains(frame, "All Locations") {
		t.Fatal("hidden sidebar reopened")
	}
	send("B")
	wait("› All Locations")
	movable := run("new-window", "-d", "-t", "other:", "-n", "movable", "-P", "-F", "#{pane_id}", "cat")
	run("new-session", "-d", "-s", "storage", "-n", "scratch", "cat")
	waitOwner := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			got := run("display-message", "-p", "-t", movable, "#{session_name}:#{window_name}")
			if got == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("expected %s, got %s:\n%s", want, got, run("capture-pane", "-p", "-t", ui))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	wait("movable")
	send("H")
	find("movable")
	send("M")
	wait("Choose destination")
	send("storage", "Enter")
	wait(view.Pad("›  ├─ movable", 26)+"│", view.Pad("›  └─ movable", 26)+"│")
	waitOwner("storage:movable")
	send("B", "B", "H")
	find("storage / movable")
	send("S")
	wait("Choose destination")
	send("other / anchor", "Enter")
	wait(view.Pad("›  ├─ movable", 26)+"│", view.Pad("›  └─ movable", 26)+"│")
	waitOwner("other:movable")
	run("link-window", "-d", "-s", "other:movable", "-t", "storage:")
	for deadline := time.Now().Add(6 * time.Second); ; {
		frame := run("capture-pane", "-p", "-t", ui)
		if strings.Count(frame, "─ movable") == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("linked window did not appear twice:", frame)
		}
		time.Sleep(50 * time.Millisecond)
	}
	send("B", "B", "H")
	find("storage / movable")
	send("x")
	wait("Close storage / movable")
	send("y")
	waitFrame("cursor on scratch and only the other link remaining", func(frame string) bool {
		return strings.Contains(frame, "›  └─ scratch") && strings.Count(frame, "─ movable") == 1
	})
	waitOwner("other:movable")
	if got := run("list-windows", "-t", "=storage", "-F", "#{window_name}"); slices.Contains(strings.Split(got, "\n"), "movable") {
		t.Fatal("closed link still present", got)
	}

	run("select-window", "-t", ui)
	piDir := filepath.Join(root, ".pi", "agent", "sessions", "demo")
	if err := os.MkdirAll(piDir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`offline=true
auto_stores=false
default_location='all'
[[harness]]
name='pi'
resume_argv=['/usr/bin/env',%q,%q,'-test.run=^TestTmuxPickerClient$','--','--session','{transcript}']
`, testcmd.OwnSupervisors(t), filepath.Join(root, "pi"))
	if err := os.WriteFile(root+"/ax.toml", []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	const piID = "12345678-1234-4321-9876-000000000001"
	const secondID = "12345678-1234-4321-9876-000000000002"
	file := filepath.Join(piDir, "old_"+piID+".jsonl")
	data := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q,"timestamp":"2026-01-01T12:00:00Z"}
{"type":"message","id":"m1","parentId":null,"timestamp":"2026-01-01T12:00:01Z","message":{"role":"user","content":[{"type":"text","text":"Old pi #{pane_id}"}]}}
`, piID, root)
	if err := os.WriteFile(file, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	send("g", "Right")
	wait("4 sessions")
	send("i", "Old pi #{pane_id}", "Enter")
	wait("Old pi #{pane_id}")
	send("R", "Old pi #{pane_id}", "Enter")
	send("M")
	wait("Move to Location")
	const draft = "not-a-real-location"
	unchanged := run("list-panes", "-a", "-F", "#{session_id}:#{window_id}.#{pane_id}")
	send("i", draft)
	wait("INSERT · Esc/Tab navigate")
	send("Escape")
	waitFrame("Move list with the draft filter intact", func(frame string) bool {
		return strings.Contains(frame, "Move to Location") && strings.Contains(frame, "NORMAL · j/k move · i edit") && strings.Contains(frame, "❯ "+draft)
	})
	send("Escape")
	waitFrame("same picker without Move popup", func(frame string) bool {
		return strings.Contains(frame, "Old pi #{pane_id}") && !strings.Contains(frame, "Move to Location")
	})
	if got := run("list-panes", "-a", "-F", "#{session_id}:#{window_id}.#{pane_id}"); got != unchanged {
		t.Fatal("canceling Move changed native Targets:", got)
	}
	send("M")
	wait("Move to Location")
	send("new-pi-#{pid}")
	wait("New window in new tmux session “new-pi-#{pid}”")
	send("Enter")
	wait("›  └─ Old pi #{pane_id}")
	pidPane := run("list-panes", "-s", "-t", "=new-pi-#{pid}:", "-F", "#{pane_id}")
	if strings.Contains(pidPane, "\n") {
		t.Fatal("unexpected placeholder pane", pidPane)
	}
	deadline := time.Now().Add(6 * time.Second)
	for !strings.Contains(run("capture-pane", "-J", "-p", "-t", pidPane), "PI_READY "+file) {
		if time.Now().After(deadline) {
			t.Fatal("pi did not resume the original transcript:", run("capture-pane", "-J", "-p", "-t", pidPane))
		}
		time.Sleep(30 * time.Millisecond)
	}
	// Attach explicitly, then verify that Move only changes AX's preference.
	viewer := func(owner broker.Info, target string, clients int) string {
		t.Helper()
		now, ok := broker.Lookup(owner.ID)
		if !ok || now.RunID != owner.RunID || now.PID != owner.PID || len(now.Clients) != clients {
			t.Fatalf("expected the same run of %s with %d viewers, got %+v", owner.ID, clients, now)
		}
		panes := run("list-panes", "-t", target, "-F", "#{pane_id} #{pane_pid}")
		for line := range strings.SplitSeq(panes, "\n") {
			id, rawPID, _ := strings.Cut(line, " ")
			if pid, err := strconv.Atoi(rawPID); err == nil && slices.Contains(now.Clients, pid) {
				return id
			}
		}
		t.Fatalf("no viewer of %s in %s: %s", owner.ID, target, panes)
		return ""
	}
	first, ok := broker.Lookup(piID)
	if !ok || viewer(first, pidPane, 1) != pidPane {
		t.Fatal("missing original managed viewer")
	}
	sibling := run("display-message", "-p", "-t", "review:desk", "#{pane_id}")
	attach := func(owner broker.Info, target string) string {
		t.Helper()
		id := run("split-window", "-d", "-t", target, "-P", "-F", "#{pane_id}", candidate, "__ax_view", owner.ID, owner.RunID)
		for deadline := time.Now().Add(4 * time.Second); ; {
			pid, _ := strconv.Atoi(run("display-message", "-p", "-t", id, "#{pane_pid}"))
			if now, ok := broker.Lookup(owner.ID); ok && now.RunID == owner.RunID && slices.Contains(now.Clients, pid) {
				return id
			}
			if time.Now().After(deadline) {
				t.Fatalf("attachment missing at %s", target)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	layout := func() string {
		return run("list-panes", "-a", "-F", "#{session_id}:#{window_id}:#{pane_id}:#{pane_pid}:#{pane_active}:#{window_active}:#{window_layout}")
	}
	deskViewer := attach(first, "review:desk")
	stale := run("new-window", "-d", "-t", "review:", "-n", "ephemeral", "-P", "-F", "#{window_id}", "cat")
	wait("─ ephemeral")
	unchanged = layout()
	send("M")
	waitFrame("only attached destinations", func(frame string) bool {
		return strings.Contains(frame, "Prefer Location") && strings.Contains(frame, "review / desk") &&
			!strings.Contains(frame, "review / ephemeral") && !strings.Contains(frame, "New Location") && !strings.Contains(frame, "New window") && !strings.Contains(frame, "Separate window")
	})
	send("i", "review / desk")
	wait("INSERT · Esc/Tab navigate")
	send("Escape")
	wait("NORMAL · j/k move · i edit")
	send("Enter")
	wait("›  ├─ desk", "›  └─ desk")
	if layout() != unchanged || viewer(first, "review:desk", 2) != deskViewer || viewer(first, pidPane, 2) != pidPane {
		t.Fatal("Move changed the native layout or an attachment")
	}
	wait("1/4 sessions")
	if got := run("display-message", "-p", "-t", "other:", "#{pane_id}"); got != ui {
		t.Fatal("move switched native focus:", got)
	}
	attach(first, stale)
	send("M")
	wait("Prefer Location")
	send("i", "review / ephemeral")
	wait("❯ review / ephemeral")
	run("kill-window", "-t", stale)
	send("Enter")
	const staleReason = "no matching attached Location; run 'ax attach ID' there first"
	waitFrame("stale Move error with the failed Session", func(frame string) bool {
		return strings.Contains(frame, "Move failed") && strings.Contains(frame, staleReason) &&
			strings.Contains(frame, "Session: "+piID) && strings.Contains(frame, "Esc back")
	})
	// At 48 columns both the reason and the Session line must wrap.
	run("resize-window", "-t", ui, "-x", "48")
	waitFrame("wrapped stale Move reason and complete Session ID", func(frame string) bool {
		// The UUID itself can break at a hyphen across the box border.
		text := strings.Join(strings.Fields(strings.ReplaceAll(frame, "│", "")), "")
		want := strings.ReplaceAll(staleReason, " ", "") + "Session:" + piID
		return strings.Contains(frame, "Move failed") && strings.Contains(frame, "Esc back") &&
			!strings.Contains(frame, "Session: "+piID) && strings.Contains(text, want)
	})
	run("resize-window", "-t", ui, "-x", "160")
	wait("Session: " + piID)
	send("Escape")
	waitFrame("failed Session still marked after Esc", func(frame string) bool {
		return !strings.Contains(frame, "Move failed") && strings.Contains(frame, "sel:1") && strings.Contains(frame, "Old pi #{pane_id}")
	})
	if viewer(first, "review:desk", 2) != deskViewer {
		t.Fatal("stale destination changed the viewer")
	}
	secondFile := filepath.Join(piDir, "old_"+secondID+".jsonl")
	second := strings.NewReplacer(piID, secondID, "Old pi #{pane_id}", "Old pi companion").Replace(data)
	if err := os.WriteFile(secondFile, []byte(second), 0600); err != nil {
		t.Fatal(err)
	}
	send("C-r")
	wait("5 sessions")
	send("i", "Old pi", "Enter", "G", "v", "k")
	wait("visual:2")
	unchanged = layout()
	send("M")
	wait("Select managed Sessions separately")
	if layout() != unchanged {
		t.Fatal("mixed batch performed native placement")
	}
	send("Escape")
	companion, err := broker.Start(t.Context(), broker.Spec{ID: secondID, Harness: "pi", Format: "pi", Dir: root, Argv: []string{"/bin/cat"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	companionPane := attach(companion, "review:desk")
	scratchViewer := attach(first, "storage:scratch")
	send("C-r")
	wait("5 sessions · 2 live")
	send("i", "Old pi", "Enter", "G", "v", "k")
	wait("visual:2")
	unchanged = layout()
	send("M")
	waitFrame("shared attachment only", func(frame string) bool {
		return strings.Contains(frame, "Prefer Location") && strings.Contains(frame, "review / desk") &&
			!strings.Contains(frame, "storage / scratch") && !strings.Contains(frame, "New Location") && !strings.Contains(frame, "New window")
	})
	send("Enter")
	wait("›  ├─ desk", "›  └─ desk")
	wait("2/5 sessions")
	panes := run("list-panes", "-t", "review:desk", "-F", "#{pane_id} #{pane_pid} #{@ax_session}")
	if layout() != unchanged || viewer(first, "review:desk", 3) != deskViewer ||
		viewer(companion, "review:desk", 1) != companionPane || run("display-message", "-p", "-t", sibling, "#{session_name}:#{window_name}") != "review:desk" {
		t.Fatal("batch changed a pane or attachment:", panes)
	}

	// Drag one Session to another attached Target. Use the actual screen rows:
	// closed history and sort order can change the sidebar offsets.
	frame = strings.Split(run("capture-pane", "-p", "-t", ui), "\n")
	sourceY := slices.IndexFunc(frame, func(line string) bool {
		return strings.Contains(view.CellWindow(line, 27, 133), "Old pi #{pane_id}")
	})
	dropY := slices.IndexFunc(frame, func(line string) bool {
		return strings.Contains(view.CellWindow(line, 0, 26), "─ scratch")
	})
	if sourceY < 2 || dropY < 1 {
		t.Fatal("missing Session or Target for drag:", strings.Join(frame, "\n"))
	}
	run("send-keys", "-t", ui, "-l", fmt.Sprintf("\x1b[<0;32;%dM\x1b[<32;5;%dM", sourceY+1, dropY+1))
	wait("Prefer storage / scratch for 1")
	if got := run("list-panes", "-t", "review:desk", "-F", "#{pane_id} #{pane_pid} #{@ax_session}"); got != panes {
		t.Fatal("drag moved a Session before release:", got)
	}
	run("send-keys", "-t", ui, "-l", fmt.Sprintf("\x1b[<0;5;%dm", dropY+1))
	wait("›  ├─ scratch", "›  └─ scratch")
	if layout() != unchanged || viewer(first, "storage:scratch", 3) != scratchViewer || viewer(first, "review:desk", 3) != deskViewer {
		t.Fatal("drop changed the native layout or attachments")
	}

	// Enter on a shell-only Target must switch the client to that exact window,
	// retaining its active split, without allocating a pane or starting a Session.
	send("q")
	activeShell := run("split-window", "-h", "-t", "review:sibling", "-P", "-F", "#{pane_id}")
	shells := run("list-panes", "-t", "review:sibling", "-F", "#{pane_id}:#{pane_pid}:#{pane_current_command}")
	client := exec.Command("tmux", "-L", socket, "attach-session", "-t", "other")
	client.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
	tty, err := pty.StartWithSize(client, &pty.Winsize{Rows: 35, Cols: 160})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tty.Close(); _ = client.Process.Kill(); _ = client.Wait() })
	go io.Copy(io.Discard, tty)
	waitFocus := func(want string) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; {
			got := run("list-clients", "-F", "#{session_name}:#{window_name}.#{pane_id}")
			if got == want && !slices.Contains(strings.Split(run("list-panes", "-a", "-F", "#{pane_id}"), "\n"), ui) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("Enter did not close AX on %s: got %s", want, got)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	ui = open("other")
	wait("← other / picker")
	send("H", "i", "review / sibling")
	wait("enter focus location")
	send("Enter")
	waitFocus("review:sibling." + activeShell)
	if got := run("list-panes", "-t", "review:sibling", "-F", "#{pane_id}:#{pane_pid}:#{pane_current_command}"); got != shells {
		t.Fatal("focus changed shell panes:", got)
	}
	// Selecting an already-open Session in scratch must reuse and focus the
	// existing scratch viewer pane (not the adjacent cat pane), without adding a
	// fourth viewer or mutating the layout.
	run("switch-client", "-t", "storage:anchor")
	scratchPanes := run("list-panes", "-t", "storage:scratch", "-F", "#{pane_id}:#{pane_pid}:#{pane_current_command}")
	ui = open("storage")
	wait("›  ├─ sibling", "›  └─ sibling")
	wait("0/5 sessions · 2 panes")

	// Enter the running Session, not the cat pane that shares its Target.
	send("H", "i", "storage / scratch", "Enter")
	wait("1/5 sessions · 1 live · 1 pane")
	send("i", "Old pi #{pane_id}", "Enter")
	waitFrame("selected Pi Session in scratch", func(frame string) bool {
		return strings.Contains(frame, "→ pi ") && strings.Contains(frame, "Old pi #{pane_id}") && !strings.Contains(frame, " cat ")
	})
	send("Enter")
	waitFocus("storage:scratch." + scratchViewer)
	if !strings.Contains(run("capture-pane", "-p", "-t", scratchViewer), "PI_READY") {
		t.Fatalf("focused scratch pane missing PI_READY: %s", run("capture-pane", "-p", "-t", scratchViewer))
	}
	if viewer(first, "storage:scratch", 3) != scratchViewer || viewer(first, "review:desk", 3) != deskViewer {
		t.Fatal("Enter added a viewer or replaced an existing client")
	}
	if got := run("list-panes", "-t", "storage:scratch", "-F", "#{pane_id}:#{pane_pid}:#{pane_current_command}"); got != scratchPanes {
		t.Fatal("Enter mutated storage:scratch panes:", got)
	}
	ui = open("storage")
	wait("›  ├─ scratch", "›  └─ scratch")
	wait("1/5 sessions")
}

func TestTmuxInPlacePaneReplaceIntegration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatal(err)
	}
	socket := fmt.Sprintf("ax-inplace-%d-%d", os.Getpid(), time.Now().UnixNano())
	tmuxCmd := func(args ...string) string {
		t.Helper()
		out, err := exec.Command(binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = exec.Command(binary, "-L", socket, "kill-server").Run() })
	info := tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "work", "-P", "-F", "#{socket_path}\t#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}", "exec sleep 60")
	parts := strings.Split(info, "\t")
	if len(parts) != 5 {
		t.Fatalf("unexpected tmux info: %q", info)
	}
	sockPath, sessID, winID, paneID := parts[0], parts[1], parts[2], parts[3]
	origPID, err := strconv.Atoi(parts[4])
	if err != nil || origPID <= 0 {
		t.Fatalf("invalid orig pid: %q %v", parts[4], err)
	}
	gotPanePID, restore, err := PrepareTmuxPaneReplace(sockPath, sessID, winID, "tmux::"+paneID, origPID)
	if err != nil {
		t.Fatalf("PrepareTmuxPaneReplace: %v", err)
	}
	if gotPanePID != origPID || restore == nil {
		t.Fatalf("PrepareTmuxPaneReplace returned pid=%d restore=%v", gotPanePID, restore != nil)
	}
	proc, err := os.FindProcess(origPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := proc.Kill(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for tmuxCmd("display-message", "-p", "-t", paneID, "#{pane_dead}") != "1" {
		if time.Now().After(deadline) {
			t.Fatal("pane did not become dead after stopping process")
		}
		time.Sleep(30 * time.Millisecond)
	}
	if err := RespawnTmuxPane(sockPath, sessID, winID, "tmux::"+paneID, origPID, t.TempDir(), "exec sleep 60"); err != nil {
		t.Fatalf("RespawnTmuxPane: %v", err)
	}
	panes := strings.Split(tmuxCmd("list-panes", "-a", "-F", "#{pane_id}\t#{pane_dead}\t#{pane_pid}"), "\n")
	if len(panes) != 1 {
		t.Fatalf("expected exactly 1 pane (no split pane), got %v", panes)
	}
	after := strings.Split(panes[0], "\t")
	if len(after) != 3 || after[0] != paneID || after[1] != "0" {
		t.Fatalf("unexpected pane after respawn: %v (want pane %s alive)", after, paneID)
	}
	newPID, err := strconv.Atoi(after[2])
	if err != nil || newPID <= 0 || newPID == origPID {
		t.Fatalf("expected new live PID != %d, got %q", origPID, after[2])
	}
}

func TestTernTmuxViewerGuard(t *testing.T) {
	if os.Getenv("AX_TEST_TMUX") != "1" {
		t.Skip("AX_TEST_TMUX=1 enables the isolated tmux server")
	}
	socket := filepath.Join(t.TempDir(), "s")
	run := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-S", socket, "-f", "/dev/null"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", socket, "kill-server").Run() })
	run("new-session", "-d", "-s", "source", "/bin/cat", "-")
	ids := strings.Fields(run("display-message", "-p", "#{pid}:#{start_time} #{session_id} #{window_id} #{pane_id} #{pane_pid}"))
	pid, err := strconv.Atoi(ids[4])
	if err != nil {
		t.Fatal(err)
	}
	pane := Pane{Location: Location{Instance: ids[0], SessionID: ids[1], WindowID: ids[2]}, ID: ids[3], rootPID: pid, rawCmd: "cat"}
	if _, err := viewerBlock(socket, pane, nil); err != nil {
		t.Fatal(err)
	}
	stale := pane
	stale.rootPID++
	if _, err := viewerBlock(socket, stale, nil); err == nil {
		t.Fatal("accepted a replacement process")
	}
	stale = pane
	stale.Location.Instance = "1:1"
	if _, err := viewerBlock(socket, stale, nil); err == nil {
		t.Fatal("accepted another server")
	}
	// A linked viewer can become tmux's default context for a bare %pane.
	// Address the original group explicitly without relaxing its identity guard.
	t.Setenv("TMUX", run("display-message", "-p", "#{socket_path},#{pid},0"))
	t.Setenv("TMUX_PANE", "")
	run("new-session", "-d", "-s", "viewer", "-t", "source")
	run("set-option", "-t", "viewer", "@ax_viewer", "1")
	if err := runGuardedTmuxSend(pane.ID, pane, "send-keys -t "+pane.ID+" -l test-input"); err != nil {
		t.Fatal(err)
	}
	if got := run("capture-pane", "-pt", "source:"); !strings.Contains(got, "test-input") {
		t.Fatalf("missing input in original: %q", got)
	}
	stale = pane
	stale.rootPID++
	if err := runGuardedTmuxSend(pane.ID, stale, "display-message -p invalid"); err == nil {
		t.Fatal("linked viewer bypassed the process guard")
	}
	run("set-option", "-w", "synchronize-panes", "on")
	if _, err := viewerBlock(socket, pane, nil); err == nil {
		t.Fatal("accepted broadcast input")
	}
	run("set-option", "-w", "synchronize-panes", "off")

	// Single-window linked viewer must work under base-index 1 + detach-on-destroy off
	// and must exit cleanly when its target window is killed instead of drifting to another window.
	run("set-option", "-g", "base-index", "1")
	run("set-option", "-g", "detach-on-destroy", "off")
	run("new-window", "-d", "-t", "source", "-n", "linked", "cat")
	linkedMeta := strings.Split(strings.TrimSpace(run("list-panes", "-t", "source:linked", "-F", "#{pid}:#{start_time}\t#{session_id}\t#{window_id}\t#{pane_id}\t#{pane_pid}")), "\t")
	if len(linkedMeta) != 5 {
		t.Fatalf("unexpected linked pane metadata: %q", linkedMeta)
	}
	linkedPID, err := strconv.Atoi(linkedMeta[4])
	if err != nil {
		t.Fatal(err)
	}
	linkedPane := Pane{
		Location: Location{Instance: linkedMeta[0], SessionID: linkedMeta[1], WindowID: linkedMeta[2]},
		ID:       linkedMeta[3],
		rootPID:  linkedPID,
		rawCmd:   "cat",
	}
	viewerArgs := ternViewerArgs(socket, linkedPane)
	// For headless verification without a PTY client, verify destroy-unattached is requested,
	// then replace attach-session with display-message and keep the unattached session alive
	// long enough to assert its single linked window, detach-on-destroy, and exit on kill-window.
	rawCmds := viewerArgs[len(viewerArgs)-2]
	if !strings.Contains(rawCmds, "destroy-unattached on") {
		t.Fatalf("ternViewerArgs missing destroy-unattached on: %q", rawCmds)
	}
	headlessCmd := strings.Replace(rawCmds, "destroy-unattached on", "destroy-unattached off", 1)
	headlessCmd = strings.Replace(headlessCmd, " ; attach-session -E -f ignore-size -t ", " ; display-message -p ", 1)
	headlessArgs := append(append([]string(nil), viewerArgs[:len(viewerArgs)-2]...), headlessCmd, viewerArgs[len(viewerArgs)-1])
	viewerName := strings.TrimSpace(run(headlessArgs[3:]...))
	if !strings.HasPrefix(viewerName, ternViewerPrefix) {
		t.Fatalf("unexpected viewer session name: %q", viewerName)
	}
	if wins := strings.Fields(strings.TrimSpace(run("list-windows", "-t", viewerName, "-F", "#{window_id}"))); len(wins) != 1 || wins[0] != linkedMeta[2] {
		t.Fatalf("viewer session windows = %v, want only [%s]", wins, linkedMeta[2])
	}
	if got := strings.TrimSpace(run("show-options", "-t", viewerName, "-v", "detach-on-destroy")); got != "on" {
		t.Fatalf("viewer detach-on-destroy = %q, want on", got)
	}
	// Attach real clients to two legacy viewers. The first client starts
	// asynchronously, as it does after a Tern tab has been created.
	t.Setenv("TERN_PANE", "")
	attachViewer := func(name string) Pane {
		t.Helper()
		client := exec.Command("sh", "-c", `sleep 0.08; exec tmux -S "$1" attach-session -t "$2"`, "sh", socket, name)
		client.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
		terminal, err := pty.StartWithSize(client, &pty.Winsize{Rows: 30, Cols: 90})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { terminal.Close(); _ = client.Process.Kill(); _ = client.Wait() })
		go func() { _, _ = io.Copy(io.Discard, terminal) }()
		if err := waitForTernViewer(socket, name); err != nil {
			t.Fatal(err)
		}
		return Pane{ID: "tern::" + name, PID: client.Process.Pid, Cmd: "tmux"}
	}
	first := attachViewer(viewerName)
	legacy := ternViewerPrefix + "legacy"
	run("new-session", "-d", "-s", legacy, "-t", viewerName)
	run("set-option", "-t", legacy, "@ax_viewer", "1")
	second := attachViewer(legacy)
	blocks := []Pane{second, first}
	want := strings.Fields(run("list-clients", "-F", "#{session_name}"))[0]
	other := run("split-window", "-t", "source:linked", "-P", "-F", "#{pane_id}", "cat")
	for range 2 {
		run("select-pane", "-t", other)
		if block, err := viewerBlock(socket, linkedPane, blocks); err != nil || block != want {
			t.Fatalf("split reuse: block=%q want=%q err=%v", block, want, err)
		}
		if got := run("display-message", "-p", "-t", viewerName+":", "#{pane_id}"); got != linkedPane.ID {
			t.Fatalf("viewer left on %s, want %s", got, linkedPane.ID)
		}
	}
	if block, err := viewerBlock(socket, linkedPane, nil); err != nil || block != "" {
		t.Fatalf("reused a different Tern window: %q %v", block, err)
	}
	run("kill-window", "-t", linkedMeta[1]+":"+linkedMeta[2])
	if sessions := run("list-sessions", "-F", "#{session_name}"); strings.Contains(sessions, viewerName) {
		t.Fatalf("viewer session %q survived after target window was killed: %q", viewerName, sessions)
	}
}
