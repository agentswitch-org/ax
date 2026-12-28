//go:build darwin || linux

package mux

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/rexcli"
)

// Exercise the stock launcher callback, not a standalone picker with a
// synthetic origin. There is no app on this server and no real harness.
func TestRexPopupNewSession(t *testing.T) {
	ax := os.Getenv("AX_TEST_BINARY")
	if os.Getenv("AX_TEST_REX_VIEWERS") != "1" || !filepath.IsAbs(ax) {
		t.Skip("requires AX_TEST_REX_VIEWERS=1 and AX_TEST_BINARY")
	}
	rex, err := rexcli.LookPath()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(rex)+":/usr/bin:/bin")
	for _, name := range []string{"existing", "named", "same window", "cancel", "failed", "detached", "labels", "labels-composite"} {
		t.Run(name, func(t *testing.T) {
			composite := name == "labels-composite"
			if composite {
				t.Setenv("TMUX_TMPDIR", t.TempDir()) // no default server, even if tmux is on PATH
			}
			root, source, r := privateRexViewer(t)
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg := fmt.Sprintf(`offline=true
mux='rex'
auto_stores=false
popup_vim=false
default_location='all'
[[harness]]
name='fixture'
launch_argv=%s
args='extra'
[[harness]]
name='missingbin'
launch_argv=['/nonexistent/ax-test-no-harness']
`, fixtureArgv(t, "/bin/sh", "-c", `echo READY "$@"; exec /bin/cat`, "fixture"))
			if composite {
				cfg = strings.Replace(cfg, "mux='rex'", "muxes=['rex','tmux']", 1)
			}
			if name == "labels" || composite {
				cfg += "[[column]]\nkey='win'\nvisible=true\nwidth=90\n"
			}
			must(os.WriteFile(os.Getenv("AX_CONFIG"), []byte(cfg), 0600))
			src := source.Initial[0]
			loc := Location{Instance: r.generation, SessionID: source.ID, WindowID: src.ID}
			if name == "detached" {
				out, err := exec.Command(ax, "new", "--detach", "--target", source.ID, "--dir", root, "--json", "fixture").CombinedOutput()
				if err != nil {
					t.Fatalf("detached launch: %v: %s", err, out)
				}
				v, w, err := r.placeView(loc)
				must(err)
				runs := broker.List()
				if v.Active != src.ID || w.Focused != r.origin || len(v.Windows) != 2 || len(runs) != 1 || !strings.Contains(string(out), runs[0].ID) {
					t.Fatalf("detached launch lost identity, duplicated or took focus: %+v, %s", v, out)
				}
				return
			}
			lua, err := os.ReadFile("../muxkeys/rex.lua")
			must(err)
			init := fmt.Appendf(nil, `local config={command=%q,keys={["ctrl+s>a"]={action="ax_pick"}}}`+"\n", ax)
			must(os.WriteFile(filepath.Join(root, "init.lua"), append(init, lua...), 0600))
			must(r.call("server.config_reload", nil, nil))
			must(r.run(t.Context(), nil, nil, "window", "rename", src.ID, "Original"))
			var other rexCreatedWindow
			wantPanes := 2
			if name == "existing" {
				must(r.run(t.Context(), nil, &other, "window", "new", "Review", "-s", source.ID, "--focus=false", "--json", "--shell=none", "--", "/bin/cat"))
			} else if composite {
				must(r.run(t.Context(), nil, nil, "new", "Basin", "--window", "CedarView", "--shell=none", "--", "/bin/cat"))
				wantPanes++ // existing terminal alongside the new viewer
			}
			var key struct{ Handled bool }
			payload := map[string]any{"session_id": source.ID, "block_id": r.origin, "prefix": []string{"ctrl+s"},
				"key": map[string]any{"key": "key_a", "mods": "", "consumed_mods": "", "text": "a", "unshifted_codepoint": 97, "composing": false, "action": "press"}}
			must(r.run(t.Context(), payload, &key, "api", "call", "-s", source.ID, "client.key", "-"))
			_, w, err := r.placeView(loc)
			must(err)
			popup := w.Focused
			if !key.Handled || popup == r.origin || !w.contains(popup) {
				t.Fatalf("Ctrl-s a did not open the picker: %+v", w)
			}
			capture := func(id, want string) string {
				t.Helper()
				deadline := time.Now().Add(5 * time.Second)
				for {
					out, err := exec.Command(r.exe, "--server", r.endpoint, "--autostart=false", "capture", "-b", id, "--trim").CombinedOutput()
					if strings.Contains(string(out), want) {
						return string(out)
					}
					if err != nil || time.Now().After(deadline) {
						t.Fatalf("waiting for %q: %v: %s", want, err, out)
					}
					time.Sleep(40 * time.Millisecond)
				}
			}
			keys := func(args ...string) {
				t.Helper()
				must(r.run(t.Context(), nil, nil, append([]string{"send-key", "-b", popup}, args...)...))
			}
			waitClosed := func() rexPlaceWindow {
				t.Helper()
				deadline := time.Now().Add(3 * time.Second)
				for {
					_, window, err := r.placeView(loc)
					must(err)
					if !window.contains(popup) {
						return window
					}
					if time.Now().After(deadline) {
						t.Fatal("picker still open", capture(popup, ""))
					}
					time.Sleep(40 * time.Millisecond)
				}
			}
			choose := func(value string) {
				t.Helper()
				must(r.run(t.Context(), nil, nil, "send", "-b", popup, value))
				keys("enter")
			}
			capture(popup, "Original")
			if name == "existing" {
				keys("shift+h", "g", "shift+c")
			} else {
				keys("shift+h", "g", "c")
			}
			capture(popup, "Create in which Location?")
			switch name {
			case "existing":
				choose("Review")
			case "same window":
				choose("Original")
			case "labels-composite":
				choose("CedarView")
			default:
				choose("New Location")
				capture(popup, "session name")
				choose("Basin")
				capture(popup, "window name")
				choose("CedarView")
			}
			capture(popup, "Harness")
			if name == "failed" {
				choose("missingbin")
			} else {
				choose("fixture")
			}
			if name != "existing" && name != "same window" && !composite {
				capture(popup, "dir❯")
				if name == "cancel" {
					keys("escape")
					capture(popup, "All Locations")
					keys("q")
					restored := waitClosed()
					inv, err := r.Inventory()
					must(err)
					if restored.Focused != r.origin || len(inv.Windows) != 2 || len(broker.List()) != 0 {
						t.Fatal("cancel created a Target or Session")
					}
					return
				}
				keys("enter")
			}
			if name == "failed" {
				text := capture(popup, "launch not confirmed")
				if strings.Contains(text, "Viewer created") || len(broker.List()) != 0 {
					t.Fatal("claimed a failed launch", text)
				}
				return
			}
			if name != "same window" {
				capture(popup, "no connected Rex app")
				keys("enter", "enter", "c", "shift+c")
				capture(popup, "Do not relaunch")
			} else {
				w = waitClosed()
			}
			runs := broker.List()
			if len(runs) != 1 || len(runs[0].Clients) != 1 {
				t.Fatalf("expected one run and viewer, got %+v", runs)
			}
			run := runs[0]
			inv, err := r.Inventory()
			must(err)
			p := inv.LiveSessions[run.ID]
			if !p.Managed || p.PID != run.Clients[0] || !p.SessionVerified {
				t.Fatalf("unverified viewer: %+v", p)
			}
			if name == "same window" {
				if w.Focused != p.ID || meta.OpenedAt(run.ID).IsZero() {
					t.Fatal("same-window viewer was not visited")
				}
				checkManagedFocus(t, run, p.PID)
				return
			}
			if name == "existing" {
				if p.Location.WindowID != other.ID || len(inv.Panes) != 3 {
					t.Fatalf("wrong split: %+v, %d visible panes", p.Location, len(inv.Panes))
				}
				capture(p.ID, "READY extra")
			} else if p.Location.DisplayPath() != "Basin / CedarView" || len(inv.Panes) != wantPanes {
				t.Fatalf("wrong named Target: %+v, %d visible panes", p.Location, len(inv.Panes))
			}
			text := capture(popup, run.ID)
			for _, want := range []string{"Viewer created", "no connected Rex app", "switch manually", p.Location.DisplayPath(), p.ID, "Esc back"} {
				if !strings.Contains(text, want) {
					t.Fatalf("missing %q: %s", want, text)
				}
			}
			v, w, err := r.placeView(loc)
			must(err)
			if v.Active != src.ID || w.Focused != popup || !meta.OpenedAt(run.ID).IsZero() {
				t.Fatal("refusal moved focus or recorded an opening")
			}
			checkManagedFocus(t, run, p.PID)
			t.Logf("popup retained: %s, Session %s, %s, PID %d; connected without acknowledging attention", p.Location.DisplayPath(), run.ID, p.ID, p.PID)
			if name == "labels" || composite {
				must(r.call("com.superlogical.terminal.resize", map[string]any{"session_id": source.ID, "block_id": popup,
					"args": map[string]int{"columns": 220, "rows": 44}}, nil))
				keys("escape")
				capture(popup, "All Locations")
				keys("shift+h", "g", "l", "i")
				choose(run.ID)
				capture(popup, "Basin / CedarView")
				keys("shift+g") // select the Session, not its group header
				checkRow := func(path string) {
					t.Helper()
					text := capture(popup, "→ "+path)
					for line := range strings.SplitSeq(text, "\n") {
						if strings.Contains(line, path) && strings.Contains(line, "fixture") && !strings.Contains(line, "block:") {
							t.Log(strings.TrimSpace(line))
							return
						}
					}
					t.Fatalf("missing Target %q on fixture row:\n%s", path, text)
				}
				checkRow("Basin / CedarView")
				newDock := func() rexCreatedWindow {
					t.Helper()
					var dock rexCreatedWindow
					must(r.run(t.Context(), nil, &dock, "window", "new", "Dock", "-s", p.Location.SessionID, "--focus=false", "--json", "--shell=none", "--", "/bin/cat"))
					return dock
				}
				instance, dock, badge := r.generation, newDock(), ""
				if composite {
					instance = "rex::" + instance
					if duplicate := newDock(); duplicate.ID > dock.ID {
						dock = duplicate
					}
					badge = "#2"
				}
				dst := fmt.Sprintf(`{"instance":%q,"session_id":%q,"window_id":%q}`, instance, p.Location.SessionID, dock.ID)
				if out, err := exec.CommandContext(t.Context(), ax, "move", run.ID, "--location-json", dst).CombinedOutput(); err == nil || !strings.Contains(string(out), "ax attach") {
					t.Fatalf("accepted unattached Dock: %v: %s", err, out)
				}
				var split rexCreatedWindow
				must(r.run(t.Context(), nil, &split, "split", "-s", p.Location.SessionID, "-b", dock.Blocks[0], "--focus=false", "--json", "--shell=none",
					"--env", "HOME="+root, "--env", "XDG_STATE_HOME="+root, "--env", "AX_CONFIG="+os.Getenv("AX_CONFIG"), "--", ax, "__ax_view", run.ID, run.RunID))
				var before broker.Info
				for deadline := time.Now().Add(4 * time.Second); ; {
					current, err := r.Inventory()
					must(err)
					before, _ = broker.Lookup(run.ID)
					if len(before.Clients) == 2 && slices.ContainsFunc(current.Panes, func(q Pane) bool {
						return q.ID == split.Blocks[0] && q.Location.WindowID == dock.ID && verifiedViewer(q, &before)
					}) {
						break
					}
					if time.Now().After(deadline) {
						out, _ := exec.Command(r.exe, "--server", r.endpoint, "--autostart=false", "capture", "-s", p.Location.SessionID, "-b", split.Blocks[0], "--trim").CombinedOutput()
						t.Fatalf("Dock attachment missing: %d clients, %s", len(before.Clients), out)
					}
					time.Sleep(40 * time.Millisecond)
				}
				if out, err := exec.CommandContext(t.Context(), ax, "move", run.ID, "--location-json", dst).CombinedOutput(); err != nil {
					t.Fatalf("private Move: %v: %s", err, out)
				}
				checkRow(strings.TrimSpace("Basin / Dock " + badge))
				after, ok := broker.Lookup(run.ID)
				if !ok || !sameViewerRun(run, after) || !slices.Equal(before.Clients, after.Clients) {
					t.Fatal("Move changed the run or its attachments")
				}
				keys("shift+l")
				text := capture(popup, "›  └─ Dock")
				for line := range strings.SplitSeq(text, "\n") {
					if strings.Contains(line, "›  └─ Dock") {
						sidebar, _, _ := strings.Cut(line, "│")
						if !strings.Contains(sidebar, badge) {
							t.Fatalf("wrong duplicate: %s", sidebar)
						}
						t.Log("L:", strings.TrimSpace(sidebar))
					}
				}
				keys("q")
				waitClosed()
				return
			}
			t.Setenv("REX_BLOCK", popup)
			t.Setenv("AX_REX_ORIGIN", r.origin)
			t.Setenv("AX_REX_ORIGIN_SESSION", source.ID)
			t.Setenv("AX_REX_ORIGIN_WINDOW", src.ID)
			stale := AgentPlacement{Agent: run.ID, Harness: run.Harness, LaunchKey: "another-launch"}
			if err := FocusRexLaunch(currentRex(), p.Location, p.ID, stale); err != errViewerChanged {
				t.Fatalf("accepted different launch: %v", err)
			}
			stale.LaunchKey = run.LaunchKey
			if err := FocusRexLaunch(currentRex(), loc, p.ID, stale); err != errRexDestination {
				t.Fatalf("followed block to different window: %v", err)
			}
			checkManagedFocus(t, run, p.PID)
			if name == "existing" {
				keys("escape")
				capture(popup, "All Locations")
			}
			keys("q")
			if restored := waitClosed(); restored.Focused != r.origin {
				t.Fatal("dismissal did not restore the source block")
			}
			after := broker.List()
			if len(after) != 1 || !sameViewerRun(run, after[0]) || len(after[0].Clients) != 1 || after[0].Clients[0] != p.PID {
				t.Fatal("repeat keys replayed the launch or replaced the viewer")
			}
			checkManagedFocus(t, run, p.PID)
		})
	}
}
