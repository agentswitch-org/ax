//go:build darwin || linux

package live

import (
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/gorilla/websocket"
)

// Keep the actual client argv visible to the kernel without launching a
// harness. The test flag parser must not consume Codex's -c option.
func init() {
	if os.Getenv("AX_TEST_CODEX_STATUS_CLIENT") == "1" && len(os.Args) > 1 && os.Args[1] == "resume" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
}

func TestSupervisedCodexNeedsVisibleStatusAndLiveThread(t *testing.T) {
	const id = "01234567-89ab-4cde-8123-456789abcdef"
	const footer = "› Ask anything\n\n────────────\n" + id + " · model default"
	if got := codexStatusID(footer); got != id {
		t.Fatalf("status UUID = %q", got)
	}
	if got := codexStatusID("› prompt\n\n" + id + " · model low\n? for shortcuts"); got != id {
		t.Fatalf("shortcut footer UUID = %q", got)
	}
	for _, screen := range []string{id, "› " + id + "\n? for shortcuts", "› prompt\n────────────\nmodel · cwd · " + id, footer + " · " + id, footer + "\nPress enter to confirm"} {
		if got := codexStatusID(screen); got != "" {
			t.Fatalf("false status match %q on %q", got, screen)
		}
	}
	root, err := os.MkdirTemp("/tmp", "ax-id-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := config.Harness{Name: filepath.Base(exe), Format: "codex", Stores: []config.Store{{Glob: filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}}}
	argv := []string{exe, "resume", id, "--model", "exec", "--yolo", "-c", `tui.status_line=["thread-id","model","provider"]`}
	client := exec.CommandContext(t.Context(), exe, argv[1:]...)
	client.Env = []string{"HOME=" + root, "AX_TEST_CODEX_STATUS_CLIENT=1", "GORACE=atexit_sleep_ms=0"}
	stdin, err := client.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stdin.Close()
		_ = client.Wait()
	}()
	resolve := func(screen func() string) (string, bool) {
		return SupervisedIdentity(h, id, root, client.Process.Pid, screen)
	}
	visible := func() string { return footer }
	if got, _ := resolve(visible); got != "" {
		t.Fatalf("status alone verified %q", got)
	}
	sock := filepath.Join(root, "app-server-control", "app-server-control.sock")
	if err := os.Mkdir(filepath.Dir(sock), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		thread, cwd, status, want string
	}{
		{id, root, "active", id},
		{id, root, "idle", id},
		{id, root, "notLoaded", ""},
		{id, t.TempDir(), "active", ""},
		{"other", root, "active", ""},
	} {
		l, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer ws.Close()
			for {
				var q struct {
					ID     int
					Method string
					Params struct {
						ThreadID     string
						IncludeTurns bool
					}
				}
				if ws.ReadJSON(&q) != nil {
					return
				}
				result := map[string]any{}
				switch q.Method {
				case "initialize":
				case "initialized":
					continue
				case "thread/read":
					if q.Params.ThreadID != id || q.Params.IncludeTurns {
						t.Error("unexpected thread read")
					}
					result["thread"] = map[string]any{"id": tc.thread, "cwd": tc.cwd, "status": map[string]string{"type": tc.status}}
				default:
					t.Errorf("unexpected method: %s", q.Method)
					return
				}
				if ws.WriteJSON(map[string]any{"id": q.ID, "result": result}) != nil {
					return
				}
			}
		})}
		go srv.Serve(l)
		got, observed := resolve(visible)
		if tc.want != "" {
			if got, _ := SupervisedIdentity(h, id, root, os.Getpid(), visible); got != "" {
				t.Errorf("client with no probe matched a loaded sibling: %q", got)
			}
			for _, args := range [][]string{
				{"codex", "resume", id},
				{"codex", "-c", `tui.status_line=["thread-title","thread-id"]`},
				append(argv, "--config=tui.status_line=[]"),
			} {
				if got, _ := supervisedCodexStatus(h, root, visible, args); got != "" {
					t.Errorf("unproven thread item for %q matched %q", args, got)
				}
			}
			calls := 0
			changed, veto := resolve(func() string {
				calls++
				if calls == 1 {
					return footer
				}
				return ""
			})
			if changed != "" || !veto {
				t.Error("screen changed during daemon read without a veto")
			}
		}
		srv.Close()
		if got != tc.want || !observed {
			t.Fatalf("thread %+v: got (%q, %v)", tc, got, observed)
		}
	}
}
