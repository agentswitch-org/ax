//go:build unix

package mux

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestTmuxSplitPaneIntegration(t *testing.T) {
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
	t.Setenv("TMUX_PANE", second)
	t.Setenv("TMUX", tmuxCmd("display-message", "-p", "#{socket_path},#{pid},0"))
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
			filepath.Join(home, "config.toml"):                                   "offline = true\nauto_stores = false\n",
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
		waitOutput("LAST OPENED")
		waitOutput("SESSION")
		waitOutput("recent popup session")
		waitOutput("All sessions")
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
		waitPrefs := func(key string, check func(any) bool) {
			t.Helper()
			deadline := time.Now().Add(3 * time.Second)
			for {
				data, err := os.ReadFile(filepath.Join(state, "ui.json"))
				var prefs map[string]any
				if err == nil && json.Unmarshal(data, &prefs) == nil && check(prefs[key]) {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("mouse did not update %s: %s", key, data)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		mouse(0, 10, 21, false)
		mouse(32, 10, 17, false)
		mouse(0, 10, 17, true)
		waitPrefs("stackedPreviewPercent", func(v any) bool { return v == float64(65) })
		mouse(0, 10, 4, false)
		mouse(0, 10, 4, true)
		waitPrefs("collapsed", func(v any) bool { a, _ := v.([]any); return len(a) == 1 })
		mouse(0, 10, 4, false)
		mouse(0, 10, 4, true)
		waitPrefs("expanded", func(v any) bool { a, _ := v.([]any); return len(a) == 1 })
		tmuxCmd("set-option", "mouse", "on")
		if _, err := terminal.Write([]byte{12}); err != nil {
			t.Fatal(err)
		}
		mouse(0, 67, 8, false)
		mouse(32, 57, 8, false)
		mouse(0, 57, 8, true)
		waitPrefs("sidePreviewPercent", func(v any) bool { return v == float64(53) })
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
			return strings.Contains(s, "SESSION") && strings.Contains(s, "claude      recent popup session")
		})
		mouse(0, 5, 4, false)
		mouse(0, 5, 4, true)
		frame := waitPane(func(s string) bool { return strings.Contains(s, "preview line 99") })
		t.Logf("side-by-side rendered frame:\n%s", frame)
		tmuxCmd("bind-key", "-n", "C-l", "select-pane", "-R")
		if _, err := terminal.Write([]byte("\\")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, strings.Repeat("─", 120)) })
		if _, err := terminal.Write([]byte("\\")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│preview line 99") })
		t.Log("plain backslash toggled both layouts with Ctrl-L reserved for tmux navigation")
		if _, err := terminal.Write([]byte("?")); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "press any key to close") })
		if _, err := terminal.Write([]byte{27}); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool {
			return strings.Contains(s, "│preview line 99") && !strings.Contains(s, "press any key to close")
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
		waitPane(func(s string) bool { return strings.Contains(s, strings.Repeat("─", 80)) })
		if err := pty.Setsize(terminal, &pty.Winsize{Rows: 40, Cols: 120}); err != nil {
			t.Fatal(err)
		}
		waitPane(func(s string) bool { return strings.Contains(s, "│preview line") })
		if _, err := terminal.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		t.Log("mouse selected the session, scrolled and dragged the preview, and survived narrow/wide terminal resizing")
	}
	if err := m.Open("", "other", "cat", "third", "other", true); err != nil {
		t.Fatal(err)
	}
	if got := tmuxCmd("list-clients", "-F", "#{session_name}"); got != "ax_other" {
		t.Fatalf("client did not follow grouped open: %q", got)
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
	t.Cleanup(func() { exec.Command(binary, "-L", socket, "kill-server").Run() })
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	id := "11111111-2222-4333-8444-555555555555"
	script := filepath.Join(root, "harness")
	transcript := filepath.Join(root, "rollout-fixture.jsonl")
	cfg := filepath.Join(root, "config.toml")
	scriptText := "#!/bin/sh\nprintf 'NATIVE_READY %s\\n' \"$$\"\nwhile IFS= read -r line; do printf 'RECEIVED %s\\n' \"$line\"; done\n"
	cfgText := "offline=true\nauto_stores=false\n"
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
	cfgText += fmt.Sprintf("[[harness]]\nname=%q\n%s\nresume_argv=['/bin/sh',%q,'{id}']\n", harness, store, script)
	files := map[string]string{script: scriptText, cfg: cfgText, transcript: data}
	for file, data := range files {
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := run("-f", "/dev/null", "new-session", "-d", "-s", "fixture", "-P", "-F", "#{pane_id}", "cat")
	run("set-option", "-g", "remain-on-exit", "on")
	client := exec.Command(binary, "-L", socket, "attach-session", "-t", "fixture")
	client.Env = append(os.Environ(), "TMUX=", "TERM=xterm-256color")
	tty, err := pty.StartWithSize(client, &pty.Winsize{Rows: 40, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { tty.Close(); client.Process.Kill(); client.Wait() })
	output, err := os.CreateTemp(root, "terminal")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { output.Close() })
	go io.Copy(output, tty)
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
	command += " " + shell.Quote(candidate) + " pick"
	pickerPane := run("new-window", "-t", "fixture", "-P", "-F", "#{pane_id}", command)
	deadlinePicker := time.Now().Add(5 * time.Second)
	for !strings.Contains(run("capture-pane", "-p", "-t", pickerPane), "(no title)") {
		if time.Now().After(deadlinePicker) {
			t.Fatal("picker did not show session")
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
				joined = joined || (strings.Contains(line, "enter ") && strings.Contains(line, "? help") && strings.Contains(line, "q quit"))
			}
			if run("display-message", "-p", "-t", pickerPane, "#{pane_width}") == fmt.Sprint(cols) && joined && hintRows == 1 && (cols != 220 || strings.Contains(frame, "ctrl-r reset")) {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("help bar did not adapt to %d columns: %s", cols, frame)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if cols == 220 {
			run("send-keys", "-t", pickerPane, "\\")
		}
	}
	columnKeys := []string{"send-keys", "-t", pickerPane, "|", "cost", "Space"}
	for range 30 {
		columnKeys = append(columnKeys, "Left")
	}
	run(append(columnKeys, "Enter")...)
	waitColumns := func(visible bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for {
			frame := run("capture-pane", "-p", "-t", pickerPane)
			cost, harness := strings.Index(frame, "COST"), strings.Index(frame, "HARNESS")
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
	run("send-keys", "-t", pickerPane, "|", "cost", "Space", "Escape")
	waitColumns(true)
	run("send-keys", "-t", pickerPane, "|", "cost", "Space", "Enter")
	waitColumns(false)
	deadlinePicker = time.Now().Add(5 * time.Second)
	run("send-keys", "-t", pickerPane, "j", "Enter")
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
	pid := run("display-message", "-p", "-t", pane, "#{pane_pid}")
	if !strings.Contains(frame, "NATIVE_READY "+pid) {
		t.Fatalf("pane still has a proxy: pid %s, frame %s", pid, frame)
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
	focus := exec.Command(candidate, "attach", id)
	focus.Env = append(os.Environ(), env...)
	focus.Env = append(focus.Env, "TMUX="+run("display-message", "-p", "#{socket_path},#{pid},0"), "TMUX_PANE="+first)
	if out, err := focus.CombinedOutput(); err != nil {
		t.Fatalf("focus existing pane: %v: %s", err, out)
	}
	if got := run("display-message", "-p", "-t", "fixture", "#{pane_id}"); got != pane {
		t.Fatalf("focused %s, want %s", got, pane)
	}
	if got := run("display-message", "-p", "-t", pane, "#{pane_pid}"); got != pid {
		t.Fatal("focus relaunched native harness")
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
	bindings, err := filepath.Abs(filepath.Join("..", "..", "tmux", "ax.tmux"))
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
			if strings.Contains(view.StripANSI(string(data[before.Size():])), want) {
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
	openShortcut('A', "harness", "new")
	if _, err := tty.Write([]byte{27}); err != nil {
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
			t.Fatal("canceling new-session popup did not return input to the harness")
		}
	}
	panesBefore := run("list-panes", "-a", "-F", "#{pane_id}:#{pane_pid}")
	openShortcut('a', "(no title)", "pick")
	if _, err := tty.Write([]byte("j\r")); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		if _, err := tty.Write([]byte("after shortcut focus\n")); err != nil {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
		if strings.Contains(run("capture-pane", "-p", "-t", pane), "RECEIVED after shortcut focus") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("selecting existing session in popup did not return to the harness")
		}
	}
	if after := run("list-panes", "-a", "-F", "#{pane_id}:#{pane_pid}"); after != panesBefore {
		t.Fatalf("shortcut duplicated or replaced a pane: before %s, after %s", panesBefore, after)
	}
	t.Log("sourced tmux bindings opened both choosers in the pane directory and returned to the same native harness")
	t.Log("native harness owns the tmux pane; attach focuses it without a holder or restart")
}
