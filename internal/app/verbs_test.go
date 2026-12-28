package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/follow"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestGroupFlagsAcceptRunAndDeprecatedGroup(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"--run", "myrun", "x"}, "myrun"},
		{[]string{"--group", "myrun", "x"}, "myrun"},
		{[]string{"x"}, ""},
	}
	for _, c := range cases {
		var got string
		rest, err := parseFlags(c.args, map[string]any{"--run": &got, "--group": &got}, true)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want {
			t.Fatalf("GroupArg(%v) = %q, want %q", c.args, got, c.want)
		}
		if len(rest) != 1 || rest[0] != "x" {
			t.Fatalf("GroupArg(%v) rest = %v, want [x]", c.args, rest)
		}
	}
}

func TestTagAcceptsRunAndDeprecatedGroup(t *testing.T) {
	var a App
	for _, flag := range []string{"--run", "--group"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			id := "sess-" + flag
			a.Tag([]string{id, flag, "myrun"})
			if got := meta.Load(id).Group; got != "myrun" {
				t.Fatalf("Tag with %s: meta.Group = %q, want %q", flag, got, "myrun")
			}
		})
	}
}

func TestTagArchivedPrefixAndUnindexedLaunch(t *testing.T) {
	home := isolate(t)
	const id = "3bef7e09-842d-4d3e-8dfc-8a98b7c755ad"
	writeClaudeTranscript(t, home, id, "saved")
	seed := meta.Meta{Labels: []string{"keep", "team=old"}}
	seed.SetArchive(true, "")
	if err := meta.Save(id, seed); err != nil {
		t.Fatal(err)
	}
	a := App{}
	a.Tag([]string{id[:8], "--name", "renamed", "--run", "dev", "--add-label", "team=red", "--add-label", "temp", "--rm-label", "temp"})
	got := meta.Load(id)
	if got.Name != "renamed" || got.Group != "dev" || !slices.Equal(got.Labels, []string{"keep", "team=red"}) ||
		!got.Archived || !got.ArchivedAt.Equal(seed.ArchivedAt) || !got.ArchiveEdit.Equal(seed.ArchiveEdit) || meta.Load(id[:8]).Name != "" {
		t.Fatalf("archived Session edit: %+v", got)
	}
	const launch = "32bbfefa-15a2-4543-8085-f7f4f9a53fa0"
	t.Setenv("AX_SESSION_ID", launch)
	a.Tag([]string{"--add-label=ax.parent=" + id})
	if got := meta.Load(launch); !slices.Equal(got.Labels, []string{"ax.parent=" + id}) {
		t.Fatalf("launch metadata: %+v", got)
	}
}

func TestReadPrefixResolution(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "abc123ff-0000-4000-8000-000000000001"}},
		{Details: session.Details{ID: "abc9zz00-0000-4000-8000-000000000002"}},
		{Details: session.Details{ID: "def45600-0000-4000-8000-000000000003"}},
		{Details: session.Details{ID: "beef0000-0000-4000-8000-000000000004"}, Host: "box01"},
	}

	if got, err := readTarget(config.Config{}, sessions, "def45600-0000-4000-8000-000000000003", readOpts{}); err != nil || got.ID != sessions[2].ID {
		t.Fatalf("exact match = %v / %v, want the def session", got, err)
	}

	if got := prefixMatches(sessions, "def456"); len(got) != 1 || got[0].ID != sessions[2].ID {
		t.Fatalf("unique prefix %q = %v, want the def session", "def456", got)
	}

	if got := prefixMatches(sessions, "abc"); len(got) != 2 {
		t.Fatalf("ambiguous prefix %q matched %d sessions, want 2", "abc", len(got))
	}

	if got := prefixMatches(sessions, "zzz"); len(got) != 0 {
		t.Fatalf("non-matching prefix %q matched %d sessions, want 0", "zzz", len(got))
	}

	if got := prefixMatches(sessions, ""); got != nil {
		t.Fatalf("empty prefix matched %v, want nil", got)
	}

	if got := prefixMatches(sessions, "beef"); len(got) != 0 {
		t.Fatalf("prefix %q matched a federated session %v, want 0", "beef", got)
	}
}

