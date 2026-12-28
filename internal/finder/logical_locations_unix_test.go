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

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestLogicalLocationsPickerPTY(t *testing.T) {
	if os.Getenv("AX_TEST_LOGICAL_PICKER") == "1" {
		dst := historyLocation("dev", "review-window")
		if err := savePrefs(uiPrefs{GroupBy: "none", HideLocations: true, LocationsWidth: 38, CollapsedLocations: []string{dst.ParentKey()}}); err != nil {
			t.Fatal(err)
		}
		s := session.Session{Details: session.Details{ID: "fixture", Name: "project-witness", Harness: "pi"}}
		writeClientHistory(t, s, broker.ClientOrigin{Kind: "web", ID: "abcdef"})
		pane := mux.Pane{Location: dst, Locator: "dev:3.0", ID: "%3", SessionID: s.ID}
		p := picker{View: View{
			Config: config.Config{Columns: []string{"name", "win"}}, Sessions: []session.Session{s},
			Meta:      map[string]view.RowMeta{s.ID: {Runtime: state.Runtime{State: state.Live}, Locator: pane.Locator, LocationKey: dst.Key()}},
			Inventory: &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}, LiveSessions: map[string]mux.Pane{s.ID: pane}},
		}}
		if err := p.run(func(Choice) error { t.Fatal("unexpected activation"); return nil }); err != nil {
			t.Fatal(err)
		}
		if !p.locations.focused || p.locations.selected.Location != dst || p.locations.hidden || p.locations.collapsed[dst.ParentKey()] || len(meta.Load(s.ID).Labels) != 0 {
			t.Fatalf("unexpected selection or metadata after clear: %+v %+v", p.locations.selected, meta.Load(s.ID))
		}
		return
	}
	root := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLogicalLocationsPickerPTY$")
	cmd.Env = []string{"AX_TEST_LOGICAL_PICKER=1", "TERM=xterm-256color", "HOME=" + root, "XDG_STATE_HOME=" + root, "XDG_CONFIG_HOME=" + root, "AX_CONFIG=" + root + "/config.toml"}
	tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 28, Cols: 140})
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	steps := []struct{ want, send string }{
		{"last visit Web abcdef", "Tp"},
		{"blank clears", "lab:software\r"},
		{"project=lab:software", "qH/lab:software"},
		{"Projects / lab:software", "\rL"},
		{"└─ review-window", "g/web"},
		{"Clients / Web abcdef", "\rTp\x15\r"},
		{"(no labels)", "qLq"},
	}
	var buf [4096]byte
	var screen bytes.Buffer
	for {
		n, readErr := tty.Read(buf[:])
		screen.Write(buf[:n])
		if len(steps) > 0 && strings.Contains(view.StripANSI(screen.String()), steps[0].want) {
			t.Log("saw", steps[0].want)
			if _, err := tty.WriteString(steps[0].send); err != nil {
				t.Fatal(err)
			}
			steps = steps[1:]
			screen.Reset()
		}
		if readErr != nil {
			break
		}
	}
	if err := cmd.Wait(); err != nil || len(steps) != 0 {
		t.Fatalf("remaining steps: %v: %v\n%s", steps, err, view.StripANSI(screen.String()))
	}
}
