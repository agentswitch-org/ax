package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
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
	peerStateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", peerStateDir)
	workDir := t.TempDir()
	now := time.Now().UTC()

	var peerPolicy atomic.Pointer[config.PeerPolicyConfig]
	peerPolicy.Store(&config.PeerPolicyConfig{})
	peerSvc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			c := config.Default()
			c.Mux = "none"
			c.PeerPolicy = *peerPolicy.Load()
			return c, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "r1", Harness: "codex", Dir: workDir, Last: now},
			}}
		},
	})

	var (
		gotArgv       []string
		gotStdin      []byte
		uploadCalls   int
		rawExecCalls  int
		customResp    []byte
		customExecErr error
	)
	setRemoteHostExecStdinForTest(t, func(ctx context.Context, argv []string, stdin []byte) ([]byte, error) {
		uploadCalls++
		gotArgv = append([]string(nil), argv...)
		gotStdin = append([]byte(nil), stdin...)
		if customExecErr != nil {
			return nil, customExecErr
		}
		if customResp != nil {
			return customResp, nil
		}
		var out bytes.Buffer
		if err := peerSvc.ServeAttachmentUpload(caller.SSHReceiver(ctx), bytes.NewReader(stdin), &out); err != nil {
			return nil, &exec.ExitError{Stderr: []byte("ax: " + err.Error() + "\n")}
		}
		// Normalize staged paths on Windows tests simulating a POSIX SSH peer.
		if runtime.GOOS == "windows" {
			var resp sshUploadResponse
			if err := json.Unmarshal(out.Bytes(), &resp); err == nil {
				for i := range resp.Attachments {
					resp.Attachments[i].Path = "/home/ops/.local/state/ax/uploads/" + filepath.Base(resp.Attachments[i].Path)
				}
				b, _ := json.Marshal(resp)
				return b, nil
			}
		}
		return out.Bytes(), nil
	})
	restoreExec := setRemoteHostExec(func(_ context.Context, _ []string) ([]byte, error) {
		rawExecCalls++
		return nil, errors.New("unexpected raw shell exec during SSH upload")
	})
	defer restoreExec()

	cfg := config.Default()
	cfg.Hosts = []config.Host{
		{Name: "worker-a", Transport: "ssh worker-a"},
		{Name: "win-a", Transport: "ssh win-a", Shell: "pwsh"},
	}
	svc := New(Options{
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			switch h.Name {
			case "worker-a":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Capability:    &wire.Capability{PeerScopes: AllScopes()},
					Sessions:      []wire.Session{{Details: session.Details{ID: "r1", Harness: "codex", Dir: "/work/app", Last: now}}},
				}, nil
			case "win-a":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					Sessions:      []wire.Session{{Details: session.Details{ID: "w1", Harness: "codex", Dir: `C:\work`, Last: now}}},
				}, nil
			default:
				return wire.Report{}, errors.New("unexpected host " + h.Name)
			}
		},
	})
	defer svc.peers.refreshes.Wait()
	svc.peers.mu.Lock()
	svc.peers.entries["worker-a"] = &peerSnapshot{
		status:      "online",
		lastFetched: now,
		nextRefresh: now.Add(time.Hour),
		capability:  &wire.Capability{PeerScopes: AllScopes()},
		sessions:    []session.Session{{Host: "worker-a", Details: session.Details{ID: "r1", Harness: "codex", Dir: "/work/app", Last: now}}},
	}
	svc.peers.entries["win-a"] = &peerSnapshot{
		status:      "online",
		lastFetched: now,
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

	// 1. Authorized multi-file upload invokes `serve --upload` (never `sh -c`) and writes exact files on peer.
	batch := []AttachmentUpload{
		{Name: "../../weird/notes.txt", MIME: "text/plain", Data: []byte("hello-remote-file")},
		{Name: "chart.png", MIME: "image/png", Data: []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")},
	}
	saved, err := svc.SaveSessionAttachments(context.Background(), "worker-a/r1", batch)
	if err != nil {
		t.Fatalf("SaveSessionAttachments(remote): %v", err)
	}
	if len(saved) != 2 {
		t.Fatalf("saved count = %d, want 2", len(saved))
	}
	if !strings.HasSuffix(saved[0].Path, "-notes.txt") || saved[0].Name != "notes.txt" || saved[0].Size != int64(len(batch[0].Data)) {
		t.Fatalf("unexpected remote result[0]: %+v", saved[0])
	}
	if !strings.HasSuffix(saved[1].Path, "-chart.png") || saved[1].Kind != "image" || saved[1].MIME != "image/png" {
		t.Fatalf("unexpected remote result[1]: %+v", saved[1])
	}
	if len(gotArgv) == 0 || gotArgv[0] != "ssh" || !strings.Contains(gotArgv[len(gotArgv)-1], "'serve' '--upload'") || strings.Contains(gotArgv[len(gotArgv)-1], "sh -c") {
		t.Fatalf("expected dedicated serve --upload command without sh -c, got argv=%v", gotArgv)
	}
	if !strings.Contains(gotArgv[len(gotArgv)-1], caller.Env+"=ssh:") {
		t.Fatalf("missing ssh caller marker on upload command: %q", gotArgv[len(gotArgv)-1])
	}
	if !bytes.HasSuffix(gotStdin, append(append([]byte(nil), batch[0].Data...), batch[1].Data...)) {
		t.Fatalf("framed stdin payload did not end with concatenated attachment bytes")
	}
	if rawExecCalls != 0 {
		t.Fatalf("unexpected raw shell exec calls: %d", rawExecCalls)
	}
	if runtime.GOOS != "windows" {
		gotBytes, rErr := os.ReadFile(saved[0].Path)
		if rErr != nil || !bytes.Equal(gotBytes, batch[0].Data) {
			t.Fatalf("staged file content = (%q, %v), want %q", gotBytes, rErr, batch[0].Data)
		}
	}

	// 2. Context capability defense-in-depth rejects missing interact or remote:write before SSH runs.
	beforeCalls := uploadCalls
	metaOnly, _ := CapabilitiesFromScopes([]string{ScopeMetadataWrite}, false)
	interactOnly, _ := CapabilitiesFromScopes([]string{ScopeSessionInteract}, false)
	if _, err := svc.SaveSessionAttachment(WithCapabilities(t.Context(), metaOnly), "worker-a/r1", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing interact scope err = %v, want ErrForbidden", err)
	}
	if _, err := svc.SaveSessionAttachment(WithCapabilities(t.Context(), interactOnly), "worker-a/r1", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrForbidden) {
		t.Fatalf("missing remote:write scope err = %v, want ErrForbidden", err)
	}
	if uploadCalls != beforeCalls {
		t.Fatalf("SSH upload executed despite missing caller context capabilities")
	}

	// 3. Unsupported legacy peer fails closed with NO fallback to raw shell script.
	beforeCalls = uploadCalls
	customExecErr = &exec.ExitError{Stderr: []byte("ax serve: unknown argument \"--upload\"\n")}
	if _, err := svc.SaveSessionAttachment(context.Background(), "worker-a/r1", "notes.txt", "text/plain", []byte("x")); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "upgrade ax on worker-a") {
		t.Fatalf("unsupported legacy peer err = %v, want ErrInvalidInput with upgrade hint", err)
	}
	if uploadCalls != beforeCalls+1 || rawExecCalls != 0 {
		t.Fatalf("legacy peer triggered fallback: uploadCalls=%d rawExecCalls=%d", uploadCalls-beforeCalls, rawExecCalls)
	}
	customExecErr = nil

	// 4. Malicious / malformed remote JSON responses are rejected cleanly.
	for _, tc := range []struct {
		name string
		resp string
	}{
		{"motd_banner", "Welcome!\n{\"attachments\":[{\"path\":\"/home/ops/.local/state/ax/uploads/0123456789ab-notes.txt\",\"name\":\"notes.txt\",\"mime\":\"text/plain\",\"size\":1,\"kind\":\"file\"}]}\n"},
		{"control_escape_path", `{"attachments":[{"path":"/home/ops/.local/state/ax/uploads/0123456789ab\u001b[31m-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"relative_path", `{"attachments":[{"path":"uploads/0123456789ab-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"traversal_path", `{"attachments":[{"path":"/home/ops/../etc/0123456789ab-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"root_dir_path", `{"attachments":[{"path":"/0123456789ab-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"non_hex_prefix", `{"attachments":[{"path":"/home/ops/.local/state/ax/uploads/zzzzzzzzzzzz-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"wrong_basename", `{"attachments":[{"path":"/home/ops/.local/state/ax/uploads/0123456789ab-evil.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}]}`},
		{"mismatched_size", `{"attachments":[{"path":"/home/ops/.local/state/ax/uploads/0123456789ab-notes.txt","name":"notes.txt","mime":"text/plain","size":999,"kind":"file"}]}`},
		{"wrong_count", `{"attachments":[]}`},
		{"unknown_field", `{"attachments":[{"path":"/home/ops/.local/state/ax/uploads/0123456789ab-notes.txt","name":"notes.txt","mime":"text/plain","size":1,"kind":"file"}],"extra":true}`},
	} {
		t.Run("bad_resp_"+tc.name, func(t *testing.T) {
			customResp = []byte(tc.resp)
			defer func() { customResp = nil }()
			if _, err := svc.SaveSessionAttachment(context.Background(), "worker-a/r1", "notes.txt", "text/plain", []byte("x")); err == nil {
				t.Fatalf("%s: expected error for malformed remote upload response", tc.name)
			}
		})
	}
}

type failingWriter struct{ err error }

func (f failingWriter) Write([]byte) (int, error) { return 0, f.err }

func TestServeAttachmentUploadPolicyValidationAndRollback(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	workDir := t.TempDir()
	now := time.Now().UTC()

	var (
		peerPolicy atomic.Pointer[config.PeerPolicyConfig]
		cfgErr     atomic.Pointer[error]
	)
	peerPolicy.Store(&config.PeerPolicyConfig{})
	svc := New(Options{
		LocalOnly: true,
		Mux:       mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			if ep := cfgErr.Load(); ep != nil && *ep != nil {
				return config.Config{}, *ep
			}
			c := config.Default()
			c.Mux = "none"
			c.PeerPolicy = *peerPolicy.Load()
			return c, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "r1", Harness: "codex", Dir: workDir, Last: now},
			}}
		},
	})

	uploadsDir := filepath.Join(stateDir, "ax", "uploads")
	assertNoUploads := func(t *testing.T, label string) {
		t.Helper()
		entries, err := os.ReadDir(uploadsDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s: ReadDir(%q): %v", label, uploadsDir, err)
		}
		if len(entries) != 0 {
			t.Fatalf("%s: expected 0 staged files, found %d", label, len(entries))
		}
	}

	makeStream := func(hdr string, body []byte) io.Reader {
		var b bytes.Buffer
		b.WriteString(hdr)
		b.WriteByte('\n')
		b.Write(body)
		return &b
	}

	// 1. Current peer_policy denials fail closed BEFORE reading stdin or creating files.
	for _, tc := range []struct {
		name   string
		policy config.PeerPolicyConfig
	}{
		{"read_only", config.PeerPolicyConfig{ReadOnly: true}},
		{"metadata_only", config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeMetadataWrite}}},
		{"lifecycle_only", config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeSessionLifecycle}}},
		{"invalid_scope", config.PeerPolicyConfig{Scopes: []string{"bogus:scope"}}},
	} {
		peerPolicy.Store(&tc.policy)
		var out bytes.Buffer
		err := svc.ServeAttachmentUpload(t.Context(), makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":2}]}`, []byte("hi")), &out)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("%s: ServeAttachmentUpload err = %v, want ErrForbidden", tc.name, err)
		}
		assertNoUploads(t, tc.name)
	}
	loadBoom := errors.New("broken config.toml")
	cfgErr.Store(&loadBoom)
	var out bytes.Buffer
	if err := svc.ServeAttachmentUpload(t.Context(), makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":2}]}`, []byte("hi")), &out); !errors.Is(err, ErrForbidden) {
		t.Fatalf("config load error err = %v, want ErrForbidden", err)
	}
	cfgErr.Store(nil)
	peerPolicy.Store(&config.PeerPolicyConfig{Scopes: []string{ScopeRead, ScopeSessionInteract}})

	// 2. Input bounds, unknown fields, multi-hop IDs, unknown session, and size overflows fail closed.
	tooManyItems := make([]sshUploadItemHeader, maxSSHUploadItems+1)
	for i := range tooManyItems {
		tooManyItems[i] = sshUploadItemHeader{Name: "f.txt", Size: 1}
	}
	tooManyJSON, _ := json.Marshal(sshUploadRequest{SessionID: "r1", Items: tooManyItems})
	oversizedHeader := `{"session_id":"r1","items":[{"name":"` + strings.Repeat("a", maxSSHUploadHeaderBytes) + `","size":1}]}`

	for _, tc := range []struct {
		name    string
		in      io.Reader
		wantErr error
	}{
		{"missing_newline", strings.NewReader(`{"session_id":"r1","items":[{"name":"a.txt","size":1}]}`), ErrInvalidInput},
		{"oversized_header", makeStream(oversizedHeader, []byte("x")), ErrInvalidInput},
		{"unknown_field", makeStream(`{"session_id":"r1","extra":1,"items":[{"name":"a.txt","size":1}]}`, []byte("x")), ErrInvalidInput},
		{"empty_session_id", makeStream(`{"session_id":"","items":[{"name":"a.txt","size":1}]}`, []byte("x")), ErrInvalidInput},
		{"multi_hop_session_id", makeStream(`{"session_id":"other/r1","items":[{"name":"a.txt","size":1}]}`, []byte("x")), ErrInvalidInput},
		{"flag_session_id", makeStream(`{"session_id":"-r1","items":[{"name":"a.txt","size":1}]}`, []byte("x")), ErrInvalidInput},
		{"empty_items", makeStream(`{"session_id":"r1","items":[]}`, nil), ErrInvalidInput},
		{"too_many_items", makeStream(string(tooManyJSON), nil), ErrInvalidInput},
		{"zero_size", makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":0}]}`, nil), ErrInvalidInput},
		{"negative_size", makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":-5}]}`, nil), ErrInvalidInput},
		{"single_item_too_large", makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":52428801}]}`, nil), ErrInvalidInput},
		{"batch_total_too_large", makeStream(`{"session_id":"r1","items":[{"name":"a.txt","size":52428800},{"name":"b.txt","size":1}]}`, nil), ErrInvalidInput},
		{"bad_mime_ctrl", makeStream(`{"session_id":"r1","items":[{"name":"a.txt","mime":"text/plain\r\nX:1","size":1}]}`, []byte("x")), ErrInvalidInput},
		{"unknown_session", makeStream(`{"session_id":"missing","items":[{"name":"a.txt","size":1}]}`, []byte("x")), ErrNotFound},
	} {
		out.Reset()
		err := svc.ServeAttachmentUpload(t.Context(), tc.in, &out)
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
		}
		assertNoUploads(t, tc.name)
	}

	// 3. Partial batch rollback on truncated second item, trailing garbage, and stdout write error.
	hdrTwo := `{"session_id":"r1","items":[{"name":"first.txt","mime":"text/plain","size":5},{"name":"second.txt","mime":"text/plain","size":5}]}`
	out.Reset()
	if err := svc.ServeAttachmentUpload(t.Context(), makeStream(hdrTwo, []byte("hello12")), &out); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("truncated second file err = %v, want ErrInvalidInput", err)
	}
	assertNoUploads(t, "truncated_second_file")

	out.Reset()
	if err := svc.ServeAttachmentUpload(t.Context(), makeStream(hdrTwo, []byte("helloworldEXTRA")), &out); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("trailing garbage err = %v, want ErrInvalidInput", err)
	}
	assertNoUploads(t, "trailing_garbage")

	writeBoom := errors.New("broken pipe")
	if err := svc.ServeAttachmentUpload(t.Context(), makeStream(hdrTwo, []byte("helloworld")), failingWriter{err: writeBoom}); !errors.Is(err, writeBoom) {
		t.Fatalf("stdout write error = %v, want %v", err, writeBoom)
	}
	assertNoUploads(t, "stdout_write_error")

	// 4. Valid two-file batch commits cleanly and returns exact JSON response.
	out.Reset()
	if err := svc.ServeAttachmentUpload(t.Context(), makeStream(hdrTwo, []byte("helloworld")), &out); err != nil {
		t.Fatalf("valid batch ServeAttachmentUpload: %v", err)
	}
	var resp sshUploadResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal upload response: %v (raw=%q)", err, out.String())
	}
	if len(resp.Attachments) != 2 || resp.Attachments[0].Name != "first.txt" || resp.Attachments[1].Name != "second.txt" {
		t.Fatalf("unexpected upload response: %+v", resp)
	}
	for i, wantBody := range []string{"hello", "world"} {
		got, err := os.ReadFile(resp.Attachments[i].Path)
		if err != nil || string(got) != wantBody {
			t.Fatalf("staged file %d = (%q, %v), want %q", i, got, err, wantBody)
		}
	}
}

