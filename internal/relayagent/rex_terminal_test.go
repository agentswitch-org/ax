//go:build darwin || linux

package relayagent_test

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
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
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/rexcli"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

// Exercise both transports against a stock Rex server. The only programs
// receiving input are cat and a private alias registered as a test harness.
func TestRexTerminalBrowserAndRelay(t *testing.T) {
	if os.Getenv("AX_TEST_REX") != "1" {
		t.Skip("set AX_TEST_REX=1 for a disposable Rex server")
	}
	exe, err := rexcli.LookPath()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp("/tmp", "ax-rex-term-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "TMUX_TMPDIR"} {
		t.Setenv(key, dir)
	}
	for _, key := range []string{"AX_CONFIG", "REX_BLOCK", "REX_CLIENT", "AX_REX_ORIGIN", "TERM_PROGRAM", "TMUX", "TMUX_PANE"} {
		t.Setenv(key, "")
	}
	t.Setenv("PATH", filepath.Dir(exe)+":/usr/bin:/bin")
	endpoint := "unix://" + filepath.Join(dir, "rex.sock")
	t.Setenv("REX_SERVER", endpoint)
	initFile := filepath.Join(dir, "init.lua")
	if err := os.WriteFile(initFile, nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "--autostart=false", "server", "run", "--listen", endpoint, "--state-dir", dir, "--restore=false", "--config", initFile)
	cmd.Env = []string{"HOME=" + dir, "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "REX_SERVER=" + endpoint}
	log, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Signal(os.Interrupt); _ = cmd.Wait() }()
	ready := false
	for scan := bufio.NewScanner(log); scan.Scan(); {
		if strings.Contains(scan.Text(), "Rex server ready") {
			ready = true
			break
		}
	}
	if !ready {
		t.Fatal("private Rex server did not start")
	}
	go io.Copy(io.Discard, log)
	call := func(args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, exe, append([]string{"--autostart=false", "--server", endpoint}, args...)...)
		c.Env = cmd.Env
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("Rex %s: %v %s", args[0], err, out)
		}
		return string(out)
	}
	harness := filepath.Join(dir, "claude")
	if err := os.Symlink("/bin/cat", harness); err != nil {
		t.Fatal(err)
	}
	const start = `stty raw -echo; printf '\033[31mREADY\033[0m\r\n'; exec "$1"`
	var created struct {
		ID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(call("new", "--json", "--shell=none", "--", "/bin/sh", "-c", start, "sh", "/bin/cat")), &created); err != nil || created.ID == "" {
		t.Fatal(created, err)
	}
	call("window", "new", "-s", created.ID, "--shell=none", "--", "/bin/sh", "-c", start, "sh", harness)
	cfg := config.Default()
	cfg.Muxes = []string{"rex", "tmux"}
	cfg.NodeID = "rex-mac"
	m := mux.NewForConfig(cfg)
	inv, err := m.(mux.Inspector).Inventory()
	if err != nil || len(inv.Panes) != 2 {
		t.Fatalf("inventory: %v %+v", err, inv.Panes)
	}
	var shell, agent mux.Pane
	for _, p := range inv.Panes {
		if p.Agent == "claude" {
			agent = p
		} else if p.Cmd == "cat" {
			shell = p
		}
	}
	if agent.PID <= 1 || shell.PID <= 1 {
		t.Fatal(inv.Panes)
	}
	const id = "01000000-0000-4000-8000-000000000001"
	if err := live.StartDirect(id, agent.PID, harness); err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Options{Mux: m, LocalOnly: true, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "claude", Dir: dir}}}
	}})
	const token = "test-rex-terminal-0123456789abcdef"
	server := func(s *service.Service, auth *serve.PeerAuthenticator) string {
		srv, err := serve.New(serve.Options{Service: s, Token: token, PeerAuth: auth})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv)
		t.Cleanup(ts.Close)
		return ts.URL
	}
	local := server(svc, nil)
	pins := func(p mux.Pane) url.Values {
		return url.Values{"instance": {p.Location.Instance}, "session_id": {p.Location.SessionID}, "window_id": {p.Location.WindowID}, "pane_id": {strings.TrimPrefix(p.ID, "rex::")}, "cols": {"89"}, "rows": {"27"}, "attach_only": {"1"}}
	}
	dial := func(base, path string, q url.Values) *websocket.Conn {
		t.Helper()
		c, resp, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(base, "http")+"/api/v1/"+path+"/terminal?"+q.Encode(), http.Header{"Authorization": {"Bearer " + token}, "Origin": {base}})
		if err != nil {
			if resp != nil {
				body, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				t.Fatalf("dial %s: %s", path, body)
			}
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	read := func(c *websocket.Conn, kind int, want string) string {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			mt, b, err := c.ReadMessage()
			if err != nil {
				t.Fatalf("waiting for %q: %v", want, err)
			}
			if mt == kind && strings.Contains(string(b), want) {
				return string(b)
			}
			if mt == websocket.TextMessage && strings.Contains(string(b), `"type":"error"`) {
				t.Fatalf("terminal: %s", b)
			}
		}
	}
	write := func(c *websocket.Conn, kind int, msg string) {
		t.Helper()
		if err := c.WriteMessage(kind, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	c := dial(local, "locations", pins(shell))
	meta := read(c, websocket.TextMessage, `"type":"meta"`)
	for _, want := range []string{`"mode":"rex-vt"`, `"cols":89`, `"rows":27`, `"resizable":true`} {
		if !strings.Contains(meta, want) {
			t.Fatal(meta)
		}
	}
	if vt := read(c, websocket.BinaryMessage, "READY"); !strings.Contains(vt, "\x1b[38;5;1m") {
		t.Fatalf("missing native color: %q", vt)
	}
	write(c, websocket.TextMessage, `{"type":"resize","cols":99,"rows":28}`)
	if size := read(c, websocket.TextMessage, `"type":"pane_size"`); !strings.Contains(size, `"cols":99`) || !strings.Contains(size, `"rows":28`) {
		t.Fatal(size)
	}
	write(c, websocket.BinaryMessage, "\x1b[?1049h\x1b[?2004h\x1b[HSHELL\x1b[3;4H")
	if vt := read(c, websocket.BinaryMessage, "SHELL"); !strings.Contains(vt, "\x1b[?1049h") || !strings.Contains(vt, "\x1b[?2004h") || !strings.Contains(vt, "\x1b[3;4H") {
		t.Fatalf("lost native modes: %q", vt)
	}
	c.Close()
	c = dial(local, "locations", pins(shell))
	if vt := read(c, websocket.BinaryMessage, "SHELL"); strings.Count(vt, "SHELL") != 1 {
		t.Fatalf("replayed: %q", vt)
	}
	c.Close()
	c = dial(local, "sessions/"+id, pins(agent))
	read(c, websocket.BinaryMessage, "READY")
	write(c, websocket.BinaryMessage, "direct\r\n")
	read(c, websocket.BinaryMessage, "direct")
	c.Close()
	gateway := service.New(service.Options{Mux: mux.New("none"), IndexSessions: func(config.Config) []session.Session { return nil }, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "gateway", Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "mac", Token: "test-peer"}}}}, nil
	}})
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"mac": "test-peer"}, token)
	if err != nil {
		t.Fatal(err)
	}
	remote := server(gateway, auth)
	a, err := relayagent.New(relayagent.Options{ServerURL: remote, Name: "mac", Token: "test-peer", Service: svc, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	relayCtx, disconnect := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(a, relayCtx); done <- err }()
	defer func() { disconnect(); <-done }()
	for {
		plan, err := gateway.PlanSessionTerminal(ctx, "mac/"+id, service.TerminalOptions{AttachOnly: true})
		if err == nil && plan.Mode == "relay-pty" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("gateway report: %v", err)
		case <-time.After(25 * time.Millisecond):
		}
	}
	c = dial(remote, "sessions/"+id, url.Values{"host": {"mac"}, "attach_only": {"1"}})
	read(c, websocket.BinaryMessage, "direct")
	write(c, websocket.BinaryMessage, "relay-\xe7")
	write(c, websocket.BinaryMessage, "\x95\x8c\r\n")
	read(c, websocket.BinaryMessage, "relay-界")
	live.Remove(id)
	if err := live.StartDirect("01000000-0000-4000-8000-000000000002", agent.PID, harness); err != nil {
		t.Fatal(err)
	}
	write(c, websocket.BinaryMessage, "wrong-owner")
	read(c, websocket.TextMessage, `"type":"error"`)
	capture := call("capture", "-s", created.ID, "-b", strings.TrimPrefix(agent.ID, "rex::"), "--trim")
	if strings.Contains(capture, "wrong-owner") || strings.Count(capture, "relay-界") != 1 || strings.Count(capture, "direct") != 1 {
		t.Fatalf("input delivery: %q", capture)
	}
	c = dial(local, "locations", pins(shell))
	read(c, websocket.BinaryMessage, "SHELL")
	shellID, agentID := pins(shell).Get("pane_id"), pins(agent).Get("pane_id")
	// Native output can change while the browser is idle. Move the block
	// without changing either its ID or its process, then try the old view.
	call("block", "call", "-s", created.ID, "-b", shellID, "write", `{"data":"native-output"}`)
	read(c, websocket.BinaryMessage, "native-output")
	call("api", "call", "-s", created.ID, "session.swap_blocks", `{"block_id":"`+shellID+`","other_block_id":"`+agentID+`"}`)
	write(c, websocket.BinaryMessage, "wrong-window")
	read(c, websocket.TextMessage, `"type":"error"`)
	for _, bid := range []string{shellID, agentID} {
		if out := call("capture", "-s", created.ID, "-b", bid, "--trim"); strings.Contains(out, "wrong-window") {
			t.Fatalf("stale Target received input: %q", out)
		}
	}
}
