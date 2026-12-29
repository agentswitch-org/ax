package shell

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func makeFakeExec(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestEnvReconciledFailClosedPolicies(t *testing.T) {
	t.Run("null-flags-rejected-in-scrollback-and-discovery", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			line   string
			fields []string
		}{
			{"short-0", "env -0 codex resume id1", []string{"env", "-0", "codex", "resume", "id1"}},
			{"long-null", "env --null codex resume id1", []string{"env", "--null", "codex", "resume", "id1"}},
			{"bundled-i0", "env -i0 codex resume id1", []string{"env", "-i0", "codex", "resume", "id1"}},
			{"split-null", `env -S "-0 codex resume id1"`, []string{"env", "-S", "-0 codex resume id1"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if res := ParseEnvPrefix(tc.fields, "/tmp"); res.OK {
					t.Fatalf("ParseEnvPrefix(%q) = %+v, want OK=false", tc.fields, res)
				}
				cmds, _, opaque, err := ScrollbackResumeCommands(tc.line)
				if tc.name == "split-null" {
					// Strict scrollback refuses to evaluate -S at all (opaque=true).
					if err != nil || !opaque || len(cmds) != 0 {
						t.Fatalf("ScrollbackResumeCommands(%q) = (%v, opaque=%v, err=%v), want opaque fail-closed", tc.line, cmds, opaque, err)
					}
					return
				}
				if err != nil || opaque || len(cmds) != 0 {
					t.Fatalf("ScrollbackResumeCommands(%q) = (%v, opaque=%v, err=%v), want deterministic reject (opaque=false, empty)", tc.line, cmds, opaque, err)
				}
			})
		}
	})

	t.Run("unknown-flags-missing-operands-and-empty-command-fail-closed", func(t *testing.T) {
		for _, fields := range [][]string{
			{"env", "--help", "codex"},
			{"env", "--version", "codex"},
			{"env", "-Z", "codex"},
			{"env", "-u"},
			{"env", "-C"},
			{"env", "-a"},
			{"env", "-P"},
			{"env", "-S"},
			{"env", "FOO=1"},
			{"env", "--", "FOO=1"},
		} {
			if res := ParseEnvPrefix(fields, "/tmp"); res.OK {
				t.Fatalf("ParseEnvPrefix(%q) = %+v, want OK=false", fields, res)
			}
			line := QuotePosix(fields[0])
			for _, f := range fields[1:] {
				line += " " + QuotePosix(f)
			}
			if cmds, _, _, _ := ScrollbackResumeCommands(line); len(cmds) != 0 {
				t.Fatalf("ScrollbackResumeCommands(%q) = %v, want fail closed (empty)", line, cmds)
			}
		}
	})

	t.Run("dash-P-honors-env-flavor-and-missing-or-indeterminate-env", func(t *testing.T) {
		root := t.TempDir()
		gnuDir := filepath.Join(root, "gnubin")
		gnuEnv := makeFakeExec(t, gnuDir, "env")
		emptyDir := filepath.Join(root, "empty")
		if err := os.MkdirAll(emptyDir, 0o755); err != nil {
			t.Fatal(err)
		}

		// genv is GNU: -P must fail closed in both discovery and scrollback.
		if res := ParseEnvPrefix([]string{"genv", "-P", "/usr/bin", "codex", "resume", "id1"}, root); res.OK {
			t.Fatalf("genv -P must fail closed in discovery: %+v", res)
		}
		if cmds, _, opaque, err := ScrollbackResumeCommands("genv -P /usr/bin codex resume id1"); err != nil || opaque || len(cmds) != 0 {
			t.Fatalf("genv -P must deterministically reject in scrollback: cmds=%v opaque=%v err=%v", cmds, opaque, err)
		}

		// gnubin/env is GNU: -P must fail closed.
		if res := ParseEnvPrefix([]string{gnuEnv, "-P", "/usr/bin", "codex"}, root); res.OK {
			t.Fatalf("gnubin/env -P must fail closed in discovery: %+v", res)
		}

		// Missing env on PATH: -P and -S must fail closed (not guess BSD).
		if res := ParseEnvPrefix([]string{"PATH=" + emptyDir, "env", "-P", "/usr/bin", "codex"}, root); res.OK {
			t.Fatalf("missing env on PATH with -P must fail closed: %+v", res)
		}
		if res := ParseEnvPrefix([]string{"PATH=" + emptyDir, "env", "-S", "codex --flag"}, root); res.OK {
			t.Fatalf("missing env on PATH with -S must fail closed: %+v", res)
		}

		for _, tc := range []struct {
			path   string
			opaque bool
		}{
			{QuotePosix(gnuDir) + `:"$PATH"`, runtime.GOOS != "linux"},
			{`"` + gnuDir + `:$PATH"`, runtime.GOOS != "linux"},
			{QuotePosix(emptyDir) + `:$PATH`, true},
			{`$PATH:` + QuotePosix(gnuDir), true},
			{QuotePosix(gnuDir) + `$suffix`, true},
			{`relbin:` + QuotePosix(gnuDir) + `:$PATH`, true},
		} {
			line := "PATH=" + tc.path + " env -P /usr/bin codex resume id1"
			if cmds, _, opaque, err := ScrollbackResumeCommands(line); err != nil || opaque != tc.opaque || len(cmds) != 0 {
				t.Fatalf("%q: cmds=%v opaque=%v (want %v) err=%v", line, cmds, opaque, tc.opaque, err)
			}
		}

		// Indeterminate PATH (relative PATH without known cwd) with -P:
		// scrollback must report opaque=true (cannot prove failure or success).
		if cmds, _, opaque, err := ScrollbackResumeCommands("PATH=relbin env -P /usr/bin codex resume id1"); err != nil || !opaque || len(cmds) != 0 {
			t.Fatalf("relative PATH with unknown cwd + -P: want (empty, opaque=true, err=nil), got (cmds=%v, opaque=%v, err=%v)", cmds, opaque, err)
		}

		if runtime.GOOS == "darwin" {
			// BSD /usr/bin/env accepts -P.
			res := ParseEnvPrefix([]string{"/usr/bin/env", "-P", "/opt/bin", "ssh", "host"}, root)
			if !res.OK || !res.HasAltPath || res.AltPath != "/opt/bin" || !slices.Equal(res.ExecFields, []string{"ssh", "host"}) {
				t.Fatalf("BSD /usr/bin/env -P failed: %+v", res)
			}
		}
	})

	t.Run("dash-S-opaque-in-scrollback-and-gnu-vs-bsd-empty-var-in-discovery", func(t *testing.T) {
		root := t.TempDir()
		gnuDir := filepath.Join(root, "gnubin")
		gnuEnv := makeFakeExec(t, gnuDir, "env")
		t.Setenv("AX_EMPTY_TEST_VAR", "")

		// Strict scrollback must mark -S opaque without evaluating live env vars.
		if cmds, _, opaque, err := ScrollbackResumeCommands(`env -S 'ssh -o User=${AX_EMPTY_TEST_VAR} host'`); err != nil || !opaque || len(cmds) != 0 {
			t.Fatalf("scrollback must mark -S opaque: cmds=%v opaque=%v err=%v", cmds, opaque, err)
		}

		// GNU env -S preserves defined-empty variable as an explicit empty argument.
		gnuRes := ParseEnvPrefix([]string{gnuEnv, "-S", `ssh ${AX_EMPTY_TEST_VAR} host`}, root)
		if !gnuRes.OK || !gnuRes.UsedDynamicEnv || !slices.Equal(gnuRes.ExecFields, []string{"ssh", "", "host"}) {
			t.Fatalf("GNU -S empty var: got %+v", gnuRes)
		}

		// Nested -C + relative PATH=gnubin resolves inner env as GNU.
		sub := filepath.Join(root, "sub")
		makeFakeExec(t, filepath.Join(sub, "gnubin"), "env")
		nested := ParseEnvPrefix([]string{"env", "-C", "sub", "PATH=gnubin", "env", "-S", `ssh ${AX_EMPTY_TEST_VAR} host`}, root)
		if !nested.OK || !slices.Equal(nested.ExecFields, []string{"ssh", "", "host"}) || nested.EffectiveWD != sub {
			t.Fatalf("nested -C + relative PATH=gnubin: got %+v", nested)
		}

		if runtime.GOOS == "darwin" {
			// BSD /usr/bin/env -S drops empty variable expansion.
			bsdRes := ParseEnvPrefix([]string{"/usr/bin/env", "-S", `ssh ${AX_EMPTY_TEST_VAR} host`}, root)
			if !bsdRes.OK || !slices.Equal(bsdRes.ExecFields, []string{"ssh", "host"}) {
				t.Fatalf("BSD -S empty var: got %+v", bsdRes)
			}
		}

		// Depth overflow (> 4 nested -S) fails closed.
		deep := []string{"env", "-S", "env -S 'env -S \"env -S \\\"env -S ssh\\\"\"'"}
		if res := ParseEnvPrefix(deep, root); res.OK {
			t.Fatalf("over-nested -S must fail closed: %+v", res)
		}
	})

	t.Run("double-dash-and-relative-env-detection", func(t *testing.T) {
		res := ParseEnvPrefix([]string{"env", "--", "FOO=1", "ssh", "box"}, "/work")
		if !res.OK || !slices.Equal(res.ExecFields, []string{"ssh", "box"}) {
			t.Fatalf("env -- FOO=1 ssh box: got %+v", res)
		}
		resDash := ParseEnvPrefix([]string{"env", "--", "-weirdcmd", "arg"}, "/work")
		if !resDash.OK || !slices.Equal(resDash.ExecFields, []string{"-weirdcmd", "arg"}) {
			t.Fatalf("env -- -weirdcmd arg: got %+v", resDash)
		}
		// --unset and --argv0 values containing ./ must NOT trigger HasRelativeEnv.
		noRel := ParseEnvPrefix([]string{"env", "--unset", "FOO=./rel", "--argv0=./alias", "ssh", "box"}, "/work")
		if !noRel.OK || noRel.HasRelativeEnv || noRel.Argv0Override != "./alias" {
			t.Fatalf("unexpected relative env on --unset/--argv0: %+v", noRel)
		}
		// Relative -C, relative PATH, empty PATH, relative KUBECONFIG MUST trigger HasRelativeEnv.
		for _, fields := range [][]string{
			{"env", "-C", "./subdir", "ssh", "box"},
			{"env", "PATH=./bin:/usr/bin", "ssh", "box"},
			{"env", "PATH=", "ssh", "box"},
			{"env", "KUBECONFIG=./kube.yaml", "kubectl", "exec"},
		} {
			got := ParseEnvPrefix(fields, "/work")
			if !got.OK || !got.HasRelativeEnv {
				t.Fatalf("expected HasRelativeEnv=true for %q, got %+v", fields, got)
			}
		}
	})

	t.Run("last-command-argv-unwraps-env-and-genv-and-fails-closed-on-null", func(t *testing.T) {
		if got, ok := LastCommandArgv([]string{"FOO=1", "genv", "BAR=2", "codex", "--model", "gpt-5"}, ""); !ok || !slices.Equal(got, []string{"codex", "--model", "gpt-5"}) {
			t.Fatalf("LastCommandArgv genv = (%v, %v)", got, ok)
		}
		if got, ok := LastCommandArgv([]string{"env", "-0", "codex"}, ""); ok || len(got) != 0 {
			t.Fatalf("LastCommandArgv env -0 must fail closed: (%v, %v)", got, ok)
		}
		if got, ok := LastCommandArgv(nil, `cd /tmp && env FOO=1 /opt/codex resume id1`); !ok || !slices.Equal(got, []string{"/opt/codex", "resume", "id1"}) {
			t.Fatalf("LastCommandArgv text = (%v, %v)", got, ok)
		}
	})
}
