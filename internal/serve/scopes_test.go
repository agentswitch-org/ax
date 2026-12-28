package serve

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/policy"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestServeOptionsScopesValidationAndPrecedence(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	const tok = "scopes-opt-token-0123456789abcdef"

	if _, err := New(Options{Service: svc, Token: tok, Scopes: []string{"bogus"}}); err == nil {
		t.Fatal("expected invalid scopes error")
	}
	if _, err := New(Options{Service: svc, Token: tok, ReadOnly: true, Scopes: []string{"bogus"}}); err == nil {
		t.Fatal("expected invalid scopes error even when ReadOnly=true")
	}

	// ReadOnly overrides Scopes and Capabilities (fail-closed).
	all := service.AllCapabilities()
	srv, err := New(Options{Service: svc, Token: tok, ReadOnly: true, Capabilities: &all})
	if err != nil {
		t.Fatal(err)
	}
	if !srv.caps.ReadOnly() || !slices.Equal(srv.caps.Scopes(), []string{service.ScopeRead}) {
		t.Fatalf("ReadOnly did not force read-only caps: %v", srv.caps.Scopes())
	}

	reader, err := New(Options{Service: svc, Token: tok, Scopes: []string{service.ScopeRead, service.ScopeTranscriptRead}})
	if err != nil {
		t.Fatal(err)
	}
	if caps := reader.effectiveCapabilities(Identity{}); !caps.ReadOnly() || !caps.Has(service.ScopeTranscriptRead) {
		t.Fatalf("lost transcript-only server grant: %v", caps.Scopes())
	}
	for _, id := range []Identity{{ReadOnly: true}, {Scopes: []string{service.ScopeRead}}} {
		if reader.effectiveCapabilities(id).Has(service.ScopeTranscriptRead) {
			t.Fatal("identity restriction did not narrow transcript access")
		}
	}

	// Scopes=["read"] alone produces read-only server.
	srvRO, err := New(Options{Service: svc, Token: tok, Scopes: []string{service.ScopeRead}})
	if err != nil {
		t.Fatal(err)
	}
	if !srvRO.readOnly || !srvRO.caps.ReadOnly() {
		t.Fatalf("Scopes=[read] should be read-only, got %v", srvRO.caps.Scopes())
	}

	// Invalid PasswordUser.Scopes and SSO UserScopes fail fast.
	pwHash, err := HashPassword("secret-pass")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPasswordAuthenticator([]PasswordUser{
		{Username: "op", PasswordHash: pwHash, Scopes: []string{"bad:scope"}},
	}, nil); err == nil {
		t.Fatal("expected invalid PasswordUser scopes error")
	}
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header:     "X-User",
		UserScopes: map[string][]string{"op": {"bad:scope"}},
		Proxy:      proxy,
	}); err == nil {
		t.Fatal("expected invalid TrustedHeaderConfig.UserScopes error")
	}
	if _, err := NewOIDCAuthenticator(OIDCConfig{
		ClientID:   "cid",
		IssuerURL:  "https://idp.example.com",
		UserScopes: map[string][]string{"op": {"bad:scope"}},
		Proxy:      proxy,
	}); err == nil {
		t.Fatal("expected invalid OIDCConfig.UserScopes error")
	}
}

