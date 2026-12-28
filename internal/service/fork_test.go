package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

type forkTestMux struct {
	opened []struct {
		dir, title, cmd, id, target string
		focus                       bool
	}
}

func (m *forkTestMux) Active() bool                    { return true }
func (m *forkTestMux) HasWindows() bool                { return true }
func (m *forkTestMux) Panes() []mux.Pane               { return nil }
func (m *forkTestMux) Focus(string) error              { return nil }
func (m *forkTestMux) Send(string, string, bool) error { return nil }
func (m *forkTestMux) Interrupt(string) error          { return nil }
func (m *forkTestMux) PaneTail(string, int) string     { return "" }
func (m *forkTestMux) MoveWindow(string, string) error { return nil }
func (m *forkTestMux) CloseWindow(string) error        { return nil }
func (m *forkTestMux) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	m.opened = append(m.opened, struct {
		dir, title, cmd, id, target string
		focus                       bool
	}{dir, title, cmd, sessionID, target, focus})
	return nil
}

func TestServiceForkLocalCrossHarnessAndModel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_SESSION_ID", "11111111-1111-4111-8111-111111111111")
	workDir := t.TempDir()
	claudeRoot := filepath.Join(t.TempDir(), "claude-store")
	codexRoot := filepath.Join(t.TempDir(), "codex-store")
	srcPath := filepath.Join(claudeRoot, "projects", "work", "11111111-1111-4111-8111-111111111111.jsonl")
	if err := os.MkdirAll(filepath.Dir(srcPath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"type":"user","uuid":"u1","timestamp":"2026-12-16T05:00:00Z","cwd":"` + filepath.ToSlash(workDir) + `","message":{"role":"user","content":"audit auth"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-16T05:00:02Z","message":{"role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Starting auth audit."},{"type":"tool_use","id":"call_1","name":"Read","input":{"file_path":"auth.go"}}]}}
`
	if err := os.WriteFile(srcPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		MuxGroup: "team",
		Harnesses: []config.Harness{
			{
				Name:       "claude",
				Format:     "claude",
				Glob:       config.StringList{filepath.Join(claudeRoot, "projects", "*", "*.jsonl")},
				ResumeArgv: []string{"claude", "--resume", "{transcript}"},
			},
			{
				Name:            "codex",
				Format:          "codex",
				Glob:            config.StringList{filepath.Join(codexRoot, "sessions", "*", "*", "*", "rollout-*.jsonl")},
				ResumeArgv:      []string{"codex", "resume", "{id}"},
				SkipPermissions: "--dangerously-bypass-approvals-and-sandbox",
			},
		},
	}
	srcSess := session.Session{
		Details: session.Details{ID: "11111111-1111-4111-8111-111111111111", Harness: "claude", Dir: workDir, Title: "Auth audit", Labels: []string{"team=review"}},
		Format:  "claude",
		File:    srcPath,
	}
	fm := &forkTestMux{}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           fm,
		IndexSessions: func(config.Config) []session.Session { return []session.Session{srcSess} },
	})

	res, err := svc.Fork(context.Background(), ForkOptions{
		ID:      srcSess.ID,
		Harness: "codex",
		Dir:     workDir,
		Model:   "gpt-6.3-astra",
		Name:    "Auth audit (codex)",
		Yolo:    true,
	})
	if err != nil {
		t.Fatalf("Fork failed: %v", err)
	}
	if res.ID == "" || res.Harness != "codex" || res.Model != "gpt-6.3-astra" || !res.Launched || res.Messages != 2 {
		t.Fatalf("unexpected fork result: %+v", res)
	}
	if len(fm.opened) != 1 {
		t.Fatalf("expected 1 mux open, got %d", len(fm.opened))
	}
	if fm.opened[0].target != "review" || fm.opened[0].focus {
		t.Fatalf("fork ignored source group or stole focus: %+v", fm.opened[0])
	}
	if !strings.Contains(fm.opened[0].cmd, "--model") || !strings.Contains(fm.opened[0].cmd, "gpt-6.3-astra") || !strings.Contains(fm.opened[0].cmd, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("unexpected resume cmd: %s", fm.opened[0].cmd)
	}
	savedMeta := meta.LoadAll()[res.ID]
	if savedMeta.Name != "Auth audit (codex)" || session.HasLabel(savedMeta.Labels, "ax.parent") || session.HasLabel(savedMeta.Labels, "team") {
		t.Fatalf("expected saved fork name, got %+v", savedMeta)
	}
}

func TestServiceForkOpenCodeLaunchMatchesIndexedStore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	inherited := filepath.Join(root, "other.db")
	t.Setenv("OPENCODE_DB", inherited)
	db := filepath.Join(root, "selected account.db")
	h, ok := lookupHarness(config.Default().Harnesses, "opencode")
	if !ok {
		t.Fatal("missing OpenCode harness")
	}
	h.Stores = []config.Store{
		{DB: filepath.Join(root, "foreign.db"), Xlate: "win2unix"},
		{DB: db}, {DB: inherited},
	}
	cfg := config.Config{Harnesses: []config.Harness{h}}
	src, err := convert.Write(convert.Conversation{
		Source:   session.Session{Details: session.Details{Dir: root}},
		Messages: []convert.Message{{Role: "user", Parts: []convert.Part{{Kind: "text", Text: "fork me"}}}},
	}, h, true)
	if err != nil {
		t.Fatal(err)
	}
	m := &forkTestMux{}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil }, IndexSessions: session.IndexSaved})
	res, err := svc.Fork(t.Context(), ForkOptions{ID: src.ID, Harness: h.Name, Dir: root})
	if err != nil || !res.Launched || res.ID == src.ID || len(m.opened) != 1 {
		t.Fatalf("OpenCode fork: %+v, %v; opened %d", res, err, len(m.opened))
	}
	for _, row := range session.IndexSaved(cfg) {
		if row.ID != res.ID {
			continue
		}
		if row.Database != db || !row.Isolated || !strings.HasPrefix(row.ID, "ses_") {
			t.Fatalf("unexpected indexed fork: %+v", row)
		}
		open := m.opened[0]
		if open.id != row.ID || !strings.Contains(open.cmd, row.ID) || !strings.Contains(open.cmd, "--standalone") ||
			!strings.Contains(open.cmd, "OPENCODE_DB") || !strings.Contains(open.cmd, row.Database) || strings.Contains(open.cmd, inherited) {
			t.Fatalf("launch disagrees with indexed fork: %s", open.cmd)
		}
		return
	}
	t.Fatalf("missing indexed fork %s", res.ID)
}

func TestObservedSavedForkLeavesOriginalUntouched(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	src := PeerSession(journalReport().Sessions[0], "")
	src.Format, src.Dir, src.File = "omp", root, filepath.Join(root, "source.jsonl")
	raw := `{"type":"session","version":3,"id":"` + src.ID + `","cwd":"` + filepath.ToSlash(root) + `"}
{"type":"message","id":"a","parentId":null,"message":{"role":"user","content":"original"}}
`
	if err := os.WriteFile(src.File, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Harnesses: []config.Harness{
		{Name: "omp", Format: "omp"},
		{Name: "codex", Format: "codex", Glob: config.StringList{filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}},
	}}
	m := &fakeMux{active: true}
	svc := New(Options{Mux: m, LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return []session.Session{src} },
	})
	result, err := svc.Fork(t.Context(), ForkOptions{ID: src.ID, Harness: "codex", Dir: root, Launch: BoolPtr(false)})
	if err != nil || !src.ObservedOnly || result.ID == "" || result.ID == src.ID || result.Messages != 1 {
		t.Fatalf("independent fork of a saved transcript: %+v %v", result, err)
	}
	if got, err := os.ReadFile(src.File); err != nil || string(got) != raw || len(m.closed)+len(m.opened)+len(m.sent) != 0 {
		t.Fatalf("source transcript or owner changed: %s %v", got, err)
	}
	src.ID, src.LivePane = "pane-0123456789abcdef01234567", "%1"
	if _, err := svc.Fork(t.Context(), ForkOptions{ID: src.ID, Harness: "codex", Dir: root, Launch: BoolPtr(false)}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("raw terminal treated as saved source: %v", err)
	}
}

func TestServiceForkRemoteToRemote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{
		Hosts: []config.Host{
			{Name: "worker-a", Transport: "ssh worker-a", Shell: "posix"},
			{Name: "worker-b", Transport: "ssh worker-b", Shell: "posix"},
		},
		Harnesses: config.Default().Harnesses,
	}

	var callsMu sync.Mutex
	var calls [][]string
	var importedPayload []byte
	restoreExec := setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		joined := strings.Join(argv, " ")
		callsMu.Lock()
		calls = append(calls, argv)
		callsMu.Unlock()
		if strings.Contains(joined, "--export-ir") {
			conv := convert.Conversation{
				Source: session.Session{Details: session.Details{ID: "src-1", Harness: "claude", Dir: "/work/a", Title: "Remote chat"}, File: "/secret/local.jsonl"},
				Messages: []convert.Message{
					{Role: "user", Parts: []convert.Part{{Kind: "text", Text: "hello from a"}}},
					{Role: "assistant", Parts: []convert.Part{{Kind: "text", Text: "reply on a"}}},
				},
			}
			return json.Marshal(conv)
		}
		if strings.Contains(joined, "HOME:") {
			return []byte("HOME:/work\nEXISTS:1\nPREFIX:/work/b\n"), nil
		}
		return []byte{}, nil
	})
	defer restoreExec()
	remoteHostExecMu.Lock()
	prevStdin := remoteHostExecStdin
	remoteHostExecStdin = func(_ context.Context, argv []string, stdin []byte) ([]byte, error) {
		callsMu.Lock()
		calls = append(calls, argv)
		importedPayload = append([]byte(nil), stdin...)
		callsMu.Unlock()
		return json.Marshal(convert.Result{ID: "22222222-2222-4222-8222-222222222222", Harness: "pi", Messages: 2})
	}
	remoteHostExecMu.Unlock()
	defer func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prevStdin
		remoteHostExecMu.Unlock()
	}()

	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           &forkTestMux{},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer:     func(context.Context, config.Host) (wire.Report, error) { return wire.Report{}, nil },
	})

	res, err := svc.Fork(context.Background(), ForkOptions{
		ID:       "worker-a/src-1",
		DestHost: "worker-b",
		Harness:  "pi",
		Dir:      "/work/b",
		Model:    "qwen4-coder",
		Name:     "Swapped to B",
		Yolo:     true,
	})
	if err != nil {
		t.Fatalf("remote-to-remote Fork failed: %v", err)
	}
	if res.Key != "worker-b/22222222-2222-4222-8222-222222222222" || res.Host != "worker-b" || res.Harness != "pi" || !res.Launched {
		t.Fatalf("unexpected remote fork result: %+v", res)
	}
	if len(calls) != 4 {
		t.Fatalf("expected 4 remote calls (export, verify dir, import, attach), got %d: %v", len(calls), calls)
	}
	if !strings.Contains(strings.Join(calls[0], " "), "worker-a") || !strings.Contains(strings.Join(calls[0], " "), "--export-ir") {
		t.Fatalf("unexpected export call: %v", calls[0])
	}
	if !strings.Contains(strings.Join(calls[1], " "), "worker-b") || !strings.Contains(strings.Join(calls[1], " "), "HOME:") {
		t.Fatalf("unexpected dir check call: %v", calls[1])
	}
	if !strings.Contains(strings.Join(calls[2], " "), "worker-b") || !strings.Contains(strings.Join(calls[2], " "), "--import-ir") || len(importedPayload) == 0 {
		t.Fatalf("unexpected import call: %v (payload=%d)", calls[2], len(importedPayload))
	}
	if !strings.Contains(strings.Join(calls[3], " "), "worker-b") || !strings.Contains(strings.Join(calls[3], " "), "--model=qwen4-coder") || !strings.Contains(strings.Join(calls[3], " "), "--yolo") {
		t.Fatalf("unexpected detached resume call: %v", calls[3])
	}
	var sentConv convert.Conversation
	if err := json.Unmarshal(importedPayload, &sentConv); err != nil {
		t.Fatalf("unmarshal imported payload: %v", err)
	}
	if sentConv.Source.ID != "" || sentConv.Source.File != "" || sentConv.Source.Database != "" {
		t.Fatalf("unexpected local metadata leaked in remote fork transfer: %+v", sentConv.Source)
	}
}

func TestForkRejectsInvalidArgsAndReportsNoMuxLaunchFailure(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	srcDir := filepath.Join(home, "repo")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(home, "src.jsonl")
	if err := os.WriteFile(srcFile, []byte(`{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"hi"}}`+"\n"+`{"type":"assistant","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux = "none"
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "src-1", Harness: "claude", Dir: srcDir, Title: "Src"},
				Format:  "claude",
				File:    srcFile,
			}}
		},
	})
	if _, err := svc.Fork(context.Background(), ForkOptions{
		ID:      "src-1",
		Harness: "codex",
		Dir:     srcDir,
		Args:    `--flag "unclosed`,
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for malformed fork args, got %v", err)
	}

	launchTrue := true
	res, err := svc.Fork(context.Background(), ForkOptions{
		ID:      "src-1",
		Harness: "codex",
		Dir:     srcDir,
		Launch:  &launchTrue,
	})
	if err != nil {
		t.Fatalf("Fork without mux failed: %v", err)
	}
	if res.Key == "" || res.Launched || res.LaunchError == "" {
		t.Fatalf("expected created key with LaunchError when mux is inactive, got %+v", res)
	}
}

