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
		Details: session.Details{ID: "11111111-1111-4111-8111-111111111111", Harness: "claude", Dir: workDir, Title: "Auth audit"},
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
	if !strings.Contains(fm.opened[0].cmd, "--model") || !strings.Contains(fm.opened[0].cmd, "gpt-6.3-astra") || !strings.Contains(fm.opened[0].cmd, "--dangerously-bypass-approvals-and-sandbox") {
		t.Fatalf("unexpected resume cmd: %s", fm.opened[0].cmd)
	}
	savedMeta := meta.LoadAll()[res.ID]
	if savedMeta.Name != "Auth audit (codex)" || session.HasLabel(savedMeta.Labels, "ax.parent") {
		t.Fatalf("expected saved fork name, got %+v", savedMeta)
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