func TestServePerRouteScopesIntersectionAndDiscovery(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()
	now := time.Now().UTC()

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &axqlHTTPPlaceMux{
		members: []string{"tmux"},
		stubMux: stubMux{
			inv: mux.Inventory{
				Scope:    "tmux:scope-test",
				Complete: true,
				Origin:   loc,
				Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"s1"}}},
				Panes:    []mux.Pane{{ID: "%1", SessionID: "s1", SessionVerified: true, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude"}},
				LiveSessions: map[string]mux.Pane{
					"s1": {ID: "%1", SessionID: "s1", SessionVerified: true, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude"},
				},
			},
		},
	}

	var fetchPeerCalls atomic.Int32
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			cfg.AutoStores = new(false)
			cfg.Hosts = []config.Host{{Name: "peer1", Transport: "ssh peer1"}}
			return cfg, nil
		},
		Mux: fm,
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			fetchPeerCalls.Add(1)
			return wire.Report{}, errors.New("stub peer offline")
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "s1", Harness: "claude", Dir: workDir, Title: "Scoped Session", Last: now},
				Format:  "claude",
			}, {
				Details: session.Details{ID: "stopped", Harness: "claude", Dir: workDir, Last: now},
				Format:  "claude",
			}}
		},
	})

	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header:        "X-User",
		ReadOnlyUsers: []string{"readonly-override"},
		UserScopes: map[string][]string{
			"meta-only":          {service.ScopeRead, service.ScopeMetadataWrite},
			"interact-only":      {service.ScopeRead, service.ScopeSessionInteract},
			"interact-lifecycle": {service.ScopeRead, service.ScopeSessionInteract, service.ScopeSessionLifecycle},
			"interact-location":  {service.ScopeRead, service.ScopeSessionInteract, service.ScopeLocationWrite},
			"interact-remote":    {service.ScopeRead, service.ScopeSessionInteract, service.ScopeRemoteWrite},
			"interact-loc-life":  {service.ScopeRead, service.ScopeSessionInteract, service.ScopeLocationWrite, service.ScopeSessionLifecycle},
			"lifecycle-only":     {service.ScopeRead, service.ScopeSessionLifecycle},
			"location-only":      {service.ScopeRead, service.ScopeLocationWrite},
			"meta-remote":        {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeRemoteWrite},
			"location-remote":    {service.ScopeRead, service.ScopeLocationWrite, service.ScopeRemoteWrite},
			"readonly-override":  {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeSessionInteract},
			"inherit-server":     nil,
		},
		Proxy: proxy,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Server grants all scopes EXCEPT batch:write so we also verify intersection!
	srv, err := New(Options{
		Service: svc,
		Auth:    hdrAuth,
		Proxy:   proxy,
		Scopes: []string{
			service.ScopeRead,
			service.ScopeMetadataWrite,
			service.ScopeSessionInteract,
			service.ScopeSessionLifecycle,
			service.ScopeLocationWrite,
			service.ScopeRemoteWrite,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	reqAs := func(user, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:7742"+path, strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		if user != "" {
			r.Header.Set("X-User", user)
		}
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Unauthenticated /api/v1/health must NOT expose scopes.
	unauthHealth := reqAs("", http.MethodGet, "/api/v1/health", "")
	var rawHealth map[string]any
	if unauthHealth.Code != http.StatusOK || json.Unmarshal(unauthHealth.Body.Bytes(), &rawHealth) != nil {
		t.Fatalf("unauth health = %d %s", unauthHealth.Code, unauthHealth.Body.String())
	}
	if _, hasScopes := rawHealth["scopes"]; hasScopes {
		t.Fatalf("unauthenticated health exposed scopes: %s", unauthHealth.Body.String())
	}

	// Authenticated /api/v1/health and /api/v1/contract expose effective intersected scopes.
	checkEffective := func(user string, wantRO bool, wantScopes []string) {
		t.Helper()
		hw := reqAs(user, http.MethodGet, "/api/v1/health", "")
		var h struct {
			ReadOnly        bool     `json:"read_only"`
			TerminalEnabled bool     `json:"terminal_enabled"`
			Scopes          []string `json:"scopes"`
		}
		if hw.Code != http.StatusOK || json.Unmarshal(hw.Body.Bytes(), &h) != nil {
			t.Fatalf("health(%s) = %d %s", user, hw.Code, hw.Body.String())
		}
		if h.ReadOnly != wantRO || !slices.Equal(h.Scopes, wantScopes) {
			t.Fatalf("health(%s): ro=%v scopes=%v, want ro=%v scopes=%v", user, h.ReadOnly, h.Scopes, wantRO, wantScopes)
		}
		cw := reqAs(user, http.MethodGet, "/api/v1/contract", "")
		var c struct {
			Scopes []string `json:"scopes"`
		}
		if cw.Code != http.StatusOK || json.Unmarshal(cw.Body.Bytes(), &c) != nil || !slices.Equal(c.Scopes, wantScopes) {
			t.Fatalf("contract(%s): code=%d scopes=%v want=%v", user, cw.Code, c.Scopes, wantScopes)
		}
	}

	checkEffective("meta-only", false, []string{service.ScopeRead, service.ScopeMetadataWrite})
	checkEffective("readonly-override", true, []string{service.ScopeRead})
	checkEffective("inherit-server", false, []string{
		service.ScopeRead,
		service.ScopeMetadataWrite,
		service.ScopeSessionInteract,
		service.ScopeSessionLifecycle,
		service.ScopeLocationWrite,
		service.ScopeRemoteWrite,
	})

	// Per-route scope enforcement matrix.
	type routeCase struct {
		method    string
		path      string
		body      string
		allowUser string
		denyUsers []string
		wantScope string
	}
	for _, tc := range []routeCase{
		// metadata:write routes
		{http.MethodPatch, "/api/v1/sessions/s1", `{"name":"Renamed"}`, "meta-only", []string{"interact-only", "lifecycle-only", "location-only"}, service.ScopeMetadataWrite},
		{http.MethodPost, "/api/v1/sessions/s1/visit", ``, "meta-only", []string{"interact-only", "lifecycle-only", "location-only"}, service.ScopeMetadataWrite},
		{http.MethodPatch, "/api/v1/ui-prefs", `{"layout":"stacked"}`, "meta-only", []string{"interact-only", "lifecycle-only", "location-only"}, service.ScopeMetadataWrite},
		{http.MethodPost, "/api/v1/restore/dismiss", ``, "meta-only", []string{"interact-only", "lifecycle-only", "location-only"}, service.ScopeMetadataWrite},
		{http.MethodGet, "/api/v1/sessions/s1/draft", ``, "meta-only", []string{"interact-only", "lifecycle-only", "location-only"}, service.ScopeMetadataWrite},
		// session:interact routes
		{http.MethodPost, "/api/v1/sessions/s1/focus", ``, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodPost, "/api/v1/sessions/s1/send", `{"text":"hi"}`, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodPost, "/api/v1/sessions/s1/respond", `{}`, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodPost, "/api/v1/sessions/s1/permissions", `{"mode":"auto"}`, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodPost, "/api/v1/sessions/s1/run-control", `{"action":"permissions","mode":"on","run_id":"r1"}`, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodPost, "/api/v1/sessions/s1/run-control", `{"action":"stop","run_id":"r1"}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/locations/focus", `{"location":{"session_id":"$1","window_id":"@1"}}`, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodGet, "/api/v1/sessions/s1/terminal", ``, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		{http.MethodGet, "/api/v1/targets/control", ``, "interact-only", []string{"meta-only", "lifecycle-only", "location-only"}, service.ScopeSessionInteract},
		// session:lifecycle routes
		{http.MethodPost, "/api/v1/sessions", `{"dir":""}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/sessions/s1/resume", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/sessions/s1/move", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/sessions/s1/convert", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/sessions/s1/fork", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodDelete, "/api/v1/sessions/s1", ``, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/restore", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/backups/create", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		{http.MethodPost, "/api/v1/backups/restore", `{}`, "lifecycle-only", []string{"meta-only", "interact-only", "location-only"}, service.ScopeSessionLifecycle},
		// location:write routes
		{http.MethodPost, "/api/v1/locations", `{"name":"scope-loc"}`, "location-only", []string{"meta-only", "interact-only", "lifecycle-only"}, service.ScopeLocationWrite},
		{http.MethodPost, "/api/v1/locations/action", `{"location":{"session_id":"$1"},"verb":"rename","value":"new"}`, "location-only", []string{"meta-only", "interact-only", "lifecycle-only"}, service.ScopeLocationWrite},
	} {
		for _, deny := range tc.denyUsers {
			w := reqAs(deny, tc.method, tc.path, tc.body)
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), tc.wantScope) {
				t.Errorf("%s %s as %s = %d %s, want 403 mentioning %s", tc.method, tc.path, deny, w.Code, w.Body.String(), tc.wantScope)
			}
		}
		// Allowed user passes the scope gate (must not return 403 scope error).
		w := reqAs(tc.allowUser, tc.method, tc.path, tc.body)
		if w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "requires ") {
			t.Errorf("%s %s as %s unexpectedly hit scope 403: %s", tc.method, tc.path, tc.allowUser, w.Body.String())
		}
	}

	// Remote write enforcement across session, launch, fork, run-control, and location routes.
	for _, rc := range []struct {
		user, method, path, body string
	}{
		{"meta-only", http.MethodPatch, "/api/v1/sessions/s1?host=peer1", `{"name":"Remote"}`},
		{"meta-only", http.MethodPatch, "/api/v1/sessions/peer1%2Fs1", `{"name":"Remote"}`},
		{"interact-only", http.MethodPost, "/api/v1/sessions/s1/send?host=peer1", `{"text":"hi"}`},
		{"interact-only", http.MethodPost, "/api/v1/sessions/s1/run-control?host=peer1", `{"action":"permissions","mode":"on","run_id":"r1"}`},
		{"lifecycle-only", http.MethodPost, "/api/v1/sessions/s1/run-control?host=peer1", `{"action":"stop","run_id":"r1"}`},
		{"lifecycle-only", http.MethodDelete, "/api/v1/sessions/s1?host=peer1", ``},
		{"lifecycle-only", http.MethodPost, "/api/v1/sessions", `{"host":"peer1","dir":"/work"}`},
		{"lifecycle-only", http.MethodPost, "/api/v1/sessions/s1/fork", `{"dest_host":"peer1"}`},
		{"location-only", http.MethodPost, "/api/v1/locations", `{"host":"peer1","name":"remote-loc"}`},
		{"location-only", http.MethodPost, "/api/v1/locations/action", `{"host":"peer1","location":{"session_id":"$1"},"verb":"rename","value":"x"}`},
		{"interact-only", http.MethodPost, "/api/v1/targets/action", `{"action":"focus_pane","session_id":"peer1/s1"}`},
		{"interact-only", http.MethodPost, "/api/v1/targets/action", `{"action":"focus_pane","location":{"instance":"peer1::1","session_id":"$1","window_id":"@1"}}`},
	} {
		w := reqAs(rc.user, rc.method, rc.path, rc.body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeRemoteWrite) {
			t.Errorf("remote %s %s as %s = %d %s, want 403 %s", rc.method, rc.path, rc.user, w.Code, w.Body.String(), service.ScopeRemoteWrite)
		}
	}

	// Unrecognized / empty action on POST /api/v1/sessions/{id}/run-control returns 400.
	for _, badRC := range []string{`{}`, `{"action":""}`, `{"action":"bogus","run_id":"r1"}`} {
		if w := reqAs("inherit-server", http.MethodPost, "/api/v1/sessions/s1/run-control", badRC); w.Code != http.StatusBadRequest {
			t.Errorf("run-control %s = %d %s, want 400", badRC, w.Code, w.Body.String())
		}
	}

	// handleSend with resume_if_stopped requires session:lifecycle in addition to session:interact.
	if w := reqAs("interact-only", http.MethodPost, "/api/v1/sessions/s1/send", `{"text":"hi","resume_if_stopped":true}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
		t.Fatalf("send resume_if_stopped as interact-only = %d %s, want 403 %s", w.Code, w.Body.String(), service.ScopeSessionLifecycle)
	}
	if w := reqAs("interact-lifecycle", http.MethodPost, "/api/v1/sessions/s1/send", `{"text":"hi","resume_if_stopped":true}`); w.Code == http.StatusForbidden {
		t.Fatalf("send resume_if_stopped as interact-lifecycle unexpectedly forbidden: %s", w.Body.String())
	}

	// handleTargetAction & dispatchTargetControlMessage enforce action-specific scopes and remote:write.
	for _, tc := range []struct {
		user     string
		body     string
		wantCode int
		wantSub  string
	}{
		{"interact-only", `{"action":"new_target","location":{"session_id":"$1","window_id":"@1"}}`, http.StatusForbidden, service.ScopeLocationWrite},
		{"interact-location", `{"action":"new_target","harness":"claude","location":{"session_id":"$1","window_id":"@1"}}`, http.StatusForbidden, service.ScopeSessionLifecycle},
		{"interact-only", `{"action":"close_pane","location":{"session_id":"$1","window_id":"@1"},"pane_id":"%1"}`, http.StatusForbidden, service.ScopeSessionLifecycle},
		{"interact-only", `{"action":"split_h","location":{"session_id":"$1","window_id":"@1"}}`, http.StatusForbidden, service.ScopeLocationWrite},
		{"interact-location", `{"action":"split_h","harness":"claude","location":{"session_id":"$1","window_id":"@1"}}`, http.StatusForbidden, service.ScopeSessionLifecycle},
		{"interact-location", `{"action":"split_v","session_id":"s1"}`, http.StatusForbidden, service.ScopeSessionLifecycle},
		{"interact-only", `{"action":"bogus","location":{"session_id":"$1","window_id":"@1"}}`, http.StatusBadRequest, "unknown target action"},
		{"interact-only", `{"action":"focus_pane","location":{"session_id":"$1","window_id":"@1"},"pane_id":"%1"}`, 0, ""},
		{"interact-only", `{"action":"zoom_pane","location":{"session_id":"$1","window_id":"@1"},"pane_id":"%1"}`, 0, ""},
		{"interact-only", `{"action":"resize_pane","direction":"left","location":{"session_id":"$1","window_id":"@1"},"pane_id":"%1"}`, 0, ""},
		{"interact-location", `{"action":"split_h","harness":"shell","location":{"session_id":"$1","window_id":"@1"}}`, 0, ""},
	} {
		w := reqAs(tc.user, http.MethodPost, "/api/v1/targets/action", tc.body)
		if tc.wantCode != 0 {
			if w.Code != tc.wantCode || !strings.Contains(w.Body.String(), tc.wantSub) {
				t.Errorf("POST /api/v1/targets/action (%s) %s = %d %s, want %d containing %q", tc.user, tc.body, w.Code, w.Body.String(), tc.wantCode, tc.wantSub)
			}
		} else if w.Code == http.StatusForbidden {
			t.Errorf("POST /api/v1/targets/action (%s) %s unexpectedly forbidden: %s", tc.user, tc.body, w.Body.String())
		}

		// Mirror exact check through WebSocket dispatchTargetControlMessage.
		var act service.TargetActionOptions
		if err := json.Unmarshal([]byte(tc.body), &act); err != nil {
			t.Fatal(err)
		}
		wsPayload, _ := json.Marshal(targetControlReq{ReqID: 1, Op: "action", Action: &act})
		id, _ := hdrAuth.Authenticate(func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = "127.0.0.1:5000"
			r.Header.Set("X-User", tc.user)
			return r
		}())
		wsCtx := service.WithCapabilities(withIdentity(t.Context(), id), srv.effectiveCapabilities(id))
		wsResp := srv.dispatchTargetControlMessage(wsCtx, wsPayload)
		if tc.wantCode != 0 {
			if wsResp.OK || !strings.Contains(wsResp.Error, tc.wantSub) {
				t.Errorf("WS dispatchTargetControlMessage (%s) %s = %+v, want error containing %q", tc.user, tc.body, wsResp, tc.wantSub)
			}
		} else if !wsResp.OK && strings.Contains(wsResp.Error, "forbidden:") {
			t.Errorf("WS dispatchTargetControlMessage (%s) %s unexpectedly forbidden: %+v", tc.user, tc.body, wsResp)
		}
	}

	// WS dispatchTargetControlMessage rejects remote targets without remote:write.
	for _, remoteAct := range []service.TargetActionOptions{
		{Action: "focus_pane", SessionID: "peer1/s1"},
		{Action: "focus_pane", Location: service.TargetLocation{Instance: "peer1::1", SessionID: "$1", WindowID: "@1"}},
		{Action: "new_target", Location: service.TargetLocation{Instance: "peer1::1", SessionID: "$1", WindowID: "@1"}},
	} {
		wsPayload, _ := json.Marshal(targetControlReq{ReqID: 2, Op: "action", Action: &remoteAct})
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-User", "interact-loc-life")
		id, _ := hdrAuth.Authenticate(r)
		wsCtx := service.WithCapabilities(withIdentity(t.Context(), id), srv.effectiveCapabilities(id))
		wsResp := srv.dispatchTargetControlMessage(wsCtx, wsPayload)
		if wsResp.OK || !strings.Contains(wsResp.Error, service.ScopeRemoteWrite) {
			t.Errorf("WS remote action %+v = %+v, want %s error", remoteAct, wsResp, service.ScopeRemoteWrite)
		}
	}

	// handleRestoreExecute enforces remote:write and location:write explicitly, clamping defaults when absent.
	for _, rc := range []struct {
		body      string
		wantScope string
	}{
		{`{"include_remote":true}`, service.ScopeRemoteWrite},
		{`{"session_ids":["peer1/s1"]}`, service.ScopeRemoteWrite},
		{`{"host":"peer1"}`, service.ScopeRemoteWrite},
		{`{"create_missing":true}`, service.ScopeLocationWrite},
		{`{"confirmed":[{"session_id":"s1","action":"new_window"}]}`, service.ScopeLocationWrite},
	} {
		w := reqAs("lifecycle-only", http.MethodPost, "/api/v1/restore", rc.body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), rc.wantScope) {
			t.Errorf("POST /api/v1/restore %s as lifecycle-only = %d %s, want 403 %s", rc.body, w.Code, w.Body.String(), rc.wantScope)
		}
	}
	if w := reqAs("lifecycle-only", http.MethodPost, "/api/v1/restore", `{}`); w.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/restore {} as lifecycle-only = %d %s, want 200 with clamped defaults", w.Code, w.Body.String())
	}

	// inspectSession reports Draft=true for metadata-only users (same-origin) without enabling session:interact capabilities.
	{
		w := reqAs("meta-only", http.MethodGet, "/api/v1/sessions/s1/inspect", "")
		var insp service.SessionInspection
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &insp) != nil {
			t.Fatalf("inspect as meta-only = %d %s", w.Code, w.Body.String())
		}
		if !insp.Capabilities.Draft || insp.Capabilities.Send || insp.Capabilities.Interrupt || insp.Capabilities.Respond || insp.Capabilities.Terminal {
			t.Fatalf("meta-only inspect capabilities = %+v, want Draft=true and interact caps=false", insp.Capabilities)
		}
		// Cross-origin inspect still disables Draft.
		coReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7742/api/v1/sessions/s1/inspect", nil)
		coReq.RemoteAddr = "127.0.0.1:5000"
		coReq.Header.Set("Origin", "https://evil.example")
		coReq.Header.Set("X-User", "meta-only")
		coRec := httptest.NewRecorder()
		srv.ServeHTTP(coRec, coReq)
		var coInsp service.SessionInspection
		if coRec.Code != http.StatusOK || json.Unmarshal(coRec.Body.Bytes(), &coInsp) != nil || coInsp.Capabilities.Draft {
			t.Fatalf("cross-origin meta-only inspect = %d %+v, want Draft=false", coRec.Code, coInsp.Capabilities)
		}
		// interact-only without metadata:write has Draft=false and Send=true.
		iw := reqAs("interact-only", http.MethodGet, "/api/v1/sessions/s1/inspect", "")
		var iInsp service.SessionInspection
		if iw.Code != http.StatusOK || json.Unmarshal(iw.Body.Bytes(), &iInsp) != nil || iInsp.Capabilities.Draft || !iInsp.Capabilities.Send {
			t.Fatalf("interact-only inspect capabilities = %+v, want Draft=false Send=true", iInsp.Capabilities)
		}
		// readonly-override has Draft=false.
		rw := reqAs("readonly-override", http.MethodGet, "/api/v1/sessions/s1/inspect", "")
		var rInsp service.SessionInspection
		if rw.Code != http.StatusOK || json.Unmarshal(rw.Body.Bytes(), &rInsp) != nil || rInsp.Capabilities.Draft {
			t.Fatalf("readonly inspect capabilities = %+v, want Draft=false", rInsp.Capabilities)
		}
	}

	// handleSessionTerminal enforces session:lifecycle for opts.Resume, plan.NeedsTmuxResume, and relay-pty without attach_only.
	{
		origPlan := srv.planSessionTerm
		defer func() { srv.planSessionTerm = origPlan }()

		// 1. opts.Resume=true (?resume=1) rejected for interact-only before WS upgrade.
		srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
			t.Error("planSessionTerm should not be called when ?resume=1 lacks session:lifecycle")
			return service.TerminalPlan{}, nil
		}
		if w := reqAs("interact-only", http.MethodGet, "/api/v1/sessions/s1/terminal?resume=1", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
			t.Fatalf("terminal ?resume=1 as interact-only = %d %s, want 403 %s", w.Code, w.Body.String(), service.ScopeSessionLifecycle)
		}

		// Windows plans directly through the service. Supply real stopped and relay
		// Sessions there, and keep exercising the independent Unix handler gate.
		stopped, err := svc.PlanSessionTerminal(t.Context(), "stopped", service.TerminalOptions{})
		if err != nil || stopped.Mode != "tmux-viewer" || !stopped.NeedsTmuxResume {
			t.Fatalf("expected deferred tmux resume: %+v, %v", stopped, err)
		}
		srv.planSessionTerm = func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error) {
			return stopped, nil
		}
		if w := reqAs("interact-only", http.MethodGet, "/api/v1/sessions/stopped/terminal", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
			t.Fatalf("terminal NeedsTmuxResume as interact-only = %d %s, want 403 %s", w.Code, w.Body.String(), service.ScopeSessionLifecycle)
		}
		if w := reqAs("interact-lifecycle", http.MethodGet, "/api/v1/sessions/stopped/terminal", ""); w.Code == http.StatusForbidden {
			t.Fatalf("terminal NeedsTmuxResume as interact-lifecycle unexpectedly forbidden: %s", w.Body.String())
		}

		// 3. plan.Mode=="relay-pty" without attach_only rejected for interact-remote; allowed with attach_only=1.
		conn := &peerlink.Conn{}
		unregister, err := svc.ActivateRelayPeer("relay", "relay-node", true, conn, wire.Capability{})
		if err != nil {
			t.Fatal(err)
		}
		defer unregister()
		svc.ApplyRelayReport("relay", conn, wire.Report{
			SchemaVersion: wire.SchemaVersion, NodeID: "relay-node",
			Sessions: []wire.Session{{Details: session.Details{ID: "s1", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}}},
		})
		srv.planSessionTerm = func(_ context.Context, id string, opts service.TerminalOptions) (service.TerminalPlan, error) {
			return svc.PlanSessionTerminal(t.Context(), id, opts)
		}
		if w := reqAs("interact-remote", http.MethodGet, "/api/v1/sessions/s1/terminal?host=relay", ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeSessionLifecycle) {
			t.Fatalf("relay-pty without attach_only as interact-remote = %d %s, want 403 %s", w.Code, w.Body.String(), service.ScopeSessionLifecycle)
		}
		if w := reqAs("interact-remote", http.MethodGet, "/api/v1/sessions/s1/terminal?host=relay&attach_only=1", ""); w.Code == http.StatusForbidden {
			t.Fatalf("relay-pty with attach_only=1 as interact-remote unexpectedly forbidden: %s", w.Body.String())
		}
		srv.planSessionTerm = origPlan
	}

	// Explicit host:"local" with remote peer1:: parent/location is rejected by CreateLocationOnHost/ChangeLocationOnHost
	// without contacting or mutating peer1!
	beforePeerCalls := fetchPeerCalls.Load()
	if w := reqAs("location-remote", http.MethodPost, "/api/v1/locations", `{"host":"local","parent":{"instance":"peer1::1","session_id":"$1"},"name":"bad"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("host=local with remote parent = %d %s, want 400", w.Code, w.Body.String())
	}
	if w := reqAs("location-remote", http.MethodPost, "/api/v1/locations/action", `{"host":"local","location":{"instance":"peer1::1","session_id":"$1"},"verb":"rename","value":"x"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("host=local action with remote location = %d %s, want 400", w.Code, w.Body.String())
	}
	if fetchPeerCalls.Load() != beforePeerCalls {
		t.Fatalf("host=local with remote instance contacted peer1 (%d -> %d)", beforePeerCalls, fetchPeerCalls.Load())
	}

	// mux + remote parent.Instance starting with <remoteHost>:: passes owner validation cleanly (both peer1::123 and peer1::tmux::123),
	// while conflicting owner (peer1::rex::123 with mux=tmux) still returns 400.
	for _, parentInst := range []string{"peer1::123", "peer1::tmux::123"} {
		body, _ := json.Marshal(map[string]any{
			"host":   "peer1",
			"mux":    "tmux",
			"parent": map[string]any{"instance": parentInst, "session_id": "$1"},
			"name":   "remote-child",
		})
		w := reqAs("location-remote", http.MethodPost, "/api/v1/locations", string(body))
		if w.Code != http.StatusServiceUnavailable {
			t.Fatalf("POST /api/v1/locations mux=tmux parent=%q = %d %s, want 503 (reached remote routing)", parentInst, w.Code, w.Body.String())
		}
	}
	if w := reqAs("location-remote", http.MethodPost, "/api/v1/locations", `{"host":"peer1","mux":"tmux","parent":{"instance":"peer1::rex::123","session_id":"$1"},"name":"conflict"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "conflicting Location owner") {
		t.Fatalf("conflicting remote mux owner = %d %s, want 400 conflicting Location owner", w.Code, w.Body.String())
	}

	// Invalid host on POST /api/v1/locations and /api/v1/locations/action returns 400.
	for _, badHost := range []string{"bad/host", "bad\\host", "-leading", "has space", "ctrl\nchar"} {
		body, _ := json.Marshal(map[string]any{"host": badHost, "name": "x"})
		if w := reqAs("location-remote", http.MethodPost, "/api/v1/locations", string(body)); w.Code != http.StatusBadRequest {
			t.Errorf("POST /api/v1/locations host=%q = %d, want 400", badHost, w.Code)
		}
		actBody, _ := json.Marshal(map[string]any{"host": badHost, "verb": "rename", "value": "y"})
		if w := reqAs("location-remote", http.MethodPost, "/api/v1/locations/action", string(actBody)); w.Code != http.StatusBadRequest {
			t.Errorf("POST /api/v1/locations/action host=%q = %d, want 400", badHost, w.Code)
		}
	}

	// host="local" on POST /api/v1/locations works for location-only without remote:write.
	w := reqAs("location-only", http.MethodPost, "/api/v1/locations", `{"host":"local","name":"local-explicit"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/locations host=local = %d %s", w.Code, w.Body.String())
	}
	beforeCreated := len(fm.created)
	// Remote host with remote:write routes through CreateLocationOnHost and returns 503 when peer1 is unreachable without mutating local mux.
	w = reqAs("location-remote", http.MethodPost, "/api/v1/locations", `{"host":"peer1","name":"remote-placeholder"}`)
	if w.Code != http.StatusServiceUnavailable || len(fm.created) != beforeCreated {
		t.Fatalf("remote location with remote:write = %d created=%d->%d body=%s", w.Code, beforeCreated, len(fm.created), w.Body.String())
	}
}

func TestServePasswordAndOIDCCookieScopesAndContextPropagation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	var (
		mu       sync.Mutex
		seenCaps []service.Capabilities
	)
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "https://ax.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	cookies := NewSessionCookies(bytes.Repeat([]byte{0x55}, 32), proxy, time.Hour)

	// 1. Password user scopes survive cookie issuance, POST /api/v1/auth, and intersection with server scopes.
	opHash, err := HashPassword("op-secret-123")
	if err != nil {
		t.Fatal(err)
	}
	pwAuth, err := NewPasswordAuthenticator([]PasswordUser{
		{Username: "operator", PasswordHash: opHash, Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeLocationWrite}},
	}, cookies)
	if err != nil {
		t.Fatal(err)
	}
	// Server only allows read + metadata:write, so intersection drops location:write!
	srv, err := New(Options{
		Service: svc,
		Auth:    pwAuth,
		Cookies: cookies,
		Proxy:   proxy,
		Scopes:  []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeSessionInteract},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Verify requireAuth attaches effective Capabilities to request context.
	srv.mux.HandleFunc("GET /api/v1/_test_caps", srv.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		caps, ok := service.CapabilitiesFromContext(r.Context())
		if !ok {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		seenCaps = append(seenCaps, caps)
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"scopes": caps.Scopes()})
	}))

	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"method":"password","username":"operator","password":"op-secret-123"}`))
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("password login = %d %s", loginRec.Code, loginRec.Body.String())
	}
	var authResp struct {
		OK       bool     `json:"ok"`
		ReadOnly bool     `json:"read_only"`
		Scopes   []string `json:"scopes"`
		Identity Identity `json:"identity"`
	}
	if err := json.Unmarshal(loginRec.Body.Bytes(), &authResp); err != nil {
		t.Fatal(err)
	}
	wantEffective := []string{service.ScopeRead, service.ScopeMetadataWrite}
	if !authResp.OK || authResp.ReadOnly || !slices.Equal(authResp.Scopes, wantEffective) {
		t.Fatalf("auth response = %+v, want scopes %v", authResp, wantEffective)
	}
	cookie := loginRec.Result().Cookies()[0]

	// Cookie encodes user scopes cleanly for SessionCookies.Authenticate as well.
	cookieReq := httptest.NewRequest(http.MethodGet, "/api/v1/_test_caps", nil)
	cookieReq.AddCookie(cookie)
	idFromCookie, ok := cookies.Authenticate(cookieReq)
	if !ok || !slices.Equal(idFromCookie.Scopes, []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeLocationWrite}) {
		t.Fatalf("cookie identity scopes = %+v ok=%v", idFromCookie.Scopes, ok)
	}

	capRec := httptest.NewRecorder()
	srv.ServeHTTP(capRec, cookieReq)
	if capRec.Code != http.StatusOK || len(seenCaps) != 1 || !slices.Equal(seenCaps[0].Scopes(), wantEffective) {
		t.Fatalf("context caps = %d %v, want %v", capRec.Code, seenCaps, wantEffective)
	}

	// Location write was dropped by intersection -> 403.
	locReq := httptest.NewRequest(http.MethodPost, "/api/v1/locations", strings.NewReader(`{"name":"blocked"}`))
	locReq.AddCookie(cookie)
	locRec := httptest.NewRecorder()
	srv.ServeHTTP(locRec, locReq)
	if locRec.Code != http.StatusForbidden {
		t.Fatalf("intersected location write = %d, want 403", locRec.Code)
	}

	// 2. OIDC UserScopes preserved through callback -> cookie -> Authenticate.
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwksBody := testRSAJWKSJSON(&priv.PublicKey, "k1")
	var capturedChallenge, capturedNonce string
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://idp.example.com/v2.0/.well-known/openid-configuration":
				body := `{"issuer":"https://idp.example.com/v2.0","authorization_endpoint":"https://idp.example.com/oauth2/authorize","token_endpoint":"https://idp.example.com/oauth2/token","jwks_uri":"https://idp.example.com/discovery/keys"}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			case "https://idp.example.com/discovery/keys":
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(jwksBody)), Header: make(http.Header)}, nil
			case "https://idp.example.com/oauth2/token":
				raw, _ := io.ReadAll(req.Body)
				vals, _ := url.ParseQuery(string(raw))
				sum := sha256.Sum256([]byte(vals.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(sum[:]) != capturedChallenge {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
				}
				idTok := makeSignedTestJWT(t, priv, "k1", map[string]any{
					"iss":   "https://idp.example.com/v2.0",
					"sub":   "oidc-sub-1",
					"aud":   "ax-client",
					"nonce": capturedNonce,
					"email": "editor@example.com",
					"exp":   time.Now().Add(time.Hour).Unix(),
				})
				respBody, _ := json.Marshal(map[string]any{"access_token": "tok", "id_token": idTok})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(respBody)), Header: make(http.Header)}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			}
		}),
	}
	oidcAuth, err := NewOIDCAuthenticator(OIDCConfig{
		IssuerURL:    "https://idp.example.com/v2.0",
		ClientID:     "ax-client",
		ClientSecret: "secret",
		AllowedUsers: []string{"editor@example.com"},
		UserScopes:   map[string][]string{"editor@example.com": {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}},
		Proxy:        proxy,
		Cookies:      cookies,
		HTTPClient:   mockClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	oidcSrv, err := New(Options{Service: svc, Auth: oidcAuth, Cookies: cookies, Proxy: proxy, OIDC: oidcAuth})
	if err != nil {
		t.Fatal(err)
	}
	startReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/sso/login", nil)
	startReq.RemoteAddr = "127.0.0.1:4444"
	startReq.Header.Set("X-Forwarded-Proto", "https")
	startRec := httptest.NewRecorder()
	oidcSrv.ServeHTTP(startRec, startReq)
	locURL, _ := url.Parse(startRec.Header().Get("Location"))
	capturedChallenge = locURL.Query().Get("code_challenge")
	capturedNonce = locURL.Query().Get("nonce")
	stateCookie := startRec.Result().Cookies()[0]

	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback?code=ok&state="+url.QueryEscape(locURL.Query().Get("state")), nil)
	cbReq.RemoteAddr = "127.0.0.1:4444"
	cbReq.Header.Set("X-Forwarded-Proto", "https")
	cbReq.AddCookie(stateCookie)
	cbRec := httptest.NewRecorder()
	oidcSrv.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther {
		t.Fatalf("OIDC callback = %d %s", cbRec.Code, cbRec.Body.String())
	}
	var oidcSessCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == authCookieName {
			oidcSessCookie = c
		}
	}
	if oidcSessCookie == nil {
		t.Fatal("missing OIDC session cookie")
	}
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hReq.AddCookie(oidcSessCookie)
	hRec := httptest.NewRecorder()
	oidcSrv.ServeHTTP(hRec, hReq)
	var oidcHealth struct {
		Authenticated bool     `json:"authenticated"`
		Scopes        []string `json:"scopes"`
	}
	if err := json.Unmarshal(hRec.Body.Bytes(), &oidcHealth); err != nil || !oidcHealth.Authenticated ||
		!slices.Equal(oidcHealth.Scopes, []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}) {
		t.Fatalf("OIDC scoped health = %+v (body=%s)", oidcHealth, hRec.Body.String())
	}
}

type dynamicScopeAuth struct {
	mu     sync.RWMutex
	scopes map[string][]string
}

func (a *dynamicScopeAuth) Methods() []AuthMethod {
	return []AuthMethod{{Type: "header", Label: "Dynamic"}}
}

func (a *dynamicScopeAuth) Authenticate(r *http.Request) (Identity, bool) {
	u := strings.TrimSpace(r.Header.Get("X-User"))
	if u == "" {
		return Identity{}, false
	}
	a.mu.RLock()
	sc := slices.Clone(a.scopes[u])
	a.mu.RUnlock()
	return Identity{Subject: u, Provider: "header", Scopes: sc}, true
}

func (a *dynamicScopeAuth) Login(http.ResponseWriter, *http.Request, AuthCredentials) (Identity, error) {
	return Identity{}, ErrUnsupportedAuthMethod
}
func (a *dynamicScopeAuth) Logout(http.ResponseWriter, *http.Request) error { return nil }
func (a *dynamicScopeAuth) HandleQueryLogin(http.ResponseWriter, *http.Request) bool {
	return false
}

func TestAXQLHTTPScopedCompletionsAndDowngradedConfirmRejection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()

	auth := &dynamicScopeAuth{
		scopes: map[string][]string{
			"meta-batch":   {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite},
			"place-batch":  {service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeBatchWrite},
			"create-batch": {service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite},
			"meta-nobatch": {service.ScopeRead, service.ScopeMetadataWrite},
			"downgrader":   policy.AllScopes(),
		},
	}

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			cfg.AutoStores = new(false)
			return cfg, nil
		},
		Mux:       mux.New("none"),
		LocalOnly: true,
		IndexSessions: func(config.Config) []session.Session {
			m := meta.Load("http-meta-1")
			return []session.Session{{
				Details: session.Details{ID: "http-meta-1", Harness: "claude", Dir: workDir, Title: "Meta Target", Name: m.Name, Group: m.Group, Labels: m.Labels},
				Format:  "claude",
			}}
		},
	})
	srv, err := New(Options{Service: svc, Auth: auth})
	if err != nil {
		t.Fatal(err)
	}

	completeAt := func(user, query string, cursor *int) axql.CompletionResult {
		t.Helper()
		payload := map[string]any{"query": query}
		if cursor != nil {
			payload["cursor"] = *cursor
		}
		raw, _ := json.Marshal(payload)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742/api/v1/query/complete", bytes.NewReader(raw))
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("complete(%s, %q, %v) = %d %s", user, query, cursor, w.Code, w.Body.String())
		}
		var res axql.CompletionResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	complete := func(user, query string) axql.CompletionResult {
		t.Helper()
		return completeAt(user, query, nil)
	}
	labels := func(res axql.CompletionResult) []string {
		out := make([]string, len(res.Candidates))
		for i, c := range res.Candidates {
			out[i] = c.Label
		}
		return out
	}

	midJoinCursor := len("SELECT a.last")
	for _, tc := range []struct {
		query  string
		cursor *int
		want   string
	}{
		{query: "SELECT * FROM m", want: "messages"},
		{query: "SELECT * FROM session_a", want: "session_activity"},
		{query: "SELECT * FROM messages WHERE con", want: "content"},
		{query: "SELECT messages.con", want: "content"},
		{query: "SELECT * FROM session_activity WHERE last", want: "last_user_message"},
		{query: "SELECT session_activity.last_user", want: "last_user_message"},
		{query: "SELECT * FROM sessions s JOIN m", want: "messages"},
		{query: "SELECT * FROM sessions s JOIN session_a", want: "session_activity"},
		{query: "SELECT a.last FROM sessions s JOIN session_activity a ON s.id = a.id", cursor: &midJoinCursor, want: "last_user_message"},
		{query: "SELECT * FROM sessions s JOIN session_activity a ON s.id = a.id WHERE a.last", want: "last_user_message"},
	} {
		if slices.Contains(labels(completeAt("meta-batch", tc.query, tc.cursor)), tc.want) {
			t.Errorf("completion for %q (cursor=%v) leaked %q without transcript:read", tc.query, tc.cursor, tc.want)
		}
		if !slices.Contains(labels(completeAt("downgrader", tc.query, tc.cursor)), tc.want) {
			t.Errorf("completion for %q (cursor=%v) missing %q with transcript:read", tc.query, tc.cursor, tc.want)
		}
	}

	// 1. meta-batch: sees SELECT+UPDATE (no CREATE), sees status/name/group/labels/archived in SET (no location).
	stmtMeta := labels(complete("meta-batch", ""))
	if !slices.Contains(stmtMeta, "UPDATE") || slices.Contains(stmtMeta, "CREATE") {
		t.Fatalf("meta-batch statement completions = %v", stmtMeta)
	}
	if c := labels(complete("meta-batch", "CREATE ")); len(c) != 0 {
		t.Fatalf("meta-batch CREATE completion leaked: %v", c)
	}
	setMeta := labels(complete("meta-batch", "UPDATE sessions SET "))
	if !slices.Contains(setMeta, "name") || !slices.Contains(setMeta, "status") || slices.Contains(setMeta, "location") {
		t.Fatalf("meta-batch SET completions = %v", setMeta)
	}

	// 2. place-batch: sees SELECT+UPDATE (no CREATE), sees ONLY location in SET (no metadata/status), empty set_value.
	stmtPlace := labels(complete("place-batch", ""))
	if !slices.Contains(stmtPlace, "UPDATE") || slices.Contains(stmtPlace, "CREATE") {
		t.Fatalf("place-batch statement completions = %v", stmtPlace)
	}
	setPlace := labels(complete("place-batch", "UPDATE sessions SET "))
	if !slices.Equal(setPlace, []string{"location"}) {
		t.Fatalf("place-batch SET completions = %v, want [location]", setPlace)
	}
	if vals := labels(complete("place-batch", "UPDATE sessions SET status = ")); len(vals) != 0 {
		t.Fatalf("place-batch set_value leaked: %v", vals)
	}

	// 3. create-batch: sees CREATE+SELECT (no UPDATE), sees LOCATION after CREATE, hides UPDATE/SET/set_field.
	stmtCreate := labels(complete("create-batch", ""))
	if !slices.Contains(stmtCreate, "CREATE") || slices.Contains(stmtCreate, "UPDATE") {
		t.Fatalf("create-batch statement completions = %v", stmtCreate)
	}
	if c := labels(complete("create-batch", "CREATE ")); !slices.Equal(c, []string{"LOCATION"}) {
		t.Fatalf("create-batch CREATE completions = %v, want [LOCATION]", c)
	}
	if c := labels(complete("create-batch", "UPDATE sessions ")); slices.Contains(c, "SET") {
		t.Fatalf("create-batch leaked SET: %v", c)
	}
	if c := labels(complete("create-batch", "UPDATE sessions SET ")); len(c) != 0 {
		t.Fatalf("create-batch leaked SET fields: %v", c)
	}

	// 4. meta-nobatch: both read forms, no write completions.
	stmtNoBatch := labels(complete("meta-nobatch", ""))
	if !slices.Equal(stmtNoBatch, []string{"SELECT", "WITH"}) {
		t.Fatalf("meta-nobatch statement completions = %v, want [SELECT WITH]", stmtNoBatch)
	}

	// 5. Confirmation token bound to sorted scopes: mint under full scopes, downgrade scopes (still keeping
	// metadata:write+batch:write), and verify replay fails with 409 axql_stale_confirm!
	postQuery := func(user string, req service.AXQLRequest) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(req)
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742/api/v1/query", bytes.NewReader(raw))
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	const metaSQL = "UPDATE sessions SET name = 'ScopedName' WHERE id = 'http-meta-1'"
	pw := postQuery("downgrader", service.AXQLRequest{Query: metaSQL, LocalOnly: true})
	var prev service.AXQLResponse
	if pw.Code != http.StatusOK || json.Unmarshal(pw.Body.Bytes(), &prev) != nil || prev.Confirm == "" {
		t.Fatalf("preview failed: %d %s", pw.Code, pw.Body.String())
	}

	// Downgrade user scopes (removing location:write while keeping metadata:write + batch:write).
	auth.mu.Lock()
	auth.scopes["downgrader"] = []string{service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite}
	auth.mu.Unlock()

	cw := postQuery("downgrader", service.AXQLRequest{Query: metaSQL, LocalOnly: true, Confirm: prev.Confirm})
	if cw.Code != http.StatusConflict {
		t.Fatalf("downgraded confirm = %d %s, want 409", cw.Code, cw.Body.String())
	}
	if meta.Load("http-meta-1").Name != "" {
		t.Fatal("downgraded confirm mutated metadata")
	}

	// Fresh preview + confirm under the downgraded scope succeeds cleanly.
	pw2 := postQuery("downgrader", service.AXQLRequest{Query: metaSQL, LocalOnly: true})
	var prev2 service.AXQLResponse
	if pw2.Code != http.StatusOK || json.Unmarshal(pw2.Body.Bytes(), &prev2) != nil || prev2.Confirm == "" {
		t.Fatalf("fresh preview failed: %d %s", pw2.Code, pw2.Body.String())
	}
	cw2 := postQuery("downgrader", service.AXQLRequest{Query: metaSQL, LocalOnly: true, Confirm: prev2.Confirm})
	var app2 service.AXQLResponse
	if cw2.Code != http.StatusOK || json.Unmarshal(cw2.Body.Bytes(), &app2) != nil || app2.Applied != 1 {
		t.Fatalf("fresh confirm failed: %d %s", cw2.Code, cw2.Body.String())
	}
	if meta.Load("http-meta-1").Name != "ScopedName" {
		t.Fatalf("expected metadata persisted, got %+v", meta.Load("http-meta-1"))
	}
	// Cleanup check: ensure no stray files created outside temp dir.
	if _, err := os.Stat(filepath.Join(workDir, "unexpected")); !os.IsNotExist(err) {
		t.Fatalf("unexpected file in workDir")
	}
}

func TestAXQLHTTPScopedCompletionsRemoteLocalOnlyAndSchemaError(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	auth := &dynamicScopeAuth{
		scopes: map[string][]string{
			"meta-batch":          {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite},
			"meta-batch-remote":   {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeBatchWrite, service.ScopeRemoteWrite},
			"place-batch":         {service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeBatchWrite},
			"place-batch-remote":  {service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeBatchWrite, service.ScopeRemoteWrite},
			"create-batch":        {service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite},
			"create-batch-remote": {service.ScopeRead, service.ScopeLocationWrite, service.ScopeBatchWrite, service.ScopeRemoteWrite},
			"all-scopes":          policy.AllScopes(),
		},
	}

	makeSrv := func(localOnly bool) *Server {
		t.Helper()
		svc := service.New(service.Options{
			LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
			Mux:           mux.New("none"),
			LocalOnly:     localOnly,
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		srv, err := New(Options{Service: svc, Auth: auth})
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}

	complete := func(srv *Server, user, query string) []string {
		t.Helper()
		raw, _ := json.Marshal(map[string]string{"query": query})
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742/api/v1/query/complete", bytes.NewReader(raw))
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("complete(%s, %q) = %d %s", user, query, w.Code, w.Body.String())
		}
		var res axql.CompletionResult
		if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(res.Candidates))
		for i, c := range res.Candidates {
			out[i] = c.Label
		}
		return out
	}

	// 1. Non-local-only server: ON keyword gated on BOTH remote:write AND authorization for that write kind.
	remoteSrv := makeSrv(false)
	if c := complete(remoteSrv, "create-batch-remote", "CREATE LOCATION 'ws' "); !slices.Contains(c, "ON") {
		t.Fatalf("create-batch-remote CREATE ON missing: %v", c)
	}
	if c := complete(remoteSrv, "create-batch", "CREATE LOCATION 'ws' "); slices.Contains(c, "ON") {
		t.Fatalf("create-batch without remote:write leaked ON: %v", c)
	}
	if c := complete(remoteSrv, "meta-batch-remote", "CREATE LOCATION 'ws' "); len(c) != 0 {
		t.Fatalf("meta-batch-remote leaked CREATE clause completions: %v", c)
	}
	if c := complete(remoteSrv, "place-batch-remote", "CREATE LOCATION 'ws' "); len(c) != 0 {
		t.Fatalf("place-batch-remote leaked CREATE clause completions: %v", c)
	}

	if c := complete(remoteSrv, "place-batch-remote", "UPDATE sessions SET location = 'ws' "); !slices.Contains(c, "ON") || !slices.Contains(c, "WHERE") {
		t.Fatalf("place-batch-remote SET location missing ON/WHERE: %v", c)
	}
	if c := complete(remoteSrv, "place-batch", "UPDATE sessions SET location = 'ws' "); slices.Contains(c, "ON") || !slices.Contains(c, "WHERE") {
		t.Fatalf("place-batch without remote:write leaked ON or dropped WHERE: %v", c)
	}
	if c := complete(remoteSrv, "meta-batch-remote", "UPDATE sessions SET name = 'a' "); !slices.Contains(c, "ON") || !slices.Contains(c, "WHERE") {
		t.Fatalf("meta-batch-remote SET name missing ON/WHERE: %v", c)
	}
	if c := complete(remoteSrv, "meta-batch", "UPDATE sessions SET name = 'a' "); slices.Contains(c, "ON") || !slices.Contains(c, "WHERE") {
		t.Fatalf("meta-batch without remote:write leaked ON or dropped WHERE: %v", c)
	}

	// Cross-kind UPDATE clause suppression: never leak =/ON/WHERE/ORDER BY/LIMIT for unauthorized SET target.
	for _, q := range []string{
		"UPDATE sessions SET location ",
		"UPDATE sessions SET location = 'ws' ",
		"UPDATE sessions SET location = 'ws' WHERE ",
		"UPDATE sessions SET location = 'ws' ORDER BY ",
		"UPDATE sessions SET location = 'ws'\n",
		"SELECT id FROM sessions; UPDATE sessions SET location = 'ws' ",
	} {
		if c := complete(remoteSrv, "meta-batch-remote", q); len(c) != 0 {
			t.Errorf("meta-batch-remote leaked candidates on %q: %v", q, c)
		}
	}
	for _, q := range []string{
		"UPDATE sessions SET name ",
		"UPDATE sessions SET name = 'a' ",
		"UPDATE sessions SET name = 'a' WHERE ",
		"UPDATE sessions SET status = 'archived' ",
		"UPDATE sessions SET group = 'g' ",
		"UPDATE sessions SET labels = 'k=v' ",
		"UPDATE sessions SET archived = TRUE ",
		"SELECT id FROM sessions; UPDATE sessions SET name = 'a' ",
	} {
		if c := complete(remoteSrv, "place-batch-remote", q); len(c) != 0 {
			t.Errorf("place-batch-remote leaked candidates on %q: %v", q, c)
		}
	}
	for _, q := range []string{
		"UPDATE ",
		"UPDATE sessions ",
		"UPDATE sessions SET ",
		"UPDATE sessions SET name = 'a' ",
		"UPDATE sessions SET location = 'ws' ",
	} {
		if c := complete(remoteSrv, "create-batch-remote", q); len(c) != 0 {
			t.Errorf("create-batch-remote leaked candidates on %q: %v", q, c)
		}
	}

	// Authorized UPDATE with WHERE mentioning other field name still completes WHERE expressions,
	// and a trailing SELECT after a disallowed statement still completes SELECT.
	if c := complete(remoteSrv, "meta-batch", "UPDATE sessions SET name = 'a' WHERE location = 'work' "); !slices.Contains(c, "AND") {
		t.Fatalf("meta-batch WHERE mentioning location lost operators: %v", c)
	}
	if c := complete(remoteSrv, "place-batch", "UPDATE sessions SET location = 'ws' WHERE status = 'stopped' "); !slices.Contains(c, "AND") {
		t.Fatalf("place-batch WHERE mentioning status lost operators: %v", c)
	}
	if c := complete(remoteSrv, "meta-batch", "CREATE LOCATION 'ws'; SELECT id FROM "); !slices.Contains(c, "sessions") {
		t.Fatalf("SELECT after CREATE lost entity completions: %v", c)
	}

	// 2. Local-only server suppresses ON even for callers with remote:write + all scopes.
	localSrv := makeSrv(true)
	for _, q := range []string{
		"CREATE LOCATION 'ws' ",
		"UPDATE sessions SET location = 'ws' ",
		"UPDATE sessions SET name = 'a' ",
	} {
		if c := complete(localSrv, "all-scopes", q); slices.Contains(c, "ON") {
			t.Errorf("local-only server leaked ON on %q: %v", q, c)
		}
	}

	// 3. handleAXQLSchema propagates LocalConfig errors as HTTP 500 instead of silently returning defaults.
	brokenSvc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Config{}, errors.New("corrupt config.toml") },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	brokenSrv, err := New(Options{Service: brokenSvc, Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	sReq := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7742/api/v1/query/schema", nil)
	sReq.Header.Set("X-User", "all-scopes")
	sRec := httptest.NewRecorder()
	brokenSrv.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusInternalServerError {
		t.Fatalf("GET /api/v1/query/schema with LoadConfig error = %d %s, want 500", sRec.Code, sRec.Body.String())
	}
}

func TestAXQLHTTPCompletionStatementInspectorAndFiltering(t *testing.T) {
	// Transcript candidate classification covers both messages and session_activity,
	// while never misclassifying session_locations or other non-transcript tables/views.
	for _, ent := range []string{"messages", "MESSAGES", "session_activity", "SESSION_ACTIVITY"} {
		if !axql.IsTranscriptEntity(ent) {
			t.Errorf("axql.IsTranscriptEntity(%q) = false, want true", ent)
		}
		if !isTranscriptCompletionCandidate("sessions", axql.CompletionCandidate{Kind: axql.CompEntity, Label: ent}) {
			t.Errorf("CompEntity %q should be classified as transcript", ent)
		}
		if !isTranscriptCompletionCandidate("sessions", axql.CompletionCandidate{Kind: axql.CompField, Label: ent + ".col"}) {
			t.Errorf("qualified CompField %q.col should be classified as transcript", ent)
		}
	}
	for _, ent := range []string{"sessions", "locations", "hosts", "session_locations", "location_occupancy", "host_summary"} {
		if axql.IsTranscriptEntity(ent) {
			t.Errorf("axql.IsTranscriptEntity(%q) = true, want false", ent)
		}
		if isTranscriptCompletionCandidate("sessions", axql.CompletionCandidate{Kind: axql.CompEntity, Label: ent}) {
			t.Errorf("CompEntity %q should not be classified as transcript", ent)
		}
	}

	// Direct filterAXQLCompletion checks backed by axql.InspectCompletionScope:
	candLabels := func(res axql.CompletionResult) []string {
		out := make([]string, len(res.Candidates))
		for i, c := range res.Candidates {
			out[i] = c.Label
		}
		return out
	}
	mustCaps := func(scopes ...string) service.Capabilities {
		t.Helper()
		caps, err := service.CapabilitiesFromScopes(scopes, false)
		if err != nil {
			t.Fatalf("CapabilitiesFromScopes(%v): %v", scopes, err)
		}
		return caps
	}
	readOnlyCaps := mustCaps(service.ScopeRead)
	transcriptCaps := mustCaps(service.ScopeRead, service.ScopeTranscriptRead)
	allWriteCaps := mustCaps(
		service.ScopeRead, service.ScopeBatchWrite, service.ScopeLocationWrite,
		service.ScopeSessionLifecycle, service.ScopeMetadataWrite, service.ScopeRemoteWrite,
	)

	// 1. SELECT ... JOIN ... ON must NEVER be stripped for read-only or local-only callers.
	joinQuery := "SELECT * FROM sessions s JOIN locations l "
	joinRes := filterAXQLCompletion(axql.CompletionResult{
		Entity:  axql.EntitySessions,
		Replace: axql.Span{Start: len(joinQuery), End: len(joinQuery)},
		Context: "join_clause",
		Candidates: []axql.CompletionCandidate{
			{Kind: axql.CompKeyword, Label: "ON", InsertText: "ON"},
			{Kind: axql.CompKeyword, Label: "WHERE", InsertText: "WHERE"},
		},
	}, joinQuery, len(joinQuery), readOnlyCaps, true)
	if got := candLabels(joinRes); !slices.Equal(got, []string{"ON", "WHERE"}) {
		t.Fatalf("SELECT JOIN ON filtered unexpectedly for read-only local-only caller: %v", got)
	}

	// 2. Remote CREATE/UPDATE ON stays gated when localOnly or lacking remote:write.
	for _, q := range []string{"CREATE LOCATION 'ws' ", "UPDATE sessions SET location = 'ws' "} {
		rawRes := axql.CompletionResult{
			Entity:  axql.EntitySessions,
			Replace: axql.Span{Start: len(q), End: len(q)},
			Context: "after_set_value",
			Candidates: []axql.CompletionCandidate{
				{Kind: axql.CompKeyword, Label: "ON", InsertText: "ON"},
				{Kind: axql.CompKeyword, Label: "WHERE", InsertText: "WHERE"},
			},
		}
		if got := candLabels(filterAXQLCompletion(rawRes, q, len(q), allWriteCaps, true)); slices.Contains(got, "ON") {
			t.Errorf("local-only %q leaked ON: %v", q, got)
		}
		if got := candLabels(filterAXQLCompletion(rawRes, q, len(q), allWriteCaps, false)); !slices.Contains(got, "ON") {
			t.Errorf("remote-capable %q lost ON: %v", q, got)
		}
	}

	// 3. Entity lists in FROM, JOIN, and after ';' hide messages+session_activity without transcript:read
	// while keeping all 6 non-transcript relational tables/views.
	allEight := []axql.CompletionCandidate{
		{Kind: axql.CompEntity, Label: "sessions", InsertText: "sessions"},
		{Kind: axql.CompEntity, Label: "locations", InsertText: "locations"},
		{Kind: axql.CompEntity, Label: "hosts", InsertText: "hosts"},
		{Kind: axql.CompEntity, Label: "messages", InsertText: "messages"},
		{Kind: axql.CompEntity, Label: "session_locations", InsertText: "session_locations"},
		{Kind: axql.CompEntity, Label: "session_activity", InsertText: "session_activity"},
		{Kind: axql.CompEntity, Label: "location_occupancy", InsertText: "location_occupancy"},
		{Kind: axql.CompEntity, Label: "host_summary", InsertText: "host_summary"},
	}
	wantSix := []string{"sessions", "locations", "hosts", "session_locations", "location_occupancy", "host_summary"}
	for _, q := range []string{
		"SELECT * FROM ",
		"SELECT * FROM sessions s JOIN ",
		"SELECT * FROM messages; SELECT * FROM ",
	} {
		rawRes := axql.CompletionResult{
			Entity:     axql.EntitySessions,
			Replace:    axql.Span{Start: len(q), End: len(q)},
			Context:    "entity",
			Candidates: slices.Clone(allEight),
		}
		if got := candLabels(filterAXQLCompletion(rawRes, q, len(q), readOnlyCaps, false)); !slices.Equal(got, wantSix) {
			t.Errorf("without transcript:read, %q candidates = %v, want %v", q, got, wantSix)
		}
		rawRes.Candidates = slices.Clone(allEight)
		if got := candLabels(filterAXQLCompletion(rawRes, q, len(q), transcriptCaps, false)); len(got) != 8 {
			t.Errorf("with transcript:read, %q candidates = %v, want all 8", q, got)
		}
	}

	// 4. Mid-query completion referencing joined session_activity suppresses all candidates without transcript:read.
	midQ := "SELECT a.last FROM sessions s LEFT JOIN session_activity a ON s.id = a.id"
	midRaw := axql.CompletionResult{
		Entity:  axql.EntitySessions,
		Replace: axql.Span{Start: len("SELECT a."), End: len("SELECT a.last")},
		Context: "field",
		Candidates: []axql.CompletionCandidate{
			{Kind: axql.CompField, Label: "last_user_message", InsertText: "last_user_message"},
		},
	}
	if got := candLabels(filterAXQLCompletion(midRaw, midQ, len("SELECT a.last"), readOnlyCaps, false)); len(got) != 0 {
		t.Fatalf("mid-query session_activity join leaked without transcript:read: %v", got)
	}
	midRaw.Candidates = []axql.CompletionCandidate{{Kind: axql.CompField, Label: "last_user_message", InsertText: "last_user_message"}}
	if got := candLabels(filterAXQLCompletion(midRaw, midQ, len("SELECT a.last"), transcriptCaps, false)); !slices.Equal(got, []string{"last_user_message"}) {
		t.Fatalf("mid-query session_activity join lost candidate with transcript:read: %v", got)
	}
}

func TestInspectDraftForRemoteMetadataScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header: "X-User",
		UserScopes: map[string][]string{
			"meta-only":   {service.ScopeRead, service.ScopeMetadataWrite},
			"meta-remote": {service.ScopeRead, service.ScopeMetadataWrite, service.ScopeRemoteWrite},
		},
		Proxy: proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", Hosts: []config.Host{{Name: "peer1", Transport: "ssh peer1"}}}, nil
		},
		Mux: mux.New("none"),
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "peer1-node",
				Sessions: []wire.Session{{
					Details: session.Details{ID: "rs1", Harness: "claude"},
					Runtime: state.Runtime{State: state.Live},
				}},
			}, nil
		},
	})
	srv, err := New(Options{Service: svc, Auth: hdrAuth, Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}
	inspectAs := func(user string) service.SessionInspection {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7742/api/v1/sessions/rs1/inspect?host=peer1", nil)
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		var out service.SessionInspection
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &out) != nil {
			t.Fatalf("remote inspect as %s = %d %s", user, w.Code, w.Body.String())
		}
		return out
	}
	if got := inspectAs("meta-only"); got.Capabilities.Draft {
		t.Fatalf("remote inspect without remote:write advertised Draft=true: %+v", got.Capabilities)
	}
	if got := inspectAs("meta-remote"); !got.Capabilities.Draft || got.Capabilities.Send {
		t.Fatalf("remote inspect as meta-remote = %+v, want Draft=true Send=false", got.Capabilities)
	}
}

type serveWindowRestorerMux struct {
	serveRestoreMux
	windowsRestored int
}

func (m *serveWindowRestorerMux) RestoreWindow(mux.Location, mux.AgentPlacement, bool) error {
	m.windowsRestored++
	return nil
}

func TestServeRestoreExecuteScopeClamping(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	repo := t.TempDir()
	scope := "tmux:/tmp/serve-restore-clamp.sock"
	now := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC)

	oldWin := mux.Location{Instance: "100:1700000100", SessionID: "$0", Session: "work", WindowID: "@1", Window: "missing"}
	oldInv := mux.Inventory{Scope: scope, Complete: true, Windows: map[string]mux.LocationRecord{}}
	oldInv.RecordPaneBinding(mux.Pane{Location: oldWin, WindowIndex: 1, PaneIndex: 0, ID: "%1", Cwd: repo}, "sess-miss", "claude", true, now)
	if _, err := mux.RememberLocations(oldInv); err != nil {
		t.Fatal(err)
	}

	// Current inventory is a new tmux instance with no matching window for oldWin,
	// so restoring sess-miss requires create_missing=true (new_window).
	otherWin := mux.Location{Instance: "200:1700000500", SessionID: "$9", Session: "other", WindowID: "@9", Window: "shell"}
	sm := &serveWindowRestorerMux{
		serveRestoreMux: serveRestoreMux{
			inv: mux.Inventory{
				Scope:    scope,
				Complete: true,
				Windows:  map[string]mux.LocationRecord{otherWin.Key(): {Location: otherWin, WindowIndex: 1, Dirs: []string{t.TempDir()}}},
			},
		},
	}
	cfg := config.Config{
		Mux: "tmux",
		Harnesses: []config.Harness{{
			Name:       "claude",
			Format:     "claude",
			ResumeArgv: []string{"claude", "--resume", "{id}"},
		}},
	}
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        sm,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-miss", Harness: "claude", Dir: repo, Title: "Missing win"}}}
		},
	})
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header: "X-User",
		UserScopes: map[string][]string{
			"lifecycle-only": {service.ScopeRead, service.ScopeSessionLifecycle},
			"life-loc":       {service.ScopeRead, service.ScopeSessionLifecycle, service.ScopeLocationWrite},
		},
		Proxy: proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Service: svc, Auth: hdrAuth, Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}

	post := func(user, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:7742/api/v1/restore", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("Origin", "http://127.0.0.1:7742")
		r.Header.Set("X-User", user)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// Default body {} from lifecycle-only clamps create_missing=false -> 200 with 0 restored and NO window created.
	w := post("lifecycle-only", `{"stagger_ms":-1}`)
	var res service.RestoreResult
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil {
		t.Fatalf("clamped restore = %d %s", w.Code, w.Body.String())
	}
	if res.Restored != 0 || sm.windowsRestored != 0 {
		t.Fatalf("clamped restore created missing window without location:write: res=%+v windowsRestored=%d", res, sm.windowsRestored)
	}

	// Explicit create_missing=true from lifecycle-only -> 403 location:write.
	if w := post("lifecycle-only", `{"create_missing":true,"stagger_ms":-1}`); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), service.ScopeLocationWrite) {
		t.Fatalf("explicit create_missing without location:write = %d %s, want 403", w.Code, w.Body.String())
	}

	// Caller with BOTH session:lifecycle and location:write restores the missing window cleanly.
	w = post("life-loc", `{"stagger_ms":-1}`)
	res = service.RestoreResult{}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || res.Restored != 1 || sm.windowsRestored != 1 {
		t.Fatalf("life-loc restore = %d res=%+v windowsRestored=%d body=%s", w.Code, res, sm.windowsRestored, w.Body.String())
	}
}
