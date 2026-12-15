package finder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestBuildMetaInvalidLiveRecordNotWorking(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "old-claude"
	tf := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(tf, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(tf, now, now); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteHook(id, "working"); err != nil {
		t.Fatal(err)
	}
	writeInvalidLiveRecordForTest(t, id, now)

	s := session.Session{Details: session.Details{ID: id}, File: tf}
	m := BuildMeta([]session.Session{s}, nil, nil)[id]
	if m.State == state.Live {
		t.Fatalf("invalid live record produced live RowMeta: %+v", m)
	}
	if m.Activity == state.Working {
		t.Fatalf("invalid live record produced working RowMeta: %+v", m)
	}
	p := &picker{scope: scopeWorking}
	if p.inScope(s, m) {
		t.Fatalf("invalid live record passed working scope: %+v", m)
	}
}

func TestBuildMetaDeadFreshHeartbeatDoesNotRenderWorking(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "dead-done"
	deadPID := 99999999
	rec := fmt.Sprintf("%d\t%d\tax run --dangerously-skip-permissions", time.Now().Unix(), deadPID)
	if err := os.WriteFile(filepath.Join(axdir.State("live"), id), []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := state.WriteHook(id, "done"); err != nil {
		t.Fatal(err)
	}

	meta := BuildMeta([]session.Session{{Details: session.Details{ID: id, Parent: "coord"}}}, nil, nil)
	m := meta[id]
	if m.State == state.Live || m.Activity == state.Working || m.DisplayPhase == state.DisplayLiveWorking {
		t.Fatalf("dead fresh heartbeat rendered live/working: %+v", m)
	}
	if m.Lifecycle != state.LifecycleConcluded || m.DisplayPhase != state.DisplayConcluded {
		t.Fatalf("dead concluded heartbeat phase = lifecycle %q display %q, want concluded", m.Lifecycle, m.DisplayPhase)
	}
}

func TestBuildMetaKeepsHostRuntimeSeparate(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := "same-native-id"
	if err := state.WriteHook(id, "done"); err != nil {
		t.Fatal(err)
	}
	local := session.Session{Details: session.Details{ID: id, Dir: t.TempDir()}}
	remote := session.Session{Details: session.Details{ID: id, Dir: "/remote/project"}, Host: "box01"}
	unknown := remote
	unknown.Host = "box02"
	runtime := state.Runtime{State: state.Live, Activity: state.Working, DirExists: true}
	for _, sessions := range [][]session.Session{{local, remote, unknown}, {unknown, remote, local}} {
		meta := BuildMeta(sessions, map[string]string{session.Key(unknown): "%3"}, map[string]state.Runtime{session.Key(remote): runtime})
		if m := meta[id]; !m.Done || !m.DirExists || m.DirGone {
			t.Errorf("local state overwritten by remote ID: %+v", m)
		}
		if m := meta[session.Key(remote)]; m.Runtime != runtime || m.DirGone {
			t.Errorf("remote runtime changed locally: %+v", m)
		}
		if m := meta[session.Key(unknown)]; m.Runtime != (state.Runtime{}) || m.DirGone {
			t.Errorf("unknown remote runtime inferred locally: %+v", m)
		}
	}
}

func TestBuildMetaNativePaneMatchesRuntime(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []session.Session{{Details: session.Details{ID: "blocked-pane", Dir: t.TempDir()}}}
	locators := map[string]string{"blocked-pane": "%1"}
	if err := state.WriteHook("blocked-pane", "blocked"); err != nil {
		t.Fatal(err)
	}
	runtime := state.ComputeAll(sessions, locators)["blocked-pane"]
	m := BuildMeta(sessions, locators, nil)["blocked-pane"]
	if runtime.State != state.Live || runtime.Waiting != "input" || m.Runtime != runtime || m.Detached {
		t.Fatalf("native pane runtime = %+v; picker = %+v", runtime, m)
	}
}

func TestGrokStaleNotificationAndLiveReindex(t *testing.T) {
	p := mousePicker(t, "stacked")
	p.Config.Columns = []string{"status", "activity", "spin"}
	p.openStamp = time.Now().Add(-time.Hour).Unix()
	id := "fixture"
	dir := filepath.Join(t.TempDir(), id)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	at := time.Now().Add(-2 * time.Minute)
	emit := func(kind string, stamp time.Time) {
		t.Helper()
		if _, err := fmt.Fprintf(f, `{"type":%q,"ts":%q,"tool_name":"Read"}`+"\n", kind, stamp.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	s := session.Session{Details: session.Details{ID: id, Harness: "grok", Last: at}, File: filepath.Join(dir, "updates.jsonl"), TurnState: "stop", TurnAt: at}
	loc := mux.Location{SessionID: "s", WindowID: "w"}
	pane := mux.Pane{ID: "%1", Location: loc}
	check := func(want, icon string) {
		t.Helper()
		rows := []session.Session{s}
		inv := &mux.Inventory{Scope: "tmux:fixture", Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}}, LiveSessions: map[string]mux.Pane{id: pane}}
		meta := BuildMeta(rows, map[string]string{id: "%1"}, nil, inv)
		p.applyReindex(HostUpdate{Sessions: rows, Meta: meta, Inventory: inv, Config: p.Config})
		p.chooseLocation(locationRow{Location: loc})
		footer := want
		if want == "needs you" {
			footer = "needs input"
		}
		line := p.rowLine(p.cursor, 100)
		if got := view.StripANSI(view.FooterState(meta[id], -1)); got != footer || p.columnFilterTextFor(0, 0) != want || p.columnFilterTextFor(0, 1) != want || p.working != (want == "working") || (p.locations.activity[loc.Key()] == locationNeedsInput) != (want == "needs you") || !strings.Contains(view.StripANSI(line), want) {
			t.Fatalf("want %s: footer %q, row %q, meta %+v, Target %+v", want, got, view.StripANSI(line), meta[id], p.locations.activity)
		}
		if !strings.Contains(line, icon) || !strings.HasSuffix(strings.TrimSpace(view.StripANSI(line)), view.StripANSI(icon)) {
			t.Fatalf("want trailing status icon %q, row %q", icon, line)
		}
	}
	emit("turn_ended", at)
	if err := state.WriteHook(id, "blocked"); err != nil {
		t.Fatal(err)
	}
	check("idle", view.ANSI("1;33", "●"))
	pane.AgentStatus, pane.StatusAt = "blocked", at.Add(time.Minute)
	emit("turn_started", at.Add(2*time.Minute))
	check("working", view.ANSI("1;32", "⠋"))
	emit("permission_requested", at.Add(121*time.Second))
	check("needs you", view.ANSI("1;31", "●"))
	emit("permission_resolved", at.Add(122*time.Second))
	check("working", view.ANSI("1;32", "⠋"))
	emit("turn_ended", at.Add(123*time.Second))
	check("idle", view.ANSI("1;33", "●"))
}

func writeInvalidLiveRecordForTest(t *testing.T, id string, lastOutput time.Time) {
	t.Helper()
	path := filepath.Join(axdir.State("live"), id)
	data := []byte(fmt.Sprintf("%d\t-1\tax run", lastOutput.Unix()))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
}
