package app

import (
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestNativeSessionEnvironmentDoesNotInheritParentIdentity(t *testing.T) {
	t.Setenv("AX_SESSION_ID", "stale-parent")
	for _, id := range []string{"", "resumed-session"} {
		env := nativeEnvironment(id, nativeCommand{})
		if slices.Contains(env, "AX_SESSION_ID=stale-parent") {
			t.Fatal("inherited the parent session ID")
		}
		var values []string
		for _, entry := range env {
			if value, ok := strings.CutPrefix(entry, "AX_SESSION_ID="); ok {
				values = append(values, value)
			}
		}
		if id == "" && len(values) != 0 || id != "" && !slices.Equal(values, []string{id}) {
			t.Fatalf("session %q: environment identities %q", id, values)
		}
	}
}

func TestNativeResumePreservesArgumentsAndStore(t *testing.T) {
	for _, h := range config.Default().Harnesses {
		t.Run(h.Name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), "account with spaces")
			transcript := filepath.Join(root, "sessions", "2026", "12", "08", "rollout-chat.jsonl")
			if h.Name == "codex" {
				h.Glob = config.StringList{filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}
			}
			s := session.Session{Details: session.Details{ID: "chat's ; $(false)", Dir: filepath.Join(root, "project"), Model: "model-that-must-not-override-session"}, File: transcript}
			empty := ""
			p, err := resumePlan(h, s, &empty)
			if err != nil {
				t.Fatal(err)
			}
			want := s.ID
			if h.Name == "pi" || h.Name == "omp" || h.Name == "claude" {
				want = s.File
			}
			wantArgv := []string{h.ResumeArgv[0], h.ResumeArgv[1], want}
			if h.Format == "codex" {
				wantArgv = append(wantArgv, "-c", "check_for_update_on_startup=false")
			}
			if !reflect.DeepEqual(p.Argv, wantArgv) {
				t.Fatalf("argv = %q, want %q", p.Argv, wantArgv)
			}
			if p.Dir != s.Dir {
				t.Fatalf("cwd = %q", p.Dir)
			}
			if h.Name == "codex" && !reflect.DeepEqual(p.Env, []string{"CODEX_HOME=" + root}) {
				t.Fatalf("store = %q", p.Env)
			}
		})
	}
}

func TestNativeCustomShellTemplateStillWorks(t *testing.T) {
	h := config.Harness{Name: "custom", Resume: "custom --id {id} {args}"}
	s := session.Session{Details: session.Details{ID: "literal ; value"}}
	p, err := resumePlan(h, s, nil)
	if err != nil || len(p.Argv) < 3 {
		t.Fatalf("plan = %+v: %v", p, err)
	}
	if !strings.Contains(nativeCommandText(t, p.Argv), "literal ; value") {
		t.Fatalf("lost session ID: %q", p.Argv)
	}
}

func TestResumeDefaultStorePreservesNativeConfiguration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := filepath.Join(home, ".claude")
	h := config.Harness{Name: "claude", Format: "claude", ResumeArgv: []string{"claude", "--resume", "{id}"}, Glob: config.StringList{filepath.Join(root, "projects", "*", "*.jsonl")}}
	s := session.Session{Details: session.Details{ID: "chat"}, File: filepath.Join(root, "projects", "project", "chat.jsonl")}
	for _, tc := range []struct {
		name, inherited string
		wantOverride    bool
	}{
		{"default", "", false},
		{"return from custom store", filepath.Join(home, "custom"), false},
		{"explicit default override", root, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", tc.inherited)
			p, err := resumePlan(h, s, nil)
			if err != nil {
				t.Fatal(err)
			}
			env := nativeEnvironment(s.ID, p)
			got := ""
			for _, kv := range env {
				if value, ok := strings.CutPrefix(kv, "CLAUDE_CONFIG_DIR="); ok {
					got = value
				}
			}
			if (got != "") != tc.wantOverride || (tc.wantOverride && got != root) {
				t.Fatalf("native configuration override = %q", got)
			}
			command := resumeCmd(h, s, nil)
			if !tc.wantOverride && strings.Contains(command, root) {
				t.Fatalf("shell resume changes default configuration location: %s", command)
			}
		})
	}
}

func TestNativeMissingBinaryDoesNotCreateLiveRecord(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	err := execNative("missing", nativeCommand{Argv: []string{"ax-test-nonexistent-harness"}})
	if err == nil {
		t.Fatal("missing executable accepted")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_STATE_HOME"), "ax", "live", "missing")); !os.IsNotExist(err) {
		t.Fatalf("failed exec created live record: %v", err)
	}
}

func TestPickerExcludesRecipeExecutions(t *testing.T) {
	got := pickerSessions([]session.Session{{Details: session.Details{ID: "session", Harness: "custom"}}, {Details: session.Details{ID: "recipe", Harness: "recipe"}}, {Details: session.Details{ID: "script", Mode: "recipe"}}})
	if len(got) != 1 || got[0].ID != "session" {
		t.Fatalf("picker sessions = %+v", got)
	}
}

