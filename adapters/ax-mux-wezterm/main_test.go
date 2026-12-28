package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
)

type fakeWezRunner struct {
	mu       sync.Mutex
	calls    []string
	stdins   []string
	listJSON string
	screen   string
	spawnID  string
}

func (f *fakeWezRunner) Run(_ context.Context, stdin string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := strings.Join(args, " ")
	f.calls = append(f.calls, key)
	f.stdins = append(f.stdins, stdin)

	switch {
	case key == "--version":
		return "wezterm 20260101-test", nil
	case strings.HasPrefix(key, "cli list"):
		return f.listJSON, nil
	case strings.HasPrefix(key, "cli spawn"), strings.HasPrefix(key, "cli split-pane"):
		if f.spawnID != "" {
			return f.spawnID + "\n", nil
		}
		return "9\n", nil
	case strings.HasPrefix(key, "cli get-text"):
		return f.screen, nil
	default:
		return "", nil
	}
}

const sampleWezList = `[
  {
    "window_id": 0,
    "tab_id": 10,
    "pane_id": 42,
    "workspace": "work",
    "title": "claude",
    "tab_title": "api",
    "cwd": "file://devbox/Users/me/proj",
    "is_active": true
  },
  {
    "window_id": 0,
    "tab_id": 11,
    "pane_id": 43,
    "workspace": "work",
    "title": "zsh",
    "tab_title": "shell",
    "cwd": "file:///C:/work/repo",
    "is_active": false
  }
]`

func TestWezTermAdapterOperations(t *testing.T) {
	fake := &fakeWezRunner{
		listJSON: sampleWezList,
		screen:   "Claude ready > ",
		spawnID:  "99",
	}
	srv := newServer(fake)
	srv.getenv = func(k string) string {
		switch k {
		case "WEZTERM_UNIX_SOCKET":
			return "/tmp/wez.sock" // portable-ok: simulated Linux socket scope
		case "WEZTERM_PANE":
			return "42"
		default:
			return ""
		}
	}
	srv.goos = "linux"

	ctx := context.Background()

	// Inventory
	invResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "mux/inventory"})
	if invResp.Error != nil {
		t.Fatalf("inventory error: %+v", invResp.Error)
	}
	invMap := invResp.Result.(map[string]any)
	if invMap["scope"] != "wezterm:/tmp/wez.sock" || invMap["parent_name"] != "workspace" || invMap["child_name"] != "tab" {
		t.Fatalf("unexpected inventory metadata: %+v", invMap)
	}
	panes := invMap["panes"].([]adapter.MuxPane)
	if len(panes) != 2 {
		t.Fatalf("expected 2 panes, got %d", len(panes))
	}
	if panes[0].ID != "42" || panes[0].Location.Session != "work" || panes[0].Location.Window != "api" || panes[0].Cwd != "/Users/me/proj" {
		t.Fatalf("unexpected pane 0: %+v", panes[0])
	}
	if panes[1].Cwd != "C:/work/repo" {
		t.Fatalf("expected cleaned Windows URI path, got %q", panes[1].Cwd)
	}

	// Focus by location
	focusParams, _ := json.Marshal(map[string]any{"location": adapter.MuxLocation{SessionID: "work", WindowID: "tab-10"}})
	focusResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "mux/focus", Params: focusParams})
	if focusResp.Error != nil {
		t.Fatalf("focus error: %+v", focusResp.Error)
	}
	if focusResp.Result.(map[string]any)["pane_id"] != "42" {
		t.Fatalf("unexpected focus result: %+v", focusResp.Result)
	}

	// Open
	openParams, _ := json.Marshal(map[string]any{"dir": "/tmp", "title": "codex", "command": "codex", "target": "work", "focus": true})
	openResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("3"), Method: "mux/open", Params: openParams})
	if openResp.Error != nil {
		t.Fatalf("open error: %+v", openResp.Error)
	}

	// ReadScreen
	rsParams, _ := json.Marshal(map[string]any{"target": "42"})
	rsResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("4"), Method: "mux/readScreen", Params: rsParams})
	if rsResp.Error != nil || rsResp.Result.(map[string]any)["text"] != "Claude ready > " {
		t.Fatalf("unexpected readScreen: %+v", rsResp)
	}

	// Send
	sendParams, _ := json.Marshal(map[string]any{"target": "42", "text": "status", "enter": true})
	sendResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("5"), Method: "mux/send", Params: sendParams})
	if sendResp.Error != nil {
		t.Fatalf("send error: %+v", sendResp.Error)
	}
	if fake.stdins[len(fake.stdins)-1] != "status\r" {
		t.Fatalf("expected send stdin %q, got %q", "status\r", fake.stdins[len(fake.stdins)-1])
	}

	// Close
	closeParams, _ := json.Marshal(map[string]any{"target": "42"})
	closeResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("6"), Method: "mux/close", Params: closeParams})
	if closeResp.Error != nil {
		t.Fatalf("close error: %+v", closeResp.Error)
	}

	// Place contract: refuse moving live panes, refuse missing command, refuse missing tab (no silent fallback).
	movePaneParams, _ := json.Marshal(map[string]any{"pane": "42", "destination": adapter.MuxLocation{SessionID: "work", WindowID: "tab-11"}})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("7"), Method: "mux/place", Params: movePaneParams}); resp.Error == nil {
		t.Fatalf("expected error when attempting to move existing live pane in WezTerm")
	}
	missingTabParams, _ := json.Marshal(map[string]any{"command": "claude", "destination": adapter.MuxLocation{SessionID: "work", WindowID: "tab-999"}})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("8"), Method: "mux/place", Params: missingTabParams}); resp.Error == nil {
		t.Fatalf("expected error when destination tab does not exist (must not silently spawn)")
	}
	emptyCmdParams, _ := json.Marshal(map[string]any{"destination": adapter.MuxLocation{SessionID: "work"}})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("9"), Method: "mux/place", Params: emptyCmdParams}); resp.Error == nil {
		t.Fatalf("expected error when place command is empty")
	}
}

func TestWezTermHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_WEZTERM_HELPER") != "1" {
		return
	}
	srv := newServer(&fakeWezRunner{listJSON: sampleWezList})
	srv.getenv = func(k string) string {
		if k == "WEZTERM_UNIX_SOCKET" {
			return "test-sock"
		}
		return ""
	}
	_ = srv.serve(os.Stdin, os.Stdout)
	os.Exit(0)
}

func TestWezTermAdapterConformanceCheck(t *testing.T) {
	res, err := adapter.Check(context.Background(), adapter.Spec{
		Name: "wezterm",
		Exec: []string{os.Args[0], "-test.run=^TestWezTermHelperProcess$"},
		Env:  map[string]string{"GO_WANT_WEZTERM_HELPER": "1"},
	})
	if err != nil {
		t.Fatalf("adapter.Check failed: %v", err)
	}
	if !res.Probe.Available || res.Describe.Name != "wezterm" {
		t.Fatalf("unexpected conformance result: %+v", res)
	}
}
