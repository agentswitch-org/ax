package mux

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

func TestHerdrFailedStagedMove(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Herdr uses Unix sockets")
	}
	root, err := os.MkdirTemp("/tmp", "ax-move-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	for _, tab := range []string{"staging", "destination", "elsewhere"} {
		t.Run(tab, func(t *testing.T) {
			h := herdr{socket: filepath.Join(root, tab)}
			server, err := net.Listen("unix", h.socket)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var closed, focused string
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
					err = json.NewDecoder(conn).Decode(&req)
					res := herdrParams{"id": "ax", "result": herdrParams{}}
					switch req.Method {
					case "session.snapshot":
						s := herdrSnapshot{Workspaces: []herdrWorkspace{{ID: "w"}}, Tabs: []herdrTab{{ID: "destination", Workspace: "w"}}, Panes: []herdrPane{{ID: "unrelated", Workspace: "w", Tab: "staging"}, {ID: "fresh", Workspace: "w", Tab: tab}}}
						res["result"] = herdrParams{"snapshot": s}
					case "layout.apply":
						res["result"] = herdrParams{"layout": herdrParams{"workspace_id": "w", "tab_id": "staging", "focused_pane_id": "fresh"}}
					case "pane.move":
						res["error"] = herdrParams{"code": "fixture", "message": "move interrupted"}
					case "pane.close":
						closed, _ = req.Params["pane_id"].(string)
					case "pane.focus":
						focused, _ = req.Params["pane_id"].(string)
					default:
						t.Errorf("unexpected method %q: %v", req.Method, err)
					}
					if err := json.NewEncoder(conn).Encode(res); err != nil {
						t.Error(err)
					}
					conn.Close()
				}
			}()
			dst := Location{Instance: h.socket, SessionID: "w", WindowID: "destination"}
			_, moveErr := h.placeAgent(dst, AgentPlacement{Command: "cat"}, true)
			server.Close()
			<-done
			switch tab {
			case "staging":
				if closed != "fresh" || moveErr == nil {
					t.Fatalf("cleanup target %q, error %v", closed, moveErr)
				}
			case "destination":
				if closed != "" || focused != "fresh" || moveErr != nil {
					t.Fatalf("ambiguous completion: closed %q, focused %q, error %v", closed, focused, moveErr)
				}
			case "elsewhere":
				if closed != "" || moveErr == nil || !strings.Contains(moveErr.Error(), "elsewhere") {
					t.Fatalf("externally moved pane: closed %q, error %v", closed, moveErr)
				}
			}
		})
	}
}

func TestHerdrPiIdentityWithoutForegroundProcesses(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "01234567-89ab-4cde-8123-456789abcdef"
	if err := live.StartDirect(id, os.Getpid(), "pi"); err != nil {
		t.Fatal(err)
	}
	pane := herdrPane{ID: "w1:p1", Agent: "pi", Tokens: map[string]string{"ax_session_0": base64.RawURLEncoding.EncodeToString([]byte(id))}}
	got := herdrInventoryPane(pane, herdrProcessInfo{}, nil, nil, live.Snapshot())
	if got.Tag != id || got.PID != os.Getpid() {
		t.Fatalf("AX-managed Pi was dropped: %+v", got)
	}
	got = herdrInventoryPane(pane, herdrProcessInfo{}, nil, nil, nil)
	if got.Tag != "" {
		t.Fatal("stale Pi identity remained bound after exit")
	}
	pane.Tokens = nil
	pane.AgentSession = &struct{ Kind, Value string }{Kind: "path", Value: "/fixture/2026-01-01_" + id + ".jsonl"}
	got = herdrInventoryPane(pane, herdrProcessInfo{}, nil, nil, nil)
	if got.Tag != id || got.Cmd != "pi" {
		t.Fatalf("native Pi transcript did not resolve: %+v", got)
	}
}

