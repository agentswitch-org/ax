package adopt

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestDiscoverMatchesExecutablesNotPromptText(t *testing.T) {
	names := map[string]bool{"claude": true, "custom harness": true}
	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@1", Window: "w"}
	for source, want := range map[string]bool{
		`sh -c 'exec claude --resume session'`:      true,
		`'/tools/custom harness' --session session`: true,
		`printf 'claude'`:                           false,
		`echo claude`:                               false,
		`echo 'sh -c claude --resume session'`:      false,
	} {
		pane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "s:1.0", Cmd: "node", Start: source, Cwd: "/proj", PID: 10}
		m := &inventoryMux{inv: mux.Inventory{
			Scope:   "tmux:exec-vs-prompt",
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:   []mux.Pane{pane},
		}}
		rows, _, inv, err := Discover(m, nil, names)
		if err != nil {
			t.Fatalf("%q: Discover: %v", source, err)
		}
		got := len(rows) == 1 && IsNativeID(rows[0].ID) && rows[0].LivePane == "%1" && rows[0].Harness != ""
		if got != want {
			t.Errorf("%q: discovered native harness=%v (rows=%+v), want %v", source, got, rows, want)
		}
		if !want {
			nonAgents := DiscoverNonAgentPanes(inv, rows, names)
			if len(nonAgents) != 1 || nonAgents[0].LivePane != "%1" {
				t.Errorf("%q: expected non-agent pane preserved, got %+v", source, nonAgents)
			}
		}
	}
}

func TestDiscoverNeverLinksByCwdAndTimestampsAlone(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	harnesses := map[string]bool{"claude": true, "pi": true}

	sessions := []session.Session{
		{Details: session.Details{ID: "old", Harness: "claude", Dir: "/proj"}, Created: base.Add(-time.Hour)},
		{Details: session.Details{ID: "mine", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Minute)},
		{Details: session.Details{ID: "tagged", Harness: "claude", Dir: "/proj"}, Created: base.Add(2 * time.Minute)},
		{Details: session.Details{ID: "worker", Harness: "claude", Dir: "/proj", Parent: "mine", Subagent: true}, Created: base.Add(3 * time.Minute)},
	}

	loc1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@90", Window: "claude"}
	loc2 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@50", Window: "tagged"}
	loc3 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@4", Window: "shell"}

	panes := []mux.Pane{
		{ID: "%90", Location: loc1, Window: "@90", Locator: "s:1.1", Tag: "", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10},
		{ID: "%50", Location: loc2, Window: "@50", Locator: "s:9.1", Tag: "tagged", SessionID: "tagged", Start: "x", Cmd: "claude", Cwd: "/proj", PID: 11},
		{ID: "%4", Location: loc3, Window: "@4", Locator: "s:2.1", Tag: "", Start: "zsh", Cmd: "zsh", Cwd: "/proj", PID: 12},
	}

	m := &inventoryMux{inv: mux.Inventory{
		Scope: "tmux:safe-owner",
		Windows: map[string]mux.LocationRecord{
			loc1.Key(): {Location: loc1},
			loc2.Key(): {Location: loc2},
			loc3.Key(): {Location: loc3},
		},
		Panes: panes,
	}}
	rows, loc, inv, err := Discover(m, sessions, harnesses)
	if err != nil {
		t.Fatal(err)
	}
	if loc["mine"] != "" || inv.LiveSessions["mine"].ID != "" {
		t.Fatalf("unverified saved Session mine must not be owned via cwd/timestamp: loc=%v live=%+v", loc, inv.LiveSessions)
	}
	if loc["tagged"] != "s:9.1" || inv.LiveSessions["tagged"].ID != "%50" {
		t.Fatalf("verified tagged route regressed: loc=%v live=%+v", loc, inv.LiveSessions)
	}
	foundNative := false
	for _, r := range rows {
		if r.LivePane == "%4" {
			t.Fatalf("interactive shell pane %%4 must not be discovered as an agent row: %+v", r)
		}
		if IsNativeID(r.ID) && r.LivePane == "%90" && r.Harness == "claude" {
			foundNative = true
		}
	}
	if !foundNative {
		t.Fatalf("expected untagged live claude pane %%90 as explicit native row, got rows=%+v", rows)
	}
}

