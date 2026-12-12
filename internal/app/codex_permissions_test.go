package app

import (
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestCodexPermissionsExactThreadProtocol(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket")
	}
	dir, err := os.MkdirTemp("", "axcp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	p := filepath.Join(dir, "s")
	l, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan map[string]any, 3)
	httpServer := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, e := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if e != nil {
			return
		}
		defer ws.Close()
		for {
			var q struct {
				ID     int
				Method string
				Params map[string]any
			}
			if ws.ReadJSON(&q) != nil {
				return
			}
			var result any = map[string]any{}
			switch q.Method {
			case "initialized":
				continue
			case "thread/loaded/list":
				if q.Params["cursor"] == nil {
					result = map[string]any{"data": []string{"other"}, "nextCursor": "page"}
				} else {
					result = map[string]any{"data": []string{"chosen"}}
				}
			case "thread/settings/update":
				calls <- q.Params
			case "initialize":
			default:
				t.Errorf("unexpected method %s", q.Method)
				return
			}
			ws.WriteJSON(map[string]any{"id": q.ID, "result": result})
		}
	})}
	go httpServer.Serve(l)
	defer httpServer.Close()
	for _, tc := range []struct {
		id, mode string
		loaded   bool
	}{{"absent", "on", false}, {"chosen", "", true}, {"chosen", "on", true}, {"chosen", "off", true}} {
		got, e := codexModeAt(p, tc.id, tc.mode)
		if e != nil || got != tc.loaded {
			t.Fatal(got, e)
		}
	}
	if len(calls) != 2 {
		t.Fatalf("got %d writes (probe/missing ID must not write)", len(calls))
	}
	for _, want := range []string{"never", "on-request"} {
		v := <-calls
		if v["threadId"] != "chosen" || v["approvalPolicy"] != want {
			t.Fatal(v)
		}
	}
}

// Runs a real, credential-free Codex server and never starts a model turn.
// Verify from a second connection (like an already-open TUI), not from the
// arguments AX requested or the generic empty JSON success response.
func TestCodexPermissionsNativeIntegration(t *testing.T) {
	if os.Getenv("AX_TEST_CODEX") == "" || runtime.GOOS == "windows" {
		t.Skip("set AX_TEST_CODEX=1 on a host with Codex and Unix sockets")
	}
	exe, err := exec.LookPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.MkdirTemp("", "axcp")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "s")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "app-server", "--listen", "unix://"+socket)
	cmd.Dir = root
	cmd.Env = []string{"HOME=" + root, "CODEX_HOME=" + root, "PATH=" + os.Getenv("PATH"), "XDG_CONFIG_HOME=" + root}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	d := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	var ws *websocket.Conn
	for start := time.Now(); time.Since(start) < 4*time.Second; {
		ws, _, err = d.DialContext(ctx, "ws://localhost/", nil)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	ws.SetReadDeadline(time.Now().Add(9 * time.Second))
	c := codexControl{Conn: ws}
	if e := c.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "ax_test", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); e != nil {
		t.Fatal(e)
	}
	ws.WriteJSON(map[string]string{"method": "initialized"})
	var started struct{ Thread struct{ ID string } }
	if e := c.call("thread/start", map[string]any{"ephemeral": true}, &started); e != nil || started.Thread.ID == "" {
		t.Fatal(started, e)
	}
	for _, mode := range []string{"on", "off"} {
		got, e := codexModeAt(socket, started.Thread.ID, mode)
		if !got || e != nil {
			t.Fatal(mode, got, e)
		}
		for {
			var event struct {
				Method string
				Params struct {
					ThreadID       string
					ThreadSettings struct {
						ActivePermissionProfile struct{ ID string }
						ApprovalPolicy          string
						SandboxPolicy           struct{ Type string }
					}
				}
			}
			if e := ws.ReadJSON(&event); e != nil {
				t.Fatalf("%s: %v", mode, e)
			}
			if event.Method != "thread/settings/updated" || event.Params.ThreadID != started.Thread.ID {
				continue
			}
			s := event.Params.ThreadSettings
			want := map[string]string{"on": "never/dangerFullAccess", "off": "on-request/workspaceWrite"}[mode]
			if s.ApprovalPolicy+"/"+s.SandboxPolicy.Type != want {
				t.Fatalf("%s: observed %+v", mode, s)
			}
			t.Logf("%s: origin client observed %s (%s)", mode, want, s.ActivePermissionProfile.ID)
			break
		}
	}
}
