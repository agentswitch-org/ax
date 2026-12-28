package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestFlagValueHelpers(t *testing.T) {
	// isHelpArg accepts -h, --help, and help only.
	for _, arg := range []string{"-h", "--help", "help"} {
		if !isHelpArg(arg) {
			t.Fatalf("isHelpArg(%q) = false, want true", arg)
		}
	}
	for _, arg := range []string{"", "h", "--h", "HELP", "-help"} {
		if isHelpArg(arg) {
			t.Fatalf("isHelpArg(%q) = true, want false", arg)
		}
	}

	// takeFlagValue: separate value, inline --flag=val, short alias without '=', and missing-value fallthrough.
	args := []string{"--host", "devbox", "--dir=work/repo", "-o", "archive.axbak", "-o=bad", "--empty=", "--host"}
	i := 0
	if v, ok := takeFlagValue(args, &i, "--host"); !ok || v != "devbox" || i != 1 {
		t.Fatalf("separate value: v=%q ok=%v i=%d", v, ok, i)
	}
	i = 2
	if v, ok := takeFlagValue(args, &i, "--dir"); !ok || v != "work/repo" || i != 2 {
		t.Fatalf("inline value: v=%q ok=%v i=%d", v, ok, i)
	}
	i = 3
	if v, ok := takeFlagValue(args, &i, "--to", "-o"); !ok || v != "archive.axbak" || i != 4 {
		t.Fatalf("short alias: v=%q ok=%v i=%d", v, ok, i)
	}
	i = 5
	if v, ok := takeFlagValue(args, &i, "--to", "-o"); ok || v != "" || i != 5 {
		t.Fatalf("short alias with '=' must not match: v=%q ok=%v i=%d", v, ok, i)
	}
	i = 6
	if v, ok := takeFlagValue(args, &i, "--empty"); !ok || v != "" || i != 6 {
		t.Fatalf("inline empty value: v=%q ok=%v i=%d", v, ok, i)
	}
	i = 7
	if v, ok := takeFlagValue(args, &i, "--host"); ok || v != "" || i != 7 {
		t.Fatalf("trailing missing value must fall through: v=%q ok=%v i=%d", v, ok, i)
	}

	// takeRequiredFlagValue distinguishes missing trailing value from unmatched flag.
	i = 5
	if v, ok, miss := takeRequiredFlagValue(args, &i, "--to", "-o"); ok || miss || v != "" {
		t.Fatalf("short alias with '=' matched required flag: v=%q ok=%v miss=%v", v, ok, miss)
	}
	i = 7
	if v, ok, miss := takeRequiredFlagValue(args, &i, "--host"); !ok || !miss || v != "" || i != 7 {
		t.Fatalf("trailing required flag: v=%q ok=%v miss=%v i=%d", v, ok, miss, i)
	}

	// matchValueFlags & matchRequiredValueFlags apply values into targets.
	var target string
	var items []string
	var custom string
	specs := []valueFlag{
		strFlagAliases(&target, "--to", "-o"),
		appendFlag("--session", &items),
		fnFlag("--name", func(v string) { custom = strings.TrimSpace(v) }),
	}
	input := []string{"-o", "dest", "--session", "s1", "--session=s2", "--name=  alpha  "}
	for idx := 0; idx < len(input); idx++ {
		if !matchValueFlags(input, &idx, specs) {
			t.Fatalf("matchValueFlags failed at %d (%q)", idx, input[idx])
		}
	}
	if target != "dest" || !slices.Equal(items, []string{"s1", "s2"}) || custom != "alpha" {
		t.Fatalf("parsed values = (%q, %v, %q)", target, items, custom)
	}

	// parsePositiveDuration rejects zero, negative, and invalid values.
	if d, ok := parsePositiveDuration("250ms"); !ok || d != 250*time.Millisecond {
		t.Fatalf("parsePositiveDuration(250ms) = (%v, %v)", d, ok)
	}
	for _, raw := range []string{"0s", "-1s", "not-a-duration", ""} {
		if d, ok := parsePositiveDuration(raw); ok {
			t.Fatalf("parsePositiveDuration(%q) unexpectedly succeeded: %v", raw, d)
		}
	}

	// parseLocationJSON handles empty, valid, and malformed payloads.
	if loc, err := parseLocationJSON("   "); err != nil || loc != nil {
		t.Fatalf("parseLocationJSON(blank) = (%+v, %v)", loc, err)
	}
	if loc, err := parseLocationJSON(`{"instance":"tmux::1","session":"work","window":"api"}`); err != nil || loc == nil || loc.Instance != "tmux::1" || loc.Session != "work" || loc.Window != "api" {
		t.Fatalf("parseLocationJSON(valid) = (%+v, %v)", loc, err)
	}
	if _, err := parseLocationJSON(`{bad`); err == nil || !strings.Contains(err.Error(), "invalid --location-json") {
		t.Fatalf("parseLocationJSON(invalid) err = %v", err)
	}
}

