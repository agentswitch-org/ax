package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/adapter"
)

type fakeDesktopRunner struct {
	mu      sync.Mutex
	bins    map[string]bool
	outputs map[string]string
	calls   []string
}

func (f *fakeDesktopRunner) Run(_ context.Context, bin string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := bin + " " + strings.Join(args, " ")
	f.calls = append(f.calls, key)
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	if out, ok := f.outputs[bin]; ok {
		return out, nil
	}
	return "", nil
}

func (f *fakeDesktopRunner) LookPath(bin string) (string, error) {
	if f.bins[bin] {
		return "/usr/bin/" + bin, nil
	}
	return "", errors.New("not found: " + bin)
}

const sampleHyprClients = `[
  {
    "address": "0x55a1",
    "pid": 1001,
    "class": "com.mitchellh.ghostty",
    "title": "claude — ax",
    "focusHistoryID": 0,
    "workspace": {"id": 1, "name": "code"}
  },
  {
    "address": "0x55a2",
    "pid": 1002,
    "class": "firefox",
    "title": "Docs",
    "focusHistoryID": 1,
    "workspace": {"id": 2, "name": "web"}
  }
]`

const sampleSwayTree = `{
  "id": 1,
  "type": "root",
  "nodes": [
    {
      "id": 2,
      "type": "output",
      "name": "DP-1",
      "nodes": [
        {
          "id": 10,
          "type": "workspace",
          "name": "1:dev",
          "nodes": [
            {
              "id": 101,
              "type": "con",
              "name": "codex",
              "pid": 2001,
              "app_id": "foot",
              "focused": true
            }
          ],
          "floating_nodes": [
            {
              "id": 102,
              "type": "floating_con",
              "name": "Notes",
              "pid": 2002,
              "window_properties": {"class": "Alacritty"}
            }
          ]
        }
      ]
    }
  ]
}`

const sampleAeroWindows = `[
  {
    "window-id": 77,
    "workspace": "A",
    "app-name": "Ghostty",
    "window-title": "ax — claude",
    "app-pid": 3001
  },
  {
    "window-id": 88,
    "workspace": "B",
    "app-name": "Safari",
    "window-title": "GitHub",
    "app-pid": 3002
  }
]`

func TestHyprlandInventoryFocusClose(t *testing.T) {
	fake := &fakeDesktopRunner{
		bins: map[string]bool{"hyprctl": true, "ghostty": true},
		outputs: map[string]string{
			"hyprctl -j clients": sampleHyprClients,
			"hyprctl version":    "Hyprland 0.45.0\n",
		},
	}
	srv := newServer("auto", fake)
	srv.getenv = func(k string) string {
		if k == "HYPRLAND_INSTANCE_SIGNATURE" {
			return "sig-1"
		}
		return ""
	}
	ctx := context.Background()

	invResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "mux/inventory"})
	if invResp.Error != nil {
		t.Fatalf("hyprland inventory error: %+v", invResp.Error)
	}
	m := invResp.Result.(map[string]any)
	if m["scope"] != "desktop:hyprland:sig-1" || m["origin_pane"] != "0x55a1" {
		t.Fatalf("unexpected hyprland metadata: %+v", m)
	}
	panes := m["panes"].([]adapter.MuxPane)
	if len(panes) != 2 || panes[0].ID != "0x55a1" || panes[0].Location.Session != "code" || panes[0].PID != 1001 {
		t.Fatalf("unexpected hyprland panes: %+v", panes)
	}

	focusParams, _ := json.Marshal(map[string]any{"target": "0x55a2"})
	focusResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "mux/focus", Params: focusParams})
	if focusResp.Error != nil {
		t.Fatalf("hyprland focus error: %+v", focusResp.Error)
	}
	closeParams, _ := json.Marshal(map[string]any{"target": "0x55a2"})
	closeResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("3"), Method: "mux/close", Params: closeParams})
	if closeResp.Error != nil {
		t.Fatalf("hyprland close error: %+v", closeResp.Error)
	}
	if !slices.Contains(fake.calls, "hyprctl dispatch focuswindow address:0x55a2") ||
		!slices.Contains(fake.calls, "hyprctl dispatch closewindow address:0x55a2") {
		t.Fatalf("unexpected hyprctl calls: %v", fake.calls)
	}

	// Open with an explicit target must fail explicitly rather than silently ignoring target.
	targetedOpen, _ := json.Marshal(map[string]any{"command": "claude", "target": "code"})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("4"), Method: "mux/open", Params: targetedOpen}); resp.Error == nil {
		t.Fatalf("expected explicit error when desktop open receives unsupported target")
	}
}

func TestSwayInventoryAndFocus(t *testing.T) {
	fake := &fakeDesktopRunner{
		bins: map[string]bool{"swaymsg": true, "foot": true},
		outputs: map[string]string{
			"swaymsg -t get_tree": sampleSwayTree,
		},
	}
	srv := newServer("auto", fake)
	srv.getenv = func(k string) string {
		if k == "SWAYSOCK" {
			return "/run/user/1000/sway.sock"
		}
		return ""
	}
	ctx := context.Background()

	invResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "mux/inventory"})
	if invResp.Error != nil {
		t.Fatalf("sway inventory error: %+v", invResp.Error)
	}
	m := invResp.Result.(map[string]any)
	if m["origin_pane"] != "101" {
		t.Fatalf("expected focused sway window 101 as origin, got %+v", m["origin_pane"])
	}
	panes := m["panes"].([]adapter.MuxPane)
	if len(panes) != 2 || panes[0].Cmd != "foot" || panes[1].Cmd != "Alacritty" {
		t.Fatalf("unexpected sway panes: %+v", panes)
	}

	focusParams, _ := json.Marshal(map[string]any{"target": "102"})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "mux/focus", Params: focusParams}); resp.Error != nil {
		t.Fatalf("sway focus error: %+v", resp.Error)
	}
	if !slices.Contains(fake.calls, "swaymsg [con_id=102] focus") {
		t.Fatalf("unexpected sway calls: %v", fake.calls)
	}
}