func TestDiscoverNeverAdoptsByDirOrTimestampAcrossEdgeCases(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)

	t.Run("no-cross-harness-antigravity-pi", func(t *testing.T) {
		names := map[string]bool{"agy": true, "pi": true}
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@1", Window: "w"}
		for cmd, harness := range map[string]string{"agy": "pi", "pi": "antigravity"} {
			pane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "one", Cmd: cmd, Start: cmd, Cwd: "/work", PID: 10}
			saved := session.Session{Details: session.Details{ID: "other", Harness: harness, Dir: "/work"}, Created: base}
			m := &inventoryMux{inv: mux.Inventory{
				Scope:   "tmux:cross-" + cmd,
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{pane},
			}}
			rows, locs, inv, err := Discover(m, []session.Session{saved}, names)
			if err != nil {
				t.Fatal(err)
			}
			if locs["other"] != "" || inv.LiveSessions["other"].ID != "" {
				t.Fatalf("%s claimed %s by directory alone: locs=%v live=%+v", cmd, harness, locs, inv.LiveSessions)
			}
			if len(rows) != 2 || !IsNativeID(rows[1].ID) || rows[1].LivePane != "%1" || rows[1].Harness != cmd {
				t.Fatalf("%s expected explicit native row alongside saved session, got %+v", cmd, rows)
			}
		}
	})

	t.Run("ambiguous-multiple-sessions-same-dir", func(t *testing.T) {
		names := map[string]bool{"claude": true}
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@90", Window: "claude"}
		pane := mux.Pane{ID: "%90", Location: loc, Window: "@90", Locator: "s:1.1", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10}
		sessions := []session.Session{
			{Details: session.Details{ID: "a", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Minute)},
			{Details: session.Details{ID: "b", Harness: "claude", Dir: "/proj"}, Created: base.Add(2 * time.Minute)},
		}
		m := &inventoryMux{inv: mux.Inventory{
			Scope:   "tmux:ambiguous",
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes:   []mux.Pane{pane},
		}}
		rows, locs, inv, err := Discover(m, sessions, names)
		if err != nil {
			t.Fatal(err)
		}
		if locs["a"] != "" || locs["b"] != "" || inv.LiveSessions["a"].ID != "" || inv.LiveSessions["b"].ID != "" {
			t.Fatalf("untagged pane claimed saved session: locs=%v live=%+v", locs, inv.LiveSessions)
		}
		if len(rows) != 3 || !IsNativeID(rows[2].ID) || rows[2].LivePane != "%90" {
			t.Fatalf("expected 2 saved + 1 native row, got %+v", rows)
		}
	})

	t.Run("two-untagged-panes-same-dir", func(t *testing.T) {
		names := map[string]bool{"claude": true}
		loc1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@90", Window: "c1"}
		loc2 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "s", WindowID: "@91", Window: "c2"}
		panes := []mux.Pane{
			{ID: "%90", Location: loc1, Window: "@90", Locator: "s:1.1", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 10},
			{ID: "%91", Location: loc2, Window: "@91", Locator: "s:1.2", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 11},
		}
		sessions := []session.Session{{Details: session.Details{ID: "only", Harness: "claude", Dir: "/proj"}, Created: base.Add(time.Minute)}}
		m := &inventoryMux{inv: mux.Inventory{
			Scope:   "tmux:two-panes",
			Windows: map[string]mux.LocationRecord{loc1.Key(): {Location: loc1}, loc2.Key(): {Location: loc2}},
			Panes:   panes,
		}}
		rows, locs, inv, err := Discover(m, sessions, names)
		if err != nil {
			t.Fatal(err)
		}
		if locs["only"] != "" || inv.LiveSessions["only"].ID != "" {
			t.Fatalf("untagged panes claimed saved session: locs=%v live=%+v", locs, inv.LiveSessions)
		}
		nativePanes := map[string]bool{}
		for _, r := range rows {
			if IsNativeID(r.ID) {
				nativePanes[r.LivePane] = true
			}
		}
		if !nativePanes["%90"] || !nativePanes["%91"] {
			t.Fatalf("expected both untagged panes as explicit native rows, got %+v", rows)
		}
	})

	t.Run("matching-latest-dir-history", func(t *testing.T) {
		names := map[string]bool{"claude": true}
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "fixture", WindowID: "@1", Window: "claude"}
		old := session.Session{Details: session.Details{ID: "chat", Harness: "claude", Dir: "/old"}, Created: base}
		pane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "fixture:0.0", Start: "claude", Cmd: "claude", Cwd: "/new", PID: 10}
		for _, dir := range []string{"/new", ""} {
			fresh := old
			fresh.Dir = dir
			m := &inventoryMux{inv: mux.Inventory{
				Scope:   "tmux:latest-dir",
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{pane},
			}}
			rows, locs, inv, err := Discover(m, []session.Session{old, fresh, fresh}, names)
			if err != nil {
				t.Fatal(err)
			}
			if locs["chat"] != "" || inv.LiveSessions["chat"].ID != "" {
				t.Fatalf("latest directory %q must not adopt by cwd/timestamp: locs=%v live=%+v", dir, locs, inv.LiveSessions)
			}
			foundNative := false
			for _, r := range rows {
				if IsNativeID(r.ID) && r.LivePane == "%1" && r.Harness == "claude" {
					foundNative = true
				}
			}
			if !foundNative {
				t.Fatalf("latest directory %q must preserve explicit native row, got %+v", dir, rows)
			}
		}
	})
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