func TestResolveIDFromSessionsAcceptsUniqueLocalPrefix(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []session.Session{
		{Details: session.Details{ID: "abc123ff-0000-4000-8000-000000000001"}},
		{Details: session.Details{ID: "abc9zz00-0000-4000-8000-000000000002"}},
		{Details: session.Details{ID: "def45600-0000-4000-8000-000000000003"}},
		{Details: session.Details{ID: "beef0000-0000-4000-8000-000000000004"}, Host: "box01"},
	}
	if got := resolveIDFromSessions("def456", sessions); got != sessions[2].ID {
		t.Fatalf("unique prefix resolved to %q, want %q", got, sessions[2].ID)
	}
	if got := resolveIDFromSessions("abc", sessions); got != "abc" {
		t.Fatalf("ambiguous prefix resolved to %q, want unchanged", got)
	}
	if got := resolveIDFromSessions("beef", sessions); got != "beef" {
		t.Fatalf("remote-only prefix resolved to %q, want unchanged", got)
	}
}

func TestResolveIDFromSessionsExactSessionBeatsStaleAlias(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	const id = "00000000-0000-4000-8000-000000000101"
	const other = "00000000-0000-4000-8000-000000000202"
	if err := writeAliasFixture(id, other); err != nil {
		t.Fatal(err)
	}
	got := resolveIDFromSessions(id, []session.Session{{Details: session.Details{ID: id}}, {Details: session.Details{ID: other}}})
	if got != id {
		t.Fatalf("exact local session resolved to %q, want %q", got, id)
	}
}

