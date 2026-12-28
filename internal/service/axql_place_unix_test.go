//go:build darwin || linux

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/creack/pty"
	"github.com/google/uuid"
)

type piPlaceFixtureMux struct {
	*fakeMux
	t             *testing.T
	mu            sync.Mutex
	nextSess      int
	nextWin       int
	placedTargets []mux.Location
	placeCount    int
	renameOnPlace string
}

func (m *piPlaceFixtureMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextSess++
	sessID := fmt.Sprintf("$%d", 10+m.nextSess)
	loc := mux.Location{Instance: "tmux:fixture", SessionID: sessID, Session: name}
	winLoc := loc
	winLoc.WindowID = fmt.Sprintf("@%d", 10+m.nextSess)
	winLoc.Window = "shell"
	m.fakeMux.mu.Lock()
	if m.fakeMux.inv.Windows == nil {
		m.fakeMux.inv.Windows = map[string]mux.LocationRecord{}
	}
	m.fakeMux.inv.Windows[winLoc.Key()] = mux.LocationRecord{Location: winLoc}
	m.fakeMux.mu.Unlock()
	return loc, nil
}

func (m *piPlaceFixtureMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func (m *piPlaceFixtureMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.mu.Lock()
	m.placeCount++
	m.nextWin++
	winNum := 20 + m.nextWin
	renameTo := m.renameOnPlace
	m.mu.Unlock()

	cmd := exec.Command("/bin/sh", "-c", req.Command)
	cmd.Dir = req.Dir
	f, err := pty.Start(cmd)
	if err != nil {
		return mux.Location{}, "", err
	}
	go io.Copy(io.Discard, f)
	m.t.Cleanup(func() {
		f.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	sessName := dst.Session
	if renameTo != "" {
		sessName = renameTo
	}
	loc := mux.Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   sessName,
		WindowID:  fmt.Sprintf("@%d", winNum),
		Window:    req.Title,
	}
	paneID := fmt.Sprintf("%%%d", winNum)

	m.fakeMux.mu.Lock()
	if m.fakeMux.inv.Windows == nil {
		m.fakeMux.inv.Windows = map[string]mux.LocationRecord{}
	}
	if renameTo != "" {
		for k, rec := range m.fakeMux.inv.Windows {
			if rec.ParentKey() == dst.ParentKey() {
				rec.Session = renameTo
				m.fakeMux.inv.Windows[k] = rec
			}
		}
	}
	m.fakeMux.inv.Windows[loc.Key()] = mux.LocationRecord{Location: loc}
	m.fakeMux.inv.Panes = append(m.fakeMux.inv.Panes, mux.Pane{
		ID:       paneID,
		Locator:  fmt.Sprintf("%s:%d.0", sessName, winNum),
		Tag:      req.Agent,
		Cmd:      "ax",
		PID:      cmd.Process.Pid,
		Location: loc,
	})
	m.fakeMux.mu.Unlock()

	m.mu.Lock()
	m.placedTargets = append(m.placedTargets, loc)
	m.mu.Unlock()
	return loc, paneID, nil
}

// Inventory mirrors managedInventory/bindViewers: a pane exposes no verified
// Session until the broker reports its attached viewer client PID.
func (m *piPlaceFixtureMux) Inventory() (mux.Inventory, error) {
	inv, err := m.fakeMux.Inventory()
	if err != nil {
		return inv, err
	}
	runs := broker.List()
	inv.Panes = slices.Clone(inv.Panes)
	inv.LiveSessions = map[string]mux.Pane{}
	for i := range inv.Panes {
		p := &inv.Panes[i]
		p.Managed, p.SessionVerified, p.SessionID, p.Agent = false, false, "", ""
		for _, run := range runs {
			if slices.Contains(run.Clients, p.PID) {
				p.Managed, p.SessionVerified, p.SessionID, p.Agent = true, true, run.ID, run.Harness
				inv.LiveSessions[run.ID] = *p
				break
			}
		}
	}
	return inv, nil
}

func writeFakePiHarnessWithFailingID(t *testing.T, root, failID string) config.Config {
	t.Helper()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--no-extensions" ]; then
  echo "  --tui-mode <mode>"
  exit 0
fi
if [ "$AX_SESSION_ID" = %q ]; then
  exit 0
fi
dir="$XDG_STATE_HOME/ax/pi-tui"
mkdir -p "$dir"
printf '%%s\t%%s' "$AX_SESSION_ID" "$AX_SESSION_ID" > "$dir/$$.tmp"
mv "$dir/$$.tmp" "$dir/$$"
stty raw -echo 2>/dev/null || true
exec /bin/cat >> "$HOME/input"
`, failID)
	if err := os.WriteFile(filepath.Join(root, "pi"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "tmux", nil
	return cfg
}

func TestAXQLPlaceOldestArchivedPiSessionsVerifiedResurrection(t *testing.T) {
	_, root := managedFixture(t)
	cfg := writeFakePiHarnessWithFailingID(t, root, "")
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	ids := []string{
		"10000000-0000-4000-8000-000000000002", // tie-b (oldest, t0)
		"10000000-0000-4000-8000-000000000001", // tie-a (oldest, t0 -> sorts first by deterministic ID)
		"10000000-0000-4000-8000-000000000003", // 3rd oldest
		"10000000-0000-4000-8000-000000000004", // 4th oldest
		"10000000-0000-4000-8000-000000000005", // 5th oldest
		"10000000-0000-4000-8000-000000000006", // 6th (excluded by LIMIT 5)
		"10000000-0000-4000-8000-000000000007", // NULL created_timestamp (NULLS LAST -> excluded)
	}
	createdAt := []time.Time{
		base.Add(-10 * time.Hour),
		base.Add(-10 * time.Hour),
		base.Add(-9 * time.Hour),
		base.Add(-8 * time.Hour),
		base.Add(-7 * time.Hour),
		base.Add(-6 * time.Hour),
		{},
	}

	var rows []session.Session
	files := make(map[string]string, len(ids))
	for i, id := range ids {
		p := filepath.Join(root, "sessions", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`+"\n", id, root)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		files[id] = p
		if err := meta.SetArchived(id, true, ""); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, session.Session{
			Details: session.Details{ID: id, Harness: "pi", Dir: root, Archived: true, Name: fmt.Sprintf("pi-%d", i+1)},
			Format:  "pi",
			File:    p,
			Created: createdAt[i],
		})
	}

	m := &piPlaceFixtureMux{
		fakeMux: &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Complete: true}},
		t:       t,
	}
	svc := New(Options{
		Mux:        m,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			out := slices.Clone(rows)
			for i := range out {
				out[i].Archived = meta.Load(out[i].ID).Archived
			}
			return out
		},
	})

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	// Step 1: CREATE LOCATION 'axql_test';
	cPrev, err := svc.AXQL(ctx, AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: true}, true)
	if err != nil || !cPrev.RequiresConfirm || cPrev.Confirm == "" {
		t.Fatalf("CREATE preview failed: resp=%+v err=%v", cPrev, err)
	}
	cApp, err := svc.AXQL(ctx, AXQLRequest{Query: "CREATE LOCATION 'axql_test';", Confirm: cPrev.Confirm, AllowCallerMux: true}, true)
	if err != nil || cApp.Applied != 1 || cApp.Destination != "axql_test" {
		t.Fatalf("CREATE confirm failed: resp=%+v err=%v", cApp, err)
	}

	// Step 2: UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;
	const placeQ = "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;"
	wantOrder := []string{ids[1], ids[0], ids[2], ids[3], ids[4]}

	pPrev, err := svc.AXQL(ctx, AXQLRequest{Query: placeQ}, true)
	if err != nil {
		t.Fatalf("place preview failed: %v", err)
	}
	if pPrev.Action != "place" || pPrev.Destination != "axql_test" || pPrev.WillResume != 5 || pPrev.WillUnarchive != 5 ||
		pPrev.Applied != 0 || !pPrev.RequiresConfirm || pPrev.Confirm == "" || !slices.Equal(pPrev.Keys, wantOrder) {
		t.Fatalf("unexpected place preview: %+v", pPrev)
	}
	for i, row := range pPrev.Rows {
		if row[0] != wantOrder[i] || row[2] != "resume+unarchive" {
			t.Fatalf("preview row[%d] = %v, want id=%s action=resume+unarchive", i, row, wantOrder[i])
		}
	}
	// Nothing launched and nothing unarchived on preview!
	if m.placeCount != 0 {
		t.Fatalf("preview launched %d sessions, want 0", m.placeCount)
	}
	for _, id := range wantOrder {
		if !meta.Load(id).Archived {
			t.Fatalf("preview unarchived %s", id)
		}
	}

	// Confirm placement: resumes all 5 into distinct child Targets, verifies Pi routes, and unarchives.
	pApp, err := svc.AXQL(ctx, AXQLRequest{Query: placeQ, Confirm: pPrev.Confirm}, true)
	if err != nil {
		t.Fatalf("place confirm failed: %v", err)
	}
	if pApp.Applied != 5 || !slices.Equal(pApp.Keys, wantOrder) || m.placeCount != 5 {
		t.Fatalf("unexpected place receipt: applied=%d keys=%v placeCount=%d", pApp.Applied, pApp.Keys, m.placeCount)
	}
	seenWin := map[string]bool{}
	for i, id := range wantOrder {
		if meta.Load(id).Archived {
			t.Fatalf("session %s remained archived after verified placement", id)
		}
		if info, ok := broker.Lookup(id); !ok || info.RunID == "" || !managedRouteReady(info) {
			t.Fatalf("session %s does not have verified live Pi supervisor: ok=%v info=%+v", id, ok, info)
		}
		if _, err := os.Stat(files[id]); err != nil {
			t.Fatalf("session %s transcript missing: %v", id, err)
		}
		if pApp.Rows[i][2] != "resumed+unarchived" {
			t.Fatalf("receipt row[%d] action = %v, want resumed+unarchived", i, pApp.Rows[i][2])
		}
		winKey := m.placedTargets[i].Key()
		if !m.placedTargets[i].IsTarget() || m.placedTargets[i].Session != "axql_test" || seenWin[winKey] {
			t.Fatalf("session %s did not get distinct concrete Location in axql_test: %+v", id, m.placedTargets[i])
		}
		seenWin[winKey] = true
	}
	// 6th and NULL-timestamp sessions remained untouched and archived.
	for _, untouched := range []string{ids[5], ids[6]} {
		if !meta.Load(untouched).Archived {
			t.Fatalf("untouched session %s was modified", untouched)
		}
	}

	// Replay must abort with ErrAXQLStaleConfirm and zero extra placements.
	if _, err := svc.AXQL(ctx, AXQLRequest{Query: placeQ, Confirm: pPrev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) || m.placeCount != 5 {
		t.Fatalf("replay failed to abort cleanly: err=%v placeCount=%d", err, m.placeCount)
	}
}

