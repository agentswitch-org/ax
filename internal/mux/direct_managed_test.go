//go:build darwin || linux

package mux

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/creack/pty"
)

func TestZellijDirectSplitAndUnsplit(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ax-zj-direct-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	cfgPath := filepath.Join(root, "ax.toml")
	if err := os.WriteFile(cfgPath, []byte("offline=true\nauto_stores=false\nmux='zellij'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	t.Setenv("ZELLIJ", "0")
	t.Setenv("ZELLIJ_SESSION_NAME", "dev")
	t.Setenv("ZELLIJ_PANE_ID", "terminal_10")

	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	panesFile := filepath.Join(root, "panes.json")
	openedFile := filepath.Join(root, "opened.json")
	logFile := filepath.Join(root, "zellij.log")
	script := fmt.Sprintf(`#!/bin/sh
set -eu
printf '%%s\n' "$*" >> %q
if [ "${1:-}" = "--session" ]; then shift 2; fi
if [ "${1:-}" = "list-sessions" ]; then
  if [ "${2:-}" = "--short" ]; then echo "dev"; else echo "dev [Created 1s ago]"; fi
  exit 0
fi
if [ "${1:-}" = "action" ] && [ "${2:-}" = "new-pane" ]; then
  if [ "${3:-}" = "--help" ]; then echo "--pane-id --no-focus"; else echo "terminal_99"; fi
  exit 0
fi
if [ "${1:-}" = "action" ] && [ "${2:-}" = "list-panes" ]; then
  if [ -f %q ]; then cat %q; else cat %q; fi
  exit 0
fi
if [ "${1:-}" = "action" ] && [ "${2:-}" = "new-tab" ]; then
  cat > %q <<'EOF'
[
  {"id":10,"is_plugin":false,"is_floating":false,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"zsh"},
  {"id":12,"is_plugin":false,"is_floating":true,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"ax"},
  {"id":99,"is_plugin":false,"is_floating":false,"exited":false,"tab_id":3,"tab_name":"fixture","pane_command":"zsh","terminal_command":"zsh"}
]
EOF
  echo "3"
  exit 0
fi
exit 0
`, logFile, openedFile, openedFile, panesFile, openedFile)
	if err := os.WriteFile(filepath.Join(binDir, "zellij"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))

	info := managedFixture(t, root)

	// 1. Tiled split (2 live tiled panes + 1 floating pane in tab 1) stays inline.
	if err := os.WriteFile(panesFile, []byte(`[
		{"id":10,"is_plugin":false,"is_floating":false,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"zsh"},
		{"id":11,"is_plugin":false,"is_floating":false,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"zsh"},
		{"id":12,"is_plugin":false,"is_floating":true,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"ax"}
	]`), 0600); err != nil {
		t.Fatal(err)
	}
	if !IsDirectSplit(zellij{}) {
		t.Fatal("expected IsDirectSplit=true for 2 tiled Zellij panes")
	}
	if handled, err := VisitManagedDirect(zellij{}, info.ID, info.RunID, "fixture", config.Host{}, nil); handled || err != nil {
		t.Fatalf("tiled split should stay inline: handled=%v err=%v", handled, err)
	}

	// 2. Floating pane caller is NOT a tiled split; when unopened it opens a new
	// tab in the calling Zellij session (like Zellij's floating popup launcher).
	t.Setenv("ZELLIJ_PANE_ID", "terminal_12")
	if IsDirectSplit(zellij{}) {
		t.Fatal("floating Zellij pane must not report IsDirectSplit=true")
	}
	_ = os.Remove(logFile)
	_ = os.Remove(openedFile)
	if handled, err := VisitManagedDirect(zellij{}, info.ID, info.RunID, "fixture", config.Host{}, nil); !handled || err != nil {
		t.Fatalf("floating Zellij pane should open new tab when unopened: handled=%v err=%v", handled, err)
	}
	if logged, err := os.ReadFile(logFile); err != nil || !strings.Contains(string(logged), "--session dev action new-tab") {
		t.Fatalf("expected floating Zellij popup to open new tab in calling session dev, got: %q (%v)", logged, err)
	}

	// 3. Tiled unsplit (1 live tiled pane + 1 floating pane in tab 1) opens a new tab in calling session.
	t.Setenv("ZELLIJ_PANE_ID", "terminal_10")
	_ = os.Remove(openedFile)
	if err := os.WriteFile(panesFile, []byte(`[
		{"id":10,"is_plugin":false,"is_floating":false,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"zsh"},
		{"id":12,"is_plugin":false,"is_floating":true,"exited":false,"tab_id":1,"tab_name":"work","pane_command":"ax"}
	]`), 0600); err != nil {
		t.Fatal(err)
	}
	if IsDirectSplit(zellij{}) {
		t.Fatal("1 tiled + 1 floating pane must not count as a tiled split")
	}
	_ = os.Remove(logFile)
	if handled, err := VisitManagedDirect(zellij{}, info.ID, info.RunID, "fixture", config.Host{}, nil); !handled || err != nil {
		t.Fatalf("unsplit tiled Zellij direct visit: handled=%v err=%v", handled, err)
	}
	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(logged), "--session dev action new-tab") {
		t.Fatalf("expected unsplit Zellij visit to open new tab in calling session dev, got:\n%s", logged)
	}
}

func TestZellijOtherSessionUnattached(t *testing.T) {
	root := t.TempDir()
	binDir := filepath.Join(root, "bin")
	if err := os.Mkdir(binDir, 0700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
if [ "$1" = "--session" ]; then sess="$2"; shift 2; fi
case "$sess" in
  free) printf 'CLIENT_ID ZELLIJ_PANE_ID RUNNING_COMMAND\n' ;;
  busy) printf 'CLIENT_ID ZELLIJ_PANE_ID RUNNING_COMMAND\n1 terminal_5 zsh\n' ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "zellij"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	if !zellijOtherSessionUnattached("free") {
		t.Fatal("expected unattached Zellij session to be reachable")
	}
	if zellijOtherSessionUnattached("busy") {
		t.Fatal("expected attached Zellij session to be excluded (other client)")
	}
	if zellijOtherSessionUnattached("missing") {
		t.Fatal("expected failed list-clients to fail safe (false)")
	}
}

