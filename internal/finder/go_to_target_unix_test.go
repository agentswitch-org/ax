//go:build unix

package finder

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestGoToTargetHiddenCollapsedPTY(t *testing.T) {
	if os.Getenv("AX_TEST_TARGET_PICKER") == "1" {
		dst := historyLocation("project", "review-window")
		if err := savePrefs(uiPrefs{GroupBy: "none", HideLocations: true, CollapsedLocations: []string{dst.ParentKey()}}); err != nil {
			t.Fatal(err)
		}
		s := session.Session{Details: session.Details{ID: "fixture", Name: "target-witness", Harness: "pi"}}
		pane := mux.Pane{Location: dst, Locator: "project:3.0", ID: "%3", SessionID: s.ID}
		p := picker{View: View{
			Config: config.Config{Columns: []string{"name", "win"}}, Sessions: []session.Session{s},
			Meta:      map[string]view.RowMeta{s.ID: {Runtime: state.Runtime{State: state.Live}, Locator: pane.Locator, LocationKey: dst.Key()}},
			Inventory: &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, LiveSessions: map[string]mux.Pane{s.ID: pane}},
		}}
		if err := p.run(func(Choice) error { t.Fatal("unexpected picker activation"); return nil }); err != nil {
			t.Fatal(err)
		}
		if !p.locations.focused || p.locations.selected.Location != dst || p.locations.hidden || p.locations.collapsed[dst.ParentKey()] {
			t.Fatalf("wrong sidebar selection: %+v", p.locations.selected)
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGoToTargetHiddenCollapsedPTY$")
	cmd.Env = []string{"AX_TEST_TARGET_PICKER=1", "TERM=xterm-256color", "HOME=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root, "AX_CONFIG=" + root + "/config.toml"}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 28, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	var screen bytes.Buffer
	var buf [4096]byte
	pressed, revealed := false, false
	for {
		n, readErr := tty.Read(buf[:])
		screen.Write(buf[:n])
		if !pressed && bytes.Contains(screen.Bytes(), []byte("target-witness")) {
			if bytes.Contains(screen.Bytes(), []byte("All Locations")) {
				t.Fatal("sidebar already visible")
			}
			pressed = true
			screen.Reset()
			_, err = tty.WriteString("L")
		} else if pressed && !revealed && bytes.Contains(screen.Bytes(), []byte("review-window")) {
			for _, line := range strings.Split(view.StripANSI(screen.String()), "\n") {
				if strings.Contains(line, "›") && strings.Contains(line, "└─ review-window") {
					revealed = true
					t.Log("L:", strings.TrimSpace(line))
					_, err = tty.WriteString("q")
					break
				}
			}
		}
		if err != nil {
			t.Fatal(err)
		}
		if readErr != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil || !revealed {
		t.Fatalf("L pressed=%v revealed=%v: %v\n%s", pressed, revealed, err, view.StripANSI(screen.String()))
	}
}
