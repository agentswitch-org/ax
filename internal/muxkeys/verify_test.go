package muxkeys

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/agentswitch-org/ax/internal/build"
)

func TestVerificationFollowsTargetAndGesture(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("HERDR_CONFIG_PATH", filepath.Join(dir, "config.toml"))
	t.Setenv("HERDR_APP_HOME", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	h := History{ID: "first", Prefix: "C-s", Configured: 3, Observed: []Observation{
		{Binding: Binding{Table: "prefix", Key: "Space", Signature: "menu", Action: "which-key creation menu"}, Count: 5},
		{Binding: Binding{Table: "prefix", Key: "c", Signature: "new", Action: "new-window"}, Count: 2},
	}}
	tui, err := renderHerdr(nil, h, false, exe)
	if err != nil {
		t.Fatal(err)
	}
	write := func(path string, data []byte) {
		t.Helper()
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(herdrPath(), tui)
	var entries []desktopEntry
	for _, g := range h.gestures() {
		e, ok := desktopBinding(h.Prefix, g, exe)
		if !ok {
			t.Fatal(g)
		}
		entries = append(entries, e)
	}
	desktop, err := renderDesktop([]byte("{}"), entries, exe)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "keys.json"), desktop)
	trial := func(target string) Trial {
		t.Helper()
		tr, err := TrialFor(target, h)
		if err != nil {
			t.Fatal(err)
		}
		return tr
	}
	verify := func(g Gesture, pass bool) {
		t.Helper()
		if err := ConfirmBehavior("herdr-app", h, g, pass); err != nil {
			t.Fatal(err)
		}
	}
	tr := trial("herdr-app")
	session, window, tab, launcher := tr.Gestures[0], tr.Gestures[1], tr.Gestures[2], tr.Gestures[3]
	verify(session, true)
	tr = trial("herdr-app")
	if tr.Result(window) != "untested" || !strings.Contains(tr.Score(h), "0/2 observed bindings, 0/7 uses") {
		t.Fatal(tr.Score(h))
	}
	verify(window, true)
	verify(tab, false)
	verify(launcher, true)
	tr = trial("herdr-app")
	if !strings.Contains(tr.Score(h), "0/2 observed bindings, 0/7 uses") || !strings.Contains(tr.Score(h), "5 menu openings with unknown selection") || tr.Result(tab) != "failed" {
		t.Fatal(tr.Score(h))
	}
	if trial("herdr").Result(window) != "unsupported" || trial("herdr").Result(tab) != "untested" {
		t.Fatal("TUI inherited a Desktop confirmation or advertised a custom menu")
	}
	desktopPath := filepath.Join(dir, "keys.json")
	write(desktopPath, bytes.Replace(desktop, []byte(`"terminal": {`), []byte(`"global":{"f3":"app.help"},"terminal": {`), 1))
	if trial("herdr-app").Result(window) != "passed" {
		t.Fatal("unrelated Desktop shortcut invalidated confirmation")
	}
	write(desktopPath, bytes.Replace(desktop, []byte(`"terminal": {`), []byte(`"terminal": {"ctrl-s space w":"tab.new",`), 1))
	if tr := trial("herdr-app"); tr.Result(window) != "not applied" || tr.Result(launcher) != "passed" {
		t.Fatal("ambiguous Desktop chord affected the wrong gestures")
	}
	oldDate := build.Date
	build.Date = "unrelated-build"
	t.Cleanup(func() { build.Date = oldDate })
	h.ID = "an-unrelated-source-binding-changed"
	write(desktopPath, desktop)
	if err := checkApplied("herdr-app", h, exe); err != nil {
		t.Fatal(err)
	}
	tr = trial("herdr-app")
	if tr.Result(session) != "passed" || tr.Result(window) != "passed" || tr.Result(tab) != "failed" {
		t.Fatal("unrelated changes invalidated results")
	}
	write(desktopPath, bytes.ReplaceAll(desktop, []byte("ctrl-s c"), []byte("ctrl-s x")))
	tr = trial("herdr-app")
	if tr.Result(tab) != "not applied" || tr.Result(window) != "passed" {
		t.Fatal("changed key was not isolated")
	}
	if err := ConfirmBehavior("herdr-app", h, tab, true); err == nil {
		t.Fatal("verified a missing binding")
	}
	verify(window, false)
	if tr = trial("herdr-app"); !strings.Contains(tr.Score(h), "0/2 observed bindings, 0/7 uses") {
		t.Fatal(tr.Score(h))
	}
	if got := h.Lines(""); strings.Contains(got[0], "mapped") {
		t.Fatal("mapping shown without destination", got)
	}
	write(desktopPath, desktop)
	verify(tab, true)
	if score := trial("herdr-app").Score(h); !strings.Contains(score, "1/2 observed bindings, 2/7 uses") {
		t.Fatal(score)
	}
	h.Observed[0].Action = "previous-window"
	h.Observed[1].Action = "detach-client"
	if !strings.Contains(h.Coverage("herdr"), "herdr: 2/2") || !strings.Contains(h.Coverage("herdr-app"), "herdr-app: 1/2") {
		t.Fatal("Desktop and TUI report the same coverage")
	}
}