func TestCommandFlagParsingEdgeCases(t *testing.T) {
	cfg := config.Default()

	t.Run("backup missing required values and short-equals rejection", func(t *testing.T) {
		cases := []struct {
			args    []string
			wantErr string
		}{
			{[]string{"create", "--to"}, "ax backup create: --to requires a value"},
			{[]string{"create", "-o"}, "ax backup create: -o requires a value"},
			{[]string{"create", "-o=foo"}, `ax backup create: unknown flag "-o=foo"`},
			{[]string{"create", "--max-media-bytes"}, "ax backup create: --max-media-bytes requires a value"},
			{[]string{"create", "--max-media-bytes=-1"}, `ax backup create: invalid --max-media-bytes "-1"`},
			{[]string{"list", "--from"}, "ax backup list: --from requires a value"},
			{[]string{"inspect", "a.axbak", "--from"}, "ax backup inspect: --from requires a value"},
			{[]string{"verify", "a.axbak", "--from"}, "ax backup verify: --from requires a value"},
			{[]string{"restore", "a.axbak", "--session"}, "ax backup restore: --session requires a value"},
		}
		for _, tc := range cases {
			var out, errBuf bytes.Buffer
			if code := runBackupCommand(cfg, tc.args, nil, &out, &errBuf); code != 2 {
				t.Fatalf("backup %v exit=%d want 2 stderr=%q", tc.args, code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("backup %v stderr=%q want %q", tc.args, errBuf.String(), tc.wantErr)
			}
		}
		var out, errBuf bytes.Buffer
		if code := runBackupCommand(cfg, []string{"create", "help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax backup:") {
			t.Fatalf("backup create help exit=%d out=%q err=%q", code, out.String(), errBuf.String())
		}
	})

	t.Run("remote verbs missing values and invalid location json", func(t *testing.T) {
		cases := []struct {
			name    string
			run     func(*bytes.Buffer, *bytes.Buffer) int
			wantErr string
		}{
			{
				name: "new trailing --dir falls through to unknown flag",
				run: func(out, errBuf *bytes.Buffer) int {
					return runDetachedNew(cfg, nil, []string{"--detach", "--dir"}, out, errBuf)
				},
				wantErr: `ax new: unknown flag "--dir"`,
			},
			{
				name: "new invalid --location-json",
				run: func(out, errBuf *bytes.Buffer) int {
					return runDetachedNew(cfg, nil, []string{"--detach", "--dir", t.TempDir(), "--location-json={bad", "codex"}, out, errBuf)
				},
				wantErr: "invalid --location-json",
			},
			{
				name: "attach trailing --host falls through to unknown flag",
				run: func(out, errBuf *bytes.Buffer) int {
					return runDetachedAttach(cfg, nil, []string{"--detach", "sess-1", "--host"}, out, errBuf)
				},
				wantErr: `ax attach: unknown flag "--host"`,
			},
			{
				name: "fork trailing --to-host falls through to unknown flag",
				run: func(out, errBuf *bytes.Buffer) int {
					return runForkCommand(cfg, nil, []string{"sess-1", "--to-host"}, out, errBuf)
				},
				wantErr: `ax fork: unknown flag "--to-host"`,
			},
			{
				name: "fork invalid --location-json",
				run: func(out, errBuf *bytes.Buffer) int {
					return runForkCommand(cfg, nil, []string{"sess-1", "--location-json", "nope"}, out, errBuf)
				},
				wantErr: "invalid --location-json",
			},
			{
				name: "permissions trailing --host falls through to unknown flag",
				run: func(out, errBuf *bytes.Buffer) int {
					return runPermissionsCommand(cfg, nil, []string{"sess-1", "on", "--host"}, out, errBuf)
				},
				wantErr: `ax permissions: unknown flag "--host"`,
			},
		}
		for _, tc := range cases {
			var out, errBuf bytes.Buffer
			if code := tc.run(&out, &errBuf); code != 2 {
				t.Fatalf("%s: exit=%d want 2 stderr=%q", tc.name, code, errBuf.String())
			}
			if !strings.Contains(errBuf.String(), tc.wantErr) {
				t.Fatalf("%s: stderr=%q want %q", tc.name, errBuf.String(), tc.wantErr)
			}
		}
	})

	t.Run("serve connect restore adapter mcp flag errors and help", func(t *testing.T) {
		cfgPath := t.TempDir() + "/config.toml"
		t.Setenv("AX_CONFIG", cfgPath)

		var out, errBuf bytes.Buffer
		if code := runServeCommand([]string{"--help"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax serve:") {
			t.Fatalf("serve --help exit=%d out=%q", code, out.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runServeCommand([]string{"--poll=0s"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "invalid --poll duration") {
			t.Fatalf("serve --poll=0s exit=%d stderr=%q", code, errBuf.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runServeCommand([]string{"--listen"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown argument "--listen"`) {
			t.Fatalf("serve trailing --listen exit=%d stderr=%q", code, errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		if code := runConnectCommand([]string{"--help"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "Usage: ax connect") {
			t.Fatalf("connect --help exit=%d out=%q", code, out.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runConnectCommand([]string{"--poll", "-5s", "https://example.test"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "invalid --poll duration") {
			t.Fatalf("connect --poll=-5s exit=%d stderr=%q", code, errBuf.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runConnectCommand([]string{"https://example.test", "--name"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown flag "--name"`) {
			t.Fatalf("connect trailing --name exit=%d stderr=%q", code, errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		if code := runRestoreCommandWithService(nil, cfg, nil, []string{"--help"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax restore:") {
			t.Fatalf("restore --help exit=%d out=%q", code, out.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runRestoreCommandWithService(nil, cfg, nil, []string{"--stagger=abc"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "invalid --stagger") {
			t.Fatalf("restore --stagger=abc exit=%d stderr=%q", code, errBuf.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runRestoreCommandWithService(nil, cfg, nil, []string{"--session"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown flag "--session"`) {
			t.Fatalf("restore trailing --session exit=%d stderr=%q", code, errBuf.String())
		}

		// Adapter subcommands keep -h/--help distinct from literal "help".
		out.Reset()
		errBuf.Reset()
		if code := runAdapterCommand(cfg, []string{"list", "-h"}, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax adapter:") {
			t.Fatalf("adapter list -h exit=%d out=%q", code, out.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runAdapterCommand(cfg, []string{"list", "help"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown flag "help"`) {
			t.Fatalf("adapter list help exit=%d stderr=%q", code, errBuf.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runAdapterCommand(cfg, []string{"check", "--timeout", "0s", "tmux"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), "invalid --timeout") {
			t.Fatalf("adapter check --timeout 0s exit=%d stderr=%q", code, errBuf.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runAdapterCommand(cfg, []string{"check", "--timeout"}, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown flag "--timeout"`) {
			t.Fatalf("adapter check trailing --timeout exit=%d stderr=%q", code, errBuf.String())
		}

		out.Reset()
		errBuf.Reset()
		if code := runMCPCommand([]string{"--help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "ax mcp:") {
			t.Fatalf("mcp --help exit=%d out=%q", code, out.String())
		}
		out.Reset()
		errBuf.Reset()
		if code := runMCPCommand([]string{"--bogus"}, nil, &out, &errBuf); code != 2 || !strings.Contains(errBuf.String(), `unknown flag "--bogus"`) {
			t.Fatalf("mcp --bogus exit=%d stderr=%q", code, errBuf.String())
		}
	})
}