func TestServiceForkRemoteRejectsMissingDirAndSanitizesPlaceholderModel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{
		Hosts: []config.Host{
			{Name: "worker-a", Transport: "ssh worker-a", Shell: "posix"},
			{Name: "worker-b", Transport: "ssh worker-b", Shell: "posix"},
		},
		Harnesses: config.Default().Harnesses,
	}
	dirExists := false
	importCalls := 0
	var attachCall string
	restoreExec := setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		joined := strings.Join(argv, " ")
		if strings.Contains(joined, "--export-ir") {
			return json.Marshal(convert.Conversation{
				Source:   session.Session{Details: session.Details{ID: "src-1", Harness: "codex", Dir: "/work/a"}},
				Messages: []convert.Message{{Role: "user", Parts: []convert.Part{{Kind: "text", Text: "hi"}}}},
			})
		}
		if strings.Contains(joined, "HOME:") {
			if !dirExists {
				return []byte("HOME:/home/worker\nEXISTS:0\nPREFIX:/home/worker\n"), nil
			}
			return []byte("HOME:/home/worker\nEXISTS:1\nPREFIX:/home/worker/work\n"), nil
		}
		if strings.Contains(joined, "attach") {
			attachCall = joined
		}
		return nil, nil
	})
	defer restoreExec()
	remoteHostExecMu.Lock()
	prevStdin := remoteHostExecStdin
	remoteHostExecStdin = func(_ context.Context, _ []string, _ []byte) ([]byte, error) {
		importCalls++
		return json.Marshal(convert.Result{ID: "33333333-3333-4333-8333-333333333333", Harness: "pi", Messages: 1})
	}
	remoteHostExecMu.Unlock()
	defer func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prevStdin
		remoteHostExecMu.Unlock()
	}()

	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           &forkTestMux{},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer:     func(context.Context, config.Host) (wire.Report, error) { return wire.Report{}, nil },
	})

	_, err := svc.Fork(context.Background(), ForkOptions{
		ID:       "worker-a/src-1",
		DestHost: "worker-b",
		Harness:  "pi",
		Dir:      "~/missing-projects",
	})
	if !errors.Is(err, ErrInvalidInput) || importCalls != 0 {
		t.Fatalf("expected ErrInvalidInput before import, got err=%v importCalls=%d", err, importCalls)
	}

	dirExists = true
	res, err := svc.Fork(context.Background(), ForkOptions{
		ID:       "worker-a/src-1",
		DestHost: "worker-b",
		Harness:  "pi",
		Dir:      "~/work",
		Model:    "unknown",
	})
	if err != nil {
		t.Fatalf("Fork with valid remote dir failed: %v", err)
	}
	if res.Dir != "/home/worker/work" || res.Model != "" || strings.Contains(attachCall, "--model") {
		t.Fatalf("expected resolved remote dir and sanitized model, got res=%+v attach=%q", res, attachCall)
	}
}