func TestReadActiveFiltersDormantAndConcludedSessions(t *testing.T) {
	sessions := []session.Session{
		{Details: session.Details{ID: "live", Group: "run-1"}},
		{Details: session.Details{ID: "stale", Group: "run-1"}},
		{Details: session.Details{ID: "dormant", Group: "run-1"}},
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if err := live.StartDirect("live", os.Getpid(), "fixture"); err != nil {
		t.Fatal(err)
	}
	snap := live.Snapshot()
	snap["stale"] = live.Entry{PID: os.Getpid(), StartToken: "direct:wrong-start"}

	got := filterActive(filterGroup(sessions, "run-1"), snap)
	if len(got) != 1 || got[0].ID != "live" {
		t.Fatalf("active run members = %+v, want only live", got)
	}
}

func TestReadTargetPreservesIdentityAndTranscriptCursor(t *testing.T) {
	path := t.TempDir() + "/worker.jsonl"
	line := `{"type":"assistant","timestamp":"2026-07-02T00:00:00Z","message":{"role":"assistant","content":"historical","usage":{"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	cfg := config.Config{Harnesses: []config.Harness{{Name: "claude", Format: "claude"}}}
	s := session.Session{Details: session.Details{ID: "worker-1", Harness: "claude", Name: "builder", Group: "run-1"}, File: path}
	got, err := readTarget(cfg, []session.Session{s}, "worker", readOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "builder" || got.Group != "run-1" || got.File != path || got.Format != "claude" {
		t.Fatalf("target identity = %+v, want session name, group and transcript", got)
	}
	if cursor := got.Cursor(); cursor != 1 {
		t.Fatalf("transcript cursor = %d, want 1", cursor)
	}
}

func TestReadFollowFromNowEmitsSelectedSession(t *testing.T) {
	home := isolate(t)
	selfID := "00000000-0000-0000-0000-00000000c0de"
	workerID := "00000000-0000-0000-0000-00000000feed"
	writeClaudeTranscript(t, home, selfID, "old self turn")
	writeClaudeTranscript(t, home, workerID, "old worker turn")
	if err := meta.Save(selfID, meta.Meta{Group: "run-1"}); err != nil {
		t.Fatal(err)
	}
	if err := meta.Save(workerID, meta.Meta{Group: "run-1", Name: "worker"}); err != nil {
		t.Fatal(err)
	}
	writeNativeLive(t, selfID, "ax run "+selfID)
	writeNativeLive(t, workerID, "ax run "+workerID)

	done := make(chan string, 1)
	go func() {
		done <- captureStdout(t, func() {
			App{mux: readTestMux{}}.Read([]string{
				workerID,
				"--follow",
				"--active",
				"--from-now",
				"--limit", "1",
				"--timeout", "4s",
			})
		})
	}()
	time.Sleep(500 * time.Millisecond)
	appendClaudeAssistantTurn(t, claudeTranscriptPath(home, selfID), "fresh self progress")
	appendClaudeAssistantTurn(t, claudeTranscriptPath(home, workerID), "fresh worker final result")

	var out string
	select {
	case out = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("read --follow did not return after worker event")
	}
	if strings.Contains(out, "fresh self progress") {
		t.Fatalf("excluded self event leaked into follow output:\n%s", out)
	}
	var ev follow.Event
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &ev); err != nil {
		t.Fatalf("decode follow event %q: %v", out, err)
	}
	if ev.ID != workerID || ev.Event != "turn" || !strings.Contains(ev.Preview, "fresh worker final result") {
		t.Fatalf("follow event = %+v, want worker turn with final preview; raw:\n%s", ev, out)
	}
}

type readTestMux struct{ inactiveMux }

func (readTestMux) PaneTail(string, int) string { return "" }

func TestReadOMPFailureCursor(t *testing.T) {
	path := t.TempDir() + "/worker.jsonl"
	const failure = `{"type":"message","message":{"role":"assistant","model":"first","stopReason":"error","errorMessage":"rate limit","content":[]}}` + "\n"
	data := strings.Repeat(failure, 4) + `{"type":"model_change","model":"second"}` + "\n" +
		`{"type":"message","message":{"role":"assistant","model":"second","content":"done"}}` + "\n"
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	target := follow.Target{ID: "worker", Format: "omp", File: path}
	out := captureStdout(t, func() {
		readOnceWithID(config.Config{}, target.ID, "", target, readOpts{since: 1, format: "json"}, nil)
	})
	var row readRow
	if err := json.Unmarshal([]byte(out), &row); err != nil || row.Cursor != 6 || len(row.Turns) != 4 || row.Turns[3].Seq != 6 || row.Turns[3].Model != "second" {
		t.Fatalf("unexpected read: %s", out)
	}
	for i, turn := range row.Turns[:3] {
		if turn.Role != "error" || turn.Seq != i+2 || turn.Text != "rate limit" || turn.Model != "first" {
			t.Fatalf("failure lost before recovery: %+v", turn)
		}
	}
}

func TestDirectReadText(t *testing.T) {
	home := isolate(t)
	id := "00000000-0000-0000-0000-00000000c0de"
	writeClaudeTranscript(t, home, id, "direct read remains visible")
	if err := meta.Save(id, meta.Meta{Group: "run-1"}); err != nil {
		t.Fatal(err)
	}

	out := captureStdout(t, func() {
		App{mux: inactiveMux{}}.Read([]string{id, "--format", "text"})
	})
	if !strings.Contains(out, "direct read remains visible") {
		t.Fatalf("direct read should ignore run exclusion filter, got:\n%s", out)
	}
}

func TestReadFollowFromNowWaitsForTranscript(t *testing.T) {
	for _, known := range []bool{false, true} {
		t.Run(map[bool]string{false: "new session", true: "empty transcript"}[known], func(t *testing.T) {
			home := isolate(t)
			id := "00000000-1111-4222-8333-444444444444"
			path := claudeTranscriptPath(home, id)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if known {
				if err := os.WriteFile(path, nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan string, 1)
			go func() {
				done <- captureStdout(t, func() {
					App{mux: readTestMux{}}.Read([]string{id, "--follow", "--from-now", "--events", "output", "--limit", "1", "--timeout", "4s"})
				})
			}()
			time.Sleep(200 * time.Millisecond)
			stamp := time.Now().UTC().Format(time.RFC3339Nano)
			if known {
				stamp = "2026-07-02T00:00:00Z"
			}
			line := `{"type":"assistant","timestamp":` + mustJSON(stamp) + `,"message":{"role":"assistant","content":"first newly discovered response"}}` + "\n"
			if err := os.WriteFile(path, []byte(line), 0600); err != nil {
				t.Fatal(err)
			}
			select {
			case output := <-done:
				var event follow.Event
				if err := json.Unmarshal([]byte(output), &event); err != nil || event.Event != "output" || event.ID != id || event.Preview != "first newly discovered response" {
					t.Fatalf("discovery output = %q / %v", output, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("follow did not discover transcript")
			}
		})
	}
}

func TestReadTargetRejectsAmbiguityAndRemoteMatches(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	sessions := []session.Session{
		{Details: session.Details{ID: "chat"}},
		{Details: session.Details{ID: "chat-second"}},
		{Details: session.Details{ID: "remote"}, Host: "fixture"},
	}
	for _, tc := range []struct{ id, want string }{{"chat", "chat"}, {"chat-s", "chat-second"}} {
		if got, err := readTarget(config.Config{}, sessions, tc.id, readOpts{}); err != nil || got.ID != tc.want {
			t.Fatalf("read %s = %+v / %v", tc.id, got, err)
		}
	}
	sessions[0].AmbiguousHistory = true
	if _, err := readTarget(config.Config{}, sessions, "chat", readOpts{format: "json", trace: true}); !errors.Is(err, service.ErrAmbiguousID) {
		t.Fatalf("SSH recovery selected a namesake: %v", err)
	}
	var ambiguous errReadAmbiguous
	if _, err := readTarget(config.Config{}, sessions, "cha", readOpts{}); !errors.As(err, &ambiguous) || ambiguous.n != 2 {
		t.Fatalf("ambiguous selection = %v", err)
	}
	for _, id := range []string{"", "remote", "missing"} {
		if _, err := readTarget(config.Config{}, sessions, id, readOpts{}); !errors.Is(err, errReadNoMatch) {
			t.Fatalf("read %q = %v", id, err)
		}
	}
}

func claudeTranscriptPath(home, id string) string {
	return filepath.Join(home, ".claude", "projects", "proj", id+".jsonl")
}

func appendClaudeAssistantTurn(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open transcript: %v", err)
	}
	line := `{"type":"assistant","timestamp":"2026-07-02T00:00:02Z","message":{"role":"assistant","content":` +
		mustJSON(text) + `,"usage":{"output_tokens":1}}}` + "\n"
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		t.Fatalf("write transcript: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close transcript: %v", err)
	}
	old := time.Now().Add(-live.Active - time.Second)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("backdate transcript: %v", err)
	}
}

func TestYoloOverride(t *testing.T) {
	claude := config.Harness{Name: "claude", Args: "--verbose", SkipPermissions: "--dangerously-skip-permissions"}
	if got := *yoloOverride(claude, nil); got != "--verbose --dangerously-skip-permissions" {
		t.Errorf("yoloOverride = %q", got)
	}
	already := "--dangerously-skip-permissions"
	if got := *yoloOverride(claude, &already); got != already {
		t.Errorf("yoloOverride must not duplicate the bypass, got %q", got)
	}
	pi := config.Harness{Name: "pi"}
	if got := *yoloOverride(pi, nil); got != "" {
		t.Errorf("yoloOverride without a bypass flag = %q, want the base args unchanged", got)
	}
}

type cliMoveMux struct {
	inspectedPaneMux
	windows map[string]mux.LocationRecord
	moves   []mux.AgentPlacement
	dst     mux.Location
}

func (m *cliMoveMux) Inventory() (mux.Inventory, error) {
	inv, err := m.inspectedPaneMux.Inventory()
	inv.Windows = m.windows
	return inv, err
}

func (m *cliMoveMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	m.moves = append(m.moves, req)
	m.dst = dst
	return dst, nil
}

func TestCLIMoveLiveOnly(t *testing.T) {
	home := isolate(t)
	if err := os.WriteFile(config.Path(), []byte("auto_stores = false\nmux = \"tmux\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const id = "11111111-0000-4000-8000-000000000001"
	const stopped = "22222222-0000-4000-8000-000000000002"
	for _, key := range []string{id, stopped} {
		writeClaudeTranscript(t, home, key, "fixture")
		if err := meta.Save(key, meta.Meta{Group: "review", Labels: []string{"team=review"}}); err != nil {
			t.Fatal(err)
		}
	}
	src := mux.Location{Instance: "tmux::1:1", SessionID: "$1", WindowID: "@1"}
	dst := mux.Location{Instance: src.Instance, SessionID: "$2", Session: "ax-review", WindowID: "@2"}
	m := &cliMoveMux{windows: map[string]mux.LocationRecord{dst.Key(): {Location: dst}}}
	p := mux.Pane{ID: "tmux::%1", Tag: id, SessionID: id, SessionVerified: true, PID: 123, Cmd: "claude", Locator: "work:1.0", Location: src}
	m.panes = []mux.Pane{p}
	old := exitFn
	t.Cleanup(func() { exitFn = old })
	for _, args := range [][]string{{id[:8], "--to", "review"}, {"--run", "review"}, {"--group", "review"}, {"--tag", "team=review"}} {
		m.moves = nil
		code := 0
		exitFn = func(c int) { code = c }
		var stdout string
		stderr := captureStderr(t, func() {
			stdout = captureStdout(t, func() { App{mux: m}.Move(args) })
		})
		if stdout != "moved 11111111 -> review\n" || len(m.moves) != 1 || m.moves[0].Pane != p.ID || m.moves[0].NativePID != p.PID || m.moves[0].Agent != id || m.moves[0].Command != "" || m.dst.SessionID != "$2" || m.dst.Session != "ax-review" || m.dst.WindowID != "" {
			t.Fatalf("%v: %q %q moves=%+v dst=%+v", args, stdout, stderr, m.moves, m.dst)
		}
		if len(args) == 2 && (code != 1 || !strings.Contains(stderr, "skip 22222222:")) || len(args) == 3 && (code != 0 || stderr != "") {
			t.Fatalf("%v: exit=%d stderr=%q", args, code, stderr)
		}
	}
}

func TestCLIEditRequiresCurrentOwner(t *testing.T) {
	isolate(t)
	const id = "11111111-0000-4000-8000-000000000001"
	p := mux.Pane{ID: "%1", Tag: id, SessionID: id, SessionVerified: true, PID: 123, Cmd: "claude", Locator: "work:1.0", Location: mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@1"}}
	other := p
	other.ID, other.PID, other.Locator = "%2", 124, "work:1.1"
	switched := p
	switched.SessionID = "other"
	cfg := loadConfig()
	row := session.Session{Details: session.Details{ID: id, Harness: "claude"}}
	for _, tc := range []struct {
		name  string
		panes []mux.Pane
	}{
		{"switched", []mux.Pane{switched}},
		{"ambiguous", []mux.Pane{p, other}},
		{"observed", []mux.Pane{p}},
		{"stale run", []mux.Pane{p}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			selected := row
			selected.ObservedOnly = tc.name == "observed"
			if tc.name == "stale run" {
				selected.Managed, selected.ManagedRunID = true, "expired"
			}
			rows := []session.Session{selected}
			m := &cliMoveMux{}
			m.panes = slices.Clone(tc.panes)
			if err := service.New(service.Options{Mux: m}).MoveLive(t.Context(), cfg, rows, id, "review", mux.Location{}); err == nil || len(m.moves) != 0 {
				t.Fatalf("moved unverified owner: %v %+v", err, m.moves)
			}
			k := &killMux{}
			k.panes = slices.Clone(tc.panes)
			if err := service.New(service.Options{Mux: k}).KillLocal(t.Context(), cfg, rows, id); err == nil || len(k.closed) != 0 {
				t.Fatalf("closed unverified owner: %v %+v", err, k.closed)
			}
		})
	}
	k := &killMux{}
	k.panes = []mux.Pane{p}
	svc := service.New(service.Options{Mux: k})
	k.panes[0].SessionVerified = false
	if err := svc.KillLocal(t.Context(), cfg, nil, id); err == nil || len(k.closed) != 0 {
		t.Fatalf("closed by unsaved tag: %v %+v", err, k.closed)
	}
	k.panes[0] = p
	if err := svc.KillLocal(t.Context(), cfg, nil, id); err != nil || !slices.Equal(k.closed, []string{p.ID}) {
		t.Fatalf("verified unsaved owner: %v %+v", err, k.closed)
	}
}

type killMux struct {
	inspectedPaneMux
	closed []string
	err    error
}

func (m *killMux) CloseWindow(id string) error {
	m.closed = append(m.closed, id)
	return m.err
}

func nativeKillFixture(t *testing.T) (*killMux, string) {
	t.Helper()
	isolate(t)
	m := &killMux{}
	m.panes = []mux.Pane{{
		ID: "%9", Locator: "fixture:1.0", Cmd: "claude", PID: os.Getpid(),
		Location: mux.Location{Instance: "1:1", SessionID: "$1", WindowID: "@1"},
	}}
	rows, _, _, err := adopt.Discover(m, nil, config.Default().HarnessNames())
	if err != nil || len(rows) != 1 || !adopt.IsNativeID(rows[0].ID) || rows[0].LivePane != "%9" {
		t.Fatalf("native discovery: rows=%+v err=%v", rows, err)
	}
	id := rows[0].ID
	if err := state.WriteHook(id, "working"); err != nil {
		t.Fatal(err)
	}
	return m, id
}

func nativeWorking(id string) bool {
	return state.ComputeAll([]session.Session{{Details: session.Details{ID: id}}}, map[string]string{id: "fixture:1.0"})[id].Activity == state.Working
}

func TestKillNativePaneWithoutProcessRecord(t *testing.T) {
	m, id := nativeKillFixture(t)
	if !nativeWorking(id) {
		t.Fatal("native activity missing before close")
	}
	if err := service.New(service.Options{Mux: m}).KillLocal(t.Context(), loadConfig(), nil, id); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(m.closed, []string{"%9"}) || m.reads != 3 {
		t.Fatalf("closed %v after %d inventories (list, resolve, verify)", m.closed, m.reads)
	}
	if nativeWorking(id) {
		t.Fatal("stale activity remains after successful stop")
	}
}

func TestKillRefusesUnverifiedPane(t *testing.T) {
	m, id := nativeKillFixture(t)
	uninspectable := struct{ mux.Multiplexer }{m}
	if err := service.New(service.Options{Mux: uninspectable}).KillLocal(t.Context(), loadConfig(), nil, id); err == nil {
		t.Fatal("closed without an inventory")
	}
	m.panes[0].PID++
	if err := service.New(service.Options{Mux: m}).KillLocal(t.Context(), loadConfig(), nil, id); err == nil {
		t.Fatal("closed a replacement process")
	}
	if len(m.closed) != 0 || !nativeWorking(id) {
		t.Fatalf("unverified stop changed activity or closed %v", m.closed)
	}
}

func TestKillFailureKeepsActivityAndReturnsNonzero(t *testing.T) {
	m, id := nativeKillFixture(t)
	m.err = errors.New("pane disappeared")
	old := exitFn
	t.Cleanup(func() { exitFn = old })
	code := 0
	exitFn = func(c int) { code = c }
	output := captureStderr(t, func() { App{mux: m}.Kill([]string{id}) })
	if code != 1 || !strings.Contains(output, "pane disappeared") || !reflect.DeepEqual(m.closed, []string{"%9"}) {
		t.Fatalf("failed stop: status=%d output=%q", code, output)
	}
	if !nativeWorking(id) {
		t.Fatal("failed stop cleared activity")
	}
	if err := service.New(service.Options{Mux: inactiveMux{}}).KillLocal(t.Context(), loadConfig(), nil, "unknown"); err == nil {
		t.Fatal("unknown process reported as stopped")
	}
}

func TestReadRejectsRetiredGroupFlagsBeforeRouting(t *testing.T) {
	old := exitFn
	t.Cleanup(func() { exitFn = old })
	for _, flag := range []string{"--run", "--group", "--hosts", "--federated", "--exclude", "--exclude-self", "--identity"} {
		t.Run(flag, func(t *testing.T) {
			code := 0
			exitFn = func(c int) { code = c }
			out := captureStderr(t, func() { App{}.Read([]string{"unknown-host/session", flag, "example"}) })
			if code != 2 || !strings.Contains(out, "retired") {
				t.Fatalf("code=%d, error=%q", code, out)
			}
		})
	}
}

func TestFollowEncodingPreservesOrderAndLimit(t *testing.T) {
	events := []follow.Event{{ID: "fixture", Event: "output", Cursor: 1}, {ID: "fixture", Event: "turn", Cursor: 2}, {ID: "fixture", Event: "exit", Cursor: 2}}
	for _, limit := range []int{-1, 0, 1, 2, 3, 4} {
		var output bytes.Buffer
		consumed, stopped := 0, false
		sequence := func(yield func(follow.Event) bool) {
			defer func() { stopped = true }()
			for _, event := range events {
				consumed++
				if !yield(event) {
					return
				}
			}
		}
		if err := encodeFollowEvents(&output, sequence, limit); err != nil {
			t.Fatal(err)
		}
		want := events
		if limit > 0 {
			want = want[:min(limit, len(want))]
		}
		var got []follow.Event
		decoder := json.NewDecoder(&output)
		for decoder.More() {
			var event follow.Event
			if err := decoder.Decode(&event); err != nil {
				t.Fatal(err)
			}
			got = append(got, event)
		}
		if !reflect.DeepEqual(got, want) || consumed != len(want) || !stopped {
			t.Fatalf("limit=%d: events=%+v consumed=%d stopped=%t", limit, got, consumed, stopped)
		}
	}
}

type failedFollowWriter struct{ err error }

func (w failedFollowWriter) Write([]byte) (int, error) { return 0, w.err }

func TestFollowEncodingReturnsWriteFailure(t *testing.T) {
	failure := errors.New("fixture output unavailable")
	consumed := 0
	events := func(yield func(follow.Event) bool) {
		for _, event := range []follow.Event{{Event: "output"}, {Event: "turn"}, {Event: "exit"}} {
			consumed++
			if !yield(event) {
				return
			}
		}
	}
	if err := encodeFollowEvents(failedFollowWriter{failure}, events, 0); !errors.Is(err, failure) || consumed != 1 {
		t.Fatalf("error=%v consumed=%d", err, consumed)
	}
}

func BenchmarkFollowEncoding(b *testing.B) {
	events := []follow.Event{{ID: "fixture", Event: "output", Cursor: 1}, {ID: "fixture", Event: "turn", Cursor: 2}, {ID: "fixture", Event: "exit", Cursor: 2}}
	var output bytes.Buffer
	b.ReportAllocs()
	for b.Loop() {
		output.Reset()
		if err := encodeFollowEvents(&output, slices.Values(events), 0); err != nil {
			b.Fatal(err)
		}
	}
}
