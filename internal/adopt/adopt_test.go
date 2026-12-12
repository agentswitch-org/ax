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