func TestDesktopConflictsAndLegacyLauncher(t *testing.T) {
	const exe = "/opt/ax"
	entry := desktopLauncher("ctrl-s a", exe, "pick")
	old := []byte(`{"terminal":{"ctrl-s a":{"args":{"place":"tab","argv":["/opt/ax","pick"]},"command":"terminal.open"}},"global":{"f3":"app.help"}}`)
	first, err := renderDesktop(old, []desktopEntry{entry}, exe)
	if err != nil {
		t.Fatal(err)
	}
	recent := []byte(`{"terminal":{"ctrl-s a":{"args":{"place":"tab","argv":["/opt/ax","bindings","desktop","pick"]},"command":"terminal.open"}},"global":{"f3":"app.help"}}`)
	migrated, err := renderDesktop(recent, []desktopEntry{entry}, exe)
	if err != nil || !bytes.Equal(migrated, first) || !bytes.Contains(migrated, []byte(`"focus": false`)) {
		t.Fatal(string(migrated), err)
	}
	second, err := renderDesktop(first, []desktopEntry{entry}, exe)
	if err != nil || !bytes.Equal(first, second) || !bytes.Contains(second, []byte("app.help")) {
		t.Fatal(string(second), err)
	}
	for _, raw := range []string{`{"terminal":{"ctrl-s a":"tab.new"}}`, `{"terminal":{"ctrl-s":"terminal"}}`} {
		if _, err := renderDesktop([]byte(raw), []desktopEntry{entry}, exe); err == nil {
			t.Fatal("ignored a chord conflict", raw)
		}
	}
	ambiguous := bytes.Replace(first, []byte(`"terminal": {`), []byte(`"terminal": {"ctrl-s":"tab.new",`), 1)
	if _, err := renderDesktop(ambiguous, []desktopEntry{entry}, exe); err == nil {
		t.Fatal("existing launcher hid an ambiguous prefix")
	}
}

func TestSplitDirectoryParity(t *testing.T) {
	for _, split := range []struct{ key, command, native string }{
		{"-", `split-window -v -c "#{pane_current_path}"`, "pane.split:down"},
		{"\\", `split-window -h -c "#{pane_current_path}"`, "pane.split:right"},
	} {
		b := Binding{Table: "prefix", Key: split.key, Action: split.command}
		g := Gesture{Binding: b}
		entry, installed := desktopBinding("C-s", g, "/opt/ax")
		if !installed || entry.value != split.native || (Trial{target: "herdr-app", prefix: "C-s"}).Result(g) != "unsupported" {
			t.Fatalf("%s lost its native split or received directory parity credit", b.Key)
		}
		if _, complete := mapping("herdr", "C-s", b); !complete {
			t.Fatalf("TUI split lost directory inheritance: %s", b.Key)
		}
	}
	if _, complete := mapping("herdr-app", "C-s", Binding{Table: "prefix", Key: "-", Action: "split-window"}); !complete {
		t.Fatal("ordinary split has no explicit directory requirement")
	}
}

func TestNativeTabImportAndLegacyMenuRemoval(t *testing.T) {
	const exe = "/opt/ax"
	prev := Binding{Table: "prefix", Key: "b", Action: "previous-window"}
	next := Binding{Table: "prefix", Key: "n", Action: "next-window"}
	tree := Binding{Table: "prefix", Key: "s", Action: "session tree"}
	h := History{Prefix: "C-s", Configured: 3, TabNavigation: []Binding{prev, next}, Observed: []Observation{{Binding: tree, Count: 1}}}
	if len(h.bindings()) != 3 || !strings.Contains(h.Coverage("herdr"), "1/3 configured") {
		t.Fatal("configured navigation must install without counting as observed")
	}
	if got := h.Coverage("herdr"); !strings.Contains(got, "0/1 observed bindings mapped") {
		t.Fatal(got)
	}
	treeGesture := h.gestures()[0]
	if treeGesture.Steps != "h/j/k/l Enter" || (Trial{target: "herdr", prefix: h.Prefix}).Result(treeGesture) != "unsupported" {
		t.Fatal("selecting a workspace does not verify window selection", treeGesture)
	}
	tui, err := renderHerdr([]byte("[[keys.command]]\nkey='prefix+s'\ntype='popup'\ncommand=\"exec '/opt/ax' bindings tree\"\n[[keys.command]]\nkey='prefix+z'\ntype='popup'\ncommand='my-picker'\n"), h, false, exe)
	if err != nil {
		t.Fatal(err)
	}
	var rendered struct{ Keys map[string]any }
	if _, err := toml.Decode(string(tui), &rendered); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"previous_tab": "prefix+b", "next_tab": "prefix+n", "workspace_picker": "prefix+s", "toggle_sidebar": ""} {
		if rendered.Keys[k] != v {
			t.Fatalf("%s=%v, want %s", k, rendered.Keys[k], v)
		}
	}
	if !bytes.Contains(tui, []byte("command='my-picker'")) {
		t.Fatal("rewrote unrelated user command", string(tui))
	}
	if strings.Contains(string(tui), "bindings tree") {
		t.Fatal(string(tui))
	}
	var entries []desktopEntry
	for _, g := range h.gestures() {
		if e, ok := desktopBinding(h.Prefix, g, exe); ok {
			entries = append(entries, e)
		}
	}
	old := []byte(`{"terminal":{"ctrl-s s":{"command":"terminal.open","args":{"place":"tab","argv":["/opt/ax","bindings","desktop","tree"]}},"ctrl-s z":"mod.open:mine","ctrl-h":"mod.open:ax-navigator-f1509ce224b84f4f"}}`)
	got, err := renderDesktop(old, entries, exe)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"ctrl-s b": "tab.prev"`, `"ctrl-s n": "tab.next"`, "mod.open:mine"} {
		if !bytes.Contains(got, []byte(want)) {
			t.Fatal(string(got), want)
		}
	}
	if bytes.Contains(got, []byte("ax-navigator")) || bytes.Contains(got, []byte(`"tree"`)) {
		t.Fatal(string(got))
	}
}
