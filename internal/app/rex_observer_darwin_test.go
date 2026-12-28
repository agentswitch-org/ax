package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

// AX_TEST_REX=1 exercises the stock floating layer, PTY and window focus
// against the same isolated writer and Tern transport as the native visit.
func testRexObserver(t *testing.T, rex, exe, run, root, id string, f *os.File) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	endpoint := "unix://" + filepath.Join(root, "rex.sock")
	for _, key := range []string{"REX_BLOCK", "REX_CLIENT", "AX_REX_ORIGIN", "TERN_PANE", "ZELLIJ", "HERDR_SOCKET", "HC_TERMINAL_ID"} {
		t.Setenv(key, "")
	}
	t.Setenv("TERM_PROGRAM", "rex")
	t.Setenv("REX_SERVER", endpoint)
	t.Setenv("PATH", filepath.Dir(rex)+":"+root)
	init := filepath.Join(root, "init.lua")
	must(os.WriteFile(init, nil, 0600))
	must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte("offline=true\nauto_stores=false\nmuxes=['rex','tern']\ncolumns=['name','status']\n"), 0600))
	server := exec.CommandContext(ctx, rex, "--autostart=false", "server", "run", "--listen", endpoint, "--state-dir", root, "--restore=false", "--config", init)
	log, err := server.StderrPipe()
	must(err)
	must(server.Start())
	defer func() { server.Process.Signal(os.Interrupt); server.Wait() }()
	scanner := bufio.NewScanner(log)
	for scanner.Scan() && !strings.Contains(scanner.Text(), "Rex server ready") {
	}
	go io.Copy(io.Discard, log)
	call := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, rex, append([]string{"--server", endpoint, "--autostart=false"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("rex %s: %s: %v", args[0], out, err)
		}
		return string(out)
	}
	type window struct {
		ID      string   `json:"window_id"`
		Blocks  []string `json:"block_ids"`
		Focused string   `json:"focused_block_id"`
	}
	var s struct {
		ID      string   `json:"session_id"`
		Initial []window `json:"initial_windows"`
	}
	must(json.Unmarshal([]byte(call("new", "fixture", "--json", "--shell=none", "--", "/bin/cat")), &s))
	origin := s.Initial[0].Blocks[0]
	t.Setenv("REX_BLOCK", origin)
	m := mux.NewForConfig(loadConfig())
	v := App{mux: m}.loadPickView()
	if v.OMPViews[id].NativeID == "" {
		t.Fatalf("missing observed Session: %+v, %v", v.Sessions, v.InventoryErr)
	}
	waitFor := func(block, want string) string {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for {
			text := call("capture", "-b", block, "--trim", "--unwrap")
			if strings.Contains(text, want) {
				return text
			}
			if time.Now().After(deadline) {
				t.Fatalf("missing %q in %q", want, text)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	opened := meta.OpenedAt(id)
	var viewer string
	for n := range 2 {
		call("focus", origin)
		env := map[string]string{"AX_TEST_TERN_ROLE": "rex-picker", "AX_REX_ORIGIN": origin, "AX_REX_ORIGIN_SESSION": s.ID, "AX_REX_ORIGIN_WINDOW": s.Initial[0].ID}
		opts := map[string]any{"command": []string{exe, run}, "shell": "none", "login": false, "env": env, "cwd": root}
		layout := map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "label": "AgentSwitch", "options": opts}}
		args, err := json.Marshal(map[string]any{"session_id": s.ID, "window_id": s.Initial[0].ID, "bounds": []float64{0.05, 0.075, 0.9, 0.85}, "layout": layout, "focus": true})
		must(err)
		var layer window
		must(json.Unmarshal([]byte(call("api", "call", "session.new_layer", string(args))), &layer))
		picker := layer.Blocks[0]
		waitFor(picker, "Saved worker")
		call("send-key", "-b", picker, "enter")
		if text := waitFor(picker, "save and exit"); !strings.Contains(text, "Enter on same ID") {
			t.Fatalf("popup omitted the recovery action: %q", text)
		}
		call("send-key", "-b", picker, "q")
		call("wait", picker, "--for", "5s")
		var view struct {
			Active  string   `json:"active_window_id"`
			Windows []window `json:"windows"`
		}
		must(json.Unmarshal([]byte(call("session", "inspect", s.ID, "--json")), &view))
		if len(view.Windows) != n+1 || view.Active != s.Initial[0].ID || !meta.OpenedAt(id).Equal(opened) {
			t.Fatalf("Enter created, focused or acknowledged an observer: %+v", view)
		}
		must(service.WatchTernOMP(ctx, id))
		must(json.Unmarshal([]byte(call("session", "inspect", s.ID, "--json")), &view))
		if len(view.Windows) != 2 || view.Active != view.Windows[1].ID || viewer != "" && viewer != view.Windows[1].Focused {
			t.Fatalf("explicit watch did not focus exactly one observer: %+v", view)
		}
		viewer = view.Windows[1].Focused
		text := waitFor(viewer, "fresh answer")
		if !strings.Contains(text, "Read-only") || !strings.Contains(text, id) || strings.Count(text, "[assistant] journal answer") != 1 {
			t.Fatalf("wrong history: %q", text)
		}
	}
	_, err = fmt.Fprintln(f, `{"type":"message","message":{"role":"assistant","content":"later reply"}}`)
	must(err)
	waitFor(viewer, "[assistant] later reply")
	fresh := App{mux: m}.loadPickView()
	if fresh.OMPViews[id].NativeID != v.OMPViews[id].NativeID || fresh.Inventory.LiveSessions[id].ID != "" {
		t.Fatal("observer took ownership")
	}
	isViewer := func(p mux.Pane) bool { return p.ID == "rex::"+viewer }
	i := slices.IndexFunc(fresh.Inventory.Panes, isViewer)
	if i < 0 {
		t.Fatal("observer not present in the native inventory")
	}
	if p := fresh.Inventory.Panes[i]; p.Managed || p.Agent != "" || p.SessionID != "" || p.Tag != "" {
		t.Fatalf("observer classified as agent: %+v", p)
	}
	must(os.WriteFile(filepath.Join(root, "switched"), nil, 0600))
	batch := service.OpenBatch{Config: v.Config, Mux: m, Sessions: v.Sessions, Observed: v.OMPViews, Focus: true}
	for _, row := range v.Sessions {
		if row.ID == id {
			visit, err := batch.Visit(ctx, row)
			if !errors.Is(err, service.ErrObservedOnly) || visit.Action != service.SkipVisit || !strings.Contains(err.Error(), "same ID") {
				t.Fatalf("expected safe handoff, got %+v %v", visit, err)
			}
		}
	}
	if err := service.WatchTernOMP(ctx, id); err == nil {
		t.Fatal("stale writer authorized observer reuse")
	}
	// No further writes: even an idle observer must leave on a switch.
	deadline := time.Now().Add(5 * time.Second)
	for {
		inv, err := m.(mux.Inspector).Inventory()
		must(err)
		if !slices.ContainsFunc(inv.Panes, isViewer) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("observer remained live after the writer switched")
		}
		time.Sleep(100 * time.Millisecond)
	}
	focus, err := os.ReadFile(filepath.Join(root, "focused"))
	must(err)
	if string(focus) != "3\n" {
		t.Fatal("Rex stole native Tern focus")
	}
	if b, err := os.ReadFile(filepath.Join(root, "unexpected")); !os.IsNotExist(err) {
		t.Fatalf("unexpected Tern commands: %s (%v)", b, err)
	}
}
