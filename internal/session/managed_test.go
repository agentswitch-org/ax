package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
)

func TestManagedIndexBeforeSaveThroughSwitchAndExit(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	h := config.Harness{Name: "work", Format: "claude", Glob: config.StringList{filepath.Join(root, "*.jsonl")}, IDRe: `/(?P<id>[^/]+)\.jsonl$`}
	cfg := config.Config{Harnesses: []config.Harness{h}}
	start := time.Now().UTC()
	run := broker.Info{ID: "first", LaunchID: "launch", RunID: "private-generation", Harness: h.Name, Format: h.Format, Dir: root, PID: 42, Started: start}
	read := func() []Session { return index(cfg, func() []broker.Info { return []broker.Info{run} }) }
	if err := meta.Save(run.ID, meta.Meta{Name: "review", Archived: true, ArchivedAt: start}); err != nil {
		t.Fatal(err)
	}
	if err := meta.SaveOpened(run.ID, start); err != nil {
		t.Fatal(err)
	}
	rows := read()
	if len(rows) != 1 || !rows[0].Managed || rows[0].ManagedRunID != run.RunID || rows[0].ID != run.ID || rows[0].Name != "review" || !rows[0].Archived || !rows[0].LastOpened.Equal(start) || rows[0].LivePane != "" || !rows[0].Last.IsZero() {
		t.Fatalf("unsaved run: %+v", rows)
	}
	if raw, err := json.Marshal(rows); err != nil || strings.Contains(string(raw), run.RunID) {
		t.Fatalf("local owner leaked: %s, %v", raw, err)
	}
	if rows := IndexSaved(cfg); len(rows) != 0 {
		t.Fatalf("unsaved Session became exportable: %+v", rows)
	}
	file := filepath.Join(root, "first.jsonl")
	if err := os.WriteFile(file, []byte(`{"type":"user","sessionId":"first","timestamp":"2026-01-02T00:00:00Z","message":{"role":"user","content":"saved turn"}}`+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	rows = read()
	if len(rows) != 1 || !rows[0].Managed || rows[0].File != file || rows[0].Title != "saved turn" || !rows[0].Archived || rows[0].Last.Year() != 2026 {
		t.Fatalf("first save: %+v", rows)
	}
	run.ID = "next"
	rows = read()
	old, current := findByID(rows, "first"), findByID(rows, "next")
	if len(rows) != 2 || old == nil || current == nil || old.Managed || old.ManagedRun != nil || !old.Archived || !current.Managed || current.Archived || current.File != "" || current.Name != "" || !current.LastOpened.IsZero() {
		t.Fatalf("/new mixed identities: %+v", rows)
	}
	if got := RefreshManaged(rows); len(got) != 1 || got[0].ID != "first" || got[0].ManagedRunID != "" || !got[0].Archived {
		t.Fatalf("stopped run survived refresh: %+v", got)
	}
}

func TestManagedIndexAliasesAndRemoteIsolation(t *testing.T) {
	run := broker.Info{ID: "same", Harness: "custom", RunID: "local"}
	saved := Session{Details: Details{ID: run.ID, Harness: run.Harness}, File: "saved"}
	other := saved
	other.Harness = "alias"
	remote := saved
	remote.Host, remote.Managed, remote.ManagedRunID = "peer", true, "remote"
	rows := mergeManaged([]Session{other, remote, saved}, []broker.Info{run})
	if len(rows) != 2 || rows[0].ManagedRunID != "remote" || rows[0].ManagedRun != nil || rows[1].Harness != "custom" || rows[1].File != "saved" || rows[1].ManagedRunID != "local" {
		t.Fatalf("alias or peer collision: %+v", rows)
	}
	if got := mergeManaged([]Session{saved}, []broker.Info{run, run}); len(got) != 1 || got[0].Managed {
		t.Fatalf("ambiguous owner accepted: %+v", got)
	}
}
