package live

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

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
