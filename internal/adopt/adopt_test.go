package adopt

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestRunsHarnessMatchesExecutablesNotPromptText(t *testing.T) {
	names := map[string]bool{"claude": true, "custom harness": true}
	for source, want := range map[string]bool{
		`sh -c 'exec claude --resume session'`:      true,
		`'/tools/custom harness' --session session`: true,
		`printf 'claude'`:                           false,
		`echo claude`:                               false,
		`echo 'sh -c claude --resume session'`:      false,
	} {
		if got := runsHarness(mux.Pane{Cmd: "node", Start: source}, names); got != want {
			t.Errorf("%q: got %v, want %v", source, got, want)
		}
	}
}

func TestMatch(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	paneStart := map[int]time.Time{
		10: base,
		11: base,
		12: base,
	}
	procStart := func(pid int) time.Time { return paneStart[pid] }
	harnesses := map[string]bool{"claude": true, "pi": true}

	sessions := []session.Session{
		{Details: session.Details{ID: "old", Harness: "claude", Dir: "/proj"}, Created: base.Add(-time.Hour)},
		{Details: session.Details{ID: "mine", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Minute)},
		{Details: session.Details{ID: "tagged", Harness: "claude", Dir: "/proj"}, Created: base.Add(2 * time.Minute)},
		{Details: session.Details{ID: "worker", Harness: "claude", Dir: "/proj", Parent: "mine", Subagent: true}, Created: base.Add(3 * time.Minute)},
	}

	located := map[string]string{"tagged": "s:9.1"}

	panes := []mux.Pane{
		{Window: "@90", Locator: "s:1.1", Tag: "", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10},
		{Window: "@50", Locator: "s:9.1", Tag: "tagged", Start: "x", Cmd: "claude", Cwd: "/proj", PID: 11},
		{Window: "@4", Locator: "s:2.1", Tag: "", Start: "zsh", Cmd: "zsh", Cwd: "/proj", PID: 12},
	}

	got := Match(panes, sessions, located, harnesses, procStart)
	if len(got) != 1 {
		t.Fatalf("want exactly one match, got %d: %v", len(got), got)
	}
	if p, ok := got["mine"]; !ok || p.Window != "@90" {
		t.Fatalf("want mine->@90, got %v", got)
	}
}

func TestMatchDoesNotCrossAntigravityAndOtherHarnesses(t *testing.T) {
	start := time.Now()
	names := map[string]bool{"agy": true, "pi": true}
	for cmd, harness := range map[string]string{"agy": "pi", "pi": "antigravity"} {
		panes := []mux.Pane{{Cmd: cmd, Cwd: "/work", Locator: "one"}}
		rows := []session.Session{{Details: session.Details{ID: "other", Harness: harness, Dir: "/work"}, Created: start}}
		if got := Match(panes, rows, nil, names, func(int) time.Time { return start }); len(got) != 0 {
			t.Fatalf("%s claimed %s by directory alone: %v", cmd, harness, got)
		}
	}
}

func TestMatchAbstainsWhenAmbiguous(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	procStart := func(int) time.Time { return base }
	harnesses := map[string]bool{"claude": true}

	sessions := []session.Session{
		{Details: session.Details{ID: "a", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Minute)},
		{Details: session.Details{ID: "b", Harness: "claude", Dir: "/proj"}, Created: base.Add(2 * time.Minute)},
	}
	panes := []mux.Pane{{Window: "@90", Locator: "s:1.1", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10}}
	if got := Match(panes, sessions, map[string]string{}, harnesses, procStart); len(got) != 0 {
		t.Fatalf("want abstain (0), got %v", got)
	}
}

func TestMatchAbstainsWhenTwoPanesClaimOne(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	procStart := func(int) time.Time { return base }
	harnesses := map[string]bool{"claude": true}
	sessions := []session.Session{{Details: session.Details{ID: "only", Harness: "claude", Dir: "/proj"}, Created: base.Add(time.Minute)}}

	panes := []mux.Pane{
		{Window: "@90", Locator: "s:1.1", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10},
		{Window: "@91", Locator: "s:1.2", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 11},
	}
	if got := Match(panes, sessions, map[string]string{}, harnesses, procStart); len(got) != 0 {
		t.Fatalf("want abstain (0), got %v", got)
	}
}

func TestMatchUsesLatestCopyOfSession(t *testing.T) {
	started := time.Unix(1_700_000_000, 0)
	old := session.Session{Details: session.Details{ID: "chat", Dir: "/old"}, Created: started}
	pane := mux.Pane{ID: "%1", Locator: "fixture:0.0", Cmd: "claude", Cwd: "/new", PID: 10}
	for _, dir := range []string{"/new", ""} {
		fresh := old
		fresh.Dir = dir
		got := Match([]mux.Pane{pane}, []session.Session{old, fresh, fresh}, nil, map[string]bool{"claude": true}, func(int) time.Time { return started })
		if (len(got) == 1) != (dir != "") {
			t.Fatalf("latest directory %q: got %v", dir, got)
		}
	}
}

