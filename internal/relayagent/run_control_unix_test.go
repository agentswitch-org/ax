//go:build darwin || linux

package relayagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

func TestDelayedRunControlAtOwner(t *testing.T) {
	dir := t.TempDir()
	testcmd.OwnSupervisors(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	ctx, id := t.Context(), uuid.NewString()
	start := func() string {
		t.Helper()
		info, err := broker.Start(ctx, broker.Spec{ID: id, Harness: "fixture", Dir: dir, Env: os.Environ(), Argv: []string{"/bin/cat"}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = broker.Stop(context.Background(), id, info.RunID) })
		return info.RunID
	}
	var applied []string
	svc := service.New(service.Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		SetPermissions: func(_ context.Context, _ config.Config, _ mux.Multiplexer, row session.Session, mode string) error {
			applied = append(applied, row.ManagedRun.RunID+":"+mode)
			return nil
		},
	})
	const token = "test-run-control-0123456789abcdef"
	srv, err := serve.New(serve.Options{Service: svc, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	agent := Agent{opts: Options{Service: svc}}
	post := func(body string, status int) {
		t.Helper()
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/sessions/"+id+"/run-control", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != status || status == 409 && !strings.Contains(w.Body.String(), `"code":"run_changed"`) {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	for _, bad := range []string{`{"action":"stop"}`, `{"action":"stop","run_id":null}`, `{"action":"permissions","run_id":"A"}`, `{"action":"stop","run_id":"A","mode":"on"}`} {
		post(bad, 400)
	}
	first := start()
	stop := fmt.Sprintf(`{"action":"stop","run_id":%q}`, first)
	permissions := fmt.Sprintf(`{"action":"permissions","mode":"on","run_id":%q}`, first)
	withID := func(body string) string { return fmt.Sprintf(`{"session_id":%q,%s`, id, body[1:]) }
	post(permissions, 200)
	if len(applied) != 1 || applied[0] != first+":on" {
		t.Fatalf("wrong permission owner: %v", applied)
	}
	post(stop, 200)
	if _, ok := broker.Lookup(id); ok {
		t.Fatal("selected owner not stopped")
	}
	// Deliver the same requests first with no owner, then with the same ID
	// and a fresh supervisor. No transport may acquire the replacement.
	var next string
	for _, replaced := range []bool{false, true} {
		if replaced {
			next = start()
		}
		for _, body := range []string{stop, permissions} {
			post(body, 409)
			_, err := agent.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(withID(body)))
			var rpc *peerlink.RPCError
			if !errors.As(err, &rpc) || rpc.Code != "run_changed" {
				t.Fatalf("delayed relay: %v", err)
			}
			var ack strings.Builder
			if err := svc.ServeRunControl(ctx, strings.NewReader(withID(body)), &ack); !errors.Is(err, service.ErrRunChanged) || ack.Len() != 0 {
				t.Fatalf("delayed SSH: %q %v", ack.String(), err)
			}
		}
		if len(applied) != 1 {
			t.Fatalf("permissions followed a replacement: %v", applied)
		}
	}
	if info, ok := broker.Lookup(id); !ok || info.RunID != next || next == first {
		t.Fatalf("lost replacement: %+v", info)
	}
	var ack strings.Builder
	if err := svc.ServeRunControl(ctx, strings.NewReader(withID(strings.Replace(permissions, first, next, 1))), &ack); err != nil || ack.String() != next || len(applied) != 2 || applied[1] != next+":on" {
		t.Fatalf("current SSH permission: %q %v %v", ack.String(), applied, err)
	}
	if _, err := agent.handleRPC(ctx, peerlink.MethodControlRun, json.RawMessage(withID(strings.Replace(stop, first, next, 1)))); err != nil {
		t.Fatal(err)
	}
	if _, ok := broker.Lookup(id); ok {
		t.Fatal("relay did not stop selected owner")
	}
}
