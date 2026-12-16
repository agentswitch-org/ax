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

	if _, err := readRemoteSessionMedia(context.Background(), localHost, "r1", workDir, "", "pipe.png", ".png", "image/png", "image", MediaOpenOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected FIFO to be rejected without blocking, got %v", err)
	}
	if _, err := readRemoteSessionMedia(context.Background(), localHost, "r1", workDir, "", "escape.png", ".png", "image/png", "image", MediaOpenOptions{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected symlink escape to be rejected, got %v", err)
	}
}