func TestAeroSpaceInventoryAndFocus(t *testing.T) {
	fake := &fakeDesktopRunner{
		bins: map[string]bool{"aerospace": true, "ghostty": true},
		outputs: map[string]string{
			"aerospace list-windows --all --json --format %{window-id}%{workspace}%{app-name}%{window-title}%{app-pid}": sampleAeroWindows,
			"aerospace list-windows --focused --json --format %{window-id}":                                             `[{"window-id": 77}]`,
			"aerospace --version": "aerospace 0.17.0",
		},
	}
	srv := newServer("aerospace", fake)
	srv.goos = "darwin"
	ctx := context.Background()

	invResp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "mux/inventory"})
	if invResp.Error != nil {
		t.Fatalf("aerospace inventory error: %+v", invResp.Error)
	}
	m := invResp.Result.(map[string]any)
	if m["origin_pane"] != "77" {
		t.Fatalf("expected focused aerospace window 77, got %+v", m["origin_pane"])
	}
	panes := m["panes"].([]adapter.MuxPane)
	if len(panes) != 2 || panes[0].Location.Session != "A" || panes[0].PID != 3001 {
		t.Fatalf("unexpected aerospace panes: %+v", panes)
	}

	focusParams, _ := json.Marshal(map[string]any{"target": "88"})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "mux/focus", Params: focusParams}); resp.Error != nil {
		t.Fatalf("aerospace focus error: %+v", resp.Error)
	}
	if !slices.Contains(fake.calls, "aerospace focus --window-id 88") {
		t.Fatalf("unexpected aerospace calls: %v", fake.calls)
	}
}

func TestWindowsTerminalHonestCapabilitiesAndOpen(t *testing.T) {
	fake := &fakeDesktopRunner{
		bins: map[string]bool{"wt": true},
	}
	srv := newServer("wt", fake)
	srv.goos = "windows"
	ctx := context.Background()

	desc := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("1"), Method: "adapter/describe"})
	caps := desc.Result.(map[string]any)["capabilities"].([]string)
	if !slices.Equal(caps, []string{"open"}) {
		t.Fatalf("expected wt to advertise only [open], got %v", caps)
	}

	openParams, _ := json.Marshal(map[string]any{"dir": `C:\repo`, "title": "claude", "command": "claude"})
	if resp := srv.handle(ctx, adapter.RPCRequest{JSONRPC: "2.0", ID: json.RawMessage("2"), Method: "mux/open", Params: openParams}); resp.Error != nil {
		t.Fatalf("wt open error: %+v", resp.Error)
	}
	if !slices.Contains(fake.calls, `wt -w 0 new-tab -d C:\repo --title claude cmd /C claude`) {
		t.Fatalf("unexpected wt calls: %v", fake.calls)
	}
}

func TestDesktopHelperProcess(t *testing.T) {
	backend := os.Getenv("GO_WANT_DESKTOP_HELPER")
	if backend == "" {
		return
	}
	fake := &fakeDesktopRunner{
		bins: map[string]bool{"hyprctl": true, "swaymsg": true, "aerospace": true, "wt": true},
		outputs: map[string]string{
			"hyprctl -j clients":                  sampleHyprClients,
			"swaymsg -t get_tree":                 sampleSwayTree,
			"aerospace list-windows --all --json": sampleAeroWindows,
			"aerospace list-windows --all --json --format %{window-id}%{workspace}%{app-name}%{window-title}%{app-pid}": sampleAeroWindows,
			"aerospace list-windows --focused --json --format %{window-id}":                                             `[{"window-id": 77}]`,
		},
	}
	srv := newServer(backend, fake)
	srv.getenv = func(k string) string {
		switch k {
		case "HYPRLAND_INSTANCE_SIGNATURE":
			return "sig-test"
		case "SWAYSOCK":
			return "/tmp/sway-test.sock" // portable-ok: simulated SWAYSOCK, never opened
		default:
			return ""
		}
	}
	_ = srv.serve(os.Stdin, os.Stdout)
	os.Exit(0)
}

func TestDesktopAdapterConformanceCheck(t *testing.T) {
	for _, backend := range []string{"hyprland", "sway", "aerospace", "wt"} {
		t.Run(backend, func(t *testing.T) {
			res, err := adapter.Check(context.Background(), adapter.Spec{
				Name: "desktop",
				Exec: []string{os.Args[0], "-test.run=^TestDesktopHelperProcess$"},
				Env:  map[string]string{"GO_WANT_DESKTOP_HELPER": backend},
			})
			if err != nil {
				t.Fatalf("adapter.Check(%s) failed: %v", backend, err)
			}
			if !res.Probe.Available || res.Describe.Name != "desktop" {
				t.Fatalf("unexpected conformance result for %s: %+v", backend, res)
			}
			if slices.Contains(res.Describe.Capabilities, adapter.CapReadScreen) ||
				slices.Contains(res.Describe.Capabilities, adapter.CapSend) {
				t.Fatalf("desktop backend %s must not falsely advertise readScreen or send: %v", backend, res.Describe.Capabilities)
			}
		})
	}
}
