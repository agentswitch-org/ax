package main

import (
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func cfgWithDefault(harness string) config.Config {
	return config.Config{
		DefaultHarness: harness,
		Harnesses: []config.Harness{
			{Name: "claude"},
			{Name: "pi"},
		},
	}
}

func cfgNoDefault() config.Config {
	return config.Config{
		Harnesses: []config.Harness{
			{Name: "claude"},
			{Name: "pi"},
		},
	}
}

func TestObserverRejectsUnpinnedReads(t *testing.T) {
	for _, args := range [][]string{
		{"read", "--watch-tern"},
		{"read", "--watch-tern", "prefix"},
		{"read", "--watch-tern", "host/id"},
		{"read", "--watch-tern", "id", "extra"},
		{"read", "--observe-tern"},
		{"read", "--observe-tern", "prefix", "pane", "source"},
		{"read", "--observe-tern", "host/id", "pane", "source", "extra"},
	} {
		if handled, err := managedCommand(args); !handled || err == nil {
			t.Fatalf("invalid observer fell through or was accepted: %v", args)
		}
	}
}

func TestPopupViewerRequiresSource(t *testing.T) {
	for _, args := range [][]string{
		{"__ax_view", "id", "run", ""},
		{"__ax_view", "id", "run", "--yolo"},
		{"__ax_terminal", "id", "run", "extra"},
		{"__ax_handoff_dir", "extra"},
		{"__ax_peer_view", "host", "id", "run"},
		{"__ax_peer_view", "-bad", "id", "0123456789abcdef0123456789abcdef", "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "0123456789abcdef"},
		{"__ax_peer_attach", "host", "id", "clean"},
		{"__ax_peer_attach", "host", "id", "bogus", "0123456789abcdef"},
		{"serve", "--start-terminal", "unexpected"},
	} {
		if handled, err := managedCommand(args); !handled || err == nil {
			t.Fatalf("invalid popup fell through or was accepted: %v", args)
		}
	}
}

func TestClassifyCmd_NoArgs(t *testing.T) {
	action, name, args := classifyCmd(nil, cfgNoDefault())
	if action != actionPick || name != "" || len(args) != 0 {
		t.Fatalf("no args: want pick/''/[], got %v/%q/%v", action, name, args)
	}
}

func TestClassifyCmd_FlagOnlyArgs(t *testing.T) {
	action, _, _ := classifyCmd([]string{"--model", "opus"}, cfgNoDefault())
	if action != actionPick {
		t.Fatalf("flag-first args: want pick, got %v", action)
	}
}

func TestUpdateNeverStartsAHarness(t *testing.T) {
	for _, args := range [][]string{{"update"}, {"update", "--host", "example"}, {"update", "--check"}} {
		action, name, _ := classifyCmd(args, cfgWithDefault("pi"))
		if action != actionVerb || name != "update" {
			t.Fatalf("%v dispatched as %v %s", args, action, name)
		}
	}
}

func TestClassifyCmd_KnownVerb(t *testing.T) {
	action, name, args := classifyCmd([]string{"list", "--json"}, cfgNoDefault())
	if action != actionVerb || name != "list" {
		t.Fatalf("list verb: want verb/list, got %v/%q", action, name)
	}
	if len(args) != 1 || args[0] != "--json" {
		t.Fatalf("list verb: want [--json], got %v", args)
	}
}

func TestCurrentDispatchWithDefaultHarness(t *testing.T) {
	action, name, args := classifyCmd([]string{"current", "--last", "--yank", "--json"}, cfgWithDefault("pi"))
	if action != actionVerb || name != "current" || len(args) != 3 {
		t.Fatalf("current dispatched as %v %s %v", action, name, args)
	}
}

func TestMediaDispatchWithDefaultHarness(t *testing.T) {
	action, name, args := classifyCmd([]string{"media", "sync", "abc", "--json"}, cfgWithDefault("pi"))
	if action != actionVerb || name != "media" || !slices.Equal(args, []string{"sync", "abc", "--json"}) {
		t.Fatalf("media dispatched as %v %s %v", action, name, args)
	}
}

func TestClassifyCmd_KnownHarness(t *testing.T) {
	action, name, args := classifyCmd([]string{"claude", "fix the flaky test"}, cfgNoDefault())
	if action != actionHarness || name != "claude" {
		t.Fatalf("known harness: want harness/claude, got %v/%q", action, name)
	}
	if len(args) != 1 || args[0] != "fix the flaky test" {
		t.Fatalf("known harness: want [fix the flaky test], got %v", args)
	}
}

func TestClassifyCmd_DefaultHarness_MultiWordPrompt(t *testing.T) {
	cfg := cfgWithDefault("claude")
	action, name, args := classifyCmd([]string{"some multi word prompt"}, cfg)
	if action != actionDefault || name != "claude" {
		t.Fatalf("default harness: want default/claude, got %v/%q", action, name)
	}
	if len(args) != 1 || args[0] != "some multi word prompt" {
		t.Fatalf("default harness: want [some multi word prompt], got %v", args)
	}
}

func TestClassifyCmd_DefaultHarness_WithFlags(t *testing.T) {
	cfg := cfgWithDefault("claude")

	action, name, args := classifyCmd([]string{"fix it", "--model", "opus"}, cfg)
	if action != actionDefault || name != "claude" {
		t.Fatalf("default+flags: want default/claude, got %v/%q", action, name)
	}
	want := []string{"fix it", "--model", "opus"}
	if len(args) != len(want) {
		t.Fatalf("default+flags: want %v, got %v", want, args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("default+flags: args[%d] want %q, got %q", i, want[i], args[i])
		}
	}
}

func TestClassifyCmd_VerbTakesPrecedenceOverDefault(t *testing.T) {
	cfg := cfgWithDefault("claude")
	action, name, _ := classifyCmd([]string{"list"}, cfg)
	if action != actionVerb || name != "list" {
		t.Fatalf("verb precedence: want verb/list, got %v/%q", action, name)
	}
}

func TestClassifyCmd_HarnessTakesPrecedenceOverDefault(t *testing.T) {
	cfg := cfgWithDefault("claude")
	action, name, args := classifyCmd([]string{"pi", "x"}, cfg)
	if action != actionHarness || name != "pi" {
		t.Fatalf("harness precedence: want harness/pi, got %v/%q", action, name)
	}
	if len(args) != 1 || args[0] != "x" {
		t.Fatalf("harness precedence: want [x], got %v", args)
	}
}

func TestClassifyCmd_UnknownNoDefault(t *testing.T) {
	action, name, _ := classifyCmd([]string{"bogusprompt"}, cfgNoDefault())
	if action != actionUnknown || name != "bogusprompt" {
		t.Fatalf("unknown/no-default: want unknown/bogusprompt, got %v/%q", action, name)
	}
}

func TestClassifyCmd_Extension(t *testing.T) {
	dir := t.TempDir()
	writeExtension(t, dir, "ax-myext")
	t.Setenv("PATH", dir)

	action, name, _ := classifyCmd([]string{"myext", "arg"}, cfgNoDefault())
	if action != actionExtension || name != "myext" {
		t.Fatalf("extension: want extension/myext, got %v/%q", action, name)
	}
}

func TestClassifyCmd_ExtensionTakesPrecedenceOverDefault(t *testing.T) {
	dir := t.TempDir()
	writeExtension(t, dir, "ax-extfoo")
	t.Setenv("PATH", dir)

	cfg := cfgWithDefault("claude")
	action, name, _ := classifyCmd([]string{"extfoo"}, cfg)
	if action != actionExtension || name != "extfoo" {
		t.Fatalf("ext over default: want extension/extfoo, got %v/%q", action, name)
	}
}

func TestClassifyCmd_DashedVersion(t *testing.T) {
	action, name, _ := classifyCmd([]string{"--version"}, cfgNoDefault())
	if action != actionVerb || name != "--version" {
		t.Fatalf("--version: want verb/--version, got %v/%q", action, name)
	}
}

func TestClassifyCmd_DashedHelp(t *testing.T) {
	action, name, _ := classifyCmd([]string{"--help"}, cfgNoDefault())
	if action != actionVerb || name != "--help" {
		t.Fatalf("--help: want verb/--help, got %v/%q", action, name)
	}
}

func TestClassifyCmd_ShortHelp(t *testing.T) {
	action, name, _ := classifyCmd([]string{"-h"}, cfgNoDefault())
	if action != actionVerb || name != "-h" {
		t.Fatalf("-h: want verb/-h, got %v/%q", action, name)
	}
}

func TestClassifyCmd_UnrecognizedDashedArgGoesToPicker(t *testing.T) {
	action, _, _ := classifyCmd([]string{"--nonsense"}, cfgNoDefault())
	if action != actionPick {
		t.Fatalf("--nonsense: want pick, got %v", action)
	}
}

func TestIsKnownVerb(t *testing.T) {
	for _, v := range []string{"new", "list", "query", "kill", "read", "send", "metrics", "hook", "skill", "version", "help"} {
		if !isKnownVerb(v) {
			t.Errorf("isKnownVerb(%q) = false, want true", v)
		}
	}
	if isKnownVerb("xql") {
		t.Error("isKnownVerb(xql) = true, want false (no XQL alias)")
	}
	if isKnownVerb("bogus") {
		t.Error("isKnownVerb(bogus) = true, want false")
	}
	if isKnownVerb("claude") {
		t.Error("isKnownVerb(claude) = true, want false (it's a harness, not a verb)")
	}
}

func TestQueryDispatchWithDefaultHarness(t *testing.T) {
	action, name, args := classifyCmd([]string{"query", "--list"}, cfgWithDefault("pi"))
	if action != actionVerb || name != "query" || !slices.Equal(args, []string{"--list"}) {
		t.Fatalf("query dispatched as %v %s %v", action, name, args)
	}
}

func TestNearVerbTypos(t *testing.T) {
	for command, want := range map[string]string{
		"pic": "pick", "piick": "pick", "pivk": "pick", "pikc": "", "pi": "",
		"killl": "kill", "convertz": "convert", "attac": "attach", "listt": "list",
		"quey": "query", "queryy": "query",
		"réad": "", "readé": "", "unknown": "",
	} {
		if got := nearVerb(command); got != want {
			t.Errorf("nearVerb(%q) = %q, want %q", command, got, want)
		}
	}
	for _, args := range [][]string{{"listt"}, {"listt", "--json"}, {"listt", "these", "files"}} {
		want := actionUnknown
		if len(args) == 3 {
			want = actionDefault
		}
		if got, _, _ := classifyCmd(args, cfgWithDefault("claude")); got != want {
			t.Errorf("classifyCmd(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestRetiredCommandsNeverBecomeHarnessPrompts(t *testing.T) {
	for command := range retiredCommands {
		for _, cfg := range []config.Config{{}, {DefaultHarness: "claude"}, {Harnesses: []config.Harness{{Name: command}}}} {
			action, name, _ := classifyCmd([]string{command, "task"}, cfg)
			if action != actionUnknown || name != command {
				t.Fatalf("retired command %q dispatched as %v %q", command, action, name)
			}
		}
	}
}

func TestNewArgsKeepsLiteralArguments(t *testing.T) {
	args := []string{"codex", "review these files", "", "a'b", "--model", "example"}
	for _, withArgs := range []bool{false, true} {
		input := args
		if withArgs {
			input = append([]string{"--with-args"}, args...)
		}
		name, with, extra := newArgs(input)
		if name != "codex" || with != withArgs || !slices.Equal(extra, args[1:]) {
			t.Fatal(name, with, extra)
		}
	}
	if _, with, extra := newArgs([]string{"--with-args", "codex"}); !with || extra != nil {
		t.Fatal(with, extra)
	}
}
