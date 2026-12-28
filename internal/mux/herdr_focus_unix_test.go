//go:build darwin || linux

package mux

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

// A session.snapshot can name the new tab while the attached client still
// displays the old shell. Read the outer PTY, not the destination pane.
func TestHerdrPickerFocus(t *testing.T) {
	bin, ax := os.Getenv("AX_TEST_HERDR_BIN"), os.Getenv("AX_TEST_AX_BIN")
	if bin == "" || ax == "" {
		t.Skip("set AX_TEST_HERDR_BIN and AX_TEST_AX_BIN to test the native picker")
	}
	if !filepath.IsAbs(bin) || !filepath.IsAbs(ax) {
		t.Fatal("use absolute paths for the Herdr and ax binaries")
	}
	for _, mode := range []string{"popup", "inline"} {
		t.Run(mode, func(t *testing.T) {
			root, err := os.MkdirTemp("/tmp", "ax-hf-")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.RemoveAll(root) })
			t.Setenv("XDG_STATE_HOME", root)
			t.Setenv("AX_CONFIG", root+"/ax.toml")
			h := herdr{socket: root + "/herdr.sock"}
			id := uuid.NewString()
			write := func(name, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
					t.Fatal(err)
				}
			}
			// Short workspace and tab labels keep the popup origin untruncated.
			work := root + "/work"
			if err := os.Mkdir(work, 0700); err != nil {
				t.Fatal(err)
			}
			write(id+".jsonl", fmt.Sprintf(`{"type":"user","cwd":%q,"message":{"content":"Lime controlled launch"},"timestamp":%q}`+"\n", work, time.Now().UTC().Format(time.RFC3339)))
			write("ax.toml", fmt.Sprintf(`offline=true
auto_stores=false
mux="herdr"
[[harness]]
name="claude"
glob=[%q]
resume_argv=%s
`, root+"/"+id+".jsonl", fixtureArgv(t, "/bin/sh", "-c", `echo HERDR-READY "$1"; exec /bin/cat`, "fixture", "{id}")))
			pick := shell.QuotePosix(ax) + " pick"
			write("herdr.toml", fmt.Sprintf(`onboarding=false
[update]
version_check=false
manifest_check=false
[keys]
prefix="ctrl+s"
[[keys.command]]
key="prefix+a"
type="popup"
command=%q
width="90%%"
height="85%%"
`, "exec "+pick))
			cmd := exec.Command(bin)
			cmd.Dir = work
			cmd.Env = []string{
				"HOME=" + root, "XDG_CONFIG_HOME=" + root, "XDG_STATE_HOME=" + root,
				"XDG_CACHE_HOME=" + root, "XDG_DATA_HOME=" + root, "XDG_RUNTIME_DIR=" + root,
				"HERDR_CONFIG_PATH=" + root + "/herdr.toml", "HERDR_SOCKET_PATH=" + h.socket,
				"AX_CONFIG=" + root + "/ax.toml", "PATH=/usr/bin:/bin", "SHELL=/bin/sh", "TERM=xterm-256color", "PS1=fixture$ ",
			}
			tty, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 42, Cols: 160})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := h.call("server.stop", nil, nil); err != nil {
					t.Error(err)
				}
				tty.Close()
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}()
			vt := cvt.NewEmulator(160, 42)
			defer vt.Close()
			go io.Copy(io.Discard, vt)
			output := make(chan []byte)
			go func() {
				defer close(output)
				for {
					buf := make([]byte, 32768)
					n, err := tty.Read(buf)
					if n > 0 {
						select {
						case output <- buf[:n]:
						case <-t.Context().Done():
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
			see := func(text string) {
				t.Helper()
				timer := time.NewTimer(6 * time.Second)
				defer timer.Stop()
				for {
					frame := vt.String()
					// The top pane row is visible above a closing popup. Wait
					// until Herdr has actually returned input to the pane.
					if strings.Contains(frame, text) && !(strings.HasPrefix(text, "HERDR-") && strings.Contains(frame, "┌popup")) {
						return
					}
					select {
					case buf, ok := <-output:
						if !ok {
							t.Fatalf("Herdr exited: %s", vt.String())
						}
						vt.Write(buf)
					case <-timer.C:
						t.Fatalf("waiting for %q:\n%s", text, vt.String())
					}
				}
			}
			keys := func(s string) {
				t.Helper()
				if _, err := tty.WriteString(s); err != nil {
					t.Fatal(err)
				}
			}
			see("$")
			keys("printf 'HERDR-%s\\n' ORIGIN\r")
			see("HERDR-ORIGIN")
			before, err := h.snapshot()
			if err != nil || len(before.Panes) != 1 || len(before.Workspaces) != 1 {
				t.Fatalf("private origin: %+v, %v", before, err)
			}
			var first broker.Info
			var target herdrTab
			for _, visit := range []string{"resume", "attach"} {
				if visit == "attach" {
					if err := h.Focus(before.Panes[0].ID); err != nil {
						t.Fatal(err)
					}
					see("HERDR-ORIGIN")
				}
				if mode == "popup" {
					keys("\x13a")
				} else {
					keys(pick + "\r")
				}
				see("All Locations")
				keys("Hg\r")
				see("Lime controlled launch")
				keys("iLime controlled launch\rj\r")
				if visit == "resume" {
					see("HERDR-READY " + id)
				} else {
					see("HERDR-READY " + id)
				}
				snap, err := h.snapshot()
				info, ok := broker.Lookup(id)
				wantClients := len(first.Clients) + 1
				if visit == "attach" {
					wantClients = len(first.Clients)
				}
				if err != nil || len(snap.Tabs) != 2 || len(snap.Panes) != 2 || !ok || len(info.Clients) != wantClients {
					t.Fatalf("%s: %+v, %v, owner %+v", visit, snap, err, info)
				}
				if visit == "resume" {
					first = info
					for _, tab := range snap.Tabs {
						if tab.ID != before.Panes[0].Tab && tab.Workspace == before.Panes[0].Workspace {
							target = tab
						}
					}
					if target.ID == "" {
						t.Fatalf("no new tab in caller workspace: %+v", snap.Tabs)
					}
				} else if mode == "inline" {
					if !sameViewerRun(first, info) || !slices.Equal(info.Clients, first.Clients) || !slices.Contains(snap.Tabs, target) {
						t.Fatalf("unsplit direct reuse replaced run or viewer: %+v -> %+v", first, info)
					}
					// A direct inline pick in a split MUST reuse the already-open viewer
					// in target tab (no 2nd viewer!), and only attach inline if unopened.
					if err := h.Focus(before.Panes[0].ID); err != nil {
						t.Fatal(err)
					}
					if err := h.call("pane.split", herdrParams{"target_pane_id": before.Panes[0].ID, "direction": "right", "focus": true}, nil); err != nil {
						t.Fatal(err)
					}
					see("$")
					keys(pick + "\r")
					see("All Locations")
					keys("Hg\r")
					see("Lime controlled launch")
					keys("iLime controlled launch\rj\r")
					see("HERDR-READY " + id)
					splitSnap, serr := h.snapshot()
					splitInfo, sok := broker.Lookup(id)
					if serr != nil || len(splitSnap.Tabs) != 2 || len(splitSnap.Panes) != 3 || !sok || !slices.Equal(splitInfo.Clients, first.Clients) {
						t.Fatalf("split inline reuse duplicated viewer: %+v, %v, owner %+v", splitSnap, serr, splitInfo)
					}
				} else {
					if !sameViewerRun(first, info) || !slices.Equal(info.Clients, first.Clients) || !slices.Contains(snap.Tabs, target) {
						t.Fatalf("popup reuse replaced or duplicated viewer: %+v -> %+v", first, info)
					}
				}
			}
			// Open and move a background shell while the resumed tab is visible.
			// The next native popup must still originate from the resumed Target.
			parent := Location{Instance: h.socket, SessionID: target.Workspace}
			// Direct exec keeps one foreground PID across startup and move.
			bg, err := h.placeAgentOpts(parent, AgentPlacement{Title: "Background", Dir: root, Command: "exec /bin/cat"}, false, true)
			if err != nil {
				t.Fatal(err)
			}
			pane, err := h.locationPane(bg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.PlaceAgent(Location{Session: "Elsewhere"}, AgentPlacement{Pane: pane.ID, Title: "Moved"}); err != nil {
				t.Fatal(err)
			}
			keys("\x13a")
			origin := before.Workspaces[0].Label + " / " + target.Label
			see("← " + origin)
			t.Logf("popup origin after background open and Move: %s", origin)
			keys("\x03")
			see("HERDR-READY " + id)
		})
	}
}
