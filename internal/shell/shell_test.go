package shell

import (
	"slices"
	"strings"
	"testing"
)

func TestMergeEnvPreservesOverridesAndUnset(t *testing.T) {
	base := []string{"KEEP=value", "AX=first", "AX=second", "EMPTY=old", "malformed", "AX"}
	for _, tc := range []struct {
		name               string
		extra, unset, want []string
	}{
		{"unchanged", nil, nil, base},
		{"replace", []string{"AX=new", "EMPTY="}, nil, []string{"KEEP=value", "malformed", "AX", "AX=new", "EMPTY="}},
		{"unset", nil, []string{"AX", "EMPTY"}, []string{"KEEP=value", "malformed"}},
		{"explicit overrides unset", []string{"AX=new"}, []string{"AX"}, []string{"KEEP=value", "EMPTY=old", "malformed", "AX=new"}},
		{"ordered overrides", []string{"AX=first override", "AX=last override", "raw"}, nil, []string{"KEEP=value", "EMPTY=old", "malformed", "AX", "AX=first override", "AX=last override", "raw"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input, extra := slices.Clone(base), slices.Clone(tc.extra)
			got := MergeEnv(input, extra, tc.unset...)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("environment = %q, want %q", got, tc.want)
			}
			if !slices.Equal(input, base) || !slices.Equal(extra, tc.extra) {
				t.Fatal("environment merge modified caller data")
			}
		})
	}
}

func TestPosixQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "''"},
		{"plain", "'plain'"},
		{"a b", "'a b'"},
		{"it's", `'it'\''s'`},
		{"a\nb", "'a\nb'"},
		{"$HOME", "'$HOME'"},
	}
	for _, c := range cases {
		if got := QuotePosix(c.in); got != c.want {
			t.Errorf("QuotePosix(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPwshQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "''"},
		{"plain", "'plain'"},
		{"a b", "'a b'"},
		{"it's", "'it''s'"},
		{"$env:X `backtick`", "'$env:X `backtick`'"},
		{"he said 'hi'", "'he said ''hi'''"},

		{"';calc;#", "''';calc;#'"},

		{"it’s done", "'it’’s done'"},
		{"‘smart‚ mix‛", "'‘‘smart‚‚ mix‛‛'"},
	}
	for _, c := range cases {
		if got := QuotePwsh(c.in); got != c.want {
			t.Errorf("QuotePwsh(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestPwshQuoteNeutralizesInjection(t *testing.T) {
	payloads := []string{
		`';calc;#`,
		`x="';calc;#"`,
		`run's name`,
		`a'; rm -rf /; echo '`,
	}
	for _, in := range payloads {
		q := QuotePwsh(in)
		if q != QuotePwsh(in) {
			t.Fatalf("QuotePwsh(%q) = %q, want pwshQuote form %q", in, q, QuotePwsh(in))
		}

		if len(q) < 2 || q[0] != '\'' || q[len(q)-1] != '\'' {
			t.Fatalf("QuotePwsh(%q) = %q: not wrapped in single quotes", in, q)
		}
		body := q[1 : len(q)-1]
		decoded, i := "", 0
		for i < len(body) {
			if body[i] == '\'' {
				if i+1 >= len(body) || body[i+1] != '\'' {
					t.Fatalf("QuotePwsh(%q) = %q: unescaped single quote at %d exposes an injection", in, q, i)
				}
				decoded += "'"
				i += 2
				continue
			}
			decoded += string(body[i])
			i++
		}
		if decoded != in {
			t.Errorf("QuotePwsh(%q) decoded to %q, want %q", in, decoded, in)
		}
	}
}

func TestInheritEnv(t *testing.T) {
	cmd := "ax attach session-id"
	cases := []struct {
		name       string
		ops        []Op
		posix, win string
	}{
		{
			name:  "no ops returns cmd unchanged",
			ops:   nil,
			posix: cmd,
			win:   cmd,
		},
		{
			name:  "subscription unsets the key env",
			ops:   []Op{Unset("ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN")},
			posix: "unset ANTHROPIC_API_KEY ANTHROPIC_AUTH_TOKEN; " + cmd,
			win:   "Remove-Item Env:ANTHROPIC_API_KEY, Env:ANTHROPIC_AUTH_TOKEN -ErrorAction SilentlyContinue; " + cmd,
		},
		{
			name:  "literal overrides are quoted",
			ops:   []Op{SetLiteral("FOO", "bar"), SetLiteral("BAZ", "a b")},
			posix: "export FOO='bar'; export BAZ='a b'; " + cmd,
			win:   "$env:FOO = 'bar'; $env:BAZ = 'a b'; " + cmd,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := inheritEnv(c.ops, cmd, Op.posixStmt); got != c.posix {
				t.Errorf("posix = %q, want %q", got, c.posix)
			}
			if got := inheritEnv(c.ops, cmd, Op.pwshStmt); got != c.win {
				t.Errorf("pwsh = %q, want %q", got, c.win)
			}
		})
	}
}

func TestInvoke(t *testing.T) {
	path := "/usr/local/bin/my ax"
	if got, want := QuotePosix(path), "'/usr/local/bin/my ax'"; got != want {
		t.Errorf("posixInvoke = %q, want %q", got, want)
	}
	winPath := `C:\Program Files\ax.exe`
	if got, want := pwshInvoke(winPath), `& 'C:\Program Files\ax.exe'`; got != want {
		t.Errorf("pwshInvoke = %q, want %q", got, want)
	}
}

func TestMergeEnvCaseInsensitive(t *testing.T) {
	base := []string{"Path=C:\\Windows", "TEMP=C:\\Temp", "Keep=1"}
	got := mergeEnv(base, []string{"PATH=C:\\Custom"}, true, "temp")
	want := []string{"Keep=1", "PATH=C:\\Custom"}
	if !slices.Equal(got, want) {
		t.Fatalf("mergeEnv(foldCase=true) = %q, want %q", got, want)
	}
}

func TestPwshBackgroundScript(t *testing.T) {
	cmd := "ax send id 'hi'"
	got := pwshBackgroundScript("pwsh.exe", cmd)
	want := "Start-Process -FilePath 'pwsh.exe' -ArgumentList '-NoProfile','-EncodedCommand','" + encodePwshCommand(cmd) + "' -WindowStyle Hidden"
	if got != want {
		t.Errorf("pwshBackgroundScript = %q, want %q", got, want)
	}
}

func TestSplitUnquotedCompatibility(t *testing.T) {
	for _, source := range []string{"", "  sh -c\t", `C:\tools\ssh.exe -i C:\keys\fixture box`, `ssh $literal ; *.key box`} {
		got, err := Split(source)
		if err != nil || !slices.Equal(got, strings.Fields(source)) {
			t.Fatalf("Split(%q) = %q, %v", source, got, err)
		}
	}
}
