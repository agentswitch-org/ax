package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

type sshAlignAuth struct {
	users map[string]Identity
}

func (a sshAlignAuth) Methods() []AuthMethod { return nil }
func (a sshAlignAuth) Authenticate(r *http.Request) (Identity, bool) {
	id, ok := a.users[r.Header.Get("X-User")]
	return id, ok
}
func (a sshAlignAuth) Login(http.ResponseWriter, *http.Request, AuthCredentials) (Identity, error) {
	return Identity{}, errors.New("unsupported")
}
func (a sshAlignAuth) Logout(http.ResponseWriter, *http.Request) error { return nil }
func (a sshAlignAuth) HandleQueryLogin(http.ResponseWriter, *http.Request) bool {
	return false
}

func TestTerminalRequiresLifecyclePredicate(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts service.TerminalOptions
		plan service.TerminalPlan
		want bool
	}{
		{
			name: "unmanaged remote-ssh without attach_only",
			plan: service.TerminalPlan{Mode: "remote-ssh", SessionID: "box/s1"},
			want: true,
		},
		{
			name: "unmanaged remote-ssh with attach_only still launch-capable",
			opts: service.TerminalOptions{AttachOnly: true},
			plan: service.TerminalPlan{Mode: "remote-ssh", SessionID: "box/s1", Options: service.TerminalOptions{AttachOnly: true}},
			want: true,
		},
		{
			name: "managed remote-ssh pinned to run",
			opts: service.TerminalOptions{Managed: true, AttachOnly: true, RunID: "run-1"},
			plan: service.TerminalPlan{Mode: "remote-ssh", SessionID: "box/s1", RunID: "run-1", Options: service.TerminalOptions{Managed: true, AttachOnly: true, RunID: "run-1"}},
			want: false,
		},
		{
			name: "unmanaged relay-pty without attach_only",
			plan: service.TerminalPlan{Mode: "relay-pty", SessionID: "peer/s1"},
			want: true,
		},
		{
			name: "unmanaged relay-pty with opts attach_only",
			opts: service.TerminalOptions{AttachOnly: true},
			plan: service.TerminalPlan{Mode: "relay-pty", SessionID: "peer/s1"},
			want: false,
		},
		{
			name: "managed relay-pty pinned to run",
			opts: service.TerminalOptions{RunID: "run-1"},
			plan: service.TerminalPlan{Mode: "relay-pty", SessionID: "peer/s1", RunID: "run-1"},
			want: false,
		},
		{
			name: "local live tmux viewer",
			plan: service.TerminalPlan{Mode: "tmux-viewer", SessionID: "s1"},
			want: false,
		},
		{
			name: "local deferred tmux resume",
			plan: service.TerminalPlan{Mode: "tmux-viewer", SessionID: "s1", NeedsTmuxResume: true},
			want: true,
		},
		{
			name: "explicit resume option",
			opts: service.TerminalOptions{Resume: true},
			plan: service.TerminalPlan{Mode: service.ManagedTerminalMode, SessionID: "s1", RunID: "run-1"},
			want: true,
		},
	} {
		if got := terminalRequiresLifecycle(tc.opts, tc.plan); got != tc.want {
			t.Errorf("%s: terminalRequiresLifecycle = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServeSSHSendAndTerminalLifecycleAlignment(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	localLoc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "api"}
	localPane := mux.Pane{
		ID:        "%1",
		Locator:   "work:1.0",
		Cmd:       "claude",
		SessionID: "local-s1",
		Location:  localLoc,
	}
	fm := &stubMux{
		inv: mux.Inventory{
			Scope:        "tmux:local",
			Complete:     true,
			Origin:       localLoc,
			Windows:      map[string]mux.LocationRecord{localLoc.Key(): {Location: localLoc, Agents: []string{"local-s1"}}},
			Panes:        []mux.Pane{localPane},
			LiveSessions: map[string]mux.Pane{"local-s1": localPane},
		},
	}

	remoteLoc := mux.Location{Instance: "tmux:remote", SessionID: "$1", WindowID: "@1"}
	// Use a nonexistent transport command so allowed SSH send paths fail locally
	// with ErrDeliveryUnknown (409) instead of invoking any real ssh binary.
	sshHost := config.Host{Name: "box", Transport: "ax-nonexistent-ssh-test-bin box", Shell: "posix"}

	svc := service.New(service.Options{
		Mux: fm,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{sshHost}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "local-s1", Harness: "claude"}}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "box-node-1",
				Capability:    &wire.Capability{StageDraft: true},
				Sessions: []wire.Session{
					{
						Details:      session.Details{ID: "unmanaged", Harness: "claude"},
						Runtime:      state.Runtime{State: state.Live},
						LocationKeys: []string{remoteLoc.Key()},
					},
					{
						Details: session.Details{ID: "managed", Harness: "claude"},
						Managed: true,
						Runtime: state.Runtime{State: state.Live, ManagedRunID: "run-ssh-1"},
					},
				},
				Locations: []wire.Location{{
					Instance:  remoteLoc.Instance,
					SessionID: remoteLoc.SessionID,
					WindowID:  remoteLoc.WindowID,
					Agents:    []string{"unmanaged"},
				}},
			}, nil
		},
	})

	// Seed the peer snapshot via Snapshot so PlanSessionTerminal has live peer state.
	if _, err := svc.Snapshot(t.Context(), service.ListOptions{}); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	auth := sshAlignAuth{users: map[string]Identity{
		"interact-only": {
			Provider: "trusted_header", Subject: "interact-only",
			Scopes: []string{service.ScopeRead, service.ScopeSessionInteract},
		},
		"interact-remote": {
			Provider: "trusted_header", Subject: "interact-remote",
			Scopes: []string{service.ScopeRead, service.ScopeSessionInteract, service.ScopeRemoteWrite},
		},
		"interact-remote-lifecycle": {
			Provider: "trusted_header", Subject: "interact-remote-lifecycle",
			Scopes: []string{service.ScopeRead, service.ScopeSessionInteract, service.ScopeRemoteWrite, service.ScopeSessionLifecycle},
		},
	}}
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Service: svc, Auth: auth, Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}

	reqAs := func(user, method, target, body string) *httptest.ResponseRecorder {
		t.Helper()
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, "http://127.0.0.1:7742"+target, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, "http://127.0.0.1:7742"+target, nil)
		}
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Explicit resume requires lifecycle access.
	for _, body := range []string{
		`{"text":"hello","enter":true,"resume_if_stopped":true}`,
		`{"text":"hello","resume_if_stopped":true}`,
	} {
		w := reqAs("interact-remote", http.MethodPost, "/api/v1/sessions/unmanaged/send?host=box", body)
		var resp map[string]string
		if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &resp) != nil ||
			resp["code"] != "forbidden" || resp["delivery"] != "rejected" || !strings.Contains(resp["error"], service.ScopeSessionLifecycle) {
			t.Fatalf("POST send %s as interact-remote = %d %s, want 403 rejected mentioning %s", body, w.Code, w.Body.String(), service.ScopeSessionLifecycle)
		}
	}

	// 2. Non-resuming SSH sends and local send remain allowed without session:lifecycle.
	allowedBodies := []string{
		`{"text":"hello","enter":true}`,
		`{"text":"hello"}`,
		`{"text":" /status","enter":true}`,
		`{"interrupt":true}`,
		`{"text":"/status","enter":true}`,
		`{"text":"","enter":true}`,
	}
	if terminalSupported() {
		allowedBodies = append(allowedBodies, `{"text":"draft","enter":false}`)
	}
	for _, body := range allowedBodies {
		w := reqAs("interact-remote", http.MethodPost, "/api/v1/sessions/unmanaged/send?host=box", body)
		if w.Code == http.StatusForbidden {
			t.Fatalf("POST send %s as interact-remote unexpectedly forbidden: %s", body, w.Body.String())
		}
	}
	if w := reqAs("interact-only", http.MethodPost, "/api/v1/sessions/local-s1/send", `{"text":"local ok","enter":true}`); w.Code != http.StatusOK {
		t.Fatalf("local POST send as interact-only = %d %s, want 200", w.Code, w.Body.String())
	}
	if w := reqAs("interact-remote-lifecycle", http.MethodPost, "/api/v1/sessions/unmanaged/send?host=box", `{"text":"hello","enter":true}`); w.Code == http.StatusForbidden {
		t.Fatalf("SSH POST send as interact-remote-lifecycle unexpectedly forbidden: %s", w.Body.String())
	}

	// 3. Web terminal: unmanaged remote SSH (with or without attach_only=1) requires session:lifecycle.
	for _, path := range []string{
		"/api/v1/sessions/unmanaged/terminal?host=box",
		"/api/v1/sessions/unmanaged/terminal?host=box&attach_only=1",
	} {
		w := reqAs("interact-remote", http.MethodGet, path, "")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
			t.Fatalf("GET %s as interact-remote = %d %s, want 403 %s", path, w.Code, w.Body.String(), service.ScopeSessionLifecycle)
		}
		if w := reqAs("interact-remote-lifecycle", http.MethodGet, path, ""); w.Code == http.StatusForbidden {
			t.Fatalf("GET %s as interact-remote-lifecycle unexpectedly forbidden: %s", path, w.Body.String())
		}
	}

	// Managed remote SSH terminal pinned to its run remains allowed for interact+remote without lifecycle.
	if w := reqAs("interact-remote", http.MethodGet, "/api/v1/sessions/managed/terminal?host=box&managed_run_id=run-ssh-1", ""); w.Code == http.StatusForbidden {
		t.Fatalf("managed remote SSH terminal as interact-remote unexpectedly forbidden: %s", w.Body.String())
	}

	// Verify serve-layer gate directly when planSessionTerm is overridden (Unix handlers).
	if terminalSupported() {
		origPlan := srv.planSessionTerm
		defer func() { srv.planSessionTerm = origPlan }()

		srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
			return service.TerminalPlan{Mode: "remote-ssh", SessionID: "box/unmanaged"}, nil
		}
		for _, path := range []string{
			"/api/v1/sessions/unmanaged/terminal?host=box",
			"/api/v1/sessions/unmanaged/terminal?host=box&attach_only=1",
		} {
			w := reqAs("interact-remote", http.MethodGet, path, "")
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
				t.Fatalf("mocked remote-ssh %s as interact-remote = %d %s, want 403 %s", path, w.Code, w.Body.String(), service.ScopeSessionLifecycle)
			}
		}

		srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
			return service.TerminalPlan{Mode: "remote-ssh", SessionID: "box/managed", RunID: "run-ssh-1"}, nil
		}
		if w := reqAs("interact-remote", http.MethodGet, "/api/v1/sessions/managed/terminal?host=box&managed_run_id=run-ssh-1", ""); w.Code == http.StatusForbidden {
			t.Fatalf("mocked managed remote-ssh as interact-remote unexpectedly forbidden: %s", w.Body.String())
		}
		srv.planSessionTerm = origPlan
	}

	// 4. Inspect reflects SSH capability restrictions for interact-remote vs interact-remote-lifecycle.
	inspectAs := func(user, id string) service.SessionInspection {
		t.Helper()
		w := reqAs(user, http.MethodGet, "/api/v1/sessions/"+id+"/inspect?host=box", "")
		var out service.SessionInspection
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("inspect %s as %s = %d %s", id, user, w.Code, w.Body.String())
		}
		return out
	}
	if got := inspectAs("interact-remote", "unmanaged"); !got.Capabilities.Send || got.Capabilities.Terminal || !got.Capabilities.Interrupt {
		t.Fatalf("inspect unmanaged SSH as interact-remote = %+v, want Send=true Terminal=false Interrupt=true", got.Capabilities)
	}
	if got := inspectAs("interact-remote", "managed"); !got.Capabilities.Send || got.Capabilities.Terminal != terminalSupported() || !got.Capabilities.Interrupt {
		t.Fatalf("inspect managed SSH as interact-remote = %+v, want Send=true Terminal=%v Interrupt=true", got.Capabilities, terminalSupported())
	}
	if got := inspectAs("interact-remote-lifecycle", "unmanaged"); !got.Capabilities.Send || got.Capabilities.Terminal != terminalSupported() {
		t.Fatalf("inspect unmanaged SSH as interact-remote-lifecycle = %+v, want Send=true Terminal=%v", got.Capabilities, terminalSupported())
	}
}
