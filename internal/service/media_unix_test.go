//go:build unix

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestReadRemoteSessionMediaConfinedAndRanged(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}
	workDir := t.TempDir()
	outsideDir := t.TempDir()
	pngHead := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	body := append(append([]byte(nil), pngHead...), bytes.Repeat([]byte("A"), 8192)...)
	imgPath := filepath.Join(workDir, "big.png")
	if err := os.WriteFile(imgPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	fifoPath := filepath.Join(workDir, "pipe.png")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}
	outsidePNG := filepath.Join(outsideDir, "secret.png")
	if err := os.WriteFile(outsidePNG, body, 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(workDir, "escape.png")
	if err := os.Symlink(outsidePNG, escapeLink); err != nil {
		t.Fatal(err)
	}

	localHost := config.Host{Name: "worker-a", Transport: "env"}
	mfMeta, err := readRemoteSessionMedia(context.Background(), localHost, "r1", workDir, "", "big.png", ".png", "image/png", "image", MediaOpenOptions{MetaOnly: true})
	if err != nil {
		t.Fatalf("readRemoteSessionMedia(MetaOnly): %v", err)
	}
	if mfMeta.Size != int64(len(body)) || mfMeta.Reader == nil || mfMeta.ModTime.IsZero() {
		t.Fatalf("unexpected MetaOnly media: size=%d reader=%v mod=%v", mfMeta.Size, mfMeta.Reader != nil, mfMeta.ModTime)
	}
	if _, err := mfMeta.Reader.Seek(5000, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	sliceBuf := make([]byte, 128)
	n, err := io.ReadFull(mfMeta.Reader, sliceBuf)
	if err != nil || n != 128 || !bytes.Equal(sliceBuf, body[5000:5128]) {
		t.Fatalf("ranged slice mismatch: n=%d err=%v", n, err)
	}

	const codexID = "01900000-0000-7000-8000-000000000001"
	t.Setenv("CODEX_HOME", outsideDir)
	out := filepath.Join(outsideDir, "generated_images", codexID)
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	generated := filepath.Join(out, "photo.png")
	if err := os.WriteFile(generated, body, 0o600); err != nil {
		t.Fatal(err)
	}
	opts := MediaOpenOptions{HasRange: true, RangeStart: 5000, RangeEnd: 5127, codexID: codexID}
	art, err := readRemoteSessionMedia(t.Context(), localHost, codexID, workDir, "", generated, ".png", "image/png", "image", opts)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = art.Close() }()
	if _, err := art.Reader.Seek(5000, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(art.Reader, sliceBuf); err != nil || !bytes.Equal(sliceBuf, body[5000:5128]) {
		t.Fatalf("generated media range: %v", err)
	}
	for _, other := range []string{"", "01900000-0000-7000-8000-000000000002"} {
		if _, err := readRemoteSessionMedia(t.Context(), localHost, other, outsideDir, "", generated, ".png", "image/png", "image", MediaOpenOptions{codexID: other}); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("unrelated Session %q: %v", other, err)
		}
	}

	if _, err := readRemoteSessionMedia(context.Background(), localHost, "r1", workDir, "", "pipe.png", ".png", "image/png", "image", MediaOpenOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected FIFO to be rejected without blocking, got %v", err)
	}
	if _, err := readRemoteSessionMedia(context.Background(), localHost, "r1", workDir, "", "escape.png", ".png", "image/png", "image", MediaOpenOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected symlink escape to be rejected, got %v", err)
	}
}

func TestStageLocalUploadsRejectsSymlinkedUploadsDir(t *testing.T) {
	stateDir := t.TempDir()
	outsideDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	axState := filepath.Join(stateDir, "ax")
	if err := os.MkdirAll(axState, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(axState, "uploads")); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		LocalOnly:     true,
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	if _, err := svc.SaveSessionAttachment(t.Context(), "", "notes.txt", "text/plain", []byte("blocked")); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("symlinked uploads dir err = %v, want ErrInvalidInput", err)
	}
	entries, err := os.ReadDir(outsideDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("file written through symlinked uploads dir: %v", entries)
	}
}