func TestDiscoverDoesNotAdoptUnindexedSyntheticLaunchTag(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	harnesses := map[string]bool{"codex": true, "claude": true}

	sessions := []session.Session{
		{Details: session.Details{ID: "real-codex-1", Harness: "codex", Dir: "/proj"}, Created: base.Add(3 * time.Second)},
		{Details: session.Details{ID: "indexed-claude", Harness: "claude", Dir: "/proj"}, Created: base.Add(1 * time.Second)},
	}

	panes := []mux.Pane{
		{ID: "%10", Window: "@10", Locator: "s:1.1", Tag: "synthetic-launch-uuid", SessionID: "synthetic-launch-uuid", Start: "codex", Cmd: "codex", Cwd: "/proj", PID: 10, Location: mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@10"}},
		{ID: "%11", Window: "@11", Locator: "s:2.1", Tag: "indexed-claude", SessionID: "indexed-claude", Start: "claude", Cmd: "claude", Cwd: "/proj", PID: 11, Location: mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@11"}},
		{ID: "%12", Window: "@12", Locator: "s:3.1", Tag: "worker-a/remote-id", SessionID: "worker-a/remote-id", Start: "codex", Cmd: "ssh", Cwd: "/proj", PID: 12, Location: mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@12"}},
	}

	m := &inventoryMux{inv: mux.Inventory{Scope: "tmux:synth", Windows: map[string]mux.LocationRecord{}, Panes: panes}}
	rows, loc, inv, err := Discover(m, sessions, harnesses)
	if err != nil {
		t.Fatal(err)
	}
	if loc["real-codex-1"] != "" || inv.LiveSessions["real-codex-1"].ID != "" {
		t.Fatalf("real-codex-1 must remain unowned: loc=%v live=%+v", loc, inv.LiveSessions)
	}
	if loc["indexed-claude"] != "s:2.1" || inv.LiveSessions["indexed-claude"].ID != "%11" {
		t.Fatalf("indexed-claude verified route regressed: loc=%v live=%+v", loc, inv.LiveSessions)
	}
	foundNative := false
	for _, r := range rows {
		if IsNativeID(r.ID) && r.LivePane == "%10" && r.Harness == "codex" {
			foundNative = true
			break
		}
	}
	if !foundNative {
		t.Fatalf("expected unindexed synthetic-tagged codex pane %%10 as explicit native row, got %+v", rows)
	}
}

func TestDiscoverKeepsKnownInteractiveHarnessesAsNativeRowsUntilVerified(t *testing.T) {
	now := time.Now()
	names := map[string]bool{
		"claude": true, "codex": true, "pi": true, "omp": true,
		"opencode": true, "agy": true, "grok": true, "muse": true,
	}
	for _, h := range []string{"claude", "codex", "pi", "omp", "opencode", "agy", "grok", "muse"} {
		t.Run(h, func(t *testing.T) {
			loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: h}
			pane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "work:1.0", Cmd: h, Start: h, Cwd: "/repo", PID: 500}
			saved := session.Session{Details: session.Details{ID: "saved-" + h, Harness: h, Dir: "/repo", Title: "Saved"}, Created: now}
			m := &inventoryMux{inv: mux.Inventory{
				Scope:   "tmux:native-" + h,
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
				Panes:   []mux.Pane{pane},
			}}
			rows, locs, inv, err := Discover(m, []session.Session{saved}, names)
			if err != nil {
				t.Fatal(err)
			}
			if locs[saved.ID] != "" || inv.LiveSessions[saved.ID].ID != "" {
				t.Fatalf("%s: unverified saved Session marked owned: locs=%v live=%+v", h, locs, inv.LiveSessions)
			}
			if len(rows) != 2 {
				t.Fatalf("%s: expected saved + explicit native row (2), got %+v", h, rows)
			}
			native := rows[1]
			if !IsNativeID(native.ID) || native.LivePane != "%1" || native.Harness != h || inv.LiveSessions[native.ID].ID != "%1" {
				t.Fatalf("%s: expected explicit native row for %%1, got row=%+v live=%+v", h, native, inv.LiveSessions)
			}
			if err := VerifyPaneSession(m, pane, saved.ID, names, nil); err == nil {
				t.Fatalf("%s: VerifyPaneSession must fail closed for unverified pane", h)
			}
		})
	}
}

func TestCensusVerifiedRouteCannotClaimAnotherHarness(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	names := map[string]bool{"pi": true, "omp": true}
	loc := mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@1"}
	const id = "10000000-0000-4000-8000-000000000041"
	p := mux.Pane{ID: "%1", Locator: "w:1.0", Location: loc, Agent: "pi", Cmd: "node", SessionID: id, SessionVerified: true}
	pi := session.Session{Details: session.Details{ID: id, Harness: "pi"}}
	omp := session.Session{Details: session.Details{ID: id, Harness: "omp"}}
	for _, saved := range [][]session.Session{{omp}, {pi, omp}, {omp, pi}} {
		m := &inventoryMux{inv: mux.Inventory{
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{id}}},
			Panes:   []mux.Pane{p},
		}}
		rows, locs, inv, err := Discover(m, saved, names)
		if err != nil || len(rows) != len(saved)+1 || locs[id] != "" || len(inv.Windows[loc.Key()].Agents) != 0 {
			t.Fatalf("cross-harness claim: %+v %v %v", rows, locs, err)
		}
		native := rows[len(saved)]
		writer := inv.LiveSessions[native.ID]
		if !IsNativeID(native.ID) || native.Harness != "pi" || writer.ID != p.ID || writer.SessionID != "" || writer.SessionVerified {
			t.Fatalf("wanted one unlinked Pi writer: %+v %+v", native, writer)
		}
	}
}

