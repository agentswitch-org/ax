package app

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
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
	s := session.Session{Details: session.Details{ID: "live"}}
	if err := archiveSession(s, false, liveIDs); !errors.Is(err, errArchiveLive) {
		t.Fatalf("archiveSession live without force err = %v, want errArchiveLive", err)
	}
	if meta.Load("live").Archived {
		t.Fatal("live session archived without force")
	}
	if err := archiveSession(s, true, liveIDs); err != nil {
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

func TestPickerArchiveChangesUseMetadataWithoutStoppingLiveSessions(t *testing.T) {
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
		t.Fatalf("live archive: %v", err)
	}
	if !meta.Load(liveID).Archived {
		t.Fatal("live session was not archived by picker callback")
	}
	if !meta.Load(dormantID).Archived {
		t.Fatal("non-live session was not archived by picker callback")
	}
	if m := meta.Load(archivedID); m.Archived || !m.ArchivedAt.IsZero() {
		t.Fatalf("archived session was not restored by picker callback: %+v", m)
	}
}

func TestPickerArchiveNativeOMPAcrossWriters(t *testing.T) {
	home := isolate(t)
	cfg := config.Default()
	loc := mux.Location{Instance: "tern:fixture", SessionID: "s", Session: "Work", WindowID: "w", Window: "Editor"}
	pane := mux.Pane{Location: loc, ID: "block", Locator: "tern:block", Agent: "omp", Cmd: "omp", PID: os.Getpid(), Cwd: home, AgentStatus: "idle"}
	file := filepath.Join(home, "missing.jsonl")
	pane.Start = "omp --session " + file
	rm := &appRestoreTestMux{inv: mux.Inventory{
		Scope: "tern:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, Panes: []mux.Pane{pane},
	}}
	a := App{mux: rm}
	var indexed []session.Session
	svc := service.New(service.Options{
		Mux: rm, LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return indexed },
	})
	pick := func(archived bool) session.Session {
		t.Helper()
		rows, locs, inv, err := adopt.Discover(rm, indexed, cfg.HarnessNames())
		if err != nil || len(rows) != 1 {
			t.Fatalf("discover: %+v, %v", rows, err)
		}
		session.ApplyMetadata(rows)
		row := rows[0]
		if row.Archived != archived || row.ArchivedAt.IsZero() == archived || locs[row.ID] != pane.Locator || inv.LiveSessions[row.ID].Location != loc {
			t.Fatalf("want archived=%v at original Location, got %+v, locators=%v", archived, row, locs)
		}
		return row
	}
	toggle := func(row session.Session) {
		t.Helper()
		if errs := a.applyArchiveChanges(nil, nil, []finder.ArchiveChange{{Session: row, Archived: !row.Archived}}); len(errs) != 0 {
			t.Fatalf("picker archive: %v", errs)
		}
	}
	patch := func(id string, archived bool) {
		t.Helper()
		if err := svc.UpdateMeta(t.Context(), id, service.MetaPatch{Archived: &archived}); err != nil {
			t.Fatalf("UpdateMeta(%s, %v): %v", id, archived, err)
		}
	}
	original := pick(false)
	if !adopt.IsNativeID(original.ID) || original.LivePane != pane.ID || original.File != "" {
		t.Fatalf("expected unlinked native OMP: %+v", original)
	}
	toggle(original)
	reopened := pick(true)
	if snap, err := svc.Snapshot(t.Context(), service.ListOptions{}); err != nil || len(snap.Sessions) != 0 {
		t.Fatalf("service showed picker-archived pane: %+v, %v", snap.Sessions, err)
	}
	toggle(reopened)
	pick(false)
	patch(original.ID, true)
	pick(true)
	a.Unarchive([]string{original.ID})
	pick(false)
	a.Archive([]string{"--force", original.ID})
	pick(true)
	patch(original.ID, false)
	pick(false)
	toggle(original)
	rm.inv.Panes[0].PID = 2147483647
	if next := pick(false); next.ID == original.ID {
		t.Fatal("replacement process inherited pane ID")
	}
	rm.inv.Panes[0] = pane
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("missing transcript was created: %v", err)
	}
}

func TestPickerArchiveDoesNotFollowConversationSwitch(t *testing.T) {
	home := isolate(t)
	if live.ProcessStartedAt(os.Getpid()).IsZero() {
		t.Skip("requires process birth tokens")
	}
	const first = "10000000-0000-4000-8000-000000000031"
	const second = "10000000-0000-4000-8000-000000000032"
	pid := os.Getpid()
	root := axdir.State("omp-tui")
	if err := live.StartOMP(first, pid); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	loc := mux.Location{Instance: "tern:fixture", SessionID: "s", WindowID: "w"}
	rm := &appRestoreTestMux{inv: mux.Inventory{Scope: "tern:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}}}
	route := func(id string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, strconv.Itoa(pid)), []byte(first+"\t"+id), 0600); err != nil {
			t.Fatal(err)
		}
		rm.inv.Panes = []mux.Pane{{Location: loc, ID: "block", Locator: "tern:block", PID: pid, Cwd: home, Agent: "omp", Cmd: "omp", SessionID: id, SessionVerified: true}}
	}
	var indexed []session.Session
	svc := service.New(service.Options{
		Mux: rm, LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return indexed },
	})
	discover := func(archived bool) session.Session {
		t.Helper()
		rows, _, _, err := adopt.Discover(rm, indexed, cfg.HarnessNames())
		if err != nil || len(rows) != 1 || rows[0].Archived != archived {
			t.Fatalf("want archived=%v: %+v, %v", archived, rows, err)
		}
		return rows[0]
	}
	route(first)
	old := discover(false)
	yes, no := true, false
	if err := svc.UpdateMeta(t.Context(), old.ID, service.MetaPatch{Archived: &yes}); err != nil {
		t.Fatal(err)
	}
	discover(true)
	if err := svc.UpdateMeta(t.Context(), first, service.MetaPatch{Archived: &no}); err != nil {
		t.Fatal(err)
	}
	discover(false)
	a := App{mux: rm}
	change := []finder.ArchiveChange{{Session: old, Archived: true}}
	if errs := a.applyArchiveChanges(nil, nil, change); len(errs) != 0 {
		t.Fatal(errs)
	}
	discover(true)
	route(second)
	if fresh := discover(false); fresh.ID != old.ID {
		t.Fatal("fixture must reuse the native pane handle")
	}
	indexed = []session.Session{{Details: session.Details{ID: second, Harness: "omp", Dir: home}, Format: "omp"}}
	if errs := a.applyArchiveChanges(nil, nil, change); len(errs) != 0 {
		t.Fatal(errs)
	}
	if err := svc.UpdateMeta(t.Context(), old.ID, service.MetaPatch{Archived: &yes}); !errors.Is(err, service.ErrNotFound) {
		t.Fatalf("stale pane archive: %v", err)
	}
	if row := discover(false); row.ID != second || row.LivePane != "" || meta.Load(second).Archived || meta.Load(first).Archived {
		t.Fatalf("pane archive followed a saved Session: %+v", row)
	}
}

func TestPickerArchiveReportsMetadataWriteFailure(t *testing.T) {
	home := isolate(t)
	if err := os.WriteFile(filepath.Join(home, "state"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	row := session.Session{Details: session.Details{ID: "saved"}}
	if errs := (App{}).applyArchiveChanges(nil, nil, []finder.ArchiveChange{{Session: row, Archived: true}}); errs[row.ID] == nil {
		t.Fatal("archive reported success with an unwritable state directory")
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
