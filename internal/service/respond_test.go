//go:build darwin || linux

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
)

func managedOpenCode(t *testing.T, cfg config.Config, dir, id string) (*Service, broker.Info) {
	t.Helper()
	run, err := broker.Start(t.Context(), broker.Spec{ID: id, Format: "opencode", Harness: "opencode", Dir: dir, Argv: []string{"/bin/cat"}, Env: os.Environ()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = broker.Stop(context.Background(), id, run.RunID) })
	path := axdir.State("opencode-tui")
	if err := os.WriteFile(filepath.Join(path, strconv.Itoa(run.PID)), []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	return New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return cfg, nil }}), run
}

func TestInspectRespondManagedPermission(t *testing.T) {
	cfg, dir := managedFixture(t)
	const id = "ses_test"
	svc, run := managedOpenCode(t, cfg, dir, id)
	var replies, requests, redirects atomic.Int32
	route := filepath.Join(axdir.StatePath("opencode-tui"), strconv.Itoa(run.PID))
	var mode atomic.Value
	mode.Store("pending")
	trap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirects.Add(1) }))
	defer trap.Close()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if user, password, ok := r.BasicAuth(); !ok || user != "opencode" || password != "registration-only" {
			t.Error("wrong native credentials")
		}
		state := mode.Load().(string)
		switch r.Method + " " + r.URL.Path {
		case "GET /api/info":
			pid := os.Getpid()
			if state == "foreign-server" {
				pid++
			}
			fmt.Fprintf(w, `{"pid":%d,"version":"2.5.1"}`, pid)
		case "GET /api/session/ses_test/permission":
			if state == "redirect" {
				http.Redirect(w, r, trap.URL, 307)
				return
			}
			if state == "consumed" {
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			sessionID, resource := id, "file"
			if state == "route-lost" {
				if err := os.Remove(route); err != nil {
					t.Error(err)
				}
			}
			if state == "foreign" {
				sessionID = "ses_other"
			}
			if state == "changed" {
				resource = "other"
			}
			fmt.Fprintf(w, `{"data":[{"sessionID":%q,"id":"per_1","action":"edit","resources":[%q],"metadata":{"private":"not-for-export"}}]}`, sessionID, resource)
		case "POST /api/session/ses_test/permission/per_1/reply":
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || len(body) != 1 || body["decision"] != "once" {
				t.Errorf("unsafe decision %v", body)
			}
			replies.Add(1)
			mode.Store("consumed")
			if state == "unknown" {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(204)
		default:
			t.Errorf("unexpected native request %s", r.URL.Path)
		}
	}))
	defer api.Close()
	registration := filepath.Join(dir, "opencode", "service.json")
	if err := os.MkdirAll(filepath.Dir(registration), 0700); err != nil {
		t.Fatal(err)
	}
	register := func(endpoint string) {
		t.Helper()
		data, _ := json.Marshal(openCodeService{ID: "service-id", URL: endpoint, Version: "2.5.1", PID: os.Getpid(), Password: "registration-only"})
		if err := os.WriteFile(registration, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	register(api.URL)
	inspect := func(readOnly bool) SessionInspection {
		t.Helper()
		out, err := svc.Inspect(t.Context(), id, InspectOptions{ReadOnly: readOnly, Terminal: true, Stage: true, Events: true, Draft: true})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Setenv("AX_OPENCODE_RESPOND", "")
	if got := inspect(false); got.Prompt != nil || got.Capabilities.Respond {
		t.Fatal("opt-in bypassed")
	}
	t.Setenv("AX_OPENCODE_RESPOND", "1")
	if got := inspect(true); got.Prompt != nil || got.Capabilities != (SessionCapabilities{Turns: true, Events: true}) || requests.Load() != 0 {
		t.Fatalf("read-only: %+v", got)
	}
	for _, endpoint := range []string{"http://example.org:4096", "http://user:secret@127.0.0.1:4096", api.URL + "/path"} {
		register(endpoint)
		if inspect(false).Prompt != nil || requests.Load() != 0 {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	register(api.URL)
	for _, state := range []string{"foreign-server", "foreign", "redirect"} {
		mode.Store(state)
		if inspect(false).Prompt != nil || redirects.Load() != 0 {
			t.Fatalf("accepted %s", state)
		}
	}
	mode.Store("pending")
	got := inspect(false)
	data, _ := json.Marshal(got)
	if got.RunID != run.RunID || got.Viewers == nil || *got.Viewers != 0 || len(got.LocationKeys) != 0 || !got.Capabilities.Respond || !got.Capabilities.Stage || !got.Capabilities.Send || !got.Capabilities.Interrupt || !got.Capabilities.Terminal || got.Prompt == nil || strings.Contains(string(data), "not-for-export") {
		t.Fatalf("unexpected inspection %s", data)
	}
	answer := PromptResponse{run.RunID, got.Prompt.ID, got.Prompt.Challenge, "once"}
	mode.Store("route-lost")
	if stale := inspect(false); stale.Prompt != nil || stale.Capabilities.Respond {
		t.Fatal("offered a permission after losing the native route during discovery")
	}
	if err := os.WriteFile(route, []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Respond(t.Context(), id, answer); !errors.Is(err, ErrPromptChanged) || replies.Load() != 0 {
		t.Fatalf("answered after losing the native route during discovery: %v", err)
	}
	if err := os.WriteFile(route, []byte(id), 0600); err != nil {
		t.Fatal(err)
	}
	mode.Store("pending")
	for _, field := range []string{"run", "id", "challenge", "choice", "changed"} {
		bad := answer
		switch field {
		case "run":
			bad.RunID = "stale"
		case "id":
			bad.PromptID = "per_2"
		case "challenge":
			bad.Challenge = "other"
		case "choice":
			bad.Choice = "always"
		case "changed":
			mode.Store("changed")
		}
		if _, err := svc.Respond(t.Context(), id, bad); err == nil || replies.Load() != 0 {
			t.Fatalf("accepted %s", field)
		}
	}
	mode.Store("pending")
	if receipt, err := svc.Respond(t.Context(), id, answer); err != nil || !receipt.OK || receipt.RunID != run.RunID || receipt.PromptID != answer.PromptID {
		t.Fatalf("receipt %+v: %v", receipt, err)
	}
	if _, err := svc.Respond(t.Context(), id, answer); !errors.Is(err, ErrPromptChanged) || replies.Load() != 1 {
		t.Fatalf("replayed consumed permission: %v", err)
	}
	mode.Store("unknown")
	if _, err := svc.Respond(t.Context(), id, answer); !errors.Is(err, ErrResponseUnknown) || replies.Load() != 2 {
		t.Fatalf("uncertain delivery: %v", err)
	}
	if _, err := svc.Respond(t.Context(), id, answer); !errors.Is(err, ErrPromptChanged) || replies.Load() != 2 {
		t.Fatalf("replayed uncertain permission: %v", err)
	}
}

// Use only a temporary native service and a synthetic permission, never an
// installed user's server, model, credentials or terminal.
func TestOpenCodeRespondNativeIntegration(t *testing.T) {
	if os.Getenv("AX_TEST_OPENCODE") != "1" {
		t.Skip("set AX_TEST_OPENCODE=1 with OpenCode v2 installed")
	}
	exe, err := exec.LookPath("opencode")
	if err != nil {
		t.Fatal(err)
	}
	cfg, dir := managedFixture(t)
	t.Setenv("AX_OPENCODE_RESPOND", "1")
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "serve", "--service", "--port", "0", "--hostname", "127.0.0.1")
	cmd.Dir = dir
	// OpenCode keeps distinct configuration and registration files both
	// named opencode/service.json. Never share a port or root with a user.
	cmd.Env = []string{"HOME=" + dir, "XDG_DATA_HOME=" + filepath.Join(dir, "data"), "XDG_STATE_HOME=" + dir, "XDG_CACHE_HOME=" + filepath.Join(dir, "cache"), "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "PATH=/usr/bin:/bin", "OPENCODE_TEST_HOME=" + dir, "OPENCODE_DISABLE_MODELS_FETCH=1", "OPENCODE_CONFIG_PROJECT_DISABLE=1"}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	var server openCodeService
	for {
		var ok bool
		server, ok = registeredOpenCode(ctx)
		if ok && server.PID == cmd.Process.Pid {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("isolated OpenCode service did not register")
		case <-time.After(50 * time.Millisecond):
		}
	}
	var created struct{ Data struct{ ID string } }
	body := `{"permissions":[{"action":"edit","resource":"*","effect":"ask"}]}`
	if code := server.request(ctx, "/api/session", body, &created); code != 200 || created.Data.ID == "" {
		t.Fatalf("session creation: %d", code)
	}
	id := created.Data.ID
	svc, _ := managedOpenCode(t, cfg, dir, id)
	for _, choice := range []string{"once", "reject"} {
		var pending struct{ Data struct{ ID, Effect string } }
		if code := server.request(ctx, "/api/session/"+id+"/permission", `{"action":"edit","resources":["test.txt"]}`, &pending); code != 200 || pending.Data.Effect != "ask" {
			t.Fatalf("create pending permission: %d %+v", code, pending)
		}
		out, err := svc.Inspect(ctx, id, InspectOptions{})
		if err != nil || out.Prompt == nil || out.Prompt.ID != pending.Data.ID || !out.Capabilities.Respond {
			t.Fatalf("native permission: %+v, %v", out, err)
		}
		answer := PromptResponse{out.RunID, out.Prompt.ID, out.Prompt.Challenge, choice}
		if receipt, err := svc.Respond(ctx, id, answer); err != nil || !receipt.OK || receipt.Choice != choice {
			t.Fatalf("native reply: %+v, %v", receipt, err)
		}
		if _, err := svc.Respond(ctx, id, answer); !errors.Is(err, ErrPromptChanged) {
			t.Fatalf("consumed request: %v", err)
		}
	}
}

func TestCheckOpenCodePendingPromptsFailsClosed(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	pid := os.Getpid()
	id := "ses_check_fail_closed"
	run := broker.Info{ID: id, RunID: strings.Repeat("a", 32), Format: "opencode", PID: pid}

	// 1. Missing route fails closed.
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err == nil {
		t.Fatal("expected missing OpenCode route to fail closed")
	}

	// Write valid route for this PID.
	routeDir := filepath.Join(stateHome, "ax", "opencode-tui")
	if err := os.MkdirAll(routeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(routeDir, strconv.Itoa(pid)), []byte(id), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Absent service.json without idle native feed fails closed.
	if err := CheckOpenCodePendingPrompts(t.Context(), run, ""); err == nil {
		t.Fatal("expected absent service.json without idle feed to fail closed")
	}
	// Absent service.json WITH idle native feed passes.
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err != nil {
		t.Fatalf("expected absent service.json with idle feed to pass, got %v", err)
	}

	// 3. Corrupt/unverifiable service.json fails closed even if feed says idle.
	svcPath := filepath.Join(stateHome, "opencode", "service.json")
	if err := os.MkdirAll(filepath.Dir(svcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(svcPath, []byte(`{"id":"bad"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err == nil {
		t.Fatal("expected corrupt service.json to fail closed")
	}

	// 4. Live loopback OpenCode v2 service: HTTP 500 fails closed, pending prompt fails closed, empty data passes.
	var permStatus int
	var permBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/info":
			fmt.Fprintf(w, `{"pid":%d,"version":"2.1.0"}`, pid)
		case "/api/session/" + id + "/permission":
			w.WriteHeader(permStatus)
			_, _ = w.Write([]byte(permBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	reg, _ := json.Marshal(map[string]any{"id": "srv1", "url": srv.URL, "version": "2.1.0", "pid": pid})
	if err := os.WriteFile(svcPath, reg, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Second)
	_ = os.Chtimes(svcPath, future, future)

	permStatus, permBody = http.StatusInternalServerError, `{}`
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err == nil {
		t.Fatal("expected HTTP 500 permission check to fail closed")
	}
	permStatus, permBody = http.StatusOK, `{}`
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err == nil {
		t.Fatal("expected malformed missing data field to fail closed")
	}
	permStatus, permBody = http.StatusOK, `{"data":[{"id":"per_1"}]}`
	if err := CheckOpenCodePendingPrompts(t.Context(), run, "idle"); err == nil || !strings.Contains(err.Error(), "active permission prompt") {
		t.Fatalf("expected pending prompt refusal, got %v", err)
	}
	permStatus, permBody = http.StatusOK, `{"data":[]}`
	if err := CheckOpenCodePendingPrompts(t.Context(), run, ""); err != nil {
		t.Fatalf("expected verified empty prompts to pass, got %v", err)
	}
}