func TestDesktopLauncherOriginNotDirectSplit(t *testing.T) {
	clearMuxHost(t)
	t.Setenv("HC_TERMINAL_ID", "t1")
	t.Setenv("HC_SOCKET", filepath.Join(t.TempDir(), "nonexistent-hc.sock"))
	t.Setenv("AX_DESKTOP_ORIGIN", "t1:s1:tab1")
	if IsDirectSplit(desktop{}) {
		t.Fatal("disposable Herdr Desktop launcher tab must never report IsDirectSplit=true")
	}
}

func TestExternalDirectMuxHelperProcess(t *testing.T) {
	if os.Getenv("AX_EXTERNAL_DIRECT_HELPER") != "1" {
		return
	}
	mode := os.Getenv("AX_EXTERNAL_DIRECT_MODE")
	openLog := os.Getenv("AX_EXTERNAL_DIRECT_LOG")
	focusLog := os.Getenv("AX_EXTERNAL_DIRECT_FOCUS_LOG")
	viewerPID, _ := strconv.Atoi(os.Getenv("AX_EXTERNAL_DIRECT_VIEWER_PID"))
	viewerScope := os.Getenv("AX_EXTERNAL_DIRECT_VIEWER_SCOPE") // "tab", "parent", "server"
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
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
					Name:            "directmux",
					Version:         "0.2.0",
					Kinds:           []string{adapter.KindMux},
					Capabilities:    []adapter.Capability{adapter.CapInventory, adapter.CapFocus, adapter.CapOpen},
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "directmux", Version: "0.2.0"},
			})
		case adapter.MethodMuxInventory:
			panes := []adapter.MuxPane{
				{
					Location: adapter.MuxLocation{Instance: "local", SessionID: "s1", Session: "dev", WindowID: "w1", Window: "shell"},
					ID:       "p1", Locator: "dev:1", Cmd: "zsh", PID: 100,
				},
			}
			if mode == "split" {
				panes = append(panes, adapter.MuxPane{
					Location: adapter.MuxLocation{Instance: "local", SessionID: "s1", Session: "dev", WindowID: "w1", Window: "shell"},
					ID:       "p2", Locator: "dev:2", Cmd: "zsh", PID: 101,
				})
			}
			if viewerPID > 1 {
				switch viewerScope {
				case "tab":
					panes = append(panes, adapter.MuxPane{
						Location: adapter.MuxLocation{Instance: "local", SessionID: "s1", Session: "dev", WindowID: "w2", Window: "agent"},
						ID:       "p3", Locator: "dev:3", Cmd: "ax", PID: viewerPID,
					})
				case "parent":
					panes = append(panes, adapter.MuxPane{
						Location: adapter.MuxLocation{Instance: "local", SessionID: "s2", Session: "other", WindowID: "w3", Window: "agent"},
						ID:       "p4", Locator: "other:1", Cmd: "ax", PID: viewerPID,
					})
				case "server":
					panes = append(panes, adapter.MuxPane{
						Location: adapter.MuxLocation{Instance: "other-server", SessionID: "s9", Session: "foreign", WindowID: "w9", Window: "agent"},
						ID:       "p5", Locator: "foreign:1", Cmd: "ax", PID: viewerPID,
					})
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxInventoryResponse{
					Scope:      "directmux:local",
					Complete:   true,
					Origin:     adapter.MuxLocation{Instance: "local", SessionID: "s1", Session: "dev", WindowID: "w1", Window: "shell"},
					OriginPane: "p1",
					Panes:      panes,
				},
			})
		case adapter.MethodMuxOpen:
			if openLog != "" {
				_ = os.WriteFile(openLog, req.Params, 0600)
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		case adapter.MethodMuxFocus:
			if focusLog != "" {
				_ = os.WriteFile(focusLog, req.Params, 0600)
			}
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": adapter.MuxFocusResponse{PaneID: "p1"}})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": "unknown"},
			})
		}
	}
	os.Exit(0)
}