func TestSeekBoundedAndReadSeekers(t *testing.T) {
	seekers := []struct {
		name string
		rs   io.Seeker
	}{
		{"remoteMediaReadSeeker", &remoteMediaReadSeeker{size: 100}},
		{"relaySliceReadSeeker", &relaySliceReadSeeker{size: 100}},
	}
	for _, tc := range seekers {
		t.Run(tc.name, func(t *testing.T) {
			if pos, err := tc.rs.Seek(10, io.SeekStart); err != nil || pos != 10 {
				t.Fatalf("SeekStart(10) = (%d, %v)", pos, err)
			}
			if pos, err := tc.rs.Seek(15, io.SeekCurrent); err != nil || pos != 25 {
				t.Fatalf("SeekCurrent(15) = (%d, %v)", pos, err)
			}
			if pos, err := tc.rs.Seek(-5, io.SeekEnd); err != nil || pos != 95 {
				t.Fatalf("SeekEnd(-5) = (%d, %v)", pos, err)
			}
			if _, err := tc.rs.Seek(-1, io.SeekStart); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("negative seek error = %v, want ErrInvalidInput", err)
			}
			if _, err := tc.rs.Seek(0, 99); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("invalid whence error = %v, want ErrInvalidInput", err)
			}
		})
	}
}
