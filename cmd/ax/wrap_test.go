package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func TestShellHistoryScope(t *testing.T) {
	cwd := t.TempDir()
	row := session.Session{Details: session.Details{ID: "abcd-123", Harness: "pi", Dir: cwd}, File: filepath.Join(cwd, "a b.jsonl")}
	other := row
	other.ID, other.Dir = "abcd-456", filepath.Join(cwd, "other")
	other.File = filepath.Join(other.Dir, "other.jsonl")
	rows := []session.Session{other, row}
	for _, key := range []string{"", row.ID, "abcd-1", "a b.jsonl", row.File} {
		r := harness.ShellRoute{Selector: key, Continue: key == "", Prefix: key != ""}
		if id, err := shellSession("pi", r, cwd, rows); err != nil || id != row.ID {
			t.Errorf("%q: got %q, %v", key, id, err)
		}
	}
	for _, key := range []string{"missing", "abcd", "peer/abcd-123", "other/a b.jsonl"} {
		if id, err := shellSession("pi", harness.ShellRoute{Selector: key, Prefix: true}, cwd, rows); err == nil {
			t.Errorf("%q incorrectly selected %q", key, id)
		}
	}
	rows[0].Dir = cwd
	if id, err := shellSession("pi", harness.ShellRoute{Continue: true}, cwd, rows); err == nil {
		t.Errorf("ambiguous continue selected %q", id)
	}
	rows[0].ID, rows[0].Harness = row.ID, "omp"
	for _, name := range []string{"pi", "omp", "claude"} {
		if id, err := shellSession(name, harness.ShellRoute{Selector: row.ID}, cwd, rows); err == nil {
			t.Errorf("%s selected shared ID %q", name, id)
		}
	}
}

func TestShellAttachArguments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", home)
	path := filepath.Join(home, "saved.jsonl")
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"type":"session","version":3,"id":"abcd-123","cwd":%q}`+"\n", home)), 0600); err != nil {
		t.Fatal(err)
	}
	h, _ := harness.LookupConfig(config.Default().Harnesses, "omp")
	h.Stores = []config.Store{{Glob: path}}
	h.Args = "--auto-approve"
	cfg := config.Config{Harnesses: []config.Harness{h}}
	for _, extra := range [][]string{nil, {"--model", "two words", "", "a'b", "$(literal)\n--yolo", "--", "--host"}} {
		r := harness.ShellRoute{Format: "omp", Selector: path, Args: extra}
		args, err := wrappedArgs(cfg, "omp", r)
		if err != nil || len(args) != 4 || !slices.Equal(args[:3], []string{"attach", "abcd-123", "--args"}) {
			t.Fatalf("attach: %q, %v", args, err)
		}
		got, err := shell.SplitPosix(args[3])
		if err != nil || !slices.Equal(got, extra) {
			t.Fatalf("resume argv = %q, %v; want %q", got, err, extra)
		}
	}
}
