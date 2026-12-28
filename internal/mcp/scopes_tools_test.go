package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestMCPScopeValidationAndDynamicToolListing(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	if _, err := New(Options{Service: svc, Scopes: []string{"invalid:scope"}}); err == nil {
		t.Fatal("expected invalid scopes error")
	}
	if _, err := New(Options{Service: svc, ReadOnly: true, Scopes: []string{"invalid:scope"}}); err == nil {
		t.Fatal("expected invalid scopes error even with ReadOnly=true")
	}

	all := service.AllCapabilities()
	roOverride, err := New(Options{Service: svc, ReadOnly: true, Capabilities: &all})
	if err != nil {
		t.Fatal(err)
	}
	if !roOverride.Capabilities().ReadOnly() {
		t.Fatalf("ReadOnly must override Capabilities, got %v", roOverride.Capabilities().Scopes())
	}

	toolNames := func(opts Options) []string {
		opts.Service = svc
		srv, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		defs := srv.tools()
		names := make([]string, len(defs))
		for i, d := range defs {
			names[i] = d.Name
		}
		return names
	}

	readTools := []string{
		"ax_list_sessions", "ax_query_schema", "ax_query", "ax_search_transcripts",
		"ax_inspect_session", "ax_read_turns", "ax_list_locations", "ax_list_adapters", "ax_metrics",
	}

	roNames := toolNames(Options{ReadOnly: true})
	if !slices.Equal(roNames, readTools) {
		t.Fatalf("read-only tools = %v, want %v", roNames, readTools)
	}

	metaNames := toolNames(Options{Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite}})
	if !slices.Contains(metaNames, "ax_update_metadata") || slices.Contains(metaNames, "ax_send_message") ||
		slices.Contains(metaNames, "ax_launch_session") || slices.Contains(metaNames, "ax_create_location") {
		t.Fatalf("metadata-only tools = %v", metaNames)
	}

	interactNames := toolNames(Options{Scopes: []string{service.ScopeRead, service.ScopeSessionInteract}})
	for _, want := range []string{"ax_focus_session", "ax_respond", "ax_send_message"} {
		if !slices.Contains(interactNames, want) {
			t.Fatalf("interact tools missing %s: %v", want, interactNames)
		}
	}
	if slices.Contains(interactNames, "ax_update_metadata") || slices.Contains(interactNames, "ax_kill_session") {
		t.Fatalf("interact tools leaked other scopes: %v", interactNames)
	}

	lifeNames := toolNames(Options{Scopes: []string{service.ScopeRead, service.ScopeSessionLifecycle}})
	for _, want := range []string{"ax_launch_session", "ax_resume_session", "ax_move_session", "ax_fork_session", "ax_kill_session"} {
		if !slices.Contains(lifeNames, want) {
			t.Fatalf("lifecycle tools missing %s: %v", want, lifeNames)
		}
	}
	if slices.Contains(lifeNames, "ax_create_location") || slices.Contains(lifeNames, "ax_send_message") {
		t.Fatalf("lifecycle tools leaked other scopes: %v", lifeNames)
	}

	locNames := toolNames(Options{Scopes: []string{service.ScopeRead, service.ScopeLocationWrite}})
	for _, want := range []string{"ax_create_location", "ax_change_location"} {
		if !slices.Contains(locNames, want) {
			t.Fatalf("location tools missing %s: %v", want, locNames)
		}
	}
	if slices.Contains(locNames, "ax_launch_session") || slices.Contains(locNames, "ax_update_metadata") {
		t.Fatalf("location tools leaked other scopes: %v", locNames)
	}

	// Zero capabilities exposes zero tools and rejects even read tool calls.
	zeroCaps := service.Capabilities{}
	zeroSrv, err := New(Options{Service: svc, Capabilities: &zeroCaps})
	if err != nil {
		t.Fatal(err)
	}
	if len(zeroSrv.tools()) != 0 {
		t.Fatalf("zero caps exposed tools: %v", zeroSrv.tools())
	}
	if _, failed := zeroSrv.callTool(t.Context(), "ax_list_sessions", json.RawMessage(`{}`)); !failed {
		t.Fatal("zero caps allowed ax_list_sessions")
	}
}

