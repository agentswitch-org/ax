//go:build darwin || linux

package relayagent_test

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestTernPaneSurfaceThroughGateway(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ax-surface-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, key := range []string{"TERM_PROGRAM", "TERN_PANE", "TERN_PANE_SOCKET", "TMUX", "TMUX_PANE", "AX_ORIGIN_TERN_PANE"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "TERN_CONFIG_DIR", "PATH"} {
		t.Setenv(key, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	sock := filepath.Join(root, "daemon.sock")
	t.Setenv("TERN_DAEMON_SOCKET", sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	// Give inventory a disposable foreground process, without a Session report.
	proc := exec.Command("/bin/sleep", "60")
	proc.Args[0] = "omp"
	if err := proc.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { proc.Process.Kill(); proc.Wait() }()
	t.Setenv("FIXTURE_PID", strconv.Itoa(proc.Process.Pid))
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	const cli = `#!/bin/sh
set -eu
if [ "$1" = inspect ]; then echo '{"clients":[{"kind":"window","window":"2"}]}'; exit; fi
[ "$2" = --window ] && [ "$3" = 2 ] || exit 1
case "$1" in
  ls) echo '{"sessions":[{"id":1,"name":"work","tabs":[{"id":2,"name":"dev","blocks":[{"id":3,"live":true}]}]}],"detached":[]}';;
  process) [ "$5" = 3 ]; printf '{"pane":3,"group":%s}\n' "$FIXTURE_PID";;
  capture) echo "$*" >> "$HOME/captures"
    [ "$4" = 3 ] || exit 1
    if [ "$#" = 5 ] && [ "$5" = --surfaces ]; then /bin/cat "$HOME/main"; fi;;
  send) : > "$HOME/sent"; exit 1;;
  *) exit 1;;
esac
`
	if err := os.WriteFile(os.Getenv("TERN_EXE"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	const latest = "Latest question\nLatest answer"
	if err := os.WriteFile(filepath.Join(root, "main"), []byte("obsolete\n"+strings.Repeat("界", 90000)+"\n"+latest+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Muxes, cfg.NodeID = []string{"tern", "tmux"}, "fixture-mac"
	m := mux.NewForConfig(cfg)
	noIndex := func(config.Config) []session.Session { return nil }
	peer := service.New(service.Options{Mux: m, LocalOnly: true, IndexSessions: noIndex, LoadConfig: func() (config.Config, error) { return cfg, nil }})
	gateway := service.New(service.Options{Mux: mux.New("none"), IndexSessions: noIndex, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "gateway", Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "mac", Token: "peer-secret"}}}}, nil
	}})
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"mac": "peer-secret"}, "api-secret")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := serve.New(serve.Options{Service: gateway, Token: "api-secret", PeerAuth: auth})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	a, err := relayagent.New(relayagent.Options{ServerURL: ts.URL, Name: "mac", Token: "peer-secret", Service: peer, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	done := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(a, ctx); done <- err }()
	defer func() { cancel(); <-done }()
	var id string
	for id == "" {
		snap, err := gateway.Snapshot(ctx, service.ListOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.Sessions) == 1 && snap.Sessions[0].Harness == "omp" && strings.HasPrefix(snap.Sessions[0].Key, "mac/pane-") {
			id = snap.Sessions[0].ID
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no unlinked Tern pane in gateway: %+v", snap.Sessions)
		case <-time.After(20 * time.Millisecond):
		}
	}
	get := func(path string, result any) {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/sessions/"+id+"/"+path, nil)
		req.Header.Set("Authorization", "Bearer api-secret")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), result) != nil {
			t.Fatalf("%s: HTTP %d %.200s", path, rec.Code, rec.Body.String())
		}
	}
	var layout service.TargetLayout
	get("target?host=mac", &layout)
	if !layout.Live || layout.Mux != "tern" {
		t.Fatalf("not a live Tern Target: %+v", layout)
	}
	if data, err := os.ReadFile(filepath.Join(root, "captures")); !os.IsNotExist(err) {
		t.Fatalf("inventory captured the pane: %q, %v", data, err)
	}
	p, screen, err := adopt.ReadNativeScreen(m, nil, id, cfg.HarnessNames())
	if err != nil || p.SessionID != "" || !strings.HasSuffix(screen, latest) || len(screen) > 64<<10 || strings.ContainsRune(screen, '\ufffd') {
		t.Fatalf("preview: session=%q bytes=%d err=%v", p.SessionID, len(screen), err)
	}
	for _, query := range []string{"limit=24&tools=0&status=0", "limit=80&tools=1", "limit=80&tools=summary"} {
		var result struct {
			Turns      []session.Turn `json:"turns"`
			ResolvedID string         `json:"resolved_id"`
		}
		get("turns?host=mac&"+query, &result)
		if result.ResolvedID != "" || len(result.Turns) != 1 || result.Turns[0].Role != "screen" || result.Turns[0].Text != screen {
			t.Fatalf("%s: resolved=%q turns=%d; expected only the native screen", query, result.ResolvedID, len(result.Turns))
		}
	}
	if err := peer.Send(ctx, service.SendOptions{ID: id, Text: "not authorized"}); err == nil {
		t.Fatal("unlinked pane allowed input")
	}
	if _, err := os.Stat(filepath.Join(root, "sent")); !os.IsNotExist(err) {
		t.Fatal("attempted native input without a confirmed Session")
	}
}
