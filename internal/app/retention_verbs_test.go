package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestArchiveUnarchiveRoundTrip(t *testing.T) {
	home := isolate(t)
	id := "00000000-0000-0000-0000-000000000a01"
	writeClaudeTranscript(t, home, id, "done")

	captureStdout(t, func() { App{}.Archive([]string{id}) })
	if m := meta.Load(id); !m.Archived || m.ArchivedAt.IsZero() {
		t.Fatalf("Archive did not set archived fields: %+v", m)
	}
	captureStdout(t, func() { App{}.Unarchive([]string{id}) })
	if m := meta.Load(id); m.Archived || !m.ArchivedAt.IsZero() {
		t.Fatalf("Unarchive did not clear archived fields: %+v", m)
	}
}

func TestArchiveLiveRequiresForce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	liveIDs := map[string]bool{"live": true}
	if err := archiveSession("live", false, liveIDs); !errors.Is(err, errArchiveLive) {
		t.Fatalf("archiveSession live without force err = %v, want errArchiveLive", err)
	}
	if meta.Load("live").Archived {
		t.Fatal("live session archived without force")
	}
	if err := archiveSession("live", true, liveIDs); err != nil {
		t.Fatal(err)
	}
	if !meta.Load("live").Archived {
		t.Fatal("live session with force was not archived")
	}
}

func TestArchiveBatchResolvesPrefixes(t *testing.T) {
	home := isolate(t)
	ids := []string{"a0000000-0000-4000-8000-000000000001", "b0000000-0000-4000-8000-000000000002"}
	for _, id := range ids {
		writeClaudeTranscript(t, home, id, "done")
	}
	args := []string{ids[0][:8], ids[1][:8]}
	for _, step := range []struct {
		run      func([]string)
		status   string
		archived bool
	}{{App{}.Archive, "archived", true}, {App{}.Archive, "already archived", true}, {App{}.Unarchive, "unarchived", false}} {
		out := captureStdout(t, func() { step.run(args) })
		for _, id := range ids {
			if !strings.Contains(out, step.status+" "+id+"\n") || meta.Load(id).Archived != step.archived {
				t.Fatalf("%s batch: output=%q, metadata=%+v", step.status, out, meta.Load(id))
			}
		}
	}
}

func TestPickerArchiveChangesUseMetadataAndLiveGuard(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	liveID := "picker-live"
	dormantID := "picker-dormant"
	archivedID := "picker-archived"
	writeNativeLive(t, liveID, "cmd")
	if err := meta.Save(archivedID, meta.Meta{Archived: true, ArchivedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	errs := App{}.applyArchiveChanges(nil, nil, []finder.ArchiveChange{
		{Session: session.Session{Details: session.Details{ID: liveID}}, Archived: true},
		{Session: session.Session{Details: session.Details{ID: dormantID}}, Archived: true},
		{Session: session.Session{Details: session.Details{ID: archivedID, Archived: true}}, Archived: false},
	})
	if err := errs[liveID]; err != nil {
		t.Fatalf("live archive err = %v, want nil (picker already confirmed)", err)
	}
	if !meta.Load(liveID).Archived {
		t.Fatal("live session was not archived by picker callback despite confirm")
	}
	if !meta.Load(dormantID).Archived {
		t.Fatal("non-live session was not archived by picker callback")
	}
	if m := meta.Load(archivedID); m.Archived || !m.ArchivedAt.IsZero() {
		t.Fatalf("archived session was not restored by picker callback: %+v", m)
	}
}

func TestArchiveCLISupportsLiveNativePaneWithForce(t *testing.T) {
	isolate(t)
	loc := mux.Location{Instance: "herdr-app", SessionID: "s1", Session: "AgentSwitch", WindowID: "t76", Window: "ax:ax·pi"}
	rm := &appRestoreTestMux{
		inv: mux.Inventory{
			Scope:   "herdr-app:default",
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:   []mux.Pane{{Location: loc, ID: "t76", Window: "t76", Locator: "herdr-app:t76", Agent: "pi", Cwd: t.TempDir()}},
		},
	}
	cfg := config.Default()
	rows, _, _, err := adopt.Discover(rm, nil, cfg.HarnessNames())
	if err != nil || len(rows) != 1 {
		t.Fatalf("Discover = %+v, err=%v", rows, err)
	}
	nativeID := rows[0].ID

	code := 0
	origExit := exitFn
	t.Cleanup(func() { exitFn = origExit })
	exitFn = func(c int) { code = c }

	App{mux: rm}.Archive([]string{nativeID})
	if code == 0 || meta.Load(nativeID).Archived {
		t.Fatalf("expected live native pane archive without --force to fail, code=%d", code)
	}
	code = 0
	App{mux: rm}.Archive([]string{"--force", nativeID})
	if code != 0 || !meta.Load(nativeID).Archived {
		t.Fatalf("expected live native pane archive with --force to succeed, code=%d archived=%v", code, meta.Load(nativeID).Archived)
	}
	App{mux: rm}.Unarchive([]string{nativeID})
	if code != 0 || meta.Load(nativeID).Archived {
		t.Fatalf("expected native pane unarchive to succeed, code=%d archived=%v", code, meta.Load(nativeID).Archived)
	}
}
