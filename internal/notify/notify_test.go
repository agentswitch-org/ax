package notify

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func waitFor(t *testing.T, path string) string {
	t.Helper()
	for i := 0; i < 1000; i++ {
		if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
			return string(data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("notify command never wrote %s", path)
	return ""
}

func writeTmpl(path string, placeholders ...string) string {
	if runtime.GOOS == "windows" {
		return "(" + strings.Join(placeholders, " + '|' + ") + ") | Set-Content -NoNewline -Path '" + path + "'"
	}
	return "printf '" + strings.TrimSuffix(strings.Repeat("%s|", len(placeholders)), "|") + "' " +
		strings.Join(placeholders, " ") + " > " + path
}

func writeLiteral(path, text string) string {
	if runtime.GOOS == "windows" {
		return "Set-Content -NoNewline -Path '" + path + "' -Value '" + text + "'"
	}
	return "printf '" + text + "' > " + path
}

func touchTmpl(path string) string {
	if runtime.GOOS == "windows" {
		return "New-Item -ItemType File -Path '" + path + "'"
	}
	return "touch " + path
}

func TestFireRunsCommand(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	Fire(Config{Attention: writeTmpl(out, "{state}", "{name}", "{run}")}, Event{
		State: NeedsYou, Name: "worker", Group: "blog",
	})
	if got := waitFor(t, out); got != "needs-you|worker|blog" {
		t.Fatalf("filled command wrong: %q", got)
	}
}

func TestFireGroupIsDeprecatedAliasForRun(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	Fire(Config{Attention: writeTmpl(out, "{run}", "{group}")}, Event{
		State: NeedsYou, Group: "blog",
	})
	if got := waitFor(t, out); got != "blog|blog" {
		t.Fatalf("{run} and {group} did not carry the same value: %q", got)
	}
}

func TestFireDoesNotInjectSummary(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	pwned := filepath.Join(dir, "pwned")
	Fire(Config{Attention: writeTmpl(out, "{summary}")}, Event{
		State:   NeedsYou,
		Summary: "$(touch " + pwned + ")`touch " + pwned + "`",
	})
	got := waitFor(t, out)
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("summary payload executed: the pwned file was created")
	}
	if got != "$(touch "+pwned+")`touch "+pwned+"`" {
		t.Fatalf("summary not passed literally: %q", got)
	}
}

func TestFireEmptyIsNoop(t *testing.T) {
	Fire(Config{}, Event{State: NeedsYou})
	Fire(Config{}, Event{State: DoneReview})
}

func TestFireRunSuccessFromTable(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	cfg := Config{Events: map[string]string{
		RunSuccess: writeTmpl(out, "{event}", "{name}"),
	}}
	Fire(cfg, Event{State: RunSuccess, Name: "root"})
	if got := waitFor(t, out); got != "run-success|root" {
		t.Fatalf("table form wrong: %q", got)
	}
}

func TestFireStringFormDoesNotFireRunSuccess(t *testing.T) {
	dir := t.TempDir()
	pwned := filepath.Join(dir, "pwned")
	Fire(Config{Attention: touchTmpl(pwned)}, Event{State: RunSuccess})

	wait := 60 * time.Millisecond
	if runtime.GOOS == "windows" {
		wait = 2 * time.Second
	}
	time.Sleep(wait)
	if _, err := os.Stat(pwned); err == nil {
		t.Fatal("string-form shorthand fired for run-success; it should only fire for attention states")
	}
}

func TestFireStringFormBackCompat(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	Fire(Config{Attention: writeLiteral(out, "ok")}, Event{State: NeedsYou})
	if got := waitFor(t, out); got != "ok" {
		t.Fatalf("string-form back-compat failed: %q", got)
	}
}

func TestFireEventAndStatePlaceholdersMatch(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "out")
	Fire(Config{Events: map[string]string{
		DoneReview: writeTmpl(out, "{state}", "{event}"),
	}}, Event{State: DoneReview})
	if got := waitFor(t, out); got != "done-review|done-review" {
		t.Fatalf("{state} and {event} differ: %q", got)
	}
}
