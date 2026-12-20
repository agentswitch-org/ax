package service

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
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
	validSVG := filepath.Join(chartsDir, "icon.svg")
	if err := os.WriteFile(validSVG, []byte("<?xml version=\"1.0\"?>\n<!-- ok -->\n<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>"), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeSVG := filepath.Join(chartsDir, "embedded.svg")
	if err := os.WriteFile(fakeSVG, []byte("<html><body><svg></svg></body></html>"), 0o600); err != nil {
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

	rootLink := filepath.Join(outsideDir, "root-alias")
	if err := os.Symlink(string(filepath.Separator), rootLink); err != nil {
		t.Fatal(err)
	}
	for _, r := range sessionMediaRoots(rootLink, "") {
		if r == rootLink || isFilesystemRoot(r) {
			t.Fatalf("expected symlink to filesystem root to be rejected, got %q", r)
		}
	}
	if got := transcriptArtifactRoot(filepath.FromSlash("/work/.system_generated-backup/logs/t.jsonl")); got != filepath.FromSlash("/work/.system_generated-backup/logs") {
		t.Fatalf("unexpected transcript root for .system_generated-backup: %q", got)
	}
	if got := transcriptArtifactRoot(filepath.FromSlash("/work/brain/s1/.system_generated/logs/t.jsonl")); got != filepath.FromSlash("/work/brain/s1") {
		t.Fatalf("unexpected transcript root for .system_generated/logs: %q", got)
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

	mfSVG, err := svc.OpenSessionMedia(ctx, "sess-media", "charts/icon.svg")
	if err != nil {
		t.Fatalf("OpenSessionMedia(valid svg): %v", err)
	}
	_ = mfSVG.Close()

	if _, err := svc.OpenSessionMedia(ctx, "sess-media", "charts/embedded.svg"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for HTML containing <svg>, got %v", err)
	}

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
	if _, err := svc.OpenSessionMedia(ctx, "sess-media", `\\evil-host\share\photo.png`); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for UNC backslash media path, got %v", err)
	}
	if _, err := svc.OpenSessionMedia(ctx, "sess-media", `//evil-host/share/photo.png`); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for UNC slash media path, got %v", err)
	}
}

func TestGeneratedMediaOwnershipAndThumbnail(t *testing.T) {
	store, work := t.TempDir(), t.TempDir()
	t.Setenv("CODEX_HOME", store)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "01900000-0000-7000-8000-000000000001"
	const other = "01900000-0000-7000-8000-000000000002"
	out := filepath.Join(store, "generated_images", id)
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 1024, 512))
	rng := rand.New(rand.NewPCG(7, 3))
	for i := 0; i < len(img.Pix); i += 4 {
		v := rng.Uint32()
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = byte(v), byte(v>>8), byte(v>>16), 255
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(out, "art.png")
	if err := os.WriteFile(name, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: id, Harness: "custom", Dir: work}, Format: "codex"},
				{Details: session.Details{ID: other, Harness: "codex", Dir: store}, Format: "codex"},
			}
		},
	})
	ctx := t.Context()
	thumb, err := svc.OpenSessionMediaWithOptions(ctx, id, name, MediaOpenOptions{Thumbnail: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = thumb.Close() }()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(thumb.Data))
	if err != nil || format != "jpeg" || thumb.ContentType != "image/jpeg" || cfg.Width != 640 || cfg.Height != 320 || len(thumb.Data) >= buf.Len()/2 {
		t.Fatalf("thumbnail %dx%d, %d of %d bytes: %v", cfg.Width, cfg.Height, len(thumb.Data), buf.Len(), err)
	}
	full, err := svc.OpenSessionMedia(ctx, id, name)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = full.Close() }()
	if full.File == nil || full.Size != int64(buf.Len()) {
		t.Fatal("full image replaced by thumbnail")
	}
	if _, err := svc.OpenSessionMedia(ctx, other, name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other Session could open generated media: %v", err)
	}
	if got := mediaHeaderMIME(".png", []byte{0xff, 0xd8, 0xff, 0xe0}); got != "image/jpeg" {
		t.Fatalf("JPEG saved as PNG: %q", got)
	}
	if mediaHeaderMIME(".png", []byte("<svg></svg>")) != "" {
		t.Fatal("accepted markup as raster")
	}
}