func TestReconcileDoesNotDuplicateLinkedPaneSessions(t *testing.T) {
	realSess := session.Session{Details: session.Details{ID: "e883061d", Harness: "agy", Dir: "/proj", Title: "App Code Review"}}
	loc1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "main", WindowID: "@2", Window: "Review"}
	loc2 := mux.Location{Instance: "1:1", SessionID: "$9", Session: "linked", WindowID: "@2", Window: "Review"}
	inv := &mux.Inventory{
		Scope: "tmux:test",
		Windows: map[string]mux.LocationRecord{
			loc1.Key(): {Location: loc1},
			loc2.Key(): {Location: loc2},
		},
		Panes: []mux.Pane{
			{ID: "%7", Location: loc1, Window: "@2", Locator: "main:2.1", SessionID: "e883061d", Tag: "e883061d", Cmd: "agy", Cwd: "/proj", PID: 42},
			{ID: "%7", Location: loc2, Window: "@2", Locator: "linked:2.1", SessionID: "e883061d", Tag: "e883061d", Cmd: "agy", Cwd: "/proj", PID: 42},
			{ID: "%8", Location: loc1, Window: "@3", Locator: "main:3.1", Cmd: "agy", Cwd: "/proj", PID: 99},
			{ID: "%8", Location: loc2, Window: "@3", Locator: "linked:3.1", Cmd: "agy", Cwd: "/proj", PID: 99},
		},
	}
	loc := map[string]string{"e883061d": "main:2.1"}
	got := reconcile(nil, []session.Session{realSess}, map[string]bool{"agy": true}, inv, loc)
	if len(got) != 2 {
		t.Fatalf("expected 1 claimed + 1 unique native session (2 total), got %d: %+v", len(got), got)
	}
	if got[0].ID != "e883061d" || got[1].LivePane != "%8" {
		t.Fatalf("unexpected reconciled rows: %+v", got)
	}
}

func TestReconcileDoesNotExposeSSHAsHarness(t *testing.T) {
	locPi := mux.Location{Instance: "1:1", SessionID: "$1", Session: "antigravity", WindowID: "@10", Window: "worker-a:general-research·pi"}
	locUnknown := mux.Location{Instance: "1:1", SessionID: "$1", Session: "antigravity", WindowID: "@11", Window: "custom-window"}
	inv := &mux.Inventory{
		Scope: "tmux:test",
		Windows: map[string]mux.LocationRecord{
			locPi.Key():      {Location: locPi},
			locUnknown.Key(): {Location: locUnknown},
		},
		Panes: []mux.Pane{
			{ID: "%45", Location: locPi, Window: "@10", Locator: "antigravity:10.1", SessionID: "worker-a/559d76e6", Tag: "worker-a/559d76e6", Agent: "ssh", Cmd: "ssh", PID: 101},
			{ID: "%46", Location: locUnknown, Window: "@11", Locator: "antigravity:11.1", SessionID: "worker-a/other", Tag: "worker-a/other", Agent: "ssh", Cmd: "ssh", PID: 102},
		},
	}
	got := reconcile(nil, nil, map[string]bool{"pi": true, "codex": true}, inv, map[string]string{})
	if len(got) != 2 {
		t.Fatalf("expected 2 rows, got %d: %+v", len(got), got)
	}
	if got[0].Harness != "pi" {
		t.Fatalf("inferred ssh window harness = %q, want %q", got[0].Harness, "pi")
	}
	if got[1].Harness != "" {
		t.Fatalf("unrecognized ssh window harness = %q, want empty (never \"ssh\")", got[1].Harness)
	}
}

func TestMatchAdoptsUnindexedSyntheticLaunchTag(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	procStart := func(int) time.Time { return base }
	harnesses := map[string]bool{"codex": true, "claude": true}

	sessions := []session.Session{
		{Details: session.Details{ID: "real-codex-1", Harness: "codex", Dir: "/proj"}, Created: base.Add(3 * time.Second)},
		{Details: session.Details{ID: "indexed-claude", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Second)},
	}
	located := map[string]string{"indexed-claude": "s:2.1"}

	panes := []mux.Pane{
		{ID: "%10", Window: "@10", Locator: "s:1.1", Tag: "synthetic-launch-uuid", SessionID: "synthetic-launch-uuid", Start: "codex", Cmd: "codex", Cwd: "/proj", PID: 10},
		{ID: "%11", Window: "@11", Locator: "s:2.1", Tag: "indexed-claude", SessionID: "indexed-claude", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 11},
		{ID: "%12", Window: "@12", Locator: "s:3.1", Tag: "worker-a/remote-id", SessionID: "worker-a/remote-id", Start: "codex", Cmd: "ssh", Cwd: "/proj", PID: 12},
	}

	got := Match(panes, sessions, located, harnesses, procStart)
	if len(got) != 1 {
		t.Fatalf("want 1 adopted match, got %d: %v", len(got), got)
	}
	if p, ok := got["real-codex-1"]; !ok || p.ID != "%10" {
		t.Fatalf("want real-codex-1->%%10, got %v", got)
	}
}
