package finder

import (
	"runtime"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestExpandBindFillsSessionAndFilePlaceholders(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "abc123", Group: "myrun", Dir: "/home/example/proj"}, File: "/home/example/.claude/x.jsonl"}
	got := expandBind("open {id} {run} {dir} {transcript} {file}", s, "~/backlog.md")
	for _, want := range []string{"'abc123'", "'myrun'", "'/home/example/proj'", "'/home/example/.claude/x.jsonl'"} {
		if !strings.Contains(got, want) {
			t.Fatalf("expandBind(...) = %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "~/backlog.md") {
		t.Fatalf("expandBind(...) = %q, {file} should have been ~-expanded", got)
	}
}

func TestExpandBindEscapesQuotesInValues(t *testing.T) {
	s := session.Session{Details: session.Details{ID: "a'; rm -rf /", Dir: "/tmp"}}
	got := expandBind("echo {id}", s, "")
	want := `'a'\''; rm -rf /'`
	if runtime.GOOS == "windows" {
		want = `'a''; rm -rf /'`
	}
	if got != "echo "+want {
		t.Fatalf("expandBind(...) = %q, want a properly escaped single-quoted id", got)
	}
}

func TestExpandBindEmptyValuesExpandToEmptyQuotes(t *testing.T) {
	got := expandBind("ax tag {id} --run {run}", session.Session{Details: session.Details{ID: "solo"}}, "")
	if strings.Contains(got, "{run}") {
		t.Fatalf("expandBind(...) = %q, left a placeholder unexpanded", got)
	}
	if !strings.Contains(got, "--run ''") {
		t.Fatalf("expandBind(...) = %q, want an empty run to expand to ''", got)
	}
}

func TestFindBindMatchesNormalizedKey(t *testing.T) {
	binds := []config.Bind{{Key: "space", Run: "true"}}
	if _, ok := findBind(binds, " "); !ok {
		t.Fatal("a \"space\" bind should match a literal space keypress")
	}
	if _, ok := findBind(binds, "space"); ok {
		t.Fatal("a \"space\" bind should not match the literal string \"space\"")
	}
}

func TestFindBindNoMatch(t *testing.T) {
	binds := []config.Bind{{Key: "e", Run: "true"}}
	if _, ok := findBind(binds, "z"); ok {
		t.Fatal("no bind is configured for \"z\"")
	}
}
