//go:build darwin || linux

package relayagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

// Re-exec the same viewer and supervisor entry points as the CLI. The SSH
// fixture runs the quoted remote command over isolated local pipes.
func init() {
	var err error
	switch {
	case len(os.Args) == 2 && os.Args[1] == "__ax_supervise":
		err = testcmd.RunOwned(broker.Serve)
	case len(os.Args) > 2 && os.Args[1] == "__ax_child":
		err = app.ExecManagedChild(os.Args[2:])
	case len(os.Args) == 4 && os.Args[1] == "__ax_terminal":
		err = service.ServeManagedTerminal(caller.SSHReceiver(context.Background()), os.Args[2], os.Args[3], os.Stdin, os.Stdout)
	default:
		return
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestManagedTerminalResumeRequiresExplicitUpgrade(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	testcmd.OwnSupervisors(t)
	t.Setenv("AX_CONFIG", "")
	const id = "01777e1e-f0e0-468d-a115-111111811112"
	const token = "test-resume-terminal-0123456789abcdef"
	svc := service.New(service.Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "tmux", Harnesses: []config.Harness{{Name: "fixture", Format: "custom", ResumeArgv: []string{"/bin/cat"}}}}, nil
	}, IndexSessions: func(config.Config) []session.Session {
		return []session.Session{{Details: session.Details{ID: id, Harness: "fixture", Dir: dir}, Format: "custom"}}
	}})
	server, err := serve.New(serve.Options{Service: svc, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(server)
	defer ts.Close()
	path := "/api/v1/sessions/" + id + "/terminal?"
	headers := http.Header{"Authorization": {"Bearer " + token}, "Origin": {ts.URL}}
	for _, q := range []string{"resume=1", "attach_only=1", "managed=1", "resume=1&managed_run_id=old", "resume=1&pane_id=%251"} {
		req := httptest.NewRequest("GET", ts.URL+path+q, nil)
		req.Header = headers
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if _, ok := broker.Lookup(id); ok || rec.Code < 400 {
			t.Fatalf("plain GET %s resumed the Session or bypassed upgrade: %d", q, rec.Code)
		}
	}
	dial := func(query string) (*websocket.Conn, error) {
		c, res, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+path+query, headers)
		if res != nil {
			res.Body.Close()
		}
		return c, err
	}
	for _, q := range []string{"attach_only=1", "managed=1", "resume=1&attach_only=1", "resume=1&managed_run_id=old", "resume=1&pane_id=%251"} {
		if c, err := dial(q); err == nil {
			c.Close()
			t.Fatal("accepted stale or conflicting request", q)
		}
	}
	c, err := dial("resume=1")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(4 * time.Second))
	_, data, err := c.ReadMessage()
	info, ok := broker.Lookup(id)
	if ok {
		defer broker.Stop(context.Background(), id, info.RunID)
	}
	if err != nil || !ok || !strings.Contains(string(data), `"managed_run_id":"`+info.RunID+`"`) {
		t.Fatalf("resume did not attach a managed generation: %s %v, %+v", data, err, info)
	}
	c.Close()
	if got, ok := broker.Lookup(id); !ok || got.PID != info.PID {
		t.Fatalf("closing browser stopped resumed Session: %+v", got)
	}
}