func TestDiscoverRejectsStaleAndCrossHarnessTags(t *testing.T) {
	names := map[string]bool{"claude": true, "codex": true, "pi": true}

	t.Run("cross-harness-stale-tag-exposes-true-native-foreground", func(t *testing.T) {
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
		pane := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "work:1.0", Cmd: "claude", Agent: "claude", Tag: "codex-1", SessionID: "codex-1", PID: 101}
		saved := session.Session{Details: session.Details{ID: "codex-1", Harness: "codex", Dir: "/repo"}}
		m := &inventoryMux{inv: mux.Inventory{
			Scope:   "tmux:cross-harness",
			Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"codex-1"}}},
			Panes:   []mux.Pane{pane},
		}}
		rows, locs, inv, err := Discover(m, []session.Session{saved}, names)
		if err != nil {
			t.Fatal(err)
		}
		if locs["codex-1"] != "" || inv.LiveSessions["codex-1"].ID != "" {
			t.Fatalf("cross-harness stale tag must not own codex-1: locs=%v live=%+v", locs, inv.LiveSessions)
		}
		if len(inv.Windows[loc.Key()].Agents) != 0 {
			t.Fatalf("stale cross-harness association remained on Location: %+v", inv.Windows[loc.Key()].Agents)
		}
		if len(rows) != 2 || !IsNativeID(rows[1].ID) || rows[1].Harness != "claude" || rows[1].LivePane != "%1" {
			t.Fatalf("expected true native claude foreground row, got %+v", rows)
		}
	})

	t.Run("stale-tag-on-shell-dead-or-non-agent-sanitized", func(t *testing.T) {
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "sh"}
		for _, tc := range []struct {
			name string
			pane mux.Pane
		}{
			{"shell", mux.Pane{ID: "%2", Location: loc, Window: "@2", Locator: "work:2.0", Cmd: "zsh", Tag: "s1", SessionID: "s1"}},
			{"non-agent", mux.Pane{ID: "%3", Location: loc, Window: "@2", Locator: "work:2.1", Cmd: "cat", Tag: "s1", SessionID: "s1"}},
			{"dead", mux.Pane{ID: "%4", Location: loc, Window: "@2", Locator: "work:2.2", Cmd: "claude", Tag: "s1", SessionID: "s1", Dead: true}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				saved := session.Session{Details: session.Details{ID: "s1", Harness: "claude"}}
				m := &inventoryMux{inv: mux.Inventory{
					Scope:   "tmux:stale-" + tc.name,
					Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
					Panes:   []mux.Pane{tc.pane},
				}}
				rows, locs, inv, err := Discover(m, []session.Session{saved}, names)
				if err != nil {
					t.Fatal(err)
				}
				if locs["s1"] != "" || inv.LiveSessions["s1"].ID != "" || len(rows) != 1 {
					t.Fatalf("%s stale tag leaked ownership: locs=%v live=%+v rows=%+v", tc.name, locs, inv.LiveSessions, rows)
				}
			})
		}
	})

	t.Run("verified-pane-wins-over-earlier-unverified-pane", func(t *testing.T) {
		loc1 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "stale"}
		loc2 := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@2", Window: "real"}
		stale := mux.Pane{ID: "%1", Location: loc1, Window: "@1", Locator: "work:1.0", Cmd: "codex", Agent: "codex", Tag: "c1", SessionID: "c1", SessionVerified: false}
		real := mux.Pane{ID: "%2", Location: loc2, Window: "@2", Locator: "work:2.0", Cmd: "codex", Agent: "codex", Tag: "c1", SessionID: "c1", SessionVerified: true}
		saved := session.Session{Details: session.Details{ID: "c1", Harness: "codex"}}
		m := &inventoryMux{inv: mux.Inventory{
			Scope:   "tmux:verified-wins",
			Windows: map[string]mux.LocationRecord{loc1.Key(): {Location: loc1}, loc2.Key(): {Location: loc2}},
			Panes:   []mux.Pane{stale, real},
		}}
		_, locs, inv, err := Discover(m, []session.Session{saved}, names)
		if err != nil {
			t.Fatal(err)
		}
		if locs["c1"] != "work:2.0" || inv.LiveSessions["c1"].ID != "%2" {
			t.Fatalf("expected verified pane %%2 to beat stale %%1: locs=%v live=%+v", locs, inv.LiveSessions)
		}
	})

	t.Run("stale-unverified-codex-tag-with-title-only-footer-exposes-native-row", func(t *testing.T) {
		loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@5", Window: "codex"}
		const staleID = "01900000-0000-7000-8000-000000000501"
		pane := mux.Pane{ID: "%5", Location: loc, Window: "@5", Locator: "work:5.0", Cmd: "codex", Agent: "codex", PID: 501, Tag: staleID, SessionID: staleID, SessionVerified: false}
		saved := session.Session{Details: session.Details{ID: staleID, Harness: "codex", Dir: "/work"}}
		m := &modelScreenMux{
			inventoryMux: inventoryMux{inv: mux.Inventory{
				Scope:   "tmux:stale-codex-tag",
				Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{staleID}}},
				Panes:   []mux.Pane{pane},
			}},
			screen: codexReady,
		}
		rows, locs, inv, err := Discover(m, []session.Session{saved}, names)
		if err != nil {
			t.Fatal(err)
		}
		if locs[staleID] != "" || inv.LiveSessions[staleID].ID != "" {
			t.Fatalf("stale unverified Codex tag must not mark saved Session owned: locs=%v live=%+v", locs, inv.LiveSessions)
		}
		if len(rows) != 2 || !IsNativeID(rows[1].ID) || rows[1].LivePane != "%5" || rows[1].Model != "gpt-6.3-astra" {
			t.Fatalf("expected explicit native Codex row with live model, got %+v", rows)
		}
		if err := VerifyPaneSession(m, pane, staleID, names, nil); err == nil {
			t.Fatal("VerifyPaneSession must reject stale unverified Codex tag")
		}
		nativePane := inv.LiveSessions[rows[1].ID]
		if err := VerifyNativePane(m, nativePane, nativePane.ScreenThreadID, pane, names, nil); err != nil {
			t.Fatalf("unchanged native Codex pane with cleared stale tag should remain controllable as native row: %v", err)
		}
	})
}