func TestExternalMuxDirectSplitAndUnsplit(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ax-ext-direct-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		adapter.CloseAll()
		ClearConfiguredAdapters()
		os.RemoveAll(root)
	})
	clearMuxHost(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME"} {
		t.Setenv(key, root)
	}
	cfgPath := filepath.Join(root, "ax.toml")
	if err := os.WriteFile(cfgPath, []byte("offline=true\nauto_stores=false\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", cfgPath)
	info := managedFixture(t, root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	openLog := filepath.Join(root, "open.json")
	focusLog := filepath.Join(root, "focus.json")

	makeExt := func(name, mode, scope string, vpid int) *externalMux {
		a := config.Adapter{
			Name:    name,
			Kind:    adapter.KindMux,
			Exec:    []string{exe, "-test.run=^TestExternalDirectMuxHelperProcess$"},
			Enabled: &enabled,
			Env: map[string]string{
				"AX_EXTERNAL_DIRECT_HELPER":       "1",
				"AX_EXTERNAL_DIRECT_MODE":         mode,
				"AX_EXTERNAL_DIRECT_LOG":          openLog,
				"AX_EXTERNAL_DIRECT_FOCUS_LOG":    focusLog,
				"AX_EXTERNAL_DIRECT_VIEWER_PID":   strconv.Itoa(vpid),
				"AX_EXTERNAL_DIRECT_VIEWER_SCOPE": scope,
			},
		}
		return newExternalMux(a, &config.Config{Adapters: []config.Adapter{a}})
	}

	// 1. External mux split when UNOPENED -> stays inline.
	splitExt := makeExt("directmux-split", "split", "", 0)
	if !IsDirectSplit(splitExt) {
		t.Fatal("expected IsDirectSplit=true for 2-pane external mux window")
	}
	if handled, err := VisitManagedDirect(splitExt, info.ID, info.RunID, "fixture", config.Host{}, nil); handled || err != nil {
		t.Fatalf("external split should stay inline: handled=%v err=%v", handled, err)
	}

	// 2. External mux unsplit when UNOPENED -> opens a new window/tab via mux.open in calling parent.
	unsplitExt := makeExt("directmux-unsplit", "unsplit", "", 0)
	if IsDirectSplit(unsplitExt) {
		t.Fatal("expected IsDirectSplit=false for 1-pane external mux window")
	}
	if handled, err := VisitManagedDirect(unsplitExt, info.ID, info.RunID, "fixture", config.Host{}, nil); !handled || err != nil {
		t.Fatalf("external unsplit direct visit: handled=%v err=%v", handled, err)
	}
	raw, err := os.ReadFile(openLog)
	if err != nil {
		t.Fatalf("expected mux.open call for external unsplit direct visit: %v", err)
	}
	if !strings.Contains(string(raw), "__ax_view") || !strings.Contains(string(raw), info.RunID) {
		t.Fatalf("unexpected external mux.open payload: %s", raw)
	}

	// 3. Attach a real viewer client, then verify split REUSES across tabs and
	// across reachable same-instance parents, while refusing cross-server reuse.
	viewerCmd := exec.Command(exe, "__ax_view", info.ID, info.RunID)
	viewerCmd.Env = os.Environ()
	viewerPTY, err := pty.Start(viewerCmd)
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, viewerPTY)
	t.Cleanup(func() {
		_ = viewerCmd.Process.Kill()
		_ = viewerPTY.Close()
		_ = viewerCmd.Wait()
	})
	vpid := viewerCmd.Process.Pid
	for deadline := time.Now().Add(4 * time.Second); ; {
		if cur, ok := broker.Lookup(info.ID); ok && slices.Contains(cur.Clients, vpid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("external test viewer did not attach")
		}
		time.Sleep(25 * time.Millisecond)
	}

	for _, tc := range []struct {
		name, scope, wantFocus string
		wantHandled            bool
	}{
		{"split-reuse-tab", "tab", "p3", true},
		{"split-reuse-other-parent", "parent", "p4", true},
		{"split-no-cross-server", "server", "", false},
	} {
		_ = os.Remove(openLog)
		_ = os.Remove(focusLog)
		ext := makeExt("directmux-"+tc.name, "split", tc.scope, vpid)
		handled, err := VisitManagedDirect(ext, info.ID, info.RunID, "fixture", config.Host{}, nil)
		if handled != tc.wantHandled || err != nil {
			t.Fatalf("%s: handled=%v err=%v; want handled=%v err=nil", tc.name, handled, err, tc.wantHandled)
		}
		if tc.wantHandled {
			if _, statErr := os.Stat(openLog); !os.IsNotExist(statErr) {
				t.Fatalf("%s unexpectedly opened a new window", tc.name)
			}
			gotFocus, readErr := os.ReadFile(focusLog)
			if readErr != nil || !strings.Contains(string(gotFocus), `"`+tc.wantFocus+`"`) {
				t.Fatalf("%s focus payload = %q (%v), want %q", tc.name, gotFocus, readErr, tc.wantFocus)
			}
		} else if _, statErr := os.Stat(focusLog); !os.IsNotExist(statErr) {
			t.Fatalf("%s unexpectedly focused cross-server pane", tc.name)
		}
	}
}

func TestDirectManagedWindowCommandForwardsTernOptOuts(t *testing.T) {
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "ax.toml"))
	t.Setenv("AX_TERN_NATIVE_CHAT", "0")
	t.Setenv("TERN_TSP", "0")
	cmd, err := directManagedWindowCommand([]string{"ax", "__ax_view", "s", "r"}, true, "r")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmd, "AX_TERN_NATIVE_CHAT='0'") || !strings.Contains(cmd, "TERN_TSP='0'") {
		t.Fatalf("directManagedWindowCommand dropped Tern opt-outs: %s", cmd)
	}
}