func TestAXQLPlacePiImmediateExitDoesNotUnarchiveAndReportsPartial(t *testing.T) {
	_, root := managedFixture(t)
	goodID := "20000000-0000-4000-8000-000000000001"
	failID := "20000000-0000-4000-8000-000000000002"
	cfg := writeFakePiHarnessWithFailingID(t, root, failID)
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	var rows []session.Session
	for i, id := range []string{goodID, failID} {
		p := filepath.Join(root, "sessions", id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`+"\n", id, root)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := meta.SetArchived(id, true, ""); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, session.Session{
			Details: session.Details{ID: id, Harness: "pi", Dir: root, Archived: true},
			Format:  "pi",
			File:    p,
			Created: base.Add(time.Duration(-10+i) * time.Hour),
		})
	}

	destWin := mux.Location{Instance: "tmux:fixture", SessionID: "$1", Session: "axql_test", WindowID: "@1", Window: "sh"}
	m := &piPlaceFixtureMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:fixture",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{destWin.Key(): {Location: destWin}},
			},
		},
		t: t,
	}
	svc := New(Options{
		Mux:        m,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			out := slices.Clone(rows)
			for i := range out {
				out[i].Archived = meta.Load(out[i].ID).Archived
			}
			return out
		},
	})

	const q = "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 2;"
	prev, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true)
	if err != nil || prev.Confirm == "" {
		t.Fatalf("preview failed: %+v %v", prev, err)
	}

	// failID exits immediately without confirming its Pi route, so placement
	// must report ErrAXQLPartial (Applied=1, Failed=[failID]) and keep failID archived.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err = svc.AXQL(ctx, AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
	ae, ok := AsAXQLError(err)
	if !errors.Is(err, ErrAXQLPartial) || !ok || ae.Applied != 1 || !slices.Equal(ae.Failed, []string{failID}) {
		t.Fatalf("expected ErrAXQLPartial with Applied=1 Failed=[%s], got err=%v ae=%+v", failID, err, ae)
	}
	if meta.Load(goodID).Archived {
		t.Fatalf("verified resumed session %s should have been unarchived", goodID)
	}
	if !meta.Load(failID).Archived {
		t.Fatalf("immediately-exited Pi session %s MUST stay archived", failID)
	}
}

func TestAXQLPlaceLiveManagedPreferOnlyAndRenamePostcheck(t *testing.T) {
	_, root := managedFixture(t)
	cfg := writeFakePiHarnessWithFailingID(t, root, "")
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	id := uuid.NewString()
	key := uuid.NewString()
	cancelExpect, err := broker.ExpectLaunch(id, key)
	if err != nil {
		t.Fatal(err)
	}
	defer cancelExpect()
	info, err := broker.Start(t.Context(), broker.Spec{
		ID: id, LaunchKey: key, Harness: "pi", Format: "pi", Dir: root, Env: os.Environ(),
		Argv: []string{"/bin/sh", "-c", "exec /bin/cat"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Stop(context.Background(), id, info.RunID)

	viewer := exec.CommandContext(t.Context(), os.Args[0], "__ax_view", id, info.RunID)
	tty, err := pty.Start(viewer)
	if err != nil {
		t.Fatal(err)
	}
	go io.Copy(io.Discard, tty)
	defer func() {
		tty.Close()
		_ = viewer.Process.Kill()
		_ = viewer.Wait()
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if cur, ok := broker.Lookup(id); ok && slices.Contains(cur.Clients, viewer.Process.Pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("viewer did not attach")
		}
		time.Sleep(20 * time.Millisecond)
	}

	destWin1 := mux.Location{Instance: "tmux:fixture", SessionID: "$2", Session: "axql_test", WindowID: "@2", Window: "v1"}
	destWin2 := mux.Location{Instance: "tmux:fixture", SessionID: "$2", Session: "axql_test", WindowID: "@3", Window: "v2"}
	otherWin := mux.Location{Instance: "tmux:fixture", SessionID: "$1", Session: "work", WindowID: "@1", Window: "v0"}

	m := &piPlaceFixtureMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:fixture",
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					destWin1.Key(): {Location: destWin1},
					otherWin.Key(): {Location: otherWin},
				},
				Panes: []mux.Pane{{ID: "%1", Locator: "work:1.0", Tag: id, Cmd: "ax", PID: viewer.Process.Pid, Location: otherWin}},
			},
		},
		t: t,
	}
	svc := New(Options{
		Mux:        m,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			cur, _ := broker.Lookup(id)
			return []session.Session{{
				Details:      session.Details{ID: id, Harness: "pi", Dir: root},
				Format:       "pi",
				Managed:      true,
				ManagedRunID: cur.RunID,
				ManagedRun:   &cur,
			}}
		},
	})

	q := fmt.Sprintf("UPDATE sessions SET location = 'axql_test' WHERE id = '%s'", id)

	// 0 attached concrete targets in axql_test -> rejected (never moves managed clients).
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true); !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "never moves managed clients") {
		t.Fatalf("expected 0-attached rejection, got %v", err)
	}

	// 2 attached concrete targets in axql_test -> rejected as ambiguous.
	m.fakeMux.inv.Windows[destWin2.Key()] = mux.LocationRecord{Location: destWin2}
	m.fakeMux.inv.Panes = []mux.Pane{
		{ID: "%2", Locator: "axql_test:2.0", Tag: id, Cmd: "ax", PID: viewer.Process.Pid, Location: destWin1},
		{ID: "%3", Locator: "axql_test:3.0", Tag: id, Cmd: "ax", PID: viewer.Process.Pid, Location: destWin2},
	}
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true); !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "multiple attached") {
		t.Fatalf("expected 2-attached ambiguity rejection, got %v", err)
	}

	// 1 attached concrete target in axql_test -> prefer_target with ZERO PlaceAgent calls.
	delete(m.fakeMux.inv.Windows, destWin2.Key())
	m.fakeMux.inv.Panes = []mux.Pane{
		{ID: "%2", Locator: "axql_test:2.0", Tag: id, Cmd: "ax", PID: viewer.Process.Pid, Location: destWin1},
	}
	prev, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true)
	if err != nil || prev.WillPrefer != 1 || prev.Confirm == "" || prev.Rows[0][2] != "prefer_target" {
		t.Fatalf("unexpected prefer_target preview: %+v err=%v", prev, err)
	}
	app, err := svc.AXQL(t.Context(), AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
	if err != nil || app.Applied != 1 || app.Rows[0][2] != "preferred_target" || m.placeCount != 0 {
		t.Fatalf("unexpected prefer_target receipt: %+v err=%v placeCount=%d", app, err, m.placeCount)
	}

	// Re-preview now reports already_preferred with no pending changes.
	already, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true)
	if err != nil || already.AlreadyPlaced != 1 || already.RequiresConfirm || already.Rows[0][2] != "already_preferred" {
		t.Fatalf("expected already_preferred preview: %+v err=%v", already, err)
	}

	// Destination rename during placement must fail postcheck and NOT unarchive.
	renameID := "30000000-0000-4000-8000-000000000001"
	renameFile := filepath.Join(root, "sessions", renameID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(renameFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renameFile, []byte(fmt.Sprintf(`{"type":"session","version":3,"id":%q,"cwd":%q}`+"\n", renameID, root)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := meta.SetArchived(renameID, true, ""); err != nil {
		t.Fatal(err)
	}
	renameMux := &piPlaceFixtureMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:fixture",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{destWin1.Key(): {Location: destWin1}},
			},
		},
		t:             t,
		renameOnPlace: "renamed_elsewhere",
	}
	renameSvc := New(Options{
		Mux:        renameMux,
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: renameID, Harness: "pi", Dir: root, Archived: meta.Load(renameID).Archived},
				Format:  "pi",
				File:    renameFile,
				Created: base.Add(-1 * time.Hour),
			}}
		},
	})
	renameQ := fmt.Sprintf("UPDATE sessions SET location = 'axql_test' WHERE id = '%s'", renameID)
	rPrev, err := renameSvc.AXQL(t.Context(), AXQLRequest{Query: renameQ}, true)
	if err != nil || rPrev.Confirm == "" {
		t.Fatalf("rename preview failed: %+v %v", rPrev, err)
	}
	_, err = renameSvc.AXQL(t.Context(), AXQLRequest{Query: renameQ, Confirm: rPrev.Confirm}, true)
	if ae, ok := AsAXQLError(err); !errors.Is(err, ErrAXQLPartial) || !ok || ae.Applied != 0 || !slices.Equal(ae.Failed, []string{renameID}) {
		t.Fatalf("expected rename postcheck failure (Applied=0 Failed=[%s]), got err=%v ae=%+v", renameID, err, ae)
	}
	if !meta.Load(renameID).Archived {
		t.Fatalf("session %s MUST stay archived when destination was renamed during placement", renameID)
	}
}