type closeCheckedMux struct {
	inventoryMux
	cur    mux.Pane
	closed []string
}

func (m *closeCheckedMux) CloseWindow(id string) error { m.closed = append(m.closed, id); return nil }
func (m *closeCheckedMux) Inventory() (mux.Inventory, error) {
	return mux.Inventory{Scope: m.inv.Scope, Panes: []mux.Pane{m.cur}}, nil
}

func TestCloseSessionPaneVerifiesNativePaneSafety(t *testing.T) {
	names := map[string]bool{"claude": true}
	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "claude"}
	orig := mux.Pane{ID: "%9", Location: loc, Window: "@1", Locator: "work:1.0", Cmd: "claude", Agent: "claude", PID: 777}
	key := nativeID("tmux:close-native", orig, "claude")

	// Replaced by shell: must refuse close even though orig.SessionID is empty.
	shellCur := orig
	shellCur.Cmd, shellCur.Agent = "zsh", ""
	m := &closeCheckedMux{inventoryMux: inventoryMux{inv: mux.Inventory{Scope: "tmux:close-native"}}, cur: shellCur}
	if err := CloseSessionPane(m, orig, key, names, nil); err == nil || len(m.closed) != 0 {
		t.Fatalf("expected CloseSessionPane to reject native pane replaced by shell: err=%v closed=%v", err, m.closed)
	}

	// Unchanged native pane: close succeeds.
	m.cur = orig
	if err := CloseSessionPane(m, orig, key, names, nil); err != nil || len(m.closed) != 1 {
		t.Fatalf("expected CloseSessionPane to close unchanged native pane: err=%v closed=%v", err, m.closed)
	}
}

