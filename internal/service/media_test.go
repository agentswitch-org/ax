package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSaveAndOpenSessionMediaLocal(t *testing.T) {
	outsideDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()

	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	chartsDir := filepath.Join(workDir, "charts")
	if err := os.MkdirAll(chartsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inWork := filepath.Join(chartsDir, "plot.png")
	if err := os.WriteFile(inWork, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(workDir, ".env")
	if err := os.WriteFile(envPath, []byte("SECRET=1"), 0o600); err != nil {
		t.Fatal(err)
	}
	disguisedLink := filepath.Join(workDir, "disguised.png")
	if err := os.Symlink(".env", disguisedLink); err != nil {
		t.Fatal(err)
	}
	outsidePNG := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsidePNG, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(workDir, "escape.png")
	if err := os.Symlink(outsidePNG, escapeLink); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "sess-media", Harness: "claude", Dir: workDir, Last: now},
			}}
		},
	})

	ctx := context.Background()
	att, err := svc.SaveSessionAttachment(ctx, "sess-media", "../../weird name/shot (1).PNG", "image/png", pngBytes)
	if err != nil {
		t.Fatalf("SaveSessionAttachment: %v", err)
	}
	if att.Kind != "image" || att.MIME != "image/png" || !strings.HasSuffix(att.Path, ".png") || strings.Contains(filepath.Base(att.Path), "..") {
		t.Fatalf("unexpected attachment result: %+v", att)
	}

	mfUploaded, err := svc.OpenSessionMedia(ctx, "sess-media", att.Path)
	if err != nil {
		t.Fatalf("OpenSessionMedia(uploaded): %v", err)
	}
	_ = mfUploaded.Close()
	if mfUploaded.ContentType != "image/png" || mfUploaded.Kind != "image" {
		t.Fatalf("unexpected uploaded media: %+v", mfUploaded)
	}

	mfRel, err := svc.OpenSessionMedia(ctx, "sess-media", "charts/plot.png")
	if err != nil {
		t.Fatalf("OpenSessionMedia(relative): %v", err)
	}
	_ = mfRel.Close()

	mfFileURI, err := svc.OpenSessionMedia(ctx, "sess-media", "file://"+inWork)
	if err != nil {
		t.Fatalf("OpenSessionMedia(file URI): %v", err)
	}
	_ = mfFileURI.Close()

	if _, err := svc.OpenSessionMedia(ctx, "sess-media", envPath); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for .env, got %v", err)
	}
	if _, err := svc.OpenSessionMedia(ctx, "sess-media", disguisedLink); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for disguised .png -> .env symlink, got %v", err)
	}
	if _, err := svc.OpenSessionMedia(ctx, "sess-media", outsidePNG); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for outside png, got %v", err)
	}
	if _, err := svc.OpenSessionMedia(ctx, "sess-media", escapeLink); err == nil {
		t.Fatal("expected symlink escape outside session root to be rejected")
	}
}

func TestSaveSessionAttachmentRemotePeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var gotArgv []string
	var gotStdin []byte
	remoteHostExecMu.Lock()
	prev := remoteHostExecStdin
	remoteHostExecStdin = func(_ context.Context, argv []string, stdin []byte) ([]byte, error) {
		gotArgv = argv
		gotStdin = append([]byte(nil), stdin...)
		script := argv[len(argv)-1]
		idx := strings.Index(script, `out="$d/"'`)
		if idx >= 0 {
			rest := script[idx+len(`out="$d/"'`):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				return []byte("/home/worker/.local/state/ax/uploads/" + rest[:end] + "\n"), nil
			}
		}
		return []byte("/home/worker/.local/state/ax/uploads/fallback-notes.txt\n"), nil
	}
	remoteHostExecMu.Unlock()
	t.Cleanup(func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prev
		remoteHostExecMu.Unlock()
	})

	cfg := config.Default()
	cfg.Hosts = []config.Host{{Name: "worker-a", Transport: "ssh worker-a"}}
	now := time.Now().UTC()
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	svc.peers.mu.Lock()
	svc.peers.entries["worker-a"] = &peerSnapshot{
		status:      "online",
		nextRefresh: now.Add(time.Hour),
		sessions:    []session.Session{{Host: "worker-a", Details: session.Details{ID: "r1", Harness: "codex", Dir: "/work/app", Last: now}}},
	}
	svc.peers.mu.Unlock()

	if _, err := svc.SaveSessionAttachment(context.Background(), "worker-a/missing", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown remote session, got %v", err)
	}

	payload := []byte("hello-remote-file")
	att, err := svc.SaveSessionAttachment(context.Background(), "worker-a/r1", "notes.txt", "text/plain", payload)
	if err != nil {
		t.Fatalf("SaveSessionAttachment(remote): %v", err)
	}
	if !strings.HasPrefix(att.Path, "/home/worker/.local/state/ax/uploads/") || !strings.HasSuffix(att.Path, "-notes.txt") {
		t.Fatalf("unexpected remote path: %+v", att)
	}
	if !bytes.Equal(gotStdin, payload) || len(gotArgv) == 0 || gotArgv[0] != "ssh" {
		t.Fatalf("unexpected remote exec: argv=%v stdin=%q", gotArgv, string(gotStdin))
	}
}
