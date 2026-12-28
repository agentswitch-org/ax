package shell

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestCommandsPreservesLiteralArguments(t *testing.T) {
	for source, want := range map[string][][]string{
		`claude --resume 'id with space'`:                             {{"claude", "--resume", "id with space"}},
		`cd '/a b' && exec '/bin/cli' --session '/a b/session.jsonl'`: {{"cd", "/a b"}, {"/bin/cli", "--session", "/a b/session.jsonl"}},
		`env ROOT='/a b' /bin/cli --resume=id`:                        {{"/bin/cli", "--resume=id"}},
		`sh -lc 'exec claude --resume "id with space"'`:               {{"claude", "--resume", "id with space"}},
		`pi --session ~/sessions/id.jsonl`:                            {{"pi", "--session", "~/sessions/id.jsonl"}},
		`cli a\ b 'single'\''quote' "a\\b\"c" $'escaped\tvalue'`:      {{"cli", "a b", "single'quote", "a\\b\"c", "escaped\tvalue"}},
		`cli 'codex resume id'`:                                       {{"cli", "codex resume id"}},
		`cli "$SESSION" "$(touch sentinel)" $((1+2))`:                 {{"cli", "", "", ""}},
		`unused() { codex resume id; }; printf example`:               {{"printf", "example"}},
	} {
		t.Run(source, func(t *testing.T) {
			got, err := Commands(source)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("commands = %#v, %v; want %#v", got, err, want)
			}
		})
	}
	if _, err := Commands(`claude --resume 'unfinished`); err == nil {
		t.Fatal("malformed command accepted")
	}
}

func TestArgvCommandsPreservesLiteralArguments(t *testing.T) {
	for _, argv := range [][]string{
		nil, {}, {""}, {"exec"}, {"sh", "--", "-c", "ignored"},
		{"/tools/custom harness", "--session", "id with ' quotes", "$(false)", "界", ""},
		{"env", "ROOT=/a b", "--", "/tools/cli", "--resume=id"},
		{"nohup", "command", "exec", "/tools/cli", "--session", "id"},
		{"sh", "-lc", `cd '/a b' && exec cli --session 'id with space'`},
		{"sh", "-c", "cli 'unfinished"},
	} {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			original := slices.Clone(argv)
			words := make([]string, len(argv))
			for i, word := range argv {
				words[i] = QuotePosix(word)
			}
			want, wantErr := Commands(strings.Join(words, " "))
			got, err := ArgvCommands(argv)
			if !reflect.DeepEqual(got, want) || (err == nil) != (wantErr == nil) {
				t.Fatalf("native argv = %#v, %v; parsed literal command = %#v, %v", got, err, want, wantErr)
			}
			if !slices.Equal(argv, original) {
				t.Fatalf("source arguments changed: %q", argv)
			}
		})
	}
}

func TestPwshInvocationArgv(t *testing.T) {
	want := []string{`C:\Program Files\ssh.exe`, "box", "$env:AX_ORIGIN_CLIENT='ssh:peer'; & 'ax'", "'attach'", "'it’s ok'", "", "a' b"}
	cmd := pwshInvoke(want[0])
	for _, arg := range want[1:] {
		cmd += " " + QuotePwsh(arg)
	}
	if got, ok := pwshInvocationArgv(cmd); !ok || !slices.Equal(got, want) {
		t.Fatalf("decoded %q as %q, want %q", cmd, got, want)
	}
	for _, bad := range []string{
		`& 'ssh' $host`, `& 'ssh' "box"`, `& 'ssh' 'box`, `& 'ssh' 'box’`, `& 'ssh' 'box' | other`,
		cmd + "; other", cmd + "\n& 'other'", `& '' 'box'`,
	} {
		if got, ok := pwshInvocationArgv(bad); ok {
			t.Errorf("accepted %q as %q", bad, got)
		}
	}
}

func TestCommandNestingLimitAppliesToNativeAndShellInputs(t *testing.T) {
	command := "cli --resume fixture"
	for range 9 {
		command = "sh -c " + QuotePosix(command)
	}
	for name, run := range map[string]func() ([][]string, error){
		"shell": func() ([][]string, error) { return Commands(command) },
		"argv":  func() ([][]string, error) { return ArgvCommands([]string{"sh", "-c", command}) },
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := run(); err == nil || !strings.Contains(err.Error(), "nesting exceeds") {
				t.Fatalf("unbounded command nesting accepted: %v", err)
			}
		})
	}
}
