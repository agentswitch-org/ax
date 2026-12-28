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
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/google/uuid"
)

func TestPinnedRunHTTPAndLegacyReceivers(t *testing.T) {
	dir := t.TempDir()
	testcmd.OwnSupervisors(t)
	for _, key := range []string{"HOME", "XDG_STATE_HOME", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR"} {
		t.Setenv(key, dir)
	}
	t.Setenv("AX_CONFIG", filepath.Join(dir, "config.toml"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	info, err := broker.Start(ctx, broker.Spec{ID: uuid.NewString(), Harness: "fixture", Dir: dir, Env: os.Environ(),
		Argv: []string{"/bin/sh", "-c", `stty raw -echo && echo ready > ready && exec /bin/cat > input`}})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), info.ID, info.RunID)
	await := func(name, want string) {
		t.Helper()
		for {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err == nil && string(data) == want {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatalf("%s = %q, %v; want %q", name, data, err, want)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	await("ready", "ready\n")
	svc := service.New(service.Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) {
		return config.Config{Mux: "none"}, nil
	}})
	const token = "pinned-input-token-0123456789abcdef"
	noTerminal, err := serve.New(serve.Options{Service: svc, Token: token, NoTerminal: true})
	if err != nil {
		t.Fatal(err)
	}
	withTerminal, err := serve.New(serve.Options{Service: svc, Token: token})
	if err != nil {
		t.Fatal(err)
	}
	send := func(srv *serve.Server, id, run, requestID, fields string, status int, delivery, code string) {
		t.Helper()
		body := fmt.Sprintf(`{"request_id":%q,"run_id":%q,%s}`, requestID, run, fields)
		r := httptest.NewRequestWithContext(ctx, "POST", "/api/v1/sessions/"+id+"/send?host=local", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var receipt struct {
			OK             bool
			RequestID      string `json:"request_id"`
			Delivery, Code string
		}
		if w.Code != status || json.Unmarshal(w.Body.Bytes(), &receipt) != nil || receipt.RequestID != requestID ||
			receipt.OK != (status == 200) || receipt.Delivery != delivery || receipt.Code != code {
			t.Fatalf("send %s: %d %s", fields, w.Code, w.Body)
		}
	}
	const submit = `"text":"once","enter":true`
	const interrupt = `"interrupt":true`
	for _, fields := range []string{submit, interrupt} {
		send(noTerminal, info.ID, "old", uuid.NewString(), fields, 409, "rejected", "run_changed")
		send(noTerminal, info.ID[:8], info.RunID, uuid.NewString(), fields, 409, "rejected", "run_changed")
		send(noTerminal, info.ID, info.RunID, uuid.NewString(), fields+`,"resume_if_stopped":true`, 400, "rejected", "invalid_input")
		// Neither dedicated stage receiver may acquire submit or interrupt
		// authority when the local Go service learns a new operation.
		body := fmt.Sprintf(`{"id":%q,"run_id":%q,"request_id":%q,%s}`, info.ID, info.RunID, uuid.NewString(), fields)
		agent := Agent{opts: Options{Service: svc}}
		for method, payload := range map[string]string{
			peerlink.MethodStageDraft: body,
			peerlink.MethodSend:       strings.Replace(body, `"id"`, `"session_id"`, 1),
		} {
			_, err := agent.handleRPC(ctx, method, json.RawMessage(payload))
			var rpc *peerlink.RPCError
			if !errors.As(err, &rpc) || rpc.Code != peerlink.ErrCodeInvalidInput {
				t.Fatalf("legacy RPC %s: %v", method, err)
			}
		}
		var ack strings.Builder
		if err := service.ServeDraftStage(ctx, strings.NewReader(body), &ack); !errors.Is(err, service.ErrInvalidInput) || ack.Len() != 0 {
			t.Fatalf("legacy SSH stage: %q, %v", ack.String(), err)
		}
	}
	for _, fields := range []string{`"text":"draft"`, `"enter":true`, `"interrupt":true,"enter":true`} {
		send(noTerminal, info.ID, info.RunID, uuid.NewString(), fields, 400, "rejected", "invalid_input")
	}
	send(noTerminal, info.ID, info.RunID, uuid.NewString(), `"text":"draft","enter":false`, 403, "rejected", "forbidden")
	// Without Enter, the terminal gate rejects text before the service validates the interrupt.
	const interruptWithText = `"interrupt":true,"text":"wrong"`
	send(noTerminal, info.ID, info.RunID, uuid.NewString(), interruptWithText, 403, "rejected", "forbidden")
	send(withTerminal, info.ID, info.RunID, uuid.NewString(), interruptWithText, 400, "rejected", "invalid_input")
	prompt, stop := uuid.NewString(), uuid.NewString()
	for range 2 {
		send(noTerminal, info.ID, info.RunID, prompt, submit, 200, "submitted", "")
		send(noTerminal, info.ID, info.RunID, stop, interrupt, 200, "interrupted", "")
	}
	send(noTerminal, info.ID, "other", prompt, submit, 400, "rejected", "invalid_input")
	send(noTerminal, info.ID, info.RunID, prompt, interrupt, 400, "rejected", "invalid_input")
	send(noTerminal, info.ID, info.RunID, uuid.NewString(), `"text":"end","enter":true`, 200, "submitted", "")
	await("input", "once\r\x03end\r")
}