func TestSharedMediaIsBoundToSessionPathAndRevision(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	work := t.TempDir()
	original := filepath.Join(work, "test.png")
	target := filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "session-media", sharedMediaKey("s1", original))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{original, target} {
		if err := os.WriteFile(name, []byte("fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(name, time.Unix(100, 0), time.Unix(100, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if f := sharedMediaFile("s1", original); f == nil {
		t.Fatal("expected Session copy")
	} else {
		_ = f.Close()
	}
	if sharedMediaFile("s2", original) != nil || sharedMediaFile("s1", filepath.Join(work, "other.png")) != nil {
		t.Fatal("shared media crossed ownership or path")
	}
	if err := os.Chtimes(original, time.Unix(200, 0), time.Unix(200, 0)); err != nil {
		t.Fatal(err)
	}
	if sharedMediaFile("s1", original) != nil {
		t.Fatal("stale shared media")
	}
}

func TestMediaOpenCancellationClosesLateFile(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "late")
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		resume := make(chan struct{})
		_, err := boundedMediaOpen(ctx, func() (*os.File, error) {
			cancel()
			<-resume
			return file, nil
		})
		close(resume)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("open: %v", err)
		}
		synctest.Wait()
		// Read checks Go's closed state. Stat on Windows queries the OS
		// handle directly and may return ERROR_INVALID_HANDLE instead.
		if _, err := file.Read(make([]byte, 1)); !errors.Is(err, os.ErrClosed) {
			t.Fatalf("read after canceled open: got %v, want os.ErrClosed", err)
		}
	})
}

func TestSaveSessionAttachmentRemotePeer(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var gotArgv []string
	var gotStdin []byte
	var cleanupCalls int
	var stageCalls int
	failSecond := false
	maliciousResp := ""

	remoteHostExecMu.Lock()
	prevStdin := remoteHostExecStdin
	prevExec := remoteHostExec
	remoteHostExecStdin = func(_ context.Context, argv []string, stdin []byte) ([]byte, error) {
		stageCalls++
		gotArgv = argv
		gotStdin = append([]byte(nil), stdin...)
		if failSecond && stageCalls == 2 {
			return nil, errors.New("disk full")
		}
		if maliciousResp != "" {
			return []byte(maliciousResp), nil
		}
		cmdStr := argv[len(argv)-1]
		idx := strings.Index(cmdStr, " _ '")
		if idx >= 0 {
			rest := cmdStr[idx+len(" _ '"):]
			if end := strings.IndexByte(rest, '\''); end >= 0 {
				return []byte("/home/ops/.local/state/ax/uploads/" + rest[:end] + "\n"), nil
			}
		}
		return []byte("/home/ops/.local/state/ax/uploads/fallback-notes.txt\n"), nil
	}
	remoteHostExec = func(_ context.Context, argv []string) ([]byte, error) {
		cleanupCalls++
		return nil, nil
	}
	remoteHostExecMu.Unlock()
	t.Cleanup(func() {
		remoteHostExecMu.Lock()
		remoteHostExecStdin = prevStdin
		remoteHostExec = prevExec
		remoteHostExecMu.Unlock()
	})

	cfg := config.Default()
	cfg.Hosts = []config.Host{
		{Name: "worker-a", Transport: "ssh worker-a"},
		{Name: "win-a", Transport: "ssh win-a", Shell: "pwsh"},
	}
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
	svc.peers.entries["win-a"] = &peerSnapshot{
		status:      "online",
		nextRefresh: now.Add(time.Hour),
		sessions:    []session.Session{{Host: "win-a", Details: session.Details{ID: "w1", Harness: "codex", Dir: `C:\work`, Last: now}}},
	}
	svc.peers.mu.Unlock()

	if _, err := svc.SaveSessionAttachment(context.Background(), "worker-a/missing", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for unknown remote session, got %v", err)
	}
	if _, err := svc.SaveSessionAttachment(context.Background(), "win-a/w1", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for pwsh host upload, got %v", err)
	}

	payload := []byte("hello-remote-file")
	att, err := svc.SaveSessionAttachment(context.Background(), "worker-a/r1", "notes.txt", "text/plain", payload)
	if err != nil {
		t.Fatalf("SaveSessionAttachment(remote): %v", err)
	}
	if !strings.HasPrefix(att.Path, "/home/ops/.local/state/ax/uploads/") || !strings.HasSuffix(att.Path, "-notes.txt") {
		t.Fatalf("unexpected remote path: %+v", att)
	}
	if !bytes.Equal(gotStdin, payload) || len(gotArgv) == 0 || gotArgv[0] != "ssh" || !strings.HasPrefix(gotArgv[len(gotArgv)-1], "sh -c ") {
		t.Fatalf("unexpected remote exec: argv=%v stdin=%q", gotArgv, string(gotStdin))
	}

	maliciousResp = "banner\n/home/ops/.local/state/ax/uploads/bad\x1b[31m-notes.txt\n"
	if _, err := svc.SaveSessionAttachment(context.Background(), "worker-a/r1", "notes.txt", "text/plain", payload); err == nil {
		t.Fatal("expected multiline/control remote staged path to be rejected")
	}
	maliciousResp = ""

	stageCalls = 0
	cleanupCalls = 0
	failSecond = true
	_, err = svc.SaveSessionAttachments(context.Background(), "worker-a/r1", []AttachmentUpload{
		{Name: "a.txt", MIME: "text/plain", Data: []byte("a")},
		{Name: "b.txt", MIME: "text/plain", Data: []byte("b")},
	})
	if err == nil {
		t.Fatal("expected batch error when second remote file fails")
	}
	if cleanupCalls == 0 {
		t.Fatal("expected remote rollback cleanup to run after partial batch failure")
	}
}
