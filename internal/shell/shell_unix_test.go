//go:build unix

package shell

import (
	"reflect"
	"testing"
)

func TestUnixExports(t *testing.T) {
	if got, want := Quote("it's a test"), QuotePosix("it's a test"); got != want {
		t.Errorf("Quote = %q, want %q", got, want)
	}
	if got := Prefix(); !reflect.DeepEqual(got, []string{"sh", "-c"}) {
		t.Errorf("Prefix = %v, want [sh -c]", got)
	}
	if path, argv := ExecReplaceArgs("echo hi"); path != "/bin/sh" || !reflect.DeepEqual(argv, []string{"sh", "-c", "echo hi"}) {
		t.Errorf("ExecReplaceArgs = %q, %v", path, argv)
	}
	if got, want := Command("echo hi").Args, []string{"sh", "-c", "echo hi"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Command.Args = %v, want %v", got, want)
	}
	if got, want := Background("echo hi").Args, []string{"sh", "-c", "echo hi &"}; !reflect.DeepEqual(got, want) {
		t.Errorf("Background.Args = %v, want %v", got, want)
	}

	ops := []Op{Unset("X"), SetLiteral("FOO", "a b")}
	if got, want := InheritEnv(ops, "cmd"), inheritEnv(ops, "cmd", Op.posixStmt); got != want {
		t.Errorf("InheritEnv = %q, want %q", got, want)
	}
	if got, want := Invoke("/usr/local/bin/ax"), QuotePosix("/usr/local/bin/ax"); got != want {
		t.Errorf("Invoke = %q, want %q", got, want)
	}
	if got, want := QuotePosix("it's"), QuotePosix("it's"); got != want {
		t.Errorf("QuotePosix = %q, want %q", got, want)
	}
}

func TestSplitQuotedLiterals(t *testing.T) {
	for _, tc := range []struct {
		source string
		want   []string
	}{
		{`"/opt/tool bin/ssh" -i 'key with spaces' box`, []string{"/opt/tool bin/ssh", "-i", "key with spaces", "box"}},
		{`sh '' "" 'literal ; $(do-not-run) 界'`, []string{"sh", "", "", "literal ; $(do-not-run) 界"}},
		{`ssh 'a'\''b' "escaped\"quote" box`, []string{"ssh", "a'b", `escaped"quote`, "box"}},
		{`ssh -o 'ProxyCommand=bridge --name "with spaces"' box`, []string{"ssh", "-o", `ProxyCommand=bridge --name "with spaces"`, "box"}},
	} {
		got, err := Split(tc.source)
		if err != nil || !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("Split(%q) = %q, %v; want %q", tc.source, got, err, tc.want)
		}
	}
	for _, source := range []string{`ssh 'unfinished`, `sh "$VARIABLE"`, "sh \"`do-not-run`\"", `sh "$(do-not-run)"`, `sh "ok"; do-not-run`} {
		if got, err := Split(source); err == nil {
			t.Fatalf("accepted nonliteral/malformed prefix %q: %q", source, got)
		}
	}
}
