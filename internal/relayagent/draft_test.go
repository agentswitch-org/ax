//go:build darwin || linux

package relayagent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

func init() {
	if len(os.Args) == 2 && os.Args[1] == "__ax_stage" {
		if service.ServeDraftStage(context.Background(), os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func TestDraftStageAcrossViewersAndPeers(t *testing.T) {
	dir := t.TempDir()
	testcmd.OwnSupervisors(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	const script = `stty echo; echo READY; IFS= read -r line; printf 'accepted:<%s>' "$line"; exec cat`
	info, err := broker.Start(ctx, broker.Spec{ID: uuid.NewString(), Harness: "fixture", Format: "custom", Dir: dir, Argv: []string{"/bin/sh", "-c", script}, Env: os.Environ(), Cols: 100, Rows: 25})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), info.ID, info.RunID)
	open := func() *broker.Client {
		t.Helper()
		c, err := broker.Open(ctx, info.ID, info.RunID, 100, 25)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	wait := func(c *broker.Client, want string) {
		t.Helper()
		stop := context.AfterFunc(ctx, func() { c.Close() })
		defer stop()
		var buf [8192]byte
		var out strings.Builder
		for !strings.Contains(out.String(), want) {
			n, err := c.Read(buf[:])
			out.Write(buf[:n])
			if err != nil {
				t.Fatalf("waiting for %q after %q: %v", want, out.String(), err)
			}
		}
	}
	first := open()
	wait(first, "READY")
	if _, err := first.Write([]byte("native-")); err != nil {
		t.Fatal(err)
	}
	wait(first, "native-")
	first.Close()
	owner := service.New(service.Options{Mux: mux.New("none"), LocalOnly: true, LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "owner-node", Harnesses: []config.Harness{{Name: "fixture", Format: "custom"}}}, nil
	}})
	const token = "draft-fixture-token-0123456789abcdef"
	server := func(svc *service.Service, auth *serve.PeerAuthenticator) *serve.Server {
		t.Helper()
		srv, err := serve.New(serve.Options{Service: svc, Token: token, PeerAuth: auth})
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	stage := func(s *serve.Server, host, run, text string, ok bool) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"text": text, "run_id": run, "enter": false, "request_id": uuid.NewString()})
		for range 2 {
			r := httptest.NewRequest("POST", "/api/v1/sessions/"+info.ID+"/send?host="+host, strings.NewReader(string(body)))
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if (w.Code == 200) != ok || ok && !strings.Contains(w.Body.String(), `"delivery":"staged"`) {
				t.Fatalf("stage %s: %d %s", host, w.Code, w.Body.String())
			}
		}
	}
	local := server(owner, nil)
	stage(local, "", "stale", "wrong", false)
	for _, text := range []string{"submit\r", "submit\n", "\x03", "\x1b[201~", "\x00"} {
		stage(local, "", info.RunID, text, false)
	}
	stage(local, "", info.RunID, "local-", true)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte("#!/bin/sh\nwhile [ \"$1\" = -o ]; do shift 2; done\n[ \"$1\" = owner ] || exit 2\nexec /bin/sh -c \"exec $2\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	host := config.Host{Name: "owner", Transport: ssh + " owner", Ax: exe}
	gateway := service.New(service.Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none", NodeID: "gateway-node", Hosts: []config.Host{host}, Server: config.ServerConfig{Peers: []config.ServerPeer{{Name: "relay", Token: "test-peer"}}}}, nil
	}, FetchPeer: func(ctx context.Context, _ config.Host) (wire.Report, error) { return owner.BuildLocalReport(ctx) }})
	auth, err := serve.NewPeerAuthenticator("", map[string]string{"relay": "test-peer"}, token)
	if err != nil {
		t.Fatal(err)
	}
	remote := server(gateway, auth)
	stage(remote, "owner", info.RunID, "ssh-", true)
	ts := httptest.NewServer(remote)
	defer ts.Close()
	a, err := relayagent.New(relayagent.Options{ServerURL: ts.URL, Name: "relay", Token: "test-peer", Service: owner, Log: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	relayCtx, disconnect := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { _, err := relayagent.RunOnceForTest(a, relayCtx); done <- err }()
	defer func() { disconnect(); <-done }()
	for {
		if _, err := gateway.DraftKey(ctx, "relay/"+info.ID); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatalf("relay unavailable: %v", ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	stage(remote, "relay", info.RunID, "relay-", true)
	second := open()
	wait(second, "relay-")
	if _, err := fmt.Fprint(second, "edited\r"); err != nil {
		t.Fatal(err)
	}
	wait(second, "accepted:<native-local-ssh-relay-edited>")
}
