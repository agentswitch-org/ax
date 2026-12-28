package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestBuiltinsRegistryAndCapabilities(t *testing.T) {
	builtins := Builtins()
	var names []string
	for _, a := range builtins {
		names = append(names, a.Name())
		if len(a.Capabilities()) == 0 {
			t.Fatalf("adapter %q reports no capabilities", a.Name())
		}
	}
	for _, want := range []string{"claude", "codex", "pi", "omp", "opencode", "grok", "agy"} {
		if !slices.Contains(names, want) {
			t.Fatalf("missing built-in adapter %q in %v", want, names)
		}
	}
	if got := Lookup("antigravity").Name(); got != "agy" {
		t.Fatalf("Lookup(antigravity) = %q, want agy", got)
	}
	if got := Lookup("unknown-tool").Name(); got != "generic" {
		t.Fatalf("Lookup(unknown-tool) = %q, want generic", got)
	}
}

func TestMatchBinaryAndPermissionArgFilter(t *testing.T) {
	byName := map[string]config.Harness{}
	for _, h := range config.Default().Harnesses {
		byName[h.Name] = h
	}

	if !MatchBinary("/usr/local/bin/agy", byName["agy"]) {
		t.Fatal("agy binary should match agy harness")
	}
	if !MatchBinary("agy.exe", byName["agy"]) {
		t.Fatal("agy.exe should match agy harness")
	}
	if !MatchBinary("/opt/homebrew/bin/claude", byName["claude"]) {
		t.Fatal("claude binary should match claude harness")
	}
	if MatchBinary("/usr/bin/vim", byName["claude"]) {
		t.Fatal("vim should not match claude harness")
	}

	// Claude permission filtering strips old permission flags & resume identity while preserving safe flags.
	kept, ok := FilterPermissionArgs(
		"claude",
		[]string{"--resume", "abc-123", "--dangerously-skip-permissions", "--model", "opus", "--verbose"},
		[]string{"--dangerously-skip-permissions"},
		nil,
	)
	if !ok {
		t.Fatal("expected claude args to filter cleanly")
	}
	if !slices.Equal(kept, []string{"--model", "opus", "--verbose"}) {
		t.Fatalf("claude preserved = %v", kept)
	}

	// Codex permission filtering strips resume subcommand, thread ID, and sandbox/approval overrides.
	kept, ok = FilterPermissionArgs(
		"codex",
		[]string{"resume", "019a0000-0000-7000-8000-000000000001", "--dangerously-bypass-approvals-and-sandbox", "--sandbox", "workspace-write", "-a", "on-request", "-c", "tui.status_line=[]", "-m", "gpt-5"},
		[]string{"--dangerously-bypass-approvals-and-sandbox"},
		nil,
	)
	if !ok {
		t.Fatal("expected codex args to filter cleanly")
	}
	if !slices.Equal(kept, []string{"-m", "gpt-5"}) {
		t.Fatalf("codex preserved = %v", kept)
	}

	// Grok permission filtering strips --yolo / -y and -r / --resume.
	kept, ok = FilterPermissionArgs(
		"grok",
		[]string{"-r", "sess-1", "--yolo", "--model", "grok-code"},
		[]string{"--yolo"},
		nil,
	)
	if !ok {
		t.Fatal("expected grok args to filter cleanly")
	}
	if !slices.Equal(kept, []string{"--model", "grok-code"}) {
		t.Fatalf("grok preserved = %v", kept)
	}

	// Antigravity rejects unknown flags cleanly and strips --yolo / --permission-mode / --resume.
	kept, ok = FilterPermissionArgs(
		"antigravity",
		[]string{"--resume", "conv-1", "--yolo", "--model", "gemini"},
		[]string{"--yolo"},
		nil,
	)
	if !ok {
		t.Fatal("expected antigravity args to filter cleanly")
	}
	if !slices.Equal(kept, []string{"--model", "gemini"}) {
		t.Fatalf("antigravity preserved = %v", kept)
	}
	if _, ok := FilterPermissionArgs("claude", []string{"--unknown-dangerous-flag"}, nil, nil); ok {
		t.Fatal("unknown flag should cause FilterPermissionArgs to return false")
	}
}