func TestHerdrPlacement(t *testing.T) {
	bin := os.Getenv("AX_TEST_HERDR_BIN")
	if bin == "" {
		t.Skip("set AX_TEST_HERDR_BIN to test against an installed Herdr TUI")
	}
	root, err := os.MkdirTemp("/tmp", "ax-herdr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	cfg := filepath.Join(root, "config.toml")
	if err := os.WriteFile(cfg, []byte("[update]\nversion_check = false\nmanifest_check = false\n[terminal]\n"), 0600); err != nil {
		t.Fatal(err)
	}
	axConfig := filepath.Join(root, "ax.toml")
	if err := os.WriteFile(axConfig, []byte("mux_close_on_exit = true\n\n[[harnesses]]\nname = \"cat\"\ncommand = \"/bin/cat\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AX_CONFIG", axConfig)
	t.Setenv("XDG_STATE_HOME", root)
	t.Setenv("HERDR_SOCKET_PATH", filepath.Join(root, "herdr.sock"))
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("TMUX", "outer")
	if EffectiveName("") != "herdr" || EffectiveName("tmux") != "tmux" {
		t.Fatal("Herdr must win over inherited mux context only in automatic mode")
	}
	h := currentHerdr()
	cmd := exec.Command(bin, "server")
	cmd.Env = []string{"HOME=" + root, "XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root, "XDG_CACHE_HOME=" + root, "HERDR_CONFIG_PATH=" + cfg, "HERDR_SOCKET_PATH=" + h.socket, "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "TERM=xterm-256color"}
	var log bytes.Buffer
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		_ = h.call("server.stop", nil, nil)
		select {
		case <-done:
		case <-time.After(time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err = h.snapshot(); err == nil {
			break
		}
		select {
		case <-done:
			t.Fatalf("isolated Herdr exited: %v: %s", waitErr, log.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("isolated Herdr socket: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	target, err := CreateLocation(currentHerdr(), Location{}, "Target")
	if err != nil {
		t.Fatal(err)
	}
	dest, err := CreateLocation(currentHerdr(), target, "Destination")
	if err != nil {
		t.Fatal(err)
	}
	solo, err := h.PlaceAgent(target, AgentPlacement{Agent: "solo", Title: "Solo", Dir: root, Command: "exec /bin/cat"})
	if err != nil {
		t.Fatal(err)
	}
	single, err := h.agentPane("solo")
	if err != nil {
		t.Fatal(err)
	}
	again, err := h.PlaceAgent(target, AgentPlacement{Agent: "solo", Pane: single.ID, Title: "Solo"})
	if err != nil || again != solo {
		t.Fatalf("single pane changed Target: %v -> %v %v", solo, again, err)
	}
	placed, err := h.PlaceAgent(dest, AgentPlacement{Agent: "review", Title: "Review", Dir: root, Command: "exec /bin/cat"})
	if err != nil || placed != dest {
		t.Fatal(placed, err)
	}
	history, err := EditLocationHistory(h.scope(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(history[dest.Key()].Agents, "review") {
		t.Fatalf("missing destination history: %+v", history)
	}
	for _, row := range history {
		if row.WindowID != dest.WindowID && slices.Contains(row.Agents, "review") {
			t.Fatalf("recorded staging tab: %+v", row)
		}
	}
	if err := h.CloseWindow("review"); err != nil {
		t.Fatal(err)
	}
	if err := h.CloseWindow("solo"); err != nil {
		t.Fatal(err)
	}
	if err := h.Open(root, "Fixture", "exec /bin/cat", "fixture-id", "Source", false); err != nil {
		t.Fatal(err)
	}
	var before Pane
	deadline = time.Now().Add(3 * time.Second)
	for {
		if before, err = h.agentPane("fixture-id"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if before.Location.Session != prefixName("Source") {
		t.Fatalf("source = %#v", before.Location)
	}
	loc, err := h.PlaceAgent(dest, AgentPlacement{Agent: "fixture-id", Pane: before.ID, Title: "Fixture"})
	if err != nil || loc != dest {
		t.Fatalf("move = %#v, %v", loc, err)
	}
	after, err := h.agentPane("fixture-id")
	if err != nil {
		t.Fatal(err)
	}
	if after.ID == before.ID || after.PID != before.PID || after.Location != dest {
		t.Fatalf("move changed the process or failed to replace the pane ID: before=%#v after=%#v", before, after)
	}
	if err := h.Focus(after.ID); err != nil {
		t.Fatal(err)
	}
	if err := h.Send("fixture-id", "fixture-echo", true); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(time.Second)
	for !strings.Contains(h.PaneTail("fixture-id", 8), "fixture-echo") {
		if time.Now().After(deadline) {
			t.Fatal("pane did not echo the fixture input")
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := h.CloseWindow("fixture-id"); err != nil {
		t.Fatal(err)
	}
	cold, err := h.PlaceAgent(Location{Session: "Old Pi"}, AgentPlacement{Agent: "old-pi", Title: "Pi transcript", Dir: root, Command: "exec /bin/cat"})
	if err != nil {
		t.Fatal(err)
	}
	if cold.Session != "Old Pi" || cold.Window != "Pi transcript" {
		t.Fatalf("cold placement = %+v", cold)
	}
	if err := ChangeLocation(currentHerdr(), cold, "close", "", Location{}); err != nil {
		t.Fatal(err)
	}
	if err := h.RestoreWindow(cold, AgentPlacement{Agent: "old-pi", Title: cold.Window, Dir: root, Command: "exec /bin/cat"}, true); err != nil {
		t.Fatal(err)
	}
	reopened, err := h.agentPane("old-pi")
	if err != nil || reopened.Location.Session != cold.Session || reopened.Location.Window != cold.Window || reopened.ID == "" {
		t.Fatalf("restored old Pi location = %+v, %v", reopened, err)
	}
	if err := ChangeLocation(h, reopened.Location, "close", "", Location{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_ACTIVE_PANE_ID", "")
	comp := NewComposite([]string{"tmux", "herdr"}).(WindowRestorer)
	if err := comp.RestoreWindow(wrapCompositeLocation("herdr", reopened.Location), AgentPlacement{Agent: "old-pi", Title: cold.Window, Dir: root, Command: "exec /bin/cat"}, false); err != nil {
		t.Fatal(err)
	}
	if p, err := h.agentPane("old-pi"); err != nil || p.Location.Session != cold.Session || p.Location.Window != cold.Window {
		t.Fatal(p, err)
	}
}
