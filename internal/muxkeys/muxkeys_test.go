package muxkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/pelletier/go-toml/v2/unstable/edit"
)

func TestWhichKeyMenuRecognition(t *testing.T) {
	const windows = `"Windows" w "show-wk-menu #{@wk_menu_windows}"`
	const sessions = `"Sessions" s "show-wk-menu #{@wk_menu_sessions}"`
	menu := `display-menu -y P -T "A different title" ` + windows + ` '' ` + sessions
	if got := classify(menu); got != "which-key creation menu" {
		t.Fatal(got)
	}
	if !whichKeyCreationMenu(strings.Replace(whichKeyRoot, "fg=green", "fg=blue", 1)) {
		t.Fatal("which-key detection depended on the original menu's styling")
	}
	for _, cmd := range []string{strings.Replace(menu, "Windows\" w", "Windows\" v", 1), menu + " " + windows, menu + ` \; kill-pane`, strings.Replace(menu, "@wk_menu_sessions", "@my_other_menu", 1)} {
		if classify(cmd) == "which-key creation menu" {
			t.Errorf("misidentified %q", cmd)
		}
	}
}

func TestHerdrReapplyKeepsUserBindingsAndComments(t *testing.T) {
	const exe = "/bin/ax"
	const note = "# keep my native settings"
	h := History{Prefix: "C-s", TabNavigation: []Binding{{Table: "prefix", Key: "b", Action: "previous-window"}}}
	raw := []byte(note + "\n[keys]\nprefix = 'alt+a'\nprevious_tab = 'alt+u' # keep my shortcut\n")
	out, owned, err := herdrKeymap(raw, h, false, exe, nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct{ Keys map[string]any }
	if _, err := toml.Decode(string(out), &doc); err != nil {
		t.Fatal(err)
	}
	if !sameValue(doc.Keys["prefix"], []string{"alt+a", "ctrl+s"}) {
		t.Fatal(doc.Keys["prefix"])
	}
	edited, err := edit.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := edited.Set([]string{"keys", "previous_tab"}, []string{"alt+u", "prefix+b", "alt+m"}); err != nil {
		t.Fatal(err)
	}
	h.TabNavigation[0].Key = "v"
	out, owned, err = herdrKeymap(edited.Bytes(), h, false, exe, owned)
	if err != nil {
		t.Fatal(err)
	}
	doc.Keys = nil
	if _, err := toml.Decode(string(out), &doc); err != nil {
		t.Fatal(err)
	}
	if !sameValue(doc.Keys["previous_tab"], []string{"alt+u", "alt+m", "prefix+v"}) || !bytes.Contains(out, []byte("# keep my shortcut")) || !bytes.Contains(out, []byte(note)) {
		t.Fatalf("reapply lost hand edits or retained a stale chord: %s", out)
	}
	again, _, err := herdrKeymap(out, h, false, exe, owned)
	if err != nil || !bytes.Equal(out, again) {
		t.Fatalf("same profile changed config: %s, %v", again, err)
	}
}

func TestDesktopReapplyAndRollback(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", dir)
	path := filepath.Join(dir, "keys.json")
	raw := []byte(`{"terminal":{"f3":"mine"},"version":1}`)
	if err := os.WriteFile(path, raw, 0640); err != nil {
		t.Fatal(err)
	}
	entries := []desktopEntry{{key: "ctrl-s b", value: "tab.prev"}}
	apply := func(check func() error) error {
		return updateKeymap(path, false, func(raw []byte, old ownership) ([]byte, ownership, error) {
			return desktopKeymap(raw, entries, "/bin/ax", old, false)
		}, nil, nil, check)
	}
	read := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if err := apply(nil); err != nil {
		t.Fatal(err)
	}
	first := read()
	entries[0].key = "ctrl-s v"
	refused := errors.New("fixture reload failed")
	if err := apply(func() error { return refused }); !errors.Is(err, refused) || !bytes.Equal(first, read()) {
		t.Fatalf("failed verification did not restore keymap: %s %v", read(), err)
	}
	if err := os.WriteFile(path, bytes.Replace(first, []byte("mine"), []byte("adjusted"), 1), 0640); err != nil {
		t.Fatal(err)
	}
	if err := apply(nil); err != nil {
		t.Fatal(err)
	}
	final := read()
	if bytes.Contains(final, []byte("ctrl-s b")) || !bytes.Contains(final, []byte("ctrl-s v")) || !bytes.Contains(final, []byte("adjusted")) {
		t.Fatal(string(final))
	}
	if backup, err := os.ReadFile(path + ".before-ax"); err != nil || !bytes.Equal(backup, raw) {
		t.Fatal("initial backup was lost", err)
	}
	if err := apply(nil); err != nil || !bytes.Equal(final, read()) {
		t.Fatal("reapply changed Desktop keymap", err)
	}
}

func renderHerdr(raw []byte, h History, launcher bool, exe string) ([]byte, error) {
	out, _, err := herdrKeymap(raw, h, launcher, exe, nil)
	return out, err
}
func renderDesktop(raw []byte, entries []desktopEntry, exe string) ([]byte, error) {
	out, _, err := desktopKeymap(raw, entries, exe, nil, false)
	return out, err
}

func TestLearnedActions(t *testing.T) {
	for src, want := range map[string]string{
		`if-shell "ps -o state= -o comm= -t '#{pane_tty}'       | grep -iqE '^[^TXZ ]+ +(\\S+\\/)?g?(view|l?n?vim?x?|fzf)(diff)?$'" "send-keys 'C-h'" "select-pane -L"`: "navigator C-h L",
		`display-popup -E -d "#{pane_current_path}" -h "85%" -w "90%" "exec ax pick"`:                                                                                   "ax pick",
		`display-popup -EE -d "#{pane_current_path}" -h "85%" -w "90%" "exec env AX_ORIGIN_TMUX_PANE=#{pane_id} ax pick"`:                                               "ax pick",
		"select-pane -L":                "select-pane -L",
		`run-shell "a private command"`: "unsupported run-shell",
		`select-pane -L \; kill-pane`:   "unsupported select-pane",
	} {
		if got := classify(src); got != want {
			t.Errorf("%q: %q, want %q", src, got, want)
		}
	}
}

func TestHerdrBootstrapAndTransfer(t *testing.T) {
	initial := []byte("onboarding = false\n[ui]\nsidebar_start_collapsed = true\n")
	first, owned, err := herdrKeymap(initial, History{}, true, "/bin/ax", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(first, initial) {
		t.Fatal("bootstrap rewrote existing configuration")
	}
	second, err := renderHerdr(first, History{}, true, "/bin/ax")
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("bootstrap not idempotent: %v", err)
	}
	h := History{Prefix: "C-s", Observed: []Observation{{Binding: Binding{Table: "prefix", Key: "b", Action: "previous-window"}, Count: 2}, {Binding: Binding{Table: "prefix", Key: "c", Action: "new-window"}, Count: 1}}}
	next, _, err := herdrKeymap(first, h, false, "/bin/ax", owned)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Keys struct {
			Prefix, PreviousTab string
			Previous            string           `toml:"previous_tab"`
			Commands            []map[string]any `toml:"command"`
		}
		UI struct {
			Sidebar bool  `toml:"sidebar_start_collapsed"`
			Prompt  *bool `toml:"prompt_new_tab_name"`
		}
	}
	if _, err := toml.Decode(string(next), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Keys.Prefix != "ctrl+s" || cfg.Keys.Previous != "prefix+b" || len(cfg.Keys.Commands) != 1 || !cfg.UI.Sidebar || cfg.UI.Prompt == nil || *cfg.UI.Prompt {
		t.Fatalf("bad merged profile: %s", next)
	}
	h.Observed[0].Action = "unsupported if-shell"
	mixed, err := renderHerdr(first, h, false, "/bin/ax")
	if err != nil || bytes.Contains(mixed, []byte("previous_tab")) || !bytes.Contains(mixed, []byte("new_tab")) {
		t.Fatalf("mixed profile should apply only its native mappings: %s %v", mixed, err)
	}
}

func TestSettingStopsPendingEvents(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "ax.toml")
	t.Setenv("AX_CONFIG", p)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("TMUX", "")
	data := "layout = \"stacked\"\n[keys]\nhelp = \"?\"\n"
	if err := os.WriteFile(p, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	if err := SetEnabled(false); err != nil {
		t.Fatal(err)
	}
	if err := Record([]string{dispatchMarker, "stale", "stale"}); err != nil {
		t.Fatal(err)
	}
	if err := SetEnabled(true); err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile(p)
	if err != nil || !strings.HasSuffix(string(out), data) {
		t.Fatalf("setting damaged other config: %s %v", out, err)
	}
}

func TestSavedTmuxActionsResolveWithoutAnotherWalkthrough(t *testing.T) {
	dir := t.TempDir()
	id := digest("menu-profile")
	h := History{ID: id, Prefix: "C-s", ConfiguredBindings: []Binding{
		{Table: "prefix", Key: ",", Action: "unsupported command-prompt", Signature: digest(`command-prompt -I "#W" { rename-window "%%" }`)},
		{Table: "prefix", Key: ";", Action: "last-pane", Signature: digest("last-pane")},
		{Table: "prefix", Key: "L", Action: "last-pane", Signature: digest("last-pane -t :1")},
	}}
	for src, action := range tmuxExactActions {
		h.Observed = append(h.Observed, Observation{Binding: Binding{Table: "prefix", Key: "s", Signature: digest(src), Action: "unsupported " + strings.Fields(src)[0]}, Count: 2})
		if classify(src) != action {
			t.Errorf("unrecognized source menu %s", action)
		}
	}
	raw, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := readHistory(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	if bs := got.ConfiguredBindings; bs[0].Action != "rename-window" || bs[1].Action != "last-pane" || bs[2].Action != "unsupported last-pane" {
		t.Fatalf("incorrectly resolved saved commands: %+v", bs)
	}
	for _, b := range got.Observed {
		if strings.HasPrefix(b.Action, "unsupported ") || b.Count != 2 {
			t.Errorf("lost observed adapter: %+v", b)
		}
	}
}