func TestMCPLifecycleLocationToolsAndRemoteWriteGuards(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()
	now := time.Now().UTC()

	// Write a minimal Claude JSONL transcript so ax_fork_session can parse a real source session.
	srcFile := filepath.Join(workDir, "src.jsonl")
	if err := os.WriteFile(srcFile, []byte(`{"type":"user","timestamp":"2026-06-01T10:00:00Z","message":{"role":"user","content":"hello"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	origin := mux.Location{Instance: "mcp-ops", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &mcpPlaceMux{
		members: []string{"tmux"},
		inv: mux.Inventory{
			Scope:    "tmux:mcp-ops",
			Complete: true,
			Origin:   origin,
			Windows:  map[string]mux.LocationRecord{origin.Key(): {Location: origin, Agents: []string{"s-live"}}},
			Panes: []mux.Pane{
				{ID: "%1", SessionID: "s-live", SessionVerified: true, Locator: "work:1.0", Location: origin, Cmd: "claude", Agent: "claude"},
			},
			LiveSessions: map[string]mux.Pane{
				"s-live": {ID: "%1", SessionID: "s-live", SessionVerified: true, Locator: "work:1.0", Location: origin, Cmd: "claude", Agent: "claude"},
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
			return []session.Session{
				{
					Details: session.Details{ID: "s-live", Harness: "claude", Dir: workDir, Title: "Live", Last: now},
					Format:  "claude",
					File:    srcFile,
				},
				{
					Details: session.Details{ID: "s-stop", Harness: "claude", Dir: workDir, Title: "Stopped", Last: now.Add(-time.Hour)},
					Format:  "claude",
					File:    srcFile,
				},
			}
		},
	})

	// 1. Inspect passes ReadOnly=!caps.Has(ScopeSessionInteract).
	metaOnly, err := New(Options{Service: svc, Scopes: []string{service.ScopeRead, service.ScopeMetadataWrite}})
	if err != nil {
		t.Fatal(err)
	}
	out, failed := metaOnly.callTool(t.Context(), "ax_inspect_session", json.RawMessage(`{"id":"s-live"}`))
	var inspRO service.SessionInspection
	if failed || json.Unmarshal([]byte(out), &inspRO) != nil || inspRO.Capabilities.Send {
		t.Fatalf("inspect without session:interact should set ReadOnly=true (Send=false): failed=%v out=%s", failed, out)
	}

	interactOnly, err := New(Options{Service: svc, Scopes: []string{service.ScopeRead, service.ScopeSessionInteract}})
	if err != nil {
		t.Fatal(err)
	}
	out, failed = interactOnly.callTool(t.Context(), "ax_inspect_session", json.RawMessage(`{"id":"s-live"}`))
	var inspRW service.SessionInspection
	if failed || json.Unmarshal([]byte(out), &inspRW) != nil || !inspRW.Capabilities.Send {
		t.Fatalf("inspect with session:interact should allow Send on live session: failed=%v out=%s", failed, out)
	}

	// 2. Scope enforcement on direct tool calls when scope is absent.
	for _, tc := range []struct {
		srv   *Server
		tool  string
		args  string
		scope string
	}{
		{metaOnly, "ax_launch_session", mustJSON(t, map[string]any{"dir": workDir}), service.ScopeSessionLifecycle},
		{metaOnly, "ax_resume_session", `{"id":"s-stop"}`, service.ScopeSessionLifecycle},
		{metaOnly, "ax_move_session", `{"id":"s-live","location":"work"}`, service.ScopeSessionLifecycle},
		{metaOnly, "ax_fork_session", `{"id":"s-stop"}`, service.ScopeSessionLifecycle},
		{metaOnly, "ax_kill_session", `{"id":"s-live"}`, service.ScopeSessionLifecycle},
		{metaOnly, "ax_create_location", `{"name":"x"}`, service.ScopeLocationWrite},
		{metaOnly, "ax_change_location", `{"verb":"rename","location":{"session_id":"$1"},"value":"y"}`, service.ScopeLocationWrite},
		{interactOnly, "ax_update_metadata", `{"id":"s-stop","name":"no"}`, service.ScopeMetadataWrite},
	} {
		got, failed := tc.srv.callTool(t.Context(), tc.tool, json.RawMessage(tc.args))
		if !failed || !strings.Contains(got, tc.scope) {
			t.Errorf("call %s without %s: failed=%v out=%s", tc.tool, tc.scope, failed, got)
		}
	}

	// 3. Remote write scope guard across ALL mutating MCP tools.
	localAll, err := New(Options{
		Service: svc,
		Scopes: []string{
			service.ScopeRead,
			service.ScopeMetadataWrite,
			service.ScopeSessionInteract,
			service.ScopeSessionLifecycle,
			service.ScopeLocationWrite,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		tool string
		args string
	}{
		{"ax_update_metadata", `{"id":"peer1/s1","name":"r"}`},
		{"ax_focus_session", `{"id":"peer1/s1"}`},
		{"ax_respond", `{"id":"peer1/s1","run_id":"r","prompt_id":"p","challenge":"c","choice":"reject"}`},
		{"ax_send_message", `{"id":"peer1/s1","text":"hi"}`},
		{"ax_launch_session", mustJSON(t, map[string]any{"host": "peer1", "dir": workDir})},
		{"ax_resume_session", `{"id":"peer1/s1"}`},
		{"ax_move_session", `{"id":"peer1/s1","location":"work"}`},
		{"ax_fork_session", `{"id":"peer1/s1"}`},
		{"ax_fork_session", `{"id":"peer1/s1","host":"local"}`},
		{"ax_fork_session", `{"id":"s-stop","host":"peer1"}`},
		{"ax_kill_session", `{"id":"peer1/s1"}`},
		{"ax_create_location", `{"name":"r-loc","host":"peer1"}`},
		{"ax_change_location", `{"verb":"rename","location":{"session_id":"$1"},"value":"z","host":"peer1"}`},
	} {
		got, failed := localAll.callTool(t.Context(), tc.tool, json.RawMessage(tc.args))
		if !failed || !strings.Contains(got, service.ScopeRemoteWrite) {
			t.Errorf("%s remote without remote:write: failed=%v out=%s", tc.tool, failed, got)
		}
	}

	// 4. Local lifecycle & location tools execute cleanly with authorized scopes.
	fullSrv, err := New(Options{Service: svc, ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}

	// ax_create_location locally + invalid host + remote host placeholder.
	out, failed = fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(`{"name":"mcp-ws","mux":"tmux"}`))
	var createdLoc mux.Location
	if failed || json.Unmarshal([]byte(out), &createdLoc) != nil || createdLoc.Session != "mcp-ws" {
		t.Fatalf("ax_create_location failed: failed=%v out=%s", failed, out)
	}
	if _, failed := fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(`{"name":"bad","host":"a/b"}`)); !failed {
		t.Fatal("ax_create_location accepted invalid host")
	}
	beforeCreated := len(fm.created)
	if out, failed := fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(`{"name":"rem","host":"peer1"}`)); !failed || len(fm.created) != beforeCreated {
		t.Fatalf("ax_create_location remote should fail cleanly without mutating local mux: failed=%v out=%s", failed, out)
	}

	// ax_change_location locally (forget verb persists through Service.ChangeLocation) + remote host placeholder.
	changeArgs, _ := json.Marshal(map[string]any{
		"verb":     "forget",
		"scope":    "tmux:mcp-ops",
		"location": map[string]any{"instance": origin.Instance, "session_id": origin.SessionID, "window_id": origin.WindowID},
	})
	if out, failed := fullSrv.callTool(t.Context(), "ax_change_location", changeArgs); failed || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("ax_change_location failed: failed=%v out=%s", failed, out)
	}
	if out, failed := fullSrv.callTool(t.Context(), "ax_change_location", json.RawMessage(`{"verb":"rename","location":{"session_id":"$1"},"value":"x","host":"peer1"}`)); !failed {
		t.Fatalf("ax_change_location remote should fail cleanly: out=%s", out)
	}

	// ax_fork_session locally (writes a forked transcript into isolated config store).
	forkArgs, _ := json.Marshal(map[string]any{
		"id":       "s-stop",
		"to":       "claude",
		"dir":      workDir,
		"name":     "Forked From MCP",
		"no_focus": true,
	})
	if out, failed := fullSrv.callTool(t.Context(), "ax_fork_session", forkArgs); failed {
		t.Fatalf("ax_fork_session failed: %s", out)
	} else {
		var forkRes service.ForkResult
		if err := json.Unmarshal([]byte(out), &forkRes); err != nil || forkRes.ID == "" || forkRes.Name != "Forked From MCP" {
			t.Fatalf("unexpected ax_fork_session result: %s (err=%v)", out, err)
		}
	}

	// Codex cannot preserve the Claude tool error flag. Explicitly refusing
	// this loss must reach the converter before any destination is launched.
	const failedTool = `{"type":"assistant","uuid":"a1","message":{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"cmd":"false"}}]}}
{"type":"user","uuid":"u2","parentUuid":"a1","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","is_error":true,"content":"failed"}]}}
`
	if err := os.WriteFile(srcFile, []byte(failedTool), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range []string{`{"id":"s-stop","to":"codex"}`, `{"id":"s-stop","to":"codex","allow_loss":false}`} {
		if out, failed := fullSrv.callTool(t.Context(), "ax_fork_session", json.RawMessage(args)); !failed || !strings.Contains(out, "unsupported content") {
			t.Fatalf("expected a rejected lossy fork for %s, got %s", args, out)
		}
	}

	// ax_launch_session with name & group.
	launchArgs, _ := json.Marshal(map[string]any{
		"harness": "claude",
		"dir":     workDir,
		"name":    "Launched From MCP",
		"group":   "mcp-group",
		"args":    []string{"--verbose"},
	})
	out, failed = fullSrv.callTool(t.Context(), "ax_launch_session", launchArgs)
	var launchRes service.LaunchResult
	if failed || json.Unmarshal([]byte(out), &launchRes) != nil || launchRes.ID == "" {
		t.Fatalf("ax_launch_session failed: failed=%v out=%s", failed, out)
	}
	lm := meta.Load(launchRes.ID)
	if lm.Name != "Launched From MCP" || lm.Group != "mcp-group" {
		t.Fatalf("ax_launch_session did not persist name/group: %+v", lm)
	}

	// ax_resume_session.
	if out, failed := fullSrv.callTool(t.Context(), "ax_resume_session", json.RawMessage(`{"id":"s-stop","no_focus":true}`)); failed || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("ax_resume_session failed: failed=%v out=%s", failed, out)
	}

	// ax_move_session with Location object.
	moveArgs, _ := json.Marshal(map[string]any{
		"id":       "s-live",
		"location": map[string]any{"instance": createdLoc.Instance, "session_id": createdLoc.SessionID, "session": createdLoc.Session},
	})
	if out, failed := fullSrv.callTool(t.Context(), "ax_move_session", moveArgs); failed || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("ax_move_session failed: failed=%v out=%s", failed, out)
	}

	// ax_create_location and ax_change_location preserve explicit host:"local" so peer1:: instances are rejected without touching peer1.
	beforePeer := fetchPeerCalls.Load()
	if out, failed := fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(`{"name":"bad","host":"local","parent":{"instance":"peer1::1","session_id":"$1"}}`)); !failed || !strings.Contains(out, "not local") {
		t.Fatalf("ax_create_location host=local with remote parent: failed=%v out=%s", failed, out)
	}
	if out, failed := fullSrv.callTool(t.Context(), "ax_change_location", json.RawMessage(`{"verb":"rename","value":"x","host":"local","location":{"instance":"peer1::1","session_id":"$1"}}`)); !failed || !strings.Contains(out, "not local") {
		t.Fatalf("ax_change_location host=local with remote location: failed=%v out=%s", failed, out)
	}
	if fetchPeerCalls.Load() != beforePeer {
		t.Fatalf("host=local with remote location contacted peer1 (%d -> %d)", beforePeer, fetchPeerCalls.Load())
	}

	// ax_create_location supports mux + remote parent.Instance (peer1::123 and peer1::tmux::123) without false owner conflicts,
	// while conflicting owners (peer1::rex::123 with mux=tmux) fail validation cleanly.
	for _, parentInst := range []string{"peer1::123", "peer1::tmux::123"} {
		args := mustJSON(t, map[string]any{
			"name":   "remote-child",
			"host":   "peer1",
			"mux":    "tmux",
			"parent": map[string]any{"instance": parentInst, "session_id": "$1"},
		})
		if out, failed := fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(args)); !failed || strings.Contains(out, "conflicting Location owner") {
			t.Fatalf("ax_create_location mux=tmux parent=%q failed=%v out=%s (should pass owner check and fail offline peer)", parentInst, failed, out)
		}
	}
	if out, failed := fullSrv.callTool(t.Context(), "ax_create_location", json.RawMessage(`{"name":"conflict","host":"peer1","mux":"tmux","parent":{"instance":"peer1::rex::123","session_id":"$1"}}`)); !failed || !strings.Contains(out, "conflicting Location owner") {
		t.Fatalf("ax_create_location conflicting remote mux owner: failed=%v out=%s", failed, out)
	}

	// ax_launch_session requires metadata:write when name or group is provided, BEFORE launching.
	lifeOnly, err := New(Options{Service: svc, Scopes: []string{service.ScopeRead, service.ScopeSessionLifecycle}})
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []map[string]any{
		{"harness": "claude", "dir": workDir, "name": "Needs Meta"},
		{"harness": "claude", "dir": workDir, "group": "needs-meta"},
	} {
		if out, failed := lifeOnly.callTool(t.Context(), "ax_launch_session", json.RawMessage(mustJSON(t, field))); !failed || !strings.Contains(out, service.ScopeMetadataWrite) {
			t.Fatalf("lifecycle-only ax_launch_session(%v) = failed=%v out=%s, want %s error", field, failed, out, service.ScopeMetadataWrite)
		}
	}
	if out, failed := lifeOnly.callTool(t.Context(), "ax_launch_session", json.RawMessage(mustJSON(t, map[string]any{"harness": "claude", "dir": workDir}))); failed {
		t.Fatalf("lifecycle-only ax_launch_session without name/group failed: %s", out)
	}

	// ax_fork_session schema accurately documents omitted host inheriting source host, and allow_loss parses *bool.
	var forkTool *toolDef
	for _, d := range fullSrv.tools() {
		if d.Name == "ax_fork_session" {
			cp := d
			forkTool = &cp
			break
		}
	}
	if forkTool == nil {
		t.Fatal("missing ax_fork_session tool definition")
	}
	hostProp := forkTool.InputSchema["properties"].(map[string]any)["host"].(map[string]any)["description"].(string)
	if !strings.Contains(hostProp, "inherit") || !strings.Contains(hostProp, "local") {
		t.Fatalf("ax_fork_session host description did not match service.Fork semantics: %q", hostProp)
	}
	if out, failed := fullSrv.callTool(t.Context(), "ax_fork_session", json.RawMessage(mustJSON(t, map[string]any{
		"id":         "s-stop",
		"to":         "codex",
		"dir":        workDir,
		"name":       "Forked AllowLoss",
		"allow_loss": true,
		"no_focus":   true,
	}))); failed {
		t.Fatalf("ax_fork_session with allow_loss=true failed: %s", out)
	}

	// ax_kill_session.
	if out, failed := fullSrv.callTool(t.Context(), "ax_kill_session", json.RawMessage(`{"id":"s-live"}`)); failed || !strings.Contains(out, `"ok":true`) {
		t.Fatalf("ax_kill_session failed: failed=%v out=%s", failed, out)
	}
}

func TestMCPLaunchMetadataFailureAndQuerySchemaConfigError(t *testing.T) {
	// 1. ax_launch_session surfaces post-launch metadata failure alongside the launched session identity.
	t.Run("launch_metadata_error_reported", func(t *testing.T) {
		stateHome := t.TempDir()
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		t.Setenv("XDG_STATE_HOME", stateHome)
		t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
		workDir := t.TempDir()

		// Place a regular file where the metadata directory lives so UpdateLocalMeta fails deterministically on all OSes.
		metaPath := axdir.StatePath("meta")
		if err := os.MkdirAll(filepath.Dir(metaPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(metaPath, []byte("not-a-dir"), 0o600); err != nil {
			t.Fatal(err)
		}

		fm := &mcpPlaceMux{members: []string{"tmux"}}
		svc := service.New(service.Options{
			LoadConfig: func() (config.Config, error) {
				cfg := config.Default()
				cfg.Mux = "tmux"
				cfg.AutoStores = new(false)
				return cfg, nil
			},
			Mux:           fm,
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		srv, err := New(Options{Service: svc, ReadOnly: false})
		if err != nil {
			t.Fatal(err)
		}
		out, failed := srv.callTool(t.Context(), "ax_launch_session", json.RawMessage(mustJSON(t, map[string]any{
			"harness": "claude",
			"dir":     workDir,
			"name":    "Will Fail Meta",
			"group":   "grp",
		})))
		if !failed {
			t.Fatalf("expected isError=true when post-launch metadata update fails, got ok: %s", out)
		}
		var payload struct {
			service.LaunchResult
			MetadataError string `json:"metadata_error"`
		}
		if err := json.Unmarshal([]byte(out), &payload); err != nil {
			t.Fatalf("expected structured JSON launch + metadata_error payload, got %q (%v)", out, err)
		}
		if payload.ID == "" || payload.MetadataError == "" {
			t.Fatalf("expected both launched ID and metadata_error, got %+v", payload)
		}
	})

	// 2. ax_query_schema returns an explicit MCP error when LocalConfig fails.
	t.Run("query_schema_config_error", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		svc := service.New(service.Options{
			LoadConfig:    func() (config.Config, error) { return config.Config{}, errors.New("broken config.toml") },
			Mux:           mux.New("none"),
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		srv, err := New(Options{Service: svc, ReadOnly: true})
		if err != nil {
			t.Fatal(err)
		}
		out, failed := srv.callTool(t.Context(), "ax_query_schema", json.RawMessage(`{}`))
		if !failed || !strings.Contains(out, "broken config.toml") {
			t.Fatalf("ax_query_schema on config error = failed=%v out=%s, want error mentioning broken config.toml", failed, out)
		}
	})
}
