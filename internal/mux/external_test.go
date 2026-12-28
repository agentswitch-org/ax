package mux

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestExternalMuxHelperProcess(t *testing.T) {
	if os.Getenv("AX_EXTERNAL_MUX_HELPER") != "1" {
		return
	}
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	lastSent := ""
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "mockmux",
					Version:         "0.2.0",
					Kinds:           []string{adapter.KindMux},
					Capabilities: []adapter.Capability{
						adapter.CapInventory, adapter.CapFocus, adapter.CapOpen,
						adapter.CapPlace, adapter.CapLocations, adapter.CapReadScreen,
						adapter.CapSend, adapter.CapClose,
					},
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "mockmux", Version: "0.2.0"},
			})
		case adapter.MethodMuxInventory:
			parentName, childName := "room", "block"
			if os.Getenv("AX_EXTERNAL_MUX_OMIT_LABELS") == "1" {
				parentName, childName = "", ""
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxInventoryResponse{
					Scope:      "mockmux:local",
					Complete:   true,
					ParentName: parentName,
					ChildName:  childName,
					Origin:     adapter.MuxLocation{Instance: "local", SessionID: "r1", Session: "dev", WindowID: "b1", Window: "agent"},
					OriginPane: "pane-1",
					Panes: []adapter.MuxPane{
						{
							Location: adapter.MuxLocation{Instance: "local", SessionID: "r1", Session: "dev", WindowID: "b1", Window: "agent"},
							ID:       "pane-1", Locator: "dev:1", Tag: "sess-1", Cmd: "claude", Agent: "claude", PID: 100,
						},
						{
							Location: adapter.MuxLocation{Instance: "local", SessionID: "r1", Session: "dev", WindowID: "b2", Window: "shell"},
							ID:       "pane-2", Locator: "dev:2", Tag: "shell-sess", Cmd: "zsh", PID: 101,
						},
					},
				},
			})
		case adapter.MethodMuxFocus:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxFocusResponse{PaneID: "pane-1"},
			})
		case adapter.MethodMuxOpen:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case adapter.MethodMuxPlace:
			var p adapter.MuxPlaceRequest
			_ = json.Unmarshal(req.Params, &p)
			loc := p.Destination
			if loc.WindowID == "" {
				loc.WindowID = "b-new"
				loc.Window = p.Title
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxPlaceResponse{Location: loc, PaneID: "pane-new"},
			})
		case adapter.MethodMuxCreateLocation:
			var p adapter.MuxCreateLocationRequest
			_ = json.Unmarshal(req.Params, &p)
			res := p.Parent
			if res.SessionID == "" {
				res = adapter.MuxLocation{Instance: "local", SessionID: "r-new", Session: p.Name}
			} else {
				res.WindowID = "b-created"
				res.Window = p.Name
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": res})
		case adapter.MethodMuxChangeLocation:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case adapter.MethodMuxReadScreen:
			text := "line1\nline2\nline3\n" + lastSent
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxReadScreenResponse{Text: text},
			})
		case adapter.MethodMuxSend:
			var p adapter.MuxSendRequest
			_ = json.Unmarshal(req.Params, &p)
			lastSent = p.Text
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case adapter.MethodMuxClose:
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown method %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func TestExternalMuxAdapterEndToEnd(t *testing.T) {
	t.Cleanup(func() {
		adapter.CloseAll()
		ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	SetConfiguredAdapters([]config.Adapter{{
		Name:      "mockmux",
		Kind:      adapter.KindMux,
		Exec:      []string{exe, "-test.run=TestExternalMuxHelperProcess"},
		Enabled:   &enabled,
		Env:       map[string]string{"AX_EXTERNAL_MUX_HELPER": "1"},
		TimeoutMS: 5000,
	}})

	if got := EffectiveName("mockmux"); got != "mockmux" {
		t.Fatalf("EffectiveName(mockmux) = %q, want mockmux", got)
	}
	m := New("mockmux")
	if !m.Active() || !m.HasWindows() {
		t.Fatalf("expected external mux to be Active and HasWindows")
	}

	inv, err := m.(Inspector).Inventory()
	if err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if inv.Scope != "mockmux:local" || !inv.Complete || len(inv.Panes) != 2 {
		t.Fatalf("unexpected inventory: %+v", inv)
	}
	ctrl := Controls("mockmux")
	if ctrl.ParentName != "room" || ctrl.ChildName != "block" || !ctrl.Restore {
		t.Fatalf("unexpected controls from external mux inventory: %+v", ctrl)
	}

	if err := m.Focus("pane-1"); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	paneID, err := m.(WindowActions).FocusLocation(inv.Origin)
	if err != nil || paneID != "pane-1" {
		t.Fatalf("FocusLocation: paneID=%q err=%v", paneID, err)
	}
	if err := m.Open(t.TempDir(), "chat", "claude", "sess-2", "", true); err != nil {
		t.Fatalf("Open: %v", err)
	}
	placed, err := m.(AgentPlacer).PlaceAgent(Location{Instance: "local", SessionID: "r1", Session: "dev"}, AgentPlacement{
		Agent: "sess-2", Title: "agent-2", Command: "claude",
	})
	if err != nil || placed.WindowID != "b-new" {
		t.Fatalf("PlaceAgent: placed=%+v err=%v", placed, err)
	}
	if err := m.(WindowRestorer).RestoreWindow(inv.Origin, AgentPlacement{Agent: "sess-3", Command: "claude"}, true); err != nil {
		t.Fatalf("RestoreWindow: %v", err)
	}

	created, err := CreateLocation(m, Location{Instance: "local", SessionID: "r1", Session: "dev"}, "ops")
	if err != nil || created.WindowID != "b-created" || created.Window != "ops" {
		t.Fatalf("CreateLocation: created=%+v err=%v", created, err)
	}
	if err := ChangeLocation(m, created, "rename", "ops-2", Location{}); err != nil {
		t.Fatalf("ChangeLocation: %v", err)
	}

	// Send into agent pane succeeds and updates ReadScreen/PaneTail.
	if err := m.Send("sess-1", "hello block", true); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if tail := m.PaneTail("sess-1", 2); !strings.Contains(tail, "hello block") {
		t.Fatalf("PaneTail = %q, want hello block", tail)
	}
	// Interactive shell safety check must refuse typing into a shell pane.
	if err := m.Send("shell-sess", "rm -rf /", true); err == nil || !strings.Contains(err.Error(), "shell") {
		t.Fatalf("expected shell refusal error, got %v", err)
	}
	if err := m.Interrupt("sess-1"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	if err := m.CloseWindow("sess-1"); err != nil {
		t.Fatalf("CloseWindow: %v", err)
	}
}

func TestExternalMuxFallbackLocationLabels(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cfg := config.Config{
		Adapters: []config.Adapter{{
			Name:      "fallbackmux",
			Kind:      adapter.KindMux,
			Exec:      []string{exe, "-test.run=TestExternalMuxHelperProcess"},
			Env:       map[string]string{"AX_EXTERNAL_MUX_HELPER": "1", "AX_EXTERNAL_MUX_OMIT_LABELS": "1"},
			TimeoutMS: 5000,
		}},
	}
	t.Cleanup(adapter.CloseAll)

	m := NewForConfig(config.Config{Mux: "fallbackmux", Adapters: cfg.Adapters})
	if ctrl := ControlsFor(m, cfg, "fallbackmux"); ctrl.ParentName != "parent Location" || ctrl.ChildName != "child Location" || !ctrl.Restore {
		t.Fatalf("pre-inventory external fallback controls = %+v", ctrl)
	}
	if _, err := m.(Inspector).Inventory(); err != nil {
		t.Fatalf("Inventory: %v", err)
	}
	if ctrl := ControlsFor(m, cfg, "fallbackmux"); ctrl.ParentName != "parent Location" || ctrl.ChildName != "child Location" || !ctrl.Restore {
		t.Fatalf("post-inventory external fallback controls = %+v", ctrl)
	}
}