func TestNonAgentPanesPreservesHelperDaemonForeground(t *testing.T) {
	names := map[string]bool{"opencode": true, "codex": true, "claude": true}
	loc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "daemons"}
	pOC := mux.Pane{ID: "%1", Location: loc, Window: "@1", Locator: "work:1.0", Cmd: "opencode", Start: "opencode serve --port 4096", PID: 101}
	pCX := mux.Pane{ID: "%2", Location: loc, Window: "@1", Locator: "work:1.1", Cmd: "codex", Start: "codex app-server --listen unix:///tmp/c.sock", PID: 102}
	pReal := mux.Pane{ID: "%3", Location: loc, Window: "@1", Locator: "work:1.2", Cmd: "codex", Start: "codex", PID: 103}
	m := &inventoryMux{inv: mux.Inventory{
		Scope:   "tmux:daemons",
		Windows: map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
		Panes:   []mux.Pane{pOC, pCX, pReal},
	}}
	agentRows, _, inv, err := Discover(m, nil, names)
	if err != nil {
		t.Fatal(err)
	}
	if len(agentRows) != 1 || agentRows[0].LivePane != "%3" || agentRows[0].Harness != "codex" {
		t.Fatalf("expected only real interactive codex %%3 as agent row, got %+v", agentRows)
	}
	nonAgentRows := DiscoverNonAgentPanes(inv, agentRows, names)
	if len(nonAgentRows) != 2 {
		t.Fatalf("expected both helper/daemon panes preserved as non-agent foreground rows, got %+v", nonAgentRows)
	}
	procs := map[string]string{}
	for _, r := range nonAgentRows {
		procs[r.LivePane] = r.Process
	}
	if procs["%1"] != "opencode" || procs["%2"] != "codex" {
		t.Fatalf("expected preserved real foreground processes for %%1 and %%2, got %v", procs)
	}
}