func TestResumeSupportedGuards(t *testing.T) {
	byName := map[string]config.Harness{}
	for _, h := range config.Default().Harnesses {
		byName[h.Name] = h
	}
	if err := ResumeSupported(byName["claude"], session.Session{Details: session.Details{ID: "sub-1", Subagent: true, Parent: "parent-1"}}); err == nil {
		t.Fatal("claude subagent should reject direct resume")
	}
	if err := ResumeSupported(byName["claude"], session.Session{Details: session.Details{ID: "main-1"}}); err != nil {
		t.Fatalf("claude top-level session should allow resume: %v", err)
	}
	if err := ResumeSupported(byName["codex"], session.Session{Details: session.Details{ID: "sub-1", Subagent: true}}); err != nil {
		t.Fatalf("codex should allow resume: %v", err)
	}
}

func TestExternalHarnessHelperProcess(t *testing.T) {
	if os.Getenv("AX_EXTERNAL_HARNESS_HELPER") != "1" {
		return
	}
	now := time.Now().UTC().Add(time.Second)
	workDir := os.Getenv("AX_EXTERNAL_WORKDIR")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "mockext",
					Version:         "1.0.0",
					Kinds:           []string{adapter.KindHarness},
					Capabilities: []adapter.Capability{
						adapter.CapDiscover,
						adapter.CapTurns,
						adapter.CapIdentifyPanes,
						adapter.CapLiveState,
						adapter.CapLaunch,
						adapter.CapResume,
						adapter.CapPermissionMode,
					},
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "mockext", Version: "1.0.0"},
			})
		case adapter.MethodHarnessList:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessListResponse{
					Conversations: []adapter.Conversation{{
						ID:        "ext-sess-1",
						Title:     "External Plugin Session",
						Dir:       workDir,
						Model:     "ext-model-v1",
						Last:      now,
						TurnState: "working",
						TurnAt:    now,
						InTok:     120,
						OutTok:    45,
					}},
				},
			})
		case adapter.MethodHarnessTurns:
			var p adapter.HarnessTurnsRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessTurnsResponse{
					Turns: []adapter.Turn{
						{Role: "user", Text: "prompt for " + p.ID, Time: now.Add(-time.Minute)},
						{Role: "assistant", Text: "reply from mockext", Time: now},
					},
				},
			})
		case adapter.MethodHarnessIdentifyPanes:
			var p adapter.IdentifyPanesRequest
			_ = json.Unmarshal(req.Params, &p)
			var matches []adapter.PaneMatch
			for _, pane := range p.Panes {
				if pane.Cmd == "mockext-cli" {
					matches = append(matches, adapter.PaneMatch{
						PaneID:    pane.ID,
						Agent:     "mockext",
						SessionID: "ext-sess-1",
					})
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.IdentifyPanesResponse{Matches: matches},
			})
		case adapter.MethodHarnessObserveState:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.StateObservation{
					HasYolo:   true,
					Yolo:      true,
					TurnState: "working",
					TurnAt:    now,
					Running:   true,
				},
			})
		case adapter.MethodHarnessPlanLaunch:
			var p adapter.PlanLaunchRequest
			_ = json.Unmarshal(req.Params, &p)
			argv := []string{"mockext-cli", "--new"}
			if p.Yolo {
				argv = append(argv, "--yolo")
			}
			if p.Model != "" {
				argv = append(argv, "--model", p.Model)
			}
			argv = append(argv, p.Args...)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: argv,
					Env:  map[string]string{"MOCKEXT_MODE": "launch"},
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessPlanResume:
			var p adapter.PlanResumeRequest
			_ = json.Unmarshal(req.Params, &p)
			argv := []string{"mockext-cli", "--resume", p.ID}
			if p.Yolo {
				argv = append(argv, "--yolo")
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: argv,
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessSetPermissionMode:
			var p adapter.SetPermissionModeRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.SetPermissionModeResponse{
					Applied: p.Mode == "yolo" || p.Mode == "guarded",
				},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown method %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func TestExternalHarnessAdapterEndToEnd(t *testing.T) {
	// session.Index merges live broker runs from the AX state root, even
	// when the configured harness list contains only this adapter.
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() {
		adapter.CloseAll()
		ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	enabled := true
	extAdapter := config.Adapter{
		Name:    "mockext",
		Kind:    adapter.KindHarness,
		Exec:    []string{exe, "-test.run=TestExternalHarnessHelperProcess"},
		Enabled: &enabled,
		Env: map[string]string{
			"AX_EXTERNAL_HARNESS_HELPER": "1",
			"AX_EXTERNAL_WORKDIR":        workDir,
		},
		TimeoutMS: 5000,
	}
	extHarness := config.Harness{
		Name:   "mockext",
		Format: "adapter:mockext",
	}
	cfg := config.Config{
		Harnesses: []config.Harness{extHarness},
		Adapters:  []config.Adapter{extAdapter},
	}

	// 1. Discover sessions via session.Index.
	sessions := session.Index(cfg)
	if len(sessions) != 1 {
		t.Fatalf("session.Index returned %d sessions, want 1", len(sessions))
	}
	s := sessions[0]
	if s.ID != "ext-sess-1" || s.Harness != "mockext" || s.Format != "adapter:mockext" || s.Title != "External Plugin Session" {
		t.Fatalf("unexpected indexed session: %+v", s)
	}

	// 2. Read conversation turns for preview via session.RecentTextForSessionWithConfig.
	turns := session.RecentTextForSessionWithConfig(cfg, s.Format, s.ID, s.File, 10, true)
	if len(turns) != 2 || !strings.Contains(turns[0].Text, "ext-sess-1") || turns[1].Text != "reply from mockext" {
		t.Fatalf("unexpected external turns: %+v", turns)
	}

	// 3. Identify mux panes via mux.IdentifyPanesForConfig (dependency-inverted into harness.IdentifyPanesForConfig).
	panes := []mux.Pane{{ID: "%42", Cmd: "mockext-cli", Cwd: workDir, PID: 999}}
	mux.IdentifyPanesForConfig(panes, cfg)
	if panes[0].Agent != "mockext" || panes[0].SessionID != "ext-sess-1" {
		t.Fatalf("pane not identified by external adapter: %+v", panes[0])
	}

	// 4. Observe live state via state.ComputeWithConfig.
	key := session.Key(s)
	states := state.ComputeWithConfig(cfg, sessions, map[string]string{key: panes[0].ID}, map[string]int{key: os.Getpid()})
	st := states[key]
	if st.State != state.Live || st.Activity != state.Working || !st.Yolo {
		t.Fatalf("expected Live + Working + Yolo from external observeState, got %+v", st)
	}

	// 5. Plan launch, plan resume, and native permission toggle.
	launchPlan, handled, err := PlanExternalLaunch(cfg, extHarness, workDir, "ext-model-v1", true, []string{"--fast"})
	if err != nil || !handled {
		t.Fatalf("PlanExternalLaunch: handled=%v err=%v", handled, err)
	}
	wantLaunch := []string{"mockext-cli", "--new", "--yolo", "--model", "ext-model-v1", "--fast"}
	if !slices.Equal(launchPlan.Argv, wantLaunch) || launchPlan.Env["MOCKEXT_MODE"] != "launch" {
		t.Fatalf("unexpected launch plan: %+v", launchPlan)
	}

	resumePlan, handled, err := PlanExternalResume(cfg, extHarness, s, true, nil)
	if err != nil || !handled {
		t.Fatalf("PlanExternalResume: handled=%v err=%v", handled, err)
	}
	wantResume := []string{"mockext-cli", "--resume", "ext-sess-1", "--yolo"}
	if !slices.Equal(resumePlan.Argv, wantResume) {
		t.Fatalf("unexpected resume plan: %+v", resumePlan)
	}

	applied, err := SetExternalPermissionMode(cfg, extHarness, s, "yolo")
	if err != nil || !applied {
		t.Fatalf("SetExternalPermissionMode: applied=%v err=%v", applied, err)
	}
}
