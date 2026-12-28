package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

type failingReader struct{ readCalled atomic.Bool }

func (r *failingReader) Read([]byte) (int, error) {
	r.readCalled.Store(true)
	return 0, errors.New("should not read dimensions when forbidden")
}

func TestPeerPolicyServeManagedTerminalEnforcesInteractScope(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", cfgPath)

	// 1. read_only = true denies ServeManagedTerminal BEFORE reading dimensions.
	if err := os.WriteFile(cfgPath, []byte("[peer_policy]\nread_only = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := &failingReader{}
	var out bytes.Buffer
	err := ServeManagedTerminal(t.Context(), "11111111-1111-4111-8111-111111111111", "run-1", in, &out)
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("read_only ServeManagedTerminal err = %v, want ErrForbidden", err)
	}
	if in.readCalled.Load() {
		t.Fatal("ServeManagedTerminal read dimensions despite read_only peer_policy")
	}

	// 2. Scopes without session:interact also deny BEFORE reading dimensions.
	if err := os.WriteFile(cfgPath, []byte("[peer_policy]\nscopes = [\"metadata:write\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in = &failingReader{}
	err = ServeManagedTerminal(t.Context(), "11111111-1111-4111-8111-111111111111", "run-1", in, &out)
	if !errors.Is(err, ErrForbidden) || in.readCalled.Load() {
		t.Fatalf("no-interact ServeManagedTerminal err = %v, readCalled=%v", err, in.readCalled.Load())
	}

	// 3. Invalid config fails closed with ErrForbidden.
	if err := os.WriteFile(cfgPath, []byte("[peer_policy\nbroken toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	in = &failingReader{}
	err = ServeManagedTerminal(t.Context(), "11111111-1111-4111-8111-111111111111", "run-1", in, &out)
	if !errors.Is(err, ErrForbidden) || in.readCalled.Load() {
		t.Fatalf("broken config ServeManagedTerminal err = %v, readCalled=%v", err, in.readCalled.Load())
	}
}

func TestPeerPolicyServeRunControlActionScopes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	var policyPtr atomic.Pointer[config.PeerPolicyConfig]
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeSessionInteract}})

	svc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.PeerPolicy = *policyPtr.Load()
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	// session:interact only: stop is forbidden, permissions passes policy gate, unknown action fails closed.
	var out bytes.Buffer
	if err := svc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"stop"}`), &out); !errors.Is(err, ErrForbidden) {
		t.Fatalf("interact-only stop err = %v, want ErrForbidden", err)
	}
	if err := svc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"permissions","mode":"on"}`), &out); errors.Is(err, ErrForbidden) {
		t.Fatalf("interact-only permissions should not be forbidden, got %v", err)
	}
	if err := svc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"bogus"}`), &out); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("unknown action err = %v, want ErrInvalidInput", err)
	}

	// session:lifecycle only: permissions is forbidden, stop passes policy gate.
	policyPtr.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeSessionLifecycle}})
	if err := svc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"permissions","mode":"on"}`), &out); !errors.Is(err, ErrForbidden) {
		t.Fatalf("lifecycle-only permissions err = %v, want ErrForbidden", err)
	}
	if err := svc.ServeRunControl(t.Context(), strings.NewReader(`{"session_id":"s1","run_id":"r1","action":"stop"}`), &out); errors.Is(err, ErrForbidden) {
		t.Fatalf("lifecycle-only stop should not be forbidden, got %v", err)
	}
}