func TestLaunchNativePreservesLiteralArgv(t *testing.T) {
	writeAppCfg(t, "[[harness]]\nname = 'fixture'\nlaunch_argv = ['fixture-cli', '--session', '{newid}']\n")
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	arguments := []string{"--", "a b", "$(touch should-not-exist)", "'quoted'", "", "--model", "test-model"}
	var got nativeCommand
	var gotID string
	execNativeFn = func(id string, plan nativeCommand) error { gotID, got = id, plan; return nil }
	App{}.LaunchNative("fixture", arguments)
	want := append([]string{"fixture-cli", "--session", gotID}, arguments[1:]...)
	if gotID == "" || !reflect.DeepEqual(got.Argv, want) || got.Dir != before {
		t.Fatalf("native launch = %q in %q with id %q, want %q in %q", got.Argv, got.Dir, gotID, want, before)
	}
	if len(got.Env) != 0 || len(got.UnsetEnv) != 0 {
		t.Fatal("native launch changed harness environment")
	}
}

func TestOpenCodeResumeUsesSelectedDatabase(t *testing.T) {
	h := harnessByName(config.Default().Harnesses)["opencode"]
	db := filepath.Join(t.TempDir(), "account's database.db")
	h.DB = config.StringList{db}
	for _, isolated := range []bool{false, true} {
		s := session.Session{Details: session.Details{ID: "session-id"}, File: "preview.txt", Database: db, Isolated: isolated}
		plan, err := resumePlan(h, s, nil)
		want := []string{"opencode", "--session", s.ID}
		if isolated {
			want = append(want, "--standalone")
		}
		if err != nil || !reflect.DeepEqual(plan.Argv, want) || !reflect.DeepEqual(plan.Env, []string{"OPENCODE_DB=" + db}) {
			t.Fatalf("plan=%+v: %v", plan, err)
		}
		if command := resumeCmd(h, s, nil); !strings.Contains(command, "OPENCODE_DB") || strings.Contains(command, "{isolation}") {
			t.Fatalf("shell command=%q", command)
		}
	}
}

func nativeCommandText(t *testing.T, argv []string) string {
	t.Helper()
	i := slices.Index(argv, "-EncodedCommand")
	if i < 0 {
		return strings.Join(argv, " ")
	}
	if i != len(argv)-2 {
		t.Fatalf("invalid encoded command arguments: %q", argv)
	}
	data, err := base64.StdEncoding.DecodeString(argv[i+1])
	if err != nil || len(data)%2 != 0 {
		t.Fatalf("invalid UTF-16 command: %v", err)
	}
	units := make([]uint16, len(data)/2)
	for j := range units {
		units[j] = binary.LittleEndian.Uint16(data[j*2:])
	}
	return string(utf16.Decode(units))
}

func TestLaunchNativeCodexRespectsCLI(t *testing.T) {
	writeAppCfg(t, "")
	for _, k := range []string{"TMUX", "HC_TERMINAL_ID", "ZELLIJ"} {
		t.Setenv(k, "")
	}
	old := execNativeFn
	t.Cleanup(func() { execNativeFn = old })
	var got []string
	execNativeFn = func(_ string, p nativeCommand) error { got = p.Argv; return nil }
	for _, args := range [][]string{{"exec", "run this"}, {"--model", "example", "exec", "review these files"}, {"--help"}, {"--version"}, {"-c", "check_for_update_on_startup=true"}, {"--config=check_for_update_on_startup=true"}} {
		App{}.LaunchNative("codex", args)
		if !slices.Equal(got, append([]string{"codex"}, args...)) {
			t.Fatalf("args %q became %q", args, got)
		}
	}
	App{}.LaunchNative("codex", nil)
	if !slices.Equal(got, []string{"codex", "-c", "check_for_update_on_startup=false"}) {
		t.Fatal(got)
	}
}

func TestNewSessionPreservesLiteralArgv(t *testing.T) {
	home := isolate(t)
	before := execNativeFn
	t.Cleanup(func() { execNativeFn = before })
	var got nativeCommand
	execNativeFn = func(_ string, p nativeCommand) error { got = p; return nil }
	a := App{find: scriptedFinder{dir: home}, dirs: staticDirs{home}}
	args := []string{"review these files", "a'b", "", "$(literal)"}
	if err := a.newLocalSession("codex", true, args, sessionDestination{}); err != nil {
		t.Fatal(err)
	}
	if want := append([]string{"codex", "-c", "check_for_update_on_startup=false"}, args...); !slices.Equal(got.Argv, want) {
		t.Fatalf("argv %q, want %q", got.Argv, want)
	}
}