func TestForkRelayLossCompatibility(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	src := session.Session{Details: session.Details{ID: "source", Harness: "claude", Dir: root}, Format: "claude", File: filepath.Join(root, "source.jsonl")}
	const raw = `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Bash","input":{"cmd":"false"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":"failed"}]}}
`
	if err := os.WriteFile(src.File, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, source string
		strict       bool
		wantCalls    string
	}{
		{"v0.10.5 local", "box/source", false, "fork_local"},
		{"v0.10.5 transfer", "source", false, "import_ir_begin import_ir_chunk import_ir_commit"},
		{"legacy import", "source", false, "import_ir_begin import_ir"},
		{"missing begin despite hello", "source", true, "import_ir_begin import_ir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(Options{
				LoadConfig: func() (config.Config, error) {
					return config.Config{NodeID: "gw", Harnesses: []config.Harness{{Name: "claude", Format: "claude"}}}, nil
				},
				Mux:           &forkTestMux{},
				IndexSessions: func(config.Config) []session.Session { return []session.Session{src} },
			})
			// A stale inventory claim is not evidence about the connected writer.
			rep := wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "node", Capability: &wire.Capability{StrictFork: true},
				Sessions: []wire.Session{{Details: src.Details, Format: src.Format}}}
			var mu sync.Mutex
			var calls []string
			// Like v0.10.5, accept the old methods and ignore unknown fields.
			attachTestRelayPeer(t, svc, "box", "node", wire.Capability{LocalFork: true, StrictFork: tc.strict}, rep, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				calls = append(calls, method)
				switch method {
				case "fork_local", "import_ir_commit", "import_ir":
					return peerlink.ImportIRRes{ID: "copy", Launched: true}, nil
				case "import_ir_begin":
					if strings.Contains(tc.wantCalls, "import_ir_chunk") {
						return peerlink.ImportIRBeginRes{TransferID: "one"}, nil
					}
				case "import_ir_chunk":
					return nil, nil
				}
				return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "unknown rpc method " + method}
			})
			checkCalls := func(want string) {
				t.Helper()
				mu.Lock()
				defer mu.Unlock()
				if got := strings.Join(calls, " "); got != want {
					t.Fatalf("RPCs = %q, want %q", got, want)
				}
				calls = nil
			}
			opts := ForkOptions{ID: tc.source, DestHost: "box", Harness: "codex", Dir: root}
			for _, opt := range []*bool{nil, BoolPtr(false)} {
				opts.AllowLoss = opt
				if res, err := svc.Fork(t.Context(), opts); err == nil || res.ID != "" || res.Launched {
					t.Fatalf("strict fork reached legacy writer: %+v, %v", res, err)
				} else if !tc.strict && !strings.Contains(err.Error(), "upgrade") {
					t.Fatalf("missing upgrade advice: %v", err)
				}
				if tc.strict {
					checkCalls("import_ir_begin")
				} else {
					checkCalls("")
				}
			}
			opts.AllowLoss = BoolPtr(true)
			if res, err := svc.Fork(t.Context(), opts); err != nil || res.Key != "box/copy" || !res.Launched {
				t.Fatalf("opted-in legacy fork: %+v, %v", res, err)
			}
			checkCalls(tc.wantCalls)
		})
	}
}