func TestPeerPolicySSHActionMarkersAndGatewayPeerScopes(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	sshHost := config.Host{Name: "box", Transport: "ssh box", Shell: "posix"}
	cfg := config.Default()
	cfg.Hosts = []config.Host{sshHost}

	// 1. remoteAXAction attaches AX_ORIGIN_CLIENT=ssh: even with empty context.Background().
	cmd, err := remoteAXAction(context.Background(), sshHost, false, "tag", "s1", "--name=x")
	if err != nil {
		t.Fatalf("remoteAXAction: %v", err)
	}
	joined := strings.Join(cmd.argv(), " ")
	if !strings.Contains(joined, caller.Env+"=ssh:") {
		t.Fatalf("remoteAXAction missing ssh caller marker: %q", joined)
	}
	// Read-only remoteAXCommand keeps no caller marker.
	readCmd, err := remoteAXCommand(sshHost, false, "list", "--json")
	if err != nil {
		t.Fatalf("remoteAXCommand: %v", err)
	}
	if strings.Contains(strings.Join(readCmd.argv(), " "), caller.Env) {
		t.Fatalf("remoteAXCommand unexpectedly attached caller marker: %q", readCmd.argv())
	}

	// 2. UpdatePeerMeta (tag + archive) and editPeer (kill + unarchive) carry AX_ORIGIN_CLIENT=ssh:.
	var seen []string
	restoreExec := setRemoteHostExec(func(_ context.Context, argv []string) ([]byte, error) {
		seen = append(seen, strings.Join(argv, " "))
		return nil, nil
	})
	defer restoreExec()

	newName := "renamed"
	archived := true
	if err := UpdatePeerMeta(context.Background(), cfg, "box", "s1", MetaPatch{Name: &newName, Archived: &archived}); err != nil {
		t.Fatalf("UpdatePeerMeta: %v", err)
	}
	if err := editPeer(context.Background(), sshHost, "kill", []string{"s1"}, peerActionTimeout); err != nil {
		t.Fatalf("editPeer(kill): %v", err)
	}
	if len(seen) != 3 {
		t.Fatalf("expected 3 ssh calls (tag, archive, kill), got %d: %v", len(seen), seen)
	}
	for _, s := range seen {
		if !strings.Contains(s, caller.Env+"=ssh:") {
			t.Fatalf("SSH mutation missing ssh caller marker: %q", s)
		}
	}

	// 3. peerSend preserves ErrForbidden when peer exits nonzero with "ax: forbidden: ...".
	restoreForbidden := setRemoteHostExec(func(_ context.Context, _ []string) ([]byte, error) {
		return nil, &exec.ExitError{Stderr: []byte("ax: forbidden: peer policy denies session:interact\n")}
	})
	defer restoreForbidden()
	if err := peerSend(context.Background(), cfg, "box", "s1", SendOptions{Text: "hi", Enter: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("peerSend forbidden err = %v, want ErrForbidden", err)
	}

	// 4. Gateway-side PeerScopes enforcement for raw SSH upload (media.go) and SSH fork import (fork.go).
	var peerScopes atomic.Value
	peerScopes.Store([]string{ScopeRead}) // read-only modern peer

	var scriptCalls atomic.Int32
	setRemoteHostExecStdinForTest(t, func(_ context.Context, _ []string, _ []byte) ([]byte, error) {
		scriptCalls.Add(1)
		return []byte("/home/user/.local/state/ax/uploads/abc-notes.txt\n"), nil
	})
	restoreExec2 := setRemoteHostExec(func(_ context.Context, _ []string) ([]byte, error) {
		scriptCalls.Add(1)
		return nil, nil
	})
	defer restoreExec2()

	workDir := t.TempDir()
	srcFile := filepath.Join(workDir, "src.jsonl")
	if err := os.WriteFile(srcFile, []byte(`{"type":"user","timestamp":"2026-12-16T05:00:00Z","message":{"role":"user","content":"hi"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			c := config.Default()
			c.NodeID = "gw-policy-node"
			c.Mux = "none"
			c.Hosts = []config.Host{sshHost}
			return c, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "local-1", Harness: "claude", Dir: workDir},
				Format:  "claude",
				File:    srcFile,
			}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "box-node-1",
				Capability: &wire.Capability{
					PeerScopes: peerScopes.Load().([]string),
				},
				Sessions: []wire.Session{{
					Details: session.Details{ID: "r1", Harness: "codex"},
				}},
			}, nil
		},
	})
	defer svc.peers.refreshes.Wait()

	// Media upload over SSH denied by PeerScopes BEFORE any upload shell script executes.
	scriptCalls.Store(0)
	if _, err := svc.SaveSessionAttachment(t.Context(), "box/r1", "notes.txt", "text/plain", []byte("hello")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("SSH upload under read-only PeerScopes err = %v, want ErrForbidden", err)
	}
	if scriptCalls.Load() != 0 {
		t.Fatalf("SSH upload executed %d remote scripts despite PeerScopes denial", scriptCalls.Load())
	}

	// Fork over SSH denied by PeerScopes when session:lifecycle is absent, BEFORE verifyRemoteDir / peerImportIR.
	peerScopes.Store([]string{ScopeRead, ScopeSessionInteract})
	svc.peers.mu.Lock()
	delete(svc.peers.entries, "box")
	svc.peers.mu.Unlock()
	scriptCalls.Store(0)
	if _, err := svc.Fork(t.Context(), ForkOptions{ID: "local-1", DestHost: "box", Harness: "codex", Dir: "/work"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("SSH fork without session:lifecycle PeerScope err = %v, want ErrForbidden", err)
	}
	if scriptCalls.Load() != 0 {
		t.Fatalf("SSH fork executed %d remote commands despite PeerScopes denial", scriptCalls.Load())
	}
}

func TestPeerPolicyServiceContextDefenseInDepth(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	svc := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "none"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})

	interactOnly, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract}, false)
	lifecycleOnly, _ := CapabilitiesFromScopes([]string{ScopeSessionLifecycle}, false)
	metaOnly, _ := CapabilitiesFromScopes([]string{ScopeMetadataWrite}, false)

	// ControlRun defense-in-depth.
	if err := svc.ControlRun(WithCapabilities(t.Context(), interactOnly), RunControl{SessionID: "s1", RunID: "r1", Action: "stop"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ControlRun stop without lifecycle err = %v, want ErrForbidden", err)
	}
	if err := svc.ControlRun(WithCapabilities(t.Context(), lifecycleOnly), RunControl{SessionID: "s1", RunID: "r1", Action: "permissions", Mode: "on"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ControlRun permissions without interact err = %v, want ErrForbidden", err)
	}
	if err := svc.ControlRun(WithCapabilities(t.Context(), lifecycleOnly), RunControl{SessionID: "box/s1", RunID: "r1", Action: "stop"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("ControlRun remote without remote:write err = %v, want ErrForbidden", err)
	}

	// Send defense-in-depth.
	if err := svc.Send(WithCapabilities(t.Context(), metaOnly), SendOptions{ID: "s1", Text: "hi", Enter: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Send without interact err = %v, want ErrForbidden", err)
	}
	if err := svc.Send(WithCapabilities(t.Context(), interactOnly), SendOptions{ID: "s1", Text: "hi", Enter: true, ResumeIfStopped: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Send ResumeIfStopped without lifecycle err = %v, want ErrForbidden", err)
	}
	if err := svc.Send(WithCapabilities(t.Context(), interactOnly), SendOptions{ID: "box/s1", Text: "hi", Enter: true}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Send remote without remote:write err = %v, want ErrForbidden", err)
	}

	// TargetAction defense-in-depth.
	if _, err := svc.TargetAction(WithCapabilities(t.Context(), metaOnly), TargetActionOptions{Action: "focus_pane"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("TargetAction focus_pane without interact err = %v, want ErrForbidden", err)
	}
	if _, err := svc.TargetAction(WithCapabilities(t.Context(), interactOnly), TargetActionOptions{Action: "split_h"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("TargetAction split_h without location:write err = %v, want ErrForbidden", err)
	}
	locOnly, _ := CapabilitiesFromScopes([]string{ScopeLocationWrite}, false)
	if _, err := svc.TargetAction(WithCapabilities(t.Context(), locOnly), TargetActionOptions{Action: "split_h", Harness: "claude"}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("TargetAction split_h with harness without lifecycle err = %v, want ErrForbidden", err)
	}

	// Restore defense-in-depth.
	if _, err := svc.Restore(WithCapabilities(t.Context(), interactOnly), RestoreOptions{}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Restore without lifecycle err = %v, want ErrForbidden", err)
	}
	if _, err := svc.Restore(WithCapabilities(t.Context(), lifecycleOnly), RestoreOptions{IncludeRemote: BoolPtr(true)}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Restore IncludeRemote without remote:write err = %v, want ErrForbidden", err)
	}
	if _, err := svc.Restore(WithCapabilities(t.Context(), lifecycleOnly), RestoreOptions{CreateMissing: BoolPtr(true)}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("Restore CreateMissing without location:write err = %v, want ErrForbidden", err)
	}
}
