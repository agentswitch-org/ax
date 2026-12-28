//go:build darwin || linux

package finder

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/testcmd"
	"github.com/creack/pty"
)

func TestManagedHeadlessPickerPTY(t *testing.T) {
	const name = "detached-worker"
	if os.Getenv("AX_TEST_HEADLESS_PICKER") != "1" {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestManagedHeadlessPickerPTY$")
		cmd.Env = append(os.Environ(), "AX_TEST_HEADLESS_PICKER=1")
		tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 28, Cols: 120})
		if err != nil {
			t.Fatal(err)
		}
		defer tty.Close()
		var screen bytes.Buffer
		var buf [4096]byte
		entered := false
		for {
			n, err := tty.Read(buf[:])
			screen.Write(buf[:n])
			if !entered && bytes.Contains(screen.Bytes(), []byte(name)) {
				if _, err := tty.WriteString("\r"); err != nil {
					t.Fatal(err)
				}
				entered = true
			}
			if err != nil {
				break
			}
		}
		if err := cmd.Wait(); err != nil || !entered {
			t.Fatalf("picker handoff: %v\n%s", err, screen.String())
		}
		return
	}
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	run, err := broker.Start(t.Context(), broker.Spec{
		ID: "headless-test", Harness: "fixture", Format: "command", Dir: root,
		Argv: []string{"/bin/sleep", "15"}, Env: []string{"TERM=xterm", "HOME=" + root, "XDG_STATE_HOME=" + root, testcmd.OwnSupervisors(t)},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := broker.Stop(t.Context(), run.ID, run.RunID); err != nil {
			t.Errorf("stop fixture: %v", err)
		}
	}()
	if err := meta.Save(run.ID, meta.Meta{Name: name}); err != nil {
		t.Fatal(err)
	}
	// Select the Session on opening, not its directory group header.
	if err := meta.SaveOpened(run.ID, run.Started); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{Harnesses: []config.Harness{{Name: run.Harness, Format: run.Format}}, Columns: []string{"status", "name", "dir"}}
	u := HostUpdate{Config: cfg, Sessions: session.Index(cfg)}
	u.Sessions = session.RefreshManaged(u.Sessions)
	u.DiscoverLocal(nil, nil, nil, true)
	if len(u.Sessions) != 1 || !u.Meta[run.ID].Detached || u.Meta[run.ID].ManagedRunID != run.RunID {
		t.Fatalf("real detached runtime not indexed: %+v %+v", u.Sessions, u.Meta)
	}
	if _, err := backup.Create(t.Context(), cfg, backup.CreateOptions{Target: root, Sessions: []string{run.ID}}); err == nil || !strings.Contains(err.Error(), "matched 0 Sessions") {
		t.Fatalf("unsaved run selected for export: %v", err)
	}
	var selected string
	err = New(nil, false).Pick(View{Config: cfg, Sessions: u.Sessions, Meta: u.Meta}, func(c Choice) error {
		if len(c.Picked) == 1 && c.Picked[0].ID == run.ID && len(c.ResumeLocations) == 0 {
			selected = c.Picked[0].ManagedRunID
		}
		return nil
	})
	if err != nil || selected != run.RunID {
		t.Fatalf("Enter selected generation %q: %v", selected, err)
	}
}