func TestManagedSessionBrowserAndPeers(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	const id = "01777e1e-f0e0-468d-a115-111111811111"
	const token = "test-managed-browser-0123456789abcdef"
	const script = `stty -echo; echo READY; i=0; while IFS= read -r line; do i=$((i+1)); printf 'reply:%s:%s:' "$i" "$line"; stty size; done`
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir, testcmd.OwnSupervisors(t)}
	info, err := broker.Start(ctx, broker.Spec{ID: id, Harness: "fixture", Format: "custom", Dir: dir, Argv: []string{"/bin/sh", "-c", script}, Env: env, Cols: 88, Rows: 25})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := broker.Stop(context.Background(), id, info.RunID); err != nil {
			t.Error(err)
		}
	}()
	owner := service.New(service.Options{Mux: mux.New("none"), LocalOnly: true, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "owner-node", Harnesses: []config.Harness{{Name: "fixture", Format: "custom"}}}, nil
	}})
	server := func(s *service.Service, auth *serve.PeerAuthenticator) *httptest.Server {
		t.Helper()
		srv, err := serve.New(serve.Options{Service: s, Token: token, PeerAuth: auth})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv)
		t.Cleanup(ts.Close)
		return ts
	}
	local := server(owner, nil)
	ordinal := 0
	exchange := func(ts *httptest.Server, host, mode, line string) {
		t.Helper()
		key := ts.URL + "/api/v1/sessions/" + id
		q := url.Values{"host": {host}, "managed": {"1"}, "managed_run_id": {info.RunID}, "attach_only": {"1"}, "cols": {"88"}, "rows": {"25"}}
		headers := http.Header{"Authorization": {"Bearer " + token}, "Origin": {ts.URL}}
		req, err := http.NewRequestWithContext(ctx, "GET", key+"/target?"+q.Encode(), nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header = headers
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var layout service.TargetLayout
		err = json.NewDecoder(resp.Body).Decode(&layout)
		resp.Body.Close()
		if err != nil || !layout.Managed || !layout.Live || layout.Controllable || layout.Location.ToMux().IsTarget() || len(layout.Panes) != 1 || layout.Panes[0].Session == nil || layout.Panes[0].Session.ManagedRunID != info.RunID {
			t.Fatalf("%s headless layout (%d): %+v, %v", mode, resp.StatusCode, layout, err)
		}
		ws := "ws" + strings.TrimPrefix(key, "http") + "/terminal?"
		for _, invalid := range []string{"pane_id=%251", "window_id=%401", "instance=old", "args=--resume", "yolo=1", "managed_run_id=stale"} {
			c, res, err := websocket.DefaultDialer.DialContext(ctx, ws+invalid+"&"+q.Encode(), headers)
			if err == nil {
				c.Close()
				t.Fatalf("%s accepted %s", mode, invalid)
			}
			if res == nil || res.StatusCode < 400 || res.StatusCode >= 500 {
				t.Fatalf("%s rejected %s: %v, %v", mode, invalid, res, err)
			}
			res.Body.Close()
		}
		c, _, err := websocket.DefaultDialer.DialContext(ctx, ws+q.Encode(), headers)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		kind, data, err := c.ReadMessage()
		var meta map[string]any
		if err != nil || kind != websocket.TextMessage || json.Unmarshal(data, &meta) != nil || meta["type"] != "meta" || meta["mode"] != mode || meta["managed"] != true || meta["managed_run_id"] != info.RunID {
			t.Fatalf("%s meta: %q %v", mode, data, err)
		}
		readUntil := func(want string) {
			t.Helper()
			var out strings.Builder
			for !strings.Contains(out.String(), want) {
				kind, data, err := c.ReadMessage()
				if err != nil || kind != websocket.BinaryMessage {
					t.Fatalf("%s waiting for %q after %q: %q %v", mode, want, out.String(), data, err)
				}
				out.Write(data)
			}
		}
		readUntil("READY")
		if err := c.WriteMessage(websocket.TextMessage, []byte(`{"type":"resize","cols":93,"rows":27}`)); err != nil {
			t.Fatal(err)
		}
		if err := c.WriteMessage(websocket.BinaryMessage, []byte(line+"\r")); err != nil {
			t.Fatal(err)
		}
		ordinal++
		readUntil(fmt.Sprintf("reply:%d:%s:27 93", ordinal, line))
	}
	exchange(local, "", service.ManagedTerminalMode, "direct")
	exchange(local, "", service.ManagedTerminalMode, "reconnect")
	local.Close()
	if current, ok := broker.Lookup(id); !ok || current.PID != info.PID || len(current.Clients) != 0 {
		t.Fatalf("closing web server changed the owner or registered a viewer PID: %+v", current)
	}

	// Exercise the same authenticated endpoint over both peer transports.
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nwhile [ \"$1\" = -o ]; do shift 2; done\n[ \"$1\" = owner ] || exit 2\nexec /bin/sh -c \"exec $2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	host := config.Host{Name: "owner", Transport: ssh + " owner", Ax: path}
	sshGateway := service.New(service.Options{Mux: mux.New("none"), IndexSessions: func(config.Config) []session.Session { return nil }, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "gateway-node", Hosts: []config.Host{host}}, nil
	}, FetchPeer: func(ctx context.Context, _ config.Host) (wire.Report, error) {
		return owner.BuildLocalReport(ctx)
	}})
	exchange(server(sshGateway, nil), "owner", "remote-ssh", "ssh")
	// A single gateway deliberately suppresses duplicate aliases of a node.
	gateway := service.New(service.Options{Mux: mux.New("none"), IndexSessions: func(config.Config) []session.Session { return nil }, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "gateway-node", Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "relay", Token: "test-peer"}}}}, nil
	}})
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"relay": "test-peer"}, token)
	if err != nil {
		t.Fatal(err)
	}
	remote := server(gateway, auth)
	a, err := relayagent.New(relayagent.Options{ServerURL: remote.URL, Name: "relay", Token: "test-peer", Service: owner, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	relayCtx, disconnect := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(a, relayCtx); done <- err }()
	defer disconnect()
	for {
		plan, err := gateway.PlanSessionTerminal(ctx, "relay/"+id, service.TerminalOptions{Managed: true, RunID: info.RunID})
		if err == nil && plan.Mode == "relay-pty" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("connector: %v", err)
		case <-ctx.Done():
			t.Fatalf("relay report: %v", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	exchange(remote, "relay", "relay-pty", "relay-界")
	disconnect()
	<-done
	exchange(server(owner, nil), "", service.ManagedTerminalMode, "survived")
}

func TestRelayManagedTerminalBoundaryPinsAndFlows(t *testing.T) {
	dir := t.TempDir()
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("AX_CONFIG", "")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	const (
		managedID   = "01777e1e-f0e0-468d-a115-111111811131"
		stoppedID   = "01777e1e-f0e0-468d-a115-111111811132"
		unmanagedID = "01777e1e-f0e0-468d-a115-111111811133"
		token       = "test-relay-pin-0123456789abcdef01"
	)

	// Start a live managed run on the peer host.
	const script = `stty -echo; echo READY; while IFS= read -r line; do printf 'got:%s\n' "$line"; done`
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + dir, "XDG_STATE_HOME=" + dir, "XDG_CONFIG_HOME=" + dir, "XDG_CACHE_HOME=" + dir, testcmd.OwnSupervisors(t)}
	info, err := broker.Start(ctx, broker.Spec{
		ID: managedID, Harness: "fixture", Format: "custom", Dir: dir,
		Argv: []string{"/bin/sh", "-c", script}, Env: env, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = broker.Stop(context.Background(), managedID, info.RunID)
	}()

	// Prepare an isolated legacy unmanaged Herdr attach fixture (no real mux daemon).
	sleeper := exec.CommandContext(ctx, "/bin/sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sleeper.Process.Kill()
		_ = sleeper.Wait()
	}()
	if err := live.StartDirect(unmanagedID, sleeper.Process.Pid, "/bin/sleep 30"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Remove(unmanagedID) })

	sockDir, err := os.MkdirTemp("/tmp", "ax-hc-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	hcSock := filepath.Join(sockDir, "hc.sock")
	hcLn, err := net.Listen("unix", hcSock)
	if err != nil {
		t.Fatal(err)
	}
	defer hcLn.Close()
	go func() {
		for {
			c, err := hcLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 4096)
				_, _ = conn.Read(buf)
				resp := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"result":{"terminals":[{"address":"t1","state":"live","labels":{"ax.session":%q,"ax.foreground":%q},"foreground":{"pid":%d}}]}}`+"\n",
					unmanagedID, strconv.Itoa(sleeper.Process.Pid), sleeper.Process.Pid)
				_, _ = conn.Write([]byte(resp))
			}(c)
		}
	}()
	fakeBinDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(fakeBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hcBin := filepath.Join(fakeBinDir, "hc")
	if err := os.WriteFile(hcBin, []byte("#!/bin/sh\nstty -echo 2>/dev/null || true\necho LEGACY_READY\nwhile IFS= read -r line; do printf 'legacy:%s\\n' \"$line\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HC_SOCKET", hcSock)
	t.Setenv("HC_TERMINAL_SOCKET", "")
	t.Setenv("PATH", fakeBinDir+":/usr/bin:/bin")

	rows := []session.Session{
		{Details: session.Details{ID: managedID, Harness: "fixture", Dir: dir}, Format: "custom"},
		{Details: session.Details{ID: stoppedID, Harness: "fixture", Dir: dir}, Format: "custom"},
		{Details: session.Details{ID: unmanagedID, Harness: "fixture", Dir: dir}, Format: "custom"},
	}
	owner := service.New(service.Options{
		Mux: mux.New("none"), LocalOnly: true,
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux: "none", NodeID: "owner-node-pin",
				Harnesses: []config.Harness{{Name: "fixture", Format: "custom", ResumeArgv: []string{"/bin/sh", "-c", script}}},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return session.RefreshManaged(slices.Clone(rows)) },
	})

	// 1. Direct connector boundary checks via peerlink (unpinned, prefix, padded, stale, correct, legacy unmanaged).
	connCh := make(chan *peerlink.Conn, 1)
	peerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		pc := peerlink.NewConn(ws, peerlink.Handlers{})
		first, err := pc.ReadFrame()
		if err != nil || first.Type != peerlink.FrameHello {
			_ = pc.Close()
			return
		}
		unregister, err := pc.Welcome(peerlink.WelcomeMsg{
			Proto: peerlink.ProtoVersion, Name: "relay", ServerNodeID: "gw-direct",
		}, func() (func(), error) { return func() {}, nil })
		if err != nil {
			_ = pc.Close()
			return
		}
		defer unregister()
		connCh <- pc
		_ = pc.Run(r.Context())
	}))
	defer peerSrv.Close()

	directAgent, err := relayagent.New(relayagent.Options{
		ServerURL: peerSrv.URL, Name: "relay", Token: "test-peer", Service: owner, Log: io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	directCtx, stopDirect := context.WithCancel(ctx)
	directDone := make(chan struct{})
	go func() { defer close(directDone); _, _ = relayagent.RunOnceForTest(directAgent, directCtx) }()
	defer func() { stopDirect(); <-directDone }()

	var directConn *peerlink.Conn
	select {
	case directConn = <-connCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for direct peerlink handshake")
	}

	expectRejected := func(name string, req peerlink.PTYOpenReq) {
		t.Helper()
		st, err := directConn.OpenPTY(ctx, req)
		if err != nil {
			return
		}
		defer st.Close()
		for ev := range st.Events() {
			if ev.Ready {
				t.Fatalf("%s: connector sent FramePTYReady for rejected request %+v", name, req)
			}
			if len(ev.Data) > 0 {
				t.Fatalf("%s: connector streamed managed output %q for rejected request %+v", name, string(ev.Data), req)
			}
			if ev.Closed {
				if ev.Error == "" {
					t.Fatalf("%s: expected error on close for %+v", name, req)
				}
				return
			}
		}
		t.Fatalf("%s: stream ended without explicit close error", name)
	}

	expectRejected("unpinned_attach_only", peerlink.PTYOpenReq{SessionID: managedID, Cols: 80, Rows: 24, AttachOnly: true})
	expectRejected("unpinned_non_attach_only", peerlink.PTYOpenReq{SessionID: managedID, Cols: 80, Rows: 24, AttachOnly: false})
	expectRejected("unpinned_prefix", peerlink.PTYOpenReq{SessionID: managedID[:8], Cols: 80, Rows: 24})
	expectRejected("pinned_prefix", peerlink.PTYOpenReq{SessionID: managedID[:8], RunID: info.RunID, Cols: 80, Rows: 24, AttachOnly: true})
	expectRejected("pinned_padded_id", peerlink.PTYOpenReq{SessionID: " " + managedID + " ", RunID: info.RunID, Cols: 80, Rows: 24, AttachOnly: true})
	expectRejected("stale_run_id", peerlink.PTYOpenReq{SessionID: managedID, RunID: "stale-run-generation", Cols: 80, Rows: 24, AttachOnly: true})

	// Exact canonical ID + exact live RunID attaches cleanly.
	{
		st, err := directConn.OpenPTY(ctx, peerlink.PTYOpenReq{
			SessionID: managedID, RunID: info.RunID, Cols: 80, Rows: 24, AttachOnly: true,
		})
		if err != nil {
			t.Fatalf("exact managed attach failed: %v", err)
		}
		var sawReady bool
		var out strings.Builder
		for ev := range st.Events() {
			if ev.Ready {
				sawReady = true
				continue
			}
			if len(ev.Data) > 0 {
				out.Write(ev.Data)
				if strings.Contains(out.String(), "READY") && !strings.Contains(out.String(), "got:exact") {
					if err := st.Write([]byte("exact\r")); err != nil {
						t.Fatalf("write exact: %v", err)
					}
				}
				if strings.Contains(out.String(), "got:exact") {
					break
				}
			}
			if ev.Closed {
				t.Fatalf("exact managed stream closed early: %+v", ev)
			}
		}
		st.Close()
		if !sawReady {
			t.Fatal("exact managed attach did not emit FramePTYReady")
		}
	}

	// Legacy unmanaged live flow (no RunID) remains intact at connector boundary.
	{
		st, err := directConn.OpenPTY(ctx, peerlink.PTYOpenReq{
			SessionID: unmanagedID, Cols: 80, Rows: 24, AttachOnly: true,
		})
		if err != nil {
			t.Fatalf("legacy unmanaged attach failed: %v", err)
		}
		var out strings.Builder
		for ev := range st.Events() {
			if ev.Ready {
				t.Fatalf("legacy unmanaged attach unexpectedly sent FramePTYReady")
			}
			if len(ev.Data) > 0 {
				out.Write(ev.Data)
				if strings.Contains(out.String(), "LEGACY_READY") && !strings.Contains(out.String(), "legacy:ok") {
					if err := st.Write([]byte("ok\n")); err != nil {
						t.Fatalf("write unmanaged: %v", err)
					}
				}
				if strings.Contains(out.String(), "legacy:ok") {
					break
				}
			}
			if ev.Closed {
				t.Fatalf("legacy unmanaged stream closed early: %+v", ev)
			}
		}
		st.Close()
	}

	// 2. Stale unmanaged gateway inventory -> gateway plans unpinned relay-pty;
	// connector MUST reject before attaching to the live managed run.
	staleGateway := service.New(service.Options{
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", NodeID: "gw-node-stale"}, nil
		},
	})
	unregisterStale, err := staleGateway.ActivateRelayPeer("relay", "owner-node-pin", true, directConn, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregisterStale()
	staleGateway.ApplyRelayReport("relay", directConn, wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "owner-node-pin",
		Sessions: []wire.Session{
			{Details: session.Details{ID: managedID, Harness: "fixture", Dir: dir}, Runtime: state.Runtime{State: state.Live}},
		},
	})
	staleSrv, err := serve.New(serve.Options{Service: staleGateway, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	staleTS := httptest.NewServer(staleSrv)
	defer staleTS.Close()
	{
		staleHeaders := http.Header{"Authorization": {"Bearer " + token}, "Origin": {staleTS.URL}}
		staleWS := "ws" + strings.TrimPrefix(staleTS.URL, "http") + "/api/v1/sessions/" + managedID + "/terminal?host=relay&attach_only=1"
		c, _, err := websocket.DefaultDialer.DialContext(ctx, staleWS, staleHeaders)
		if err != nil {
			t.Fatalf("stale unmanaged ws dial: %v", err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		sawErr := false
		for {
			mt, data, err := c.ReadMessage()
			if err != nil {
				break
			}
			if mt == websocket.BinaryMessage {
				t.Fatalf("stale unmanaged gateway received managed PTY data: %q", string(data))
			}
			var msg map[string]any
			if json.Unmarshal(data, &msg) == nil && msg["type"] == "error" {
				sawErr = true
				break
			}
		}
		if !sawErr {
			t.Fatal("stale unmanaged gateway request did not receive connector rejection error")
		}
	}

	stopDirect()
	<-directDone

	// 3. Explicit stopped resume over relay (?host=relay&resume=1) preserves StartTerminal receipt and attaches.
	gateway := service.New(service.Options{
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux: "none", NodeID: "gw-node-pin",
				Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "relay", Token: "test-peer"}}},
			}, nil
		},
	})
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"relay": "test-peer"}, token)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serve.Options{Service: gateway, Token: token, PeerAuth: auth})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	var gwLog bytes.Buffer
	gwAgent, err := relayagent.New(relayagent.Options{
		ServerURL: ts.URL, Name: "relay", Token: "test-peer", Service: owner, Log: &gwLog,
	})
	if err != nil {
		t.Fatal(err)
	}
	gwCtx, stopGW := context.WithCancel(ctx)
	gwDone := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(gwAgent, gwCtx); gwDone <- err }()
	defer func() { stopGW(); <-gwDone }()

	// Wait until gateway sees the peer online.
	for {
		plan, err := gateway.PlanSessionTerminal(ctx, "relay/"+managedID, service.TerminalOptions{Managed: true, RunID: info.RunID})
		if err == nil && plan.Mode == "relay-pty" {
			break
		}
		select {
		case err := <-gwDone:
			t.Fatalf("connector exited: %v (log=%q)", err, gwLog.String())
		case <-ctx.Done():
			t.Fatalf("timed out waiting for gateway relay report: %v (log=%q)", err, gwLog.String())
		case <-time.After(20 * time.Millisecond):
		}
	}

	headers := http.Header{"Authorization": {"Bearer " + token}, "Origin": {ts.URL}}
	wsBase := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/sessions/"

	{
		c, _, err := websocket.DefaultDialer.DialContext(ctx, wsBase+stoppedID+"/terminal?host=relay&resume=1&cols=80&rows=24", headers)
		if err != nil {
			t.Fatalf("explicit relay resume dial: %v", err)
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		kind, data, err := c.ReadMessage()
		resumedInfo, ok := broker.Lookup(stoppedID)
		if ok {
			defer broker.Stop(context.Background(), stoppedID, resumedInfo.RunID)
		}
		var meta map[string]any
		if err != nil || !ok || kind != websocket.TextMessage || json.Unmarshal(data, &meta) != nil ||
			meta["type"] != "meta" || meta["managed"] != true || meta["managed_run_id"] != resumedInfo.RunID {
			t.Fatalf("explicit relay resume meta: %q err=%v info=%+v", string(data), err, resumedInfo)
		}
		var out strings.Builder
		for !strings.Contains(out.String(), "got:resumed") {
			mt, chunk, err := c.ReadMessage()
			if err != nil || mt != websocket.BinaryMessage {
				t.Fatalf("explicit relay resume read: mt=%d chunk=%q err=%v", mt, string(chunk), err)
			}
			out.Write(chunk)
			if strings.Contains(out.String(), "READY") && !strings.Contains(out.String(), "got:resumed") {
				if err := c.WriteMessage(websocket.BinaryMessage, []byte("resumed\r")); err != nil {
					t.Fatalf("explicit relay resume write: %v", err)
				}
			}
		}
		c.Close()
		if got, ok := broker.Lookup(stoppedID); !ok || got.RunID != resumedInfo.RunID {
			t.Fatalf("closing resumed relay terminal stopped managed run: %+v", got)
		}
	}
}
