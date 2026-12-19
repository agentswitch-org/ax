package live

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

func TestReadCodexLoadedThreadsPrefersDirectReadOverThreadList(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket")
	}
	const (
		id1 = "01900000-0000-7000-8000-000000000001"
		id2 = "01900000-0000-7000-8000-000000000002"
	)
	for _, tc := range []struct {
		name           string
		failThreadRead bool
		wantListCalls  int32
	}{
		{name: "direct-read", failThreadRead: false, wantListCalls: 0},
		{name: "fallback-list", failThreadRead: true, wantListCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, err := os.MkdirTemp("", "axcl")
			if err != nil {
				t.Fatal(err)
			}
			defer os.RemoveAll(dir)
			sock := filepath.Join(dir, "s")
			l, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			var listCalls atomic.Int32
			srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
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
					switch q.Method {
					case "initialized":
						continue
					case "initialize":
						_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{}})
					case "thread/loaded/list":
						_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{"data": []string{id1, id2}}})
					case "thread/read":
						if tc.failThreadRead {
							_ = ws.WriteJSON(map[string]any{"id": q.ID, "error": map[string]any{"code": -32601, "message": "unsupported"}})
							continue
						}
						tid, _ := q.Params["threadId"].(string)
						name := "First Thread"
						if tid == id2 {
							name = "Second Thread"
						}
						_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{
							"thread": map[string]any{"id": tid, "name": name, "cwd": "/tmp/work"},
						}})
					case "thread/list":
						listCalls.Add(1)
						_ = ws.WriteJSON(map[string]any{"id": q.ID, "result": map[string]any{
							"data": []map[string]any{
								{"id": id1, "name": "First Thread", "cwd": "/tmp/work"},
								{"id": id2, "name": "Second Thread", "cwd": "/tmp/work"},
							},
						}})
					default:
						t.Errorf("unexpected method %s", q.Method)
						return
					}
				}
			})}
			go srv.Serve(l)
			defer srv.Close()

			got, err := ReadCodexLoadedThreads(sock)
			if err != nil {
				t.Fatalf("ReadCodexLoadedThreads: %v", err)
			}
			if len(got) != 2 || got[0].ID != id1 || got[0].Name != "First Thread" || got[1].ID != id2 || got[1].Name != "Second Thread" {
				t.Fatalf("unexpected threads: %+v", got)
			}
			if listCalls.Load() != tc.wantListCalls {
				t.Fatalf("thread/list calls = %d, want %d", listCalls.Load(), tc.wantListCalls)
			}
		})
	}
}

func TestSendLoadedCodexTextUsesExactWriter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix control socket")
	}
	const id = "01900000-0000-7000-8000-000000000001"
	const token = "01900000-0000-7000-8000-000000000002"
	root, err := os.MkdirTemp("/tmp", "ax-rpc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	file := filepath.Join(root, "sessions", "2026", "01", "02", "rollout-date-"+id+".jsonl")
	lockPath := filepath.Join(root, "thread-writer-locks", id+".lock")
	sock := filepath.Join(root, "app-server-control", "app-server-control.sock")
	for _, path := range []string{file, lockPath, sock} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.Create(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	h := config.Harness{Format: "codex", Stores: []config.Store{{Glob: filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}}}
	if ok, err := SendLoadedCodexText(t.Context(), h, file, id, token, "example"); err != nil || ok {
		t.Fatal(ok, err)
	}
	if err := axdir.Lock(lock, false); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, status, threadID, path, method string
		unknown                              bool
	}{
		{"idle", "idle", id, file, "turn/start", false},
		{"working", "active", id, file, "thread/queue/add", false},
		{"wrong-thread", "idle", token, file, "", false},
		{"wrong-transcript", "idle", id, lockPath, "", false},
		{"unloaded", "notLoaded", id, file, "", false},
		{"lost-ack", "idle", id, file, "turn/start", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			var submissions atomic.Int32
			srv := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
							ThreadID, ClientUserMessageID string
							IncludeTurns                  bool
							Input                         []struct{ Type, Text string }
						}
					}
					if ws.ReadJSON(&q) != nil {
						return
					}
					var result any = map[string]any{}
					switch q.Method {
					case "initialize":
					case "initialized":
						continue
					case "thread/read":
						if q.Params.ThreadID != id || q.Params.IncludeTurns {
							t.Error("unexpected thread read")
						}
						result = map[string]any{"thread": map[string]any{"id": tc.threadID, "path": tc.path, "status": map[string]string{"type": tc.status}}}
					case "turn/start", "thread/queue/add":
						submissions.Add(1)
						if q.Method != tc.method || q.Params.ThreadID != id || q.Params.ClientUserMessageID != token || len(q.Params.Input) != 1 || q.Params.Input[0].Type != "text" || q.Params.Input[0].Text != "example" {
							t.Error("incorrect submission")
						}
						if tc.unknown {
							return
						}
						result = map[string]any{"turn": map[string]string{"id": "turn"}, "queuedSubmission": map[string]string{"id": "queue", "clientUserMessageId": token}}
					default:
						t.Errorf("unexpected method %s", q.Method)
						return
					}
					if ws.WriteJSON(map[string]any{"id": q.ID, "result": result}) != nil {
						return
					}
				}
			})}
			go srv.Serve(l)
			defer srv.Close()
			delivered, err := SendLoadedCodexText(t.Context(), h, file, id, token, "example")
			if delivered != (tc.method != "" && !tc.unknown) || (err != nil) != tc.unknown || errors.Is(err, ErrCodexDeliveryUnknown) != tc.unknown {
				t.Fatal(delivered, err)
			}
			var want int32
			if tc.method != "" {
				want = 1
			}
			if calls := submissions.Load(); calls != want {
				t.Fatal(calls)
			}
		})
	}
}