func TestForkAllowLossHonoredLocallyRelayAndSSH(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))

	workDir := filepath.Join(home, "repo")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Claude transcript with a tool_result having is_error=true, which records a deterministic
	// loss ("tool error flag unavailable in Codex output records") when writing to codex.
	srcFile := filepath.Join(home, "lossy.jsonl")
	raw := `{"type":"user","uuid":"u1","timestamp":"2026-12-16T05:00:00Z","cwd":"` + filepath.ToSlash(workDir) + `","message":{"role":"user","content":"check this"}}
{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2026-12-16T05:00:01Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"cmd":"false"}}]}}
{"type":"user","uuid":"u2","parentUuid":"a1","timestamp":"2026-12-16T05:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","is_error":true,"content":"failed"}]}}
`
	if err := os.WriteFile(srcFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Mux = "none"
	cfg.Hosts = []config.Host{{Name: "sshbox", Transport: "ssh sshbox", Shell: "posix"}}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "loss-src-1", Harness: "claude", Dir: workDir, Title: "Lossy"},
				Format:  "claude",
				File:    srcFile,
			}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) { return wire.Report{}, nil },
	})

	conv, err := svc.ExportForkIRLocal(t.Context(), "loss-src-1", "codex")
	if err != nil {
		t.Fatal(err)
	}
	req := peerlink.ImportIRReq{Conversation: conv, Harness: "codex", Dir: workDir, Launch: true}
	opts := ForkOptions{ID: "loss-src-1", Harness: "codex", Dir: workDir}
	for _, opt := range []*bool{nil, BoolPtr(false)} {
		req.AllowLoss, opts.AllowLoss = opt, opt
		if _, err := svc.ImportForkIRLocal(t.Context(), req); err == nil || !strings.Contains(err.Error(), "unsupported content") {
			t.Fatalf("strict relay import: %v", err)
		}
		if _, err := svc.Fork(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "unsupported content") {
			t.Fatalf("strict local fork: %v", err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".codex", "sessions")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("strict fork touched the destination: %v", err)
	}
	req.AllowLoss, req.Launch = BoolPtr(true), false
	if res, err := svc.ImportForkIRLocal(t.Context(), req); err != nil || res.ID == "" || len(res.Losses) == 0 {
		t.Fatalf("opted-in relay import: %+v, %v", res, err)
	}
	opts.AllowLoss, opts.Launch = BoolPtr(true), BoolPtr(false)
	if res, err := svc.Fork(t.Context(), opts); err != nil || res.ID == "" || len(res.Losses) == 0 {
		t.Fatalf("opted-in local fork: %+v, %v", res, err)
	}
	var sshImportArgvs []string
	restoreExec := setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		if strings.Contains(strings.Join(argv, " "), "HOME:") {
			return []byte("HOME:/work\nEXISTS:1\nPREFIX:/work\n"), nil
		}
		return nil, nil
	})
	defer restoreExec()
	setRemoteHostExecStdinForTest(t, func(_ context.Context, argv []string, _ []byte) ([]byte, error) {
		sshImportArgvs = append(sshImportArgvs, strings.Join(argv, " "))
		return json.Marshal(convert.Result{ID: "44444444-4444-4444-8444-444444444444", Harness: "codex", Messages: 1})
	})

	opts.DestHost, opts.Dir = "sshbox", "/work"
	for i, opt := range []*bool{nil, BoolPtr(false), BoolPtr(true)} {
		opts.AllowLoss = opt
		if _, err := svc.Fork(t.Context(), opts); err != nil {
			t.Fatalf("SSH fork: %v", err)
		}
		if len(sshImportArgvs) != i+1 || strings.Contains(sshImportArgvs[i], "--allow-loss") != (i == 2) {
			t.Fatalf("unexpected SSH imports: %v", sshImportArgvs)
		}
	}
}
