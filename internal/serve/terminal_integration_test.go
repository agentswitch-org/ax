//go:build !windows

package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

func TestRealTmuxCompetingBrowserPTYAttachesAndDisconnects(t *testing.T) {
	tmuxBin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	dir, err := os.MkdirTemp("/tmp", "ax-srv-it-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "tmux.sock")

	cleanEnv := func() []string {
		var out []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
				continue
			}
			out = append(out, kv)
		}
		return out
	}
	runTmux := func(args ...string) (string, error) {
		full := append([]string{"-S", socket, "-f", "/dev/null"}, args...)
		cmd := exec.Command(tmuxBin, full...)
		cmd.Env = cleanEnv()
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}

	if out, err := runTmux("new-session", "-d", "-s", "work", "-n", "main", "-x", "100", "-y", "30", "/bin/sh"); err != nil {
		if strings.Contains(out, "operation not permitted") || strings.Contains(err.Error(), "operation not permitted") {
			t.Skipf("tmux socket blocked in sandbox: %s", out)
		}
		t.Fatalf("start ephemeral tmux: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = runTmux("kill-server") })

	metaOut, err := runTmux("list-panes", "-t", "work:main", "-F", "#{session_id} #{window_id} #{pane_id} #{pid}:#{start_time}")
	if err != nil {
		t.Fatalf("list-panes: %v (%s)", err, metaOut)
	}
	parts := strings.Fields(metaOut)
	if len(parts) != 4 {
		t.Fatalf("expected four tmux identity fields, got %q", metaOut)
	}
	sid, wid, pid := parts[0], parts[1], parts[2]
	// Opening a browser viewer must select the requested Target even when
	// the desktop is on a different window, without changing desktop focus.
	if out, err := runTmux("new-window", "-t", "work:", "-n", "other", "/bin/sh"); err != nil {
		t.Fatalf("create sibling: %v (%s)", err, out)
	}

	t.Setenv("TMUX", socket+",1,0")
	t.Setenv("TMUX_PANE", pid)

	cfg := config.Default()
	cfg.Mux = "tmux"
	realMux := mux.New("tmux")
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           realMux,
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	const tok = "real-tmux-it-token-0123456789abcdef"
	srv, err := New(Options{Service: svc, Token: tok, EnableUI: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	q := url.Values{}
	q.Set("instance", parts[3])
	q.Set("session_id", sid)
	q.Set("session", "work")
	q.Set("window_id", wid)
	q.Set("window", "main")
	q.Set("status", "off")
	q.Set("pane_id", pid)
	q.Set("cols", "100")
	q.Set("rows", "30")
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/locations/terminal?" + q.Encode()
	hdr := http.Header{
		"Authorization": []string{"Bearer " + tok},
		"Origin":        []string{ts.URL},
	}

	dialViewer := func() *websocket.Conn {
		c, resp, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			status := 0
			body := ""
			if resp != nil {
				status = resp.StatusCode
				b := make([]byte, 512)
				n, _ := resp.Body.Read(b)
				body = string(b[:n])
				resp.Body.Close()
			}
			t.Fatalf("WS dial: %v (status=%d body=%q)", err, status, body)
		}
		_ = c.SetReadDeadline(time.Now().Add(4 * time.Second))
		mt, data, err := c.ReadMessage()
		if err != nil || mt != websocket.TextMessage {
			c.Close()
			t.Fatalf("expected meta frame, got mt=%d data=%q err=%v", mt, string(data), err)
		}
		var meta map[string]any
		if err := json.Unmarshal(data, &meta); err != nil || meta["type"] != "meta" {
			c.Close()
			t.Fatalf("unexpected meta frame: %s", string(data))
		}
		// The meta frame precedes the tmux client executing its commands.
		for {
			mt, _, err := c.ReadMessage()
			if err != nil {
				c.Close()
				t.Fatal(err)
			}
			if mt == websocket.BinaryMessage {
				break
			}
		}
		return c
	}

	// Open two competing browser PTY viewers on the same real tmux Target.
	c1 := dialViewer()
	c2 := dialViewer()
	t.Cleanup(func() { _ = c1.Close(); _ = c2.Close() })
	viewers, err := runTmux("list-sessions", "-F", "#{session_name} #{window_name} #{status} #{session_windows}")
	if err != nil || strings.Count(viewers, " main off 1") != 2 || !strings.Contains(viewers, "work other ") {
		t.Fatalf("browser viewers missed the Target or changed desktop focus: %q (%v)", viewers, err)
	}

	// While both viewers are attached, mux.Inventory() MUST NOT leak ax-web-* sessions.
	inv, err := realMux.(mux.Inspector).Inventory()
	if err != nil {
		t.Fatalf("Inventory during active browser PTY: %v", err)
	}
	for _, rec := range inv.Windows {
		if strings.HasPrefix(rec.Session, "ax-web-") {
			t.Fatalf("internal viewer session leaked into Inventory: %+v", rec)
		}
	}

	// Disconnect both competing browser tabs.
	_ = c1.Close()
	_ = c2.Close()

	// Wait for ephemeral ax-web-* viewer sessions to tear down cleanly,
	// while verifying the underlying real tmux session "work" and pane survive!
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		out, err := runTmux("list-sessions", "-F", "#{session_name}")
		if err != nil {
			t.Fatalf("list-sessions after disconnect: %v (%s)", err, out)
		}
		leaked := false
		for _, name := range strings.Split(out, "\n") {
			if strings.HasPrefix(name, "ax-web-") {
				leaked = true
			}
		}
		if !leaked {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	sessionsOut, err := runTmux("list-sessions", "-F", "#{session_name}")
	if err != nil {
		t.Fatalf("list-sessions final check: %v", err)
	}
	if !strings.Contains(sessionsOut, "work") {
		t.Fatalf("closing browser PTYs killed underlying tmux session! remaining: %q", sessionsOut)
	}
	for _, name := range strings.Split(sessionsOut, "\n") {
		if strings.HasPrefix(name, "ax-web-") {
			t.Fatalf("ephemeral viewer session %q was not cleaned up on browser disconnect", name)
		}
	}
	if paneCheck, err := runTmux("list-panes", "-t", "work:main", "-F", "#{pane_id}"); err != nil || !strings.Contains(paneCheck, pid) {
		t.Fatalf("original pane %s did not survive browser disconnect: %q (%v)", pid, paneCheck, err)
	}

	login := httptest.NewRecorder()
	srv.ServeHTTP(login, httptest.NewRequest("POST", "/api/v1/auth", strings.NewReader(`{"token":"`+tok+`"}`)))
	cookie := login.Result().Cookies()[0]
	streamURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/targets/pane-stream?" + q.Encode()
	stream, _, err := websocket.DefaultDialer.Dial(streamURL, http.Header{"Cookie": []string{cookie.String()}, "Origin": []string{ts.URL}})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	_ = stream.SetReadDeadline(time.Now().Add(3 * time.Second))
	for {
		kind, _, err := stream.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		if kind == websocket.BinaryMessage {
			break
		}
	}
	if err := stream.WriteMessage(websocket.BinaryMessage, []byte("printf 'shell-%s\\n' alive\r")); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	for !strings.Contains(output.String(), "shell-alive") {
		kind, chunk, err := stream.ReadMessage()
		if err != nil {
			t.Fatal("isolated shell input", err, output.String())
		}
		if kind == websocket.BinaryMessage {
			output.Write(chunk)
		}
	}
	logout := httptest.NewRequest("POST", "/api/v1/auth/logout", nil)
	logout.AddCookie(cookie)
	srv.ServeHTTP(httptest.NewRecorder(), logout)
	for {
		if _, _, err := stream.ReadMessage(); err != nil {
			if strings.Contains(err.Error(), "timeout") {
				t.Fatal("logout left pane stream open")
			}
			break
		}
	}
	if got, err := runTmux("list-panes", "-t", "work:main", "-F", "#{pane_id}"); err != nil || got != pid {
		t.Fatal("logout interrupted underlying pane", got, err)
	}

	create := httptest.NewRequest("POST", "/api/v1/locations", strings.NewReader(`{"mux":"tmux","name":"filtered"}`))
	create.Header.Set("Authorization", "Bearer "+tok)
	result := httptest.NewRecorder()
	srv.ServeHTTP(result, create)
	if result.Code != http.StatusCreated {
		t.Fatal(result.Code, result.Body.String())
	}
	if got, err := runTmux("display-message", "-p", "-t", "filtered:", "#{session_name}"); err != nil || got != "filtered" {
		t.Fatal("missing parent", got, err)
	}
}