func TestCodexTextNativeIntegration(t *testing.T) {
	if os.Getenv("AX_TEST_CODEX") == "" || runtime.GOOS == "windows" {
		t.Skip("requires Codex and Unix sockets")
	}
	root, err := os.MkdirTemp("/tmp", "ax-thread-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	var hold atomic.Bool
	unblock := make(chan struct{}, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hold.Load() {
			select {
			case <-unblock:
			case <-r.Context().Done():
				return
			}
		}
		http.Error(w, "fixture", http.StatusBadRequest)
	}))
	defer provider.Close()
	defer close(unblock)
	cfg := fmt.Sprintf("model = %q\nmodel_provider = %q\n[model_providers.fixture]\nname = %q\nbase_url = %q\nwire_api = %q\n[analytics]\nenabled = false\n", "fixture", "fixture", "fixture", provider.URL+"/v1", "responses")
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "app-server-control")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "app-server-control.sock")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "app-server", "--listen", "unix://"+socket)
	cmd.Env = []string{"HOME=" + root, "CODEX_HOME=" + root, "PATH=" + os.Getenv("PATH"), "XDG_CONFIG_HOME=" + root, "OTEL_SDK_DISABLED=true", "DO_NOT_TRACK=1"}
	cmd.Dir = root
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); cmd.Wait() }()
	var client *codexRPC
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		client, err = connectCodexControl(ctx, socket)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	var started struct{ Thread struct{ ID, Path string } }
	if err := client.call("thread/start", map[string]any{"cwd": root}, &started); err != nil {
		t.Fatal(err)
	}
	id := started.Thread.ID
	if uuid.Validate(id) != nil {
		t.Fatal("missing native thread ID")
	}
	start := map[string]any{"threadId": id, "input": []map[string]string{{"type": "text", "text": "fixture setup"}}}
	if err := client.call("turn/start", start, nil); err != nil {
		t.Fatal(err)
	}
	var thread struct {
		Thread struct {
			Path   string
			Status struct{ Type string }
		}
	}
	for {
		if err := client.call("thread/read", map[string]any{"threadId": id}, &thread); err != nil {
			t.Fatal(err)
		}
		if thread.Thread.Status.Type == "idle" && thread.Thread.Path != "" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	h := config.Harness{Format: "codex", Stores: []config.Store{{Glob: filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}}}
	hold.Store(true)
	if ok, err := SendLoadedCodexText(ctx, h, thread.Thread.Path, id, uuid.NewString(), "fixture follow-up"); !ok || err != nil {
		t.Fatalf("native send accepted=%v, err=%v, writer busy=%v", ok, err, CodexWriterBusy(h, thread.Thread.Path, id))
	}
	if ok, err := SendLoadedCodexText(ctx, h, thread.Thread.Path, id, uuid.NewString(), "queued fixture"); !ok || err != nil {
		t.Fatalf("active thread queue accepted=%v: %v", ok, err)
	}
	hold.Store(false)
	unblock <- struct{}{}
	for {
		var e struct {
			Method string
			Params struct {
				ThreadID string
				Item     struct {
					Type    string
					Content []struct{ Text string }
				}
			}
		}
		if err := client.ReadJSON(&e); err != nil {
			t.Fatal(err)
		}
		if e.Method == "item/started" && e.Params.ThreadID == id && e.Params.Item.Type == "userMessage" && len(e.Params.Item.Content) > 0 && e.Params.Item.Content[0].Text == "fixture follow-up" {
			break
		}
	}

}
