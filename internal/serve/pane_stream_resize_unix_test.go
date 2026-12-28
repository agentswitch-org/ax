//go:build !windows

package serve

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/service"
)

func TestResizeDetachedTmuxWindowClampsConsistently(t *testing.T) {
	bin, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("requires tmux")
	}
	dir, err := os.MkdirTemp("/tmp", "ax-size-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cfg := service.PaneStreamConfig{
		TmuxBin:   bin,
		Socket:    filepath.Join(dir, "s"),
		SessionID: "$0",
		WindowID:  "@0",
		PaneID:    "%0",
	}
	cmd := exec.CommandContext(t.Context(), bin, "-S", cfg.Socket, "-f", "/dev/null",
		"new-session", "-d", "-x", "80", "-y", "24", "exec sleep 60")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("private tmux: %v: %s", err, out)
	}
	defer exec.Command(bin, "-S", cfg.Socket, "kill-server").Run()
	for _, size := range []struct{ cols, rows, wantCols, wantRows int }{
		{0, 20, 80, 24},
		{10, 2, 20, 5},
		{600, 300, 400, 200},
	} {
		if err := resizeDetachedTmuxWindow(t.Context(), cfg, size.cols, size.rows); err != nil {
			t.Fatal(err)
		}
		got := queryTmuxPaneState(t.Context(), cfg)
		if got.Cols != size.wantCols || got.Rows != size.wantRows {
			t.Fatalf("resize %dx%d: got %dx%d, want %dx%d", size.cols, size.rows,
				got.Cols, got.Rows, size.wantCols, size.wantRows)
		}
	}
}
