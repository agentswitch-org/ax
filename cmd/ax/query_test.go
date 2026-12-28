package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

type queryStubMux struct {
	inv mux.Inventory
}

func (m *queryStubMux) Active() bool                                            { return true }
func (m *queryStubMux) HasWindows() bool                                        { return true }
func (m *queryStubMux) Panes() []mux.Pane                                       { return slices.Clone(m.inv.Panes) }
func (m *queryStubMux) Inventory() (mux.Inventory, error)                       { return m.inv, nil }
func (m *queryStubMux) Focus(string) error                                      { return nil }
func (m *queryStubMux) Open(string, string, string, string, string, bool) error { return nil }
func (m *queryStubMux) Send(string, string, bool) error                         { return nil }
func (m *queryStubMux) Interrupt(string) error                                  { return nil }
func (m *queryStubMux) PaneTail(string, int) string                             { return "" }
func (m *queryStubMux) ReadScreen(string) (string, error)                       { return "", nil }
func (m *queryStubMux) MoveWindow(string, string) error                         { return nil }
func (m *queryStubMux) FocusLocation(mux.Location) (string, error)              { return "", nil }
func (m *queryStubMux) NewPane(mux.Location, string) error                      { return nil }
func (m *queryStubMux) CloseWindow(string) error                                { return nil }

func newSyntheticQueryService(t *testing.T) (*service.Service, config.Config, *sync.Mutex, *[]session.Session) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("AX_CONFIG", cfgPath)

	workDir := t.TempDir()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	var mu sync.Mutex
	sessions := []session.Session{
		{
			Details: session.Details{
				ID:      "sess-live-1",
				Harness: "claude",
				Title:   "Live <alpha> & \"quoted\", comma\nline2\x1b[31mRED\x1b[0m",
				Dir:     workDir,
				Last:    base.Add(3 * time.Hour),
				InTok:   1200,
				OutTok:  340,
			},
			Format: "claude",
		},
		{
			Details: session.Details{
				ID:      "sess-stop-1",
				Harness: "codex",
				Title:   "Stopped first =formula",
				Dir:     workDir,
				Last:    base.Add(2 * time.Hour),
				InTok:   500,
				OutTok:  100,
			},
			Format: "codex",
		},
		{
			Details: session.Details{
				ID:      "sess-stop-2",
				Harness: "pi",
				Title:   "Stopped second",
				Dir:     workDir,
				Last:    base.Add(1 * time.Hour),
				InTok:   900,
				OutTok:  250,
			},
			Format: "pi",
		},
	}

	loc := mux.Location{Instance: "1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &queryStubMux{
		inv: mux.Inventory{
			Scope:    "tmux:query-cli-test",
			Complete: true,
			Origin:   loc,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"sess-live-1"}}},
			Panes:    []mux.Pane{{ID: "%1", SessionID: "sess-live-1", Locator: "work:1.0", Location: loc, Cmd: "claude"}},
			LiveSessions: map[string]mux.Pane{
				"sess-live-1": {ID: "%1", SessionID: "sess-live-1", Locator: "work:1.0", Location: loc, Cmd: "claude"},
			},
		},
	}

	cfg := config.Default()
	cfg.Mux = "tmux"
	cfg.AutoStores = new(false)

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        fm,
		LocalOnly:  true,
		IndexSessions: func(config.Config) []session.Session {
			mu.Lock()
			defer mu.Unlock()
			out := slices.Clone(sessions)
			for i := range out {
				m := meta.Load(out[i].ID)
				if m.Archived {
					out[i].Archived = true
					out[i].ArchivedAt = m.ArchivedAt
					out[i].ArchiveOwner = m.ArchiveOwner
				}
			}
			return out
		},
	})
	return svc, cfg, &mu, &sessions
}

func TestQueryCLISQLitePagesAndStoredPatterns(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)
	const sql = `WITH x AS (SELECT id FROM sessions WHERE lower(id) LIKE '%stop_%')
SELECT id AS session_id, CASE WHEN id = 'sess-stop-1' THEN 7 ELSE 'two' END AS mixed FROM x ORDER BY id`
	run := func(args ...string) {
		t.Helper()
		var out, stderr bytes.Buffer
		flags := []string{"--local", "--json", "--all-pages", "--page-size", "1"}
		if code := runQueryCommandWithService(svc, cfg, append(flags, args...), nil, &out, &stderr); code != 0 {
			t.Fatalf("query failed: %s", stderr.String())
		}
		var resp service.AXQLResponse
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Entity != "query" || len(resp.SessionKeys) != 0 ||
			len(resp.ColumnTypes) != 2 || resp.ColumnTypes[1] != "unknown" || len(resp.Rows) != 2 ||
			!slices.Equal(resp.Rows[0], []any{"sess-stop-1", float64(7)}) || !slices.Equal(resp.Rows[1], []any{"sess-stop-2", "two"}) {
			t.Fatalf("unexpected generic pages: %s (%v)", out.String(), err)
		}
	}
	run(sql)
	if err := queryfile.Save("legacy", sql, false); err != nil {
		t.Fatal(err)
	}
	path, err := queryfile.Path("legacy")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--saved", "legacy"}, {"-f", path}, {"--file", "-"}, nil} {
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		var out, stderr bytes.Buffer
		code := runQueryCommandWithService(svc, cfg, args, f, &out, &stderr)
		f.Close()
		if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), "ESCAPE") {
			t.Fatalf("%v silently ran old LIKE: code=%d out=%s err=%s", args, code, out.String(), stderr.String())
		}
	}
	if err := queryfile.Save("legacy", "/* ax:sqlite */\n"+sql, true); err != nil {
		t.Fatal(err)
	}
	run("--saved", "legacy")
	run("-f", path)
}

func TestQueryCLISQLiteColumnOrderAndNativePatterns(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)
	for _, tt := range []struct {
		query string
		want  string
	}{
		{`WITH x AS (SELECT id FROM sessions) SELECT id AS k, NULL AS k, json_extract('{"n":3}', '$.n') AS n FROM x ORDER BY id LIMIT 1`, "k,k,n\nsess-live-1,,3\n"},
		{`SELECT id FROM sessions WHERE id LIKE '%STOP_%' ORDER BY id`, "id\nsess-stop-1\nsess-stop-2\n"},
		{`SELECT lower('ÄZ') AS l, upper('öz') AS u, trim('xyx', 'x') AS t`, "l,u,t\nÄz,öZ,y\n"},
		{`SELECT 'hit' AS v WHERE 'Äx' ILIKE '%ä%'`, "v\nhit\n"},
		{`WITH active AS (SELECT harness FROM sessions WHERE live) SELECT DISTINCT harness FROM active`, "harness\nclaude\n"},
		{`SELECT id, description FROM sessions WHERE LOWER(description) LIKE '%release%' ORDER BY id LIMIT 20`, "id,description\n"},
	} {
		var out, stderr bytes.Buffer
		code := runQueryCommandWithService(svc, cfg, []string{"--local", "--format", "csv", tt.query}, nil, &out, &stderr)
		if code != 0 || out.String() != tt.want {
			t.Errorf("%s: code=%d csv=%q want=%q stderr=%s", tt.query, code, out.String(), tt.want, stderr.String())
		}
	}
}

func TestQueryCLIInputSourcesAndFlagValidation(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)

	// Inline positional query string.
	var out, errBuf bytes.Buffer
	code := runQueryCommandWithService(svc, cfg, []string{"--format", "json", "SELECT id FROM sessions ORDER BY id ASC"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("inline query code=%d stderr=%s", code, errBuf.String())
	}
	var resp service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Rows) != 3 {
		t.Fatalf("inline json response = %s err=%v", out.String(), err)
	}

	// Query starting with `--` comment via `--` end-of-flags separator.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--json", "--", "-- comment\nSELECT id FROM sessions WHERE id = 'sess-stop-1'"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("comment query code=%d stderr=%s", code, errBuf.String())
	}
	resp = service.AXQLResponse{}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Rows) != 1 || resp.Rows[0][0] != "sess-stop-1" {
		t.Fatalf("comment query response = %s err=%v", out.String(), err)
	}

	// File input (-f file.axql).
	qFile := filepath.Join(t.TempDir(), "active.axql")
	if err := os.WriteFile(qFile, []byte("SELECT id, harness FROM sessions WHERE live = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"-f", qFile, "--format", "json"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("-f query code=%d stderr=%s", code, errBuf.String())
	}
	resp = service.AXQLResponse{}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Rows) != 1 || resp.Rows[0][0] != "sess-live-1" {
		t.Fatalf("-f response = %s err=%v", out.String(), err)
	}

	// Stdin input (implicit piped stdin and explicit -f -).
	for _, args := range [][]string{{"--json"}, {"-f", "-", "--json"}} {
		out.Reset()
		errBuf.Reset()
		code = runQueryCommandWithService(svc, cfg, args, strings.NewReader("SELECT id FROM sessions WHERE harness = 'pi'\n"), &out, &errBuf)
		if code != 0 {
			t.Fatalf("stdin %v code=%d stderr=%s", args, code, errBuf.String())
		}
		resp = service.AXQLResponse{}
		if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Rows) != 1 || resp.Rows[0][0] != "sess-stop-2" {
			t.Fatalf("stdin %v response = %s err=%v", args, out.String(), err)
		}
	}

	// Saved query (--saved NAME).
	if err := queryfile.Save("stopped-only", "SELECT id FROM sessions WHERE live = false ORDER BY id ASC\n", false); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--saved", "stopped-only", "--json"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("--saved code=%d stderr=%s", code, errBuf.String())
	}
	resp = service.AXQLResponse{}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || len(resp.Rows) != 2 {
		t.Fatalf("--saved response = %s err=%v", out.String(), err)
	}

	// Help returns 0.
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommandWithService(svc, cfg, []string{"--help"}, nil, &out, &errBuf); code != 0 || !strings.Contains(out.String(), "--confirm") {
		t.Fatalf("--help code=%d out=%s", code, out.String())
	}

	// Invalid flag combinations fail closed with exit 2.
	for _, badArgs := range [][]string{
		{"--unknown-flag"},
		{"--format", "xml", "SELECT id FROM sessions"},
		{"--json", "--format", "csv", "SELECT id FROM sessions"},
		{"--page-size", "0", "SELECT id FROM sessions"},
		{"--page-size", "-5", "SELECT id FROM sessions"},
		{"--confirm", "", "UPDATE sessions SET status = 'archived' WHERE live = false"},
		{"--confirm", "tok", "--page-size", "10", "SELECT id FROM sessions"},
		{"--confirm", "tok", "--all-pages", "SELECT id FROM sessions"},
		{"--all-pages", "--cursor", "abc", "SELECT id FROM sessions"},
		{"-f", qFile, "--saved", "stopped-only"},
		{"--list", "--confirm", "tok"},
		{"--edit", "foo", "--json"},
		{"SELECT id FROM sessions", "extra"},
		{"--saved", "bad.axql"},
	} {
		out.Reset()
		errBuf.Reset()
		if code := runQueryCommandWithService(svc, cfg, badArgs, nil, &out, &errBuf); code != 2 {
			t.Errorf("bad args %v: code=%d, want 2 (stderr=%s)", badArgs, code, errBuf.String())
		}
	}
}

func TestCheckInboundSSHPeerPolicy(t *testing.T) {
	roCfg := config.Config{PeerPolicy: config.PeerPolicyConfig{ReadOnly: true}}
	interactCfg := config.Config{PeerPolicy: config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionInteract}}}
	metaCfg := config.Config{PeerPolicy: config.PeerPolicyConfig{Scopes: []string{service.ScopeMetadataWrite}}}
	lifeCfg := config.Config{PeerPolicy: config.PeerPolicyConfig{Scopes: []string{service.ScopeSessionLifecycle}}}

	// Local human invocations (unset or non-ssh prefix) are 100% unaffected even under read_only.
	for _, origin := range []string{"", "cli.0123456789abcdef0123456789abcdef"} {
		for _, verb := range []string{"send", "permissions", "tag", "archive", "unarchive", "new", "attach", "kill"} {
			if err := checkInboundSSHPeerPolicy(roCfg, origin, actionVerb, verb, []string{"s1"}); err != nil {
				t.Fatalf("local origin %q verb %q unexpectedly blocked: %v", origin, verb, err)
			}
		}
	}

	const sshOrigin = "ssh:cli.0123456789abcdef0123456789abcdef"
	loc := config.Config{PeerPolicy: config.PeerPolicyConfig{Scopes: []string{service.ScopeLocationWrite}}}
	if !errors.Is(checkInboundSSHPeerPolicy(loc, sshOrigin, actionVerb, "move", []string{"s1"}), service.ErrForbidden) ||
		checkInboundSSHPeerPolicy(lifeCfg, sshOrigin, actionVerb, "move", []string{"s1"}) != nil {
		t.Fatal("moving a Session requires lifecycle permission, not Location creation")
	}

	// Read-only peer policy denies all mutating SSH CLI commands while allowing read-only ones.
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"send", []string{"s1", "--", "hi"}},
		{"permissions", []string{"s1", "on"}},
		{"tag", []string{"s1", "--name=x"}},
		{"archive", []string{"s1"}},
		{"unarchive", []string{"s1"}},
		{"new", []string{"--detach", "--dir=/tmp", "claude"}},
		{"attach", []string{"--detach", "s1"}},
		{"kill", []string{"s1"}},
		{"convert", []string{"--import-ir", "--to=codex"}},
	} {
		err := checkInboundSSHPeerPolicy(roCfg, sshOrigin, actionVerb, tc.verb, tc.args)
		if !errors.Is(err, service.ErrForbidden) || !strings.Contains(err.Error(), "forbidden: peer policy denies") {
			t.Fatalf("read_only SSH %s %v = %v, want ErrForbidden", tc.verb, tc.args, err)
		}
	}
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"list", []string{"--json"}},
		{"read", []string{"s1"}},
		{"search", []string{"--json", "foo"}},
		{"convert", []string{"--export-ir", "--", "s1"}},
		{"kill", []string{"--help"}},
	} {
		if err := checkInboundSSHPeerPolicy(roCfg, sshOrigin, actionVerb, tc.verb, tc.args); err != nil {
			t.Fatalf("read_only SSH %s %v should be allowed, got %v", tc.verb, tc.args, err)
		}
	}

	// Scope-specific checks.
	if err := checkInboundSSHPeerPolicy(interactCfg, sshOrigin, actionVerb, "send", []string{"s1", "--", "hi"}); err != nil {
		t.Fatalf("interact-only send err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(interactCfg, sshOrigin, actionVerb, "send", []string{"--resume", "s1", "--", "hi"}); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("interact-only send --resume err = %v, want ErrForbidden", err)
	}
	if err := checkInboundSSHPeerPolicy(interactCfg, sshOrigin, actionVerb, "permissions", []string{"s1", "on"}); err != nil {
		t.Fatalf("interact-only permissions err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(interactCfg, sshOrigin, actionVerb, "tag", []string{"s1"}); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("interact-only tag err = %v, want ErrForbidden", err)
	}
	if err := checkInboundSSHPeerPolicy(metaCfg, sshOrigin, actionVerb, "tag", []string{"s1"}); err != nil {
		t.Fatalf("meta-only tag err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(metaCfg, sshOrigin, actionVerb, "archive", []string{"s1"}); err != nil {
		t.Fatalf("meta-only archive err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(metaCfg, sshOrigin, actionVerb, "unarchive", []string{"s1"}); err != nil {
		t.Fatalf("meta-only unarchive err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(metaCfg, sshOrigin, actionVerb, "kill", []string{"s1"}); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("meta-only kill err = %v, want ErrForbidden", err)
	}
	if err := checkInboundSSHPeerPolicy(lifeCfg, sshOrigin, actionVerb, "new", []string{"--detach"}); err != nil {
		t.Fatalf("lifecycle-only new err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(lifeCfg, sshOrigin, actionVerb, "attach", []string{"--detach", "s1"}); err != nil {
		t.Fatalf("lifecycle-only attach err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(lifeCfg, sshOrigin, actionVerb, "kill", []string{"s1"}); err != nil {
		t.Fatalf("lifecycle-only kill err = %v", err)
	}
	if err := checkInboundSSHPeerPolicy(lifeCfg, sshOrigin, actionVerb, "send", []string{"s1"}); !errors.Is(err, service.ErrForbidden) {
		t.Fatalf("lifecycle-only send err = %v, want ErrForbidden", err)
	}

	// Stable shared marker (config.SSHPeerPolicyOrigin = "ssh:peer") enforces
	// [peer_policy] identically on interactive attach and new commands.
	peerOrigin := config.SSHPeerPolicyOrigin
	for _, tc := range []struct {
		verb string
		args []string
	}{
		{"attach", []string{"s1"}},
		{"attach", []string{"s1", "--args", ""}},
		{"attach", []string{"s1", "--yolo"}},
		{"new", nil},
		{"new", []string{"--popup-vim=true"}},
		{"new", []string{"--with-args"}},
	} {
		for _, denied := range []config.Config{roCfg, interactCfg, metaCfg} {
			if err := checkInboundSSHPeerPolicy(denied, peerOrigin, actionVerb, tc.verb, tc.args); !errors.Is(err, service.ErrForbidden) {
				t.Fatalf("ssh:peer %s %v under %+v = %v, want ErrForbidden", tc.verb, tc.args, denied.PeerPolicy, err)
			}
		}
		if err := checkInboundSSHPeerPolicy(lifeCfg, peerOrigin, actionVerb, tc.verb, tc.args); err != nil {
			t.Fatalf("ssh:peer %s %v under lifecycle policy = %v, want nil", tc.verb, tc.args, err)
		}
	}
}

func TestWriteQueryResponseRendersRemoteHost(t *testing.T) {
	// Table preview renders Host clearly alongside Preview and Confirm.
	var out, errBuf bytes.Buffer
	resp := service.AXQLResponse{
		Kind:            "create",
		Entity:          "locations",
		Host:            "devbox",
		Columns:         []string{"name", "action"},
		Rows:            [][]any{{"work", "create"}},
		Preview:         "Preview: create live remote (devbox) session \"work\" (Client: tmux).",
		Confirm:         "axqlr1.tok",
		RequiresConfirm: true,
	}
	if err := writeQueryResponse(&out, &errBuf, "table", resp); err != nil {
		t.Fatalf("table writeQueryResponse: %v", err)
	}
	if !strings.Contains(out.String(), "Host: devbox\n") || !strings.Contains(out.String(), "Preview: create live remote (devbox)") {
		t.Fatalf("table output missing host rendering:\n%s", out.String())
	}

	// Table SELECT with Host also renders Host on stdout.
	out.Reset()
	errBuf.Reset()
	selResp := service.AXQLResponse{
		Kind:    "select",
		Entity:  "sessions",
		Host:    "devbox",
		Columns: []string{"id"},
		Rows:    [][]any{{"s1"}},
	}
	if err := writeQueryResponse(&out, &errBuf, "table", selResp); err != nil {
		t.Fatalf("table SELECT writeQueryResponse: %v", err)
	}
	if !strings.Contains(out.String(), "Host: devbox\n") {
		t.Fatalf("table SELECT output missing Host:\n%s", out.String())
	}

	// CSV keeps stdout strictly RFC 4180 CSV and emits host note on stderr.
	out.Reset()
	errBuf.Reset()
	if err := writeQueryResponse(&out, &errBuf, "csv", resp); err != nil {
		t.Fatalf("csv writeQueryResponse: %v", err)
	}
	recs, err := csv.NewReader(&out).ReadAll()
	if err != nil || len(recs) != 2 {
		t.Fatalf("csv output corrupted: %q (%v)", out.String(), err)
	}
	if !strings.Contains(errBuf.String(), "ax query: host: devbox") {
		t.Fatalf("csv stderr missing host sidecar note: %q", errBuf.String())
	}
}

func TestQueryCLIOutputFormatsAndExactValues(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)
	query := "SELECT id, title, live, in_tokens, updated_timestamp FROM sessions ORDER BY id ASC"

	// JSON: exact types, unescaped <>&, exact timestamps.
	var out, errBuf bytes.Buffer
	code := runQueryCommandWithService(svc, cfg, []string{"--format", "json", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("json code=%d stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), `\u003c`) || strings.Contains(out.String(), `\u0026`) {
		t.Fatalf("json HTML-escaped exact characters: %s", out.String())
	}
	dec := json.NewDecoder(&out)
	dec.UseNumber()
	var parsed map[string]any
	if err := dec.Decode(&parsed); err != nil {
		t.Fatalf("decode json: %v", err)
	}
	rows := parsed["rows"].([]any)
	first := rows[0].([]any)
	if first[0] != "sess-live-1" || first[2] != true || first[3].(json.Number).String() != "1200" {
		t.Fatalf("unexpected exact JSON row: %#v", first)
	}
	if first[1] != "Live <alpha> & \"quoted\", comma\nline2\x1b[31mRED\x1b[0m" {
		t.Fatalf("JSON string value altered: %q", first[1])
	}

	// CSV: safe RFC 4180 encoding and exact round-trip values (commas, quotes, newlines, =formula).
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "csv", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("csv code=%d stderr=%s", code, errBuf.String())
	}
	csvRows, err := csv.NewReader(&out).ReadAll()
	if err != nil {
		t.Fatalf("parse csv: %v\nraw:\n%s", err, out.String())
	}
	if len(csvRows) != 4 {
		t.Fatalf("csv row count = %d, want 4 (header + 3)", len(csvRows))
	}
	if !slices.Equal(csvRows[0], []string{"id", "title", "live", "in_tokens", "updated_timestamp"}) {
		t.Fatalf("csv header = %v", csvRows[0])
	}
	if csvRows[1][1] != "Live <alpha> & \"quoted\", comma\nline2\x1b[31mRED\x1b[0m" || csvRows[1][2] != "true" || csvRows[1][3] != "1200" {
		t.Fatalf("csv row 1 exact values mismatch: %#v", csvRows[1])
	}
	if csvRows[2][1] != "Stopped first =formula" || csvRows[2][2] != "false" {
		t.Fatalf("csv row 2 exact values mismatch: %#v", csvRows[2])
	}

	// Table: aligned and escapes terminal control sequences (no raw ESC).
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "table", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("table code=%d stderr=%s", code, errBuf.String())
	}
	tableText := out.String()
	if strings.ContainsRune(tableText, '\x1b') {
		t.Fatalf("table output leaked raw ESC byte: %q", tableText)
	}
	if !strings.Contains(tableText, `\x1b[31mRED\x1b[0m`) || !strings.Contains(tableText, `\nline2`) {
		t.Fatalf("table output did not escape control sequences cleanly:\n%s", tableText)
	}
}

func TestQueryCLIPagingAndAllPages(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)
	query := "SELECT id FROM sessions ORDER BY id ASC"

	// Manual page 1 -> page 2 via --cursor (JSON).
	var out, errBuf bytes.Buffer
	code := runQueryCommandWithService(svc, cfg, []string{"--format", "json", "--page-size", "2", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("page 1 code=%d stderr=%s", code, errBuf.String())
	}
	var p1 service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &p1); err != nil {
		t.Fatal(err)
	}
	if len(p1.Rows) != 2 || p1.Total != 3 || p1.NextCursor == "" {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "json", "--page-size", "2", "--cursor", p1.NextCursor, query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("page 2 code=%d stderr=%s", code, errBuf.String())
	}
	var p2 service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &p2); err != nil {
		t.Fatal(err)
	}
	if len(p2.Rows) != 1 || p2.NextCursor != "" || p2.Rows[0][0] != "sess-stop-2" {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--cursor", " " + p1.NextCursor, query}, nil, &out, &errBuf)
	if code == 0 || out.Len() != 0 || !strings.Contains(errBuf.String(), "cursor") {
		t.Fatalf("noncanonical cursor: code=%d stdout=%q stderr=%q", code, out.String(), errBuf.String())
	}

	// Single-page CSV keeps stdout valid CSV and emits cursor hint to stderr.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "csv", "--page-size", "2", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("csv page 1 code=%d stderr=%s", code, errBuf.String())
	}
	csvPage1, err := csv.NewReader(&out).ReadAll()
	if err != nil || len(csvPage1) != 3 {
		t.Fatalf("csv page 1 invalid: rows=%v err=%v", csvPage1, err)
	}
	if !strings.Contains(errBuf.String(), "--cursor ") {
		t.Fatalf("expected next cursor hint on stderr, got %q", errBuf.String())
	}

	// --all-pages in CSV produces single header + all 3 rows.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "csv", "--page-size", "1", "--all-pages", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("csv all-pages code=%d stderr=%s", code, errBuf.String())
	}
	allCSV, err := csv.NewReader(&out).ReadAll()
	if err != nil || len(allCSV) != 4 {
		t.Fatalf("csv all-pages = %v, err=%v", allCSV, err)
	}
	if allCSV[1][0] != "sess-live-1" || allCSV[2][0] != "sess-stop-1" || allCSV[3][0] != "sess-stop-2" {
		t.Fatalf("csv all-pages rows = %v", allCSV)
	}

	// --all-pages in JSON produces a single valid JSON response with all rows, no next_cursor, and no stale expires_at.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "json", "--page-size", "1", "--all-pages", query}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("json all-pages code=%d stderr=%s", code, errBuf.String())
	}
	if strings.Contains(out.String(), `"expires_at"`) {
		t.Fatalf("json all-pages leaked stale expires_at:\n%s", out.String())
	}
	var allJSON service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &allJSON); err != nil {
		t.Fatalf("json all-pages invalid JSON: %v\n%s", err, out.String())
	}
	if len(allJSON.Rows) != 3 || len(allJSON.Keys) != 3 || allJSON.NextCursor != "" || !allJSON.ExpiresAt.IsZero() {
		t.Fatalf("json all-pages = %+v", allJSON)
	}

	// --all-pages in CSV must not write truncated CSV to stdout when page 2 fails.
	out.Reset()
	errBuf.Reset()
	pageNum := 0
	code = runQueryAllPagesWith(context.Background(), query, queryCLIOptions{
		format:   "csv",
		pageSize: 1,
		allPages: true,
	}, &out, &errBuf, func(ctx context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
		pageNum++
		if pageNum == 2 {
			// Tamper with the page-2 cursor so real Service.AXQL rejects it mid-stream.
			req.Cursor += "tampered"
		}
		return svc.AXQL(ctx, req, true)
	})
	if code == 0 {
		t.Fatal("expected mid-stream CSV all-pages error to exit nonzero")
	}
	if out.Len() != 0 {
		t.Fatalf("mid-stream CSV all-pages leaked truncated stdout: %q", out.String())
	}
	if !strings.Contains(errBuf.String(), "ax query:") {
		t.Fatalf("expected error diagnostic on stderr, got %q", errBuf.String())
	}
}

func TestQueryAllPagesRejectsIncompleteHistory(t *testing.T) {
	for _, format := range []string{"json", "csv"} {
		for _, problem := range []string{"missing cursor", "wrong host", "missing owner", "wrong total"} {
			var out, stderr bytes.Buffer
			code := runQueryAllPagesWith(t.Context(), "SELECT content FROM messages", queryCLIOptions{format: format, allPages: true},
				&out, &stderr, func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
					resp := service.AXQLResponse{Kind: "select", Entity: "messages", Columns: []string{"content"},
						Rows: [][]any{{"turn"}}, Keys: []string{"k1"}, SessionKeys: []string{"id"}, Total: 2, PageSize: 1}
					if req.Cursor == "" {
						resp.NextCursor, resp.HasMore = "page2", true
						if problem == "missing cursor" {
							resp.NextCursor = ""
						}
					} else {
						resp.Keys = []string{"k2"}
						switch problem {
						case "wrong host":
							resp.Host = "other"
						case "missing owner":
							resp.SessionKeys = nil
						case "wrong total":
							resp.Total = 3
						}
					}
					return resp, nil
				})
			if code == 0 || out.Len() != 0 {
				t.Fatalf("%s %s returned a partial result: %s", format, problem, out.String())
			}
		}
	}
}

func TestQueryAllPagesPreservesMessageOwners(t *testing.T) {
	var out, stderr bytes.Buffer
	owners := []string{"first", "first", "peer/second"}
	i := 0
	code := runQueryAllPagesWith(t.Context(), "SELECT content FROM messages", queryCLIOptions{
		format: "json", pageSize: 1, allPages: true,
	}, &out, &stderr, func(context.Context, service.AXQLRequest) (service.AXQLResponse, error) {
		page := service.AXQLResponse{
			Kind: "select", Entity: "messages", Columns: []string{"content"},
			Rows: [][]any{{"reply"}}, Keys: []string{"message-" + string(rune('a'+i))},
			SessionKeys: owners[i : i+1], Total: len(owners), PageSize: 1,
		}
		i++
		if i < len(owners) {
			page.NextCursor = page.Keys[0]
			page.HasMore = true
		}
		return page, nil
	})
	var result service.AXQLResponse
	if code != 0 || json.Unmarshal(out.Bytes(), &result) != nil || !slices.Equal(result.SessionKeys, owners) {
		t.Fatalf("lost message owners: %s %s", out.String(), stderr.String())
	}
}

func TestQueryCLISizeLimitParityAndPartialArchiveError(t *testing.T) {
	if queryfile.MaxBytes != axql.DefaultLimits().MaxQueryBytes {
		t.Fatalf("queryfile.MaxBytes=%d != axql MaxQueryBytes=%d", queryfile.MaxBytes, axql.DefaultLimits().MaxQueryBytes)
	}

	svc, cfg, _, _ := newSyntheticQueryService(t)

	// Oversized file (> 8 KiB) fails with exit 2.
	oversized := filepath.Join(t.TempDir(), "too-big.axql")
	if err := os.WriteFile(oversized, []byte(strings.Repeat("a", queryfile.MaxBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errBuf bytes.Buffer
	if code := runQueryCommandWithService(svc, cfg, []string{"-f", oversized}, nil, &out, &errBuf); code != 2 {
		t.Fatalf("oversized -f code=%d, want 2 (stderr=%s)", code, errBuf.String())
	}

	// Trigger a genuine partial archive failure in isolated state by obstructing
	// one session's metadata file path with a directory after preview.
	updateQuery := "UPDATE sessions SET status = 'archived' WHERE live = false"
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommandWithService(svc, cfg, []string{"--json", updateQuery}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("preview code=%d stderr=%s", code, errBuf.String())
	}
	var prev service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &prev); err != nil || prev.Confirm == "" {
		t.Fatalf("preview response = %s err=%v", out.String(), err)
	}

	obstructPath := filepath.Join(axdir.State("meta"), "sess-stop-2.json")
	if err := os.MkdirAll(obstructPath, 0o700); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	errBuf.Reset()
	code := runQueryCommandWithService(svc, cfg, []string{"--json", "--confirm", prev.Confirm, updateQuery}, nil, &out, &errBuf)
	if code != 1 {
		t.Fatalf("partial archive code=%d, want 1 (stdout=%s stderr=%s)", code, out.String(), errBuf.String())
	}
	var partial struct {
		Code    string   `json:"code"`
		Error   string   `json:"error"`
		Applied int      `json:"applied"`
		Failed  []string `json:"failed"`
	}
	if err := json.Unmarshal(out.Bytes(), &partial); err != nil {
		t.Fatalf("partial JSON decode: %v\nstdout=%s\nstderr=%s", err, out.String(), errBuf.String())
	}
	if partial.Code != string(service.AXQLErrPartial) || partial.Applied != 1 || !slices.Equal(partial.Failed, []string{"sess-stop-2"}) {
		t.Fatalf("unexpected partial JSON: %+v", partial)
	}
	if !strings.Contains(errBuf.String(), "applied=1") || !strings.Contains(errBuf.String(), "sess-stop-2") {
		t.Fatalf("partial stderr missing counts/keys: %q", errBuf.String())
	}
	if !meta.Load("sess-stop-1").Archived {
		t.Fatal("expected sess-stop-1 to be archived in partial batch")
	}
}

func TestQueryCLIDeletePreviewAndConfirm(t *testing.T) {
	svc, cfg, _, rows := newSyntheticQueryService(t)
	file := filepath.Join(t.TempDir(), "saved.jsonl")
	if err := os.WriteFile(file, []byte("saved"), 0o600); err != nil {
		t.Fatal(err)
	}
	(*rows)[1].File = file
	(*rows)[1].Harness, (*rows)[1].Format = "fixture", "fixture"
	const query = "DELETE FROM sessions WHERE id = 'sess-stop-1'"
	run := func(args ...string) service.AXQLResponse {
		t.Helper()
		var out, stderr bytes.Buffer
		var resp service.AXQLResponse
		if code := runQueryCommandWithService(svc, cfg, append([]string{"--local", "--json"}, args...), nil, &out, &stderr); code != 0 || json.Unmarshal(out.Bytes(), &resp) != nil {
			t.Fatalf("query failed: %d %s %s", code, stderr.String(), out.String())
		}
		return resp
	}
	prev := run(query)
	if prev.Kind != "delete" || !prev.RequiresConfirm || prev.Confirm == "" || prev.Applied != 0 || !slices.Equal(prev.Keys, []string{"sess-stop-1"}) {
		t.Fatalf("preview: %+v", prev)
	}
	if receipt := run("--confirm", prev.Confirm, query); receipt.Applied != 1 || receipt.Rows[0][2] != "deleted" {
		t.Fatalf("receipt: %+v", receipt)
	}
	if result := run("SELECT id FROM sessions WHERE id = 'sess-stop-1'"); result.Total != 0 {
		t.Fatalf("deleted record still present: %+v", result)
	}
}

func TestQueryCLIUpdatePreviewAndConfirmSafety(t *testing.T) {
	svc, cfg, _, _ := newSyntheticQueryService(t)
	updateQuery := "UPDATE sessions SET status = 'archived' WHERE live = false"

	// Default UPDATE previews only; no mutation occurs without --confirm.
	var out, errBuf bytes.Buffer
	code := runQueryCommandWithService(svc, cfg, []string{"--format", "json", updateQuery}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("update preview code=%d stderr=%s", code, errBuf.String())
	}
	var preview service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &preview); err != nil {
		t.Fatal(err)
	}
	if preview.Applied != 0 || preview.Confirm == "" || preview.Preview == "" || preview.Total != 2 {
		t.Fatalf("unexpected preview response: %+v", preview)
	}
	if meta.Load("sess-stop-1").Archived || meta.Load("sess-stop-2").Archived {
		t.Fatal("preview unexpectedly mutated session archive state")
	}

	// Table preview prints both preview summary and confirm fingerprint.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "table", updateQuery}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("table preview code=%d stderr=%s", code, errBuf.String())
	}
	if !strings.Contains(out.String(), "Preview:") || !strings.Contains(out.String(), "--confirm ") {
		t.Fatalf("table preview missing guidance/token:\n%s", out.String())
	}

	// Bogus confirmation fingerprint is rejected with zero mutation.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--confirm", "not-a-valid-token", updateQuery}, nil, &out, &errBuf)
	if code == 0 {
		t.Fatal("expected bogus --confirm to fail")
	}
	if meta.Load("sess-stop-1").Archived {
		t.Fatal("bogus --confirm mutated session")
	}

	// Explicit valid confirmation fingerprint applies cleanly.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--format", "json", "--confirm", preview.Confirm, updateQuery}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("confirm apply code=%d stderr=%s", code, errBuf.String())
	}
	var applied service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &applied); err != nil {
		t.Fatal(err)
	}
	if applied.Applied != 2 {
		t.Fatalf("expected Applied=2, got %+v", applied)
	}
	if !meta.Load("sess-stop-1").Archived || !meta.Load("sess-stop-2").Archived {
		t.Fatal("confirmed sessions were not archived")
	}
	if meta.Load("sess-live-1").Archived {
		t.Fatal("live session was unexpectedly archived")
	}

	// Replaying the same single-use confirmation fingerprint must fail closed.
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommandWithService(svc, cfg, []string{"--confirm", preview.Confirm, updateQuery}, nil, &out, &errBuf); code == 0 {
		t.Fatal("expected replayed --confirm token to fail")
	}

	// UPDATE matching a live session must fail closed without mutating.
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommandWithService(svc, cfg, []string{"UPDATE sessions SET status = 'archived' WHERE id = 'sess-live-1'"}, nil, &out, &errBuf); code == 0 {
		t.Fatal("expected live session UPDATE to fail")
	}
}

func TestQueryCLIListAndEditEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test editor script uses POSIX /bin/sh")
	}
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// Empty --list returns [] in JSON.
	var out, errBuf bytes.Buffer
	if code := runQueryCommand(config.Default(), []string{"--list", "--json"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("--list empty code=%d stderr=%s", code, errBuf.String())
	}
	if strings.TrimSpace(out.String()) != "{\n  \"queries\": []\n}" {
		t.Fatalf("--list empty json = %q", out.String())
	}

	// Fake editor script that writes a valid AXQL query to $1.
	binDir := t.TempDir()
	editorScript := filepath.Join(binDir, "fake-editor")
	script := "#!/bin/sh\nprintf 'SELECT id, status FROM sessions WHERE live = true\\n' > \"$1\"\n"
	if err := os.WriteFile(editorScript, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", editorScript)
	t.Setenv("EDITOR", "")

	out.Reset()
	errBuf.Reset()
	if code := runQueryCommand(config.Default(), []string{"--edit", "active-live"}, strings.NewReader(""), &out, &errBuf); code != 0 {
		t.Fatalf("--edit create code=%d stderr=%s", code, errBuf.String())
	}
	got, err := queryfile.Load("active-live")
	if err != nil || got != "SELECT id, status FROM sessions WHERE live = true\n" {
		t.Fatalf("saved edited query = (%q, %v)", got, err)
	}

	// Verify --list table, csv, json show the saved query name without .axql extension.
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommand(config.Default(), []string{"--list"}, nil, &out, &errBuf); code != 0 || strings.TrimSpace(out.String()) != "active-live" {
		t.Fatalf("--list table = (%d, %q, %q)", code, out.String(), errBuf.String())
	}
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommand(config.Default(), []string{"--list", "--format", "csv"}, nil, &out, &errBuf); code != 0 {
		t.Fatalf("--list csv code=%d stderr=%s", code, errBuf.String())
	}
	csvList, err := csv.NewReader(&out).ReadAll()
	if err != nil || len(csvList) != 2 || csvList[0][0] != "name" || csvList[1][0] != "active-live" {
		t.Fatalf("--list csv = %v, err=%v", csvList, err)
	}

	// Failing editor leaves saved query untouched.
	failScript := filepath.Join(binDir, "fail-editor")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\nprintf 'CORRUPT' > \"$1\"\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", failScript)
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommand(config.Default(), []string{"--edit", "active-live"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected failing editor to exit non-zero")
	}
	if after, err := queryfile.Load("active-live"); err != nil || after != got {
		t.Fatalf("failing editor modified saved query: %q, %v", after, err)
	}

	// Symlinked saved query is refused BEFORE invoking editor.
	marker := filepath.Join(t.TempDir(), "editor-ran")
	markerScript := filepath.Join(binDir, "marker-editor")
	if err := os.WriteFile(markerScript, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VISUAL", markerScript)
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(queryfile.Dir(), "sym.axql")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommand(config.Default(), []string{"--edit", "sym"}, strings.NewReader(""), &out, &errBuf); code == 0 {
		t.Fatal("expected --edit on symlinked query to fail")
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("editor was invoked despite symlinked saved query")
	}
}

type queryPlaceStubMux struct {
	queryStubMux
	mu       sync.Mutex
	members  []string
	nextSess int
	nextWin  int
	created  []string
	placed   []mux.AgentPlacement
}

func (m *queryPlaceStubMux) Inventory() (mux.Inventory, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	inv := m.inv
	inv.Panes = slices.Clone(inv.Panes)
	inv.Windows = make(map[string]mux.LocationRecord, len(m.inv.Windows))
	for k, v := range m.inv.Windows {
		inv.Windows[k] = v
	}
	return inv, nil
}

func (m *queryPlaceStubMux) ActiveMembers() []string {
	return slices.Clone(m.members)
}

func (m *queryPlaceStubMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.created = append(m.created, parent.Instance+"|"+name)
	m.nextSess++
	sessID := "$1" + string(rune('0'+m.nextSess))
	inst := parent.Instance
	if owner, rest, ok := mux.UnwrapLocation(parent); ok && rest.Instance == "" {
		inst = owner + "::cli-place-" + owner
	} else if inst == "" {
		inst = "cli-place-tmux"
	}
	loc := mux.Location{Instance: inst, SessionID: sessID, Session: name}
	win := loc
	win.WindowID = "@1" + string(rune('0'+m.nextSess))
	win.Window = "shell"
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	return loc, nil
}

func (m *queryPlaceStubMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func (m *queryPlaceStubMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.placed = append(m.placed, req)
	m.nextWin++
	win := mux.Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   dst.Session,
		WindowID:  "@2" + string(rune('0'+m.nextWin)),
		Window:    req.Title,
	}
	m.inv.Windows[win.Key()] = mux.LocationRecord{Location: win}
	paneID := req.Pane
	if paneID == "" {
		paneID = "tmux::%2" + string(rune('0'+m.nextWin))
	}
	for i := range m.inv.Panes {
		if m.inv.Panes[i].ID == paneID {
			m.inv.Panes[i].Location = win
		}
	}
	return win, paneID, nil
}

func TestQueryCLICreateLocationAndPlacementFlow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	workDir := t.TempDir()
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

	origin := mux.Location{Instance: "tmux::cli-place-tmux", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &queryPlaceStubMux{
		members: []string{"tmux", "rex", "tern"},
		queryStubMux: queryStubMux{
			inv: mux.Inventory{
				Scope:      "composite:tmux+rex+tern",
				Complete:   true,
				Origin:     origin,
				OriginPane: "tmux::%1",
				Windows:    map[string]mux.LocationRecord{origin.Key(): {Location: origin}},
				Panes: []mux.Pane{
					{ID: "tmux::%1", Locator: "tmux:work:1.0", Location: origin, PID: os.Getpid(), Cmd: "zsh"},
					{ID: "tmux::%2", Locator: "tmux:work:1.1", Location: origin, PID: os.Getpid(), Cmd: "codex", Agent: "codex", SessionID: "cli-live-1", SessionVerified: true, Tag: "cli-live-1"},
				},
			},
		},
	}
	cfg := config.Default()
	cfg.Mux = "all"
	cfg.AutoStores = new(false)

	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		Mux:        fm,
		LocalOnly:  true,
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{
				Details: session.Details{ID: "cli-live-1", Harness: "codex", Dir: workDir, Title: "CLI Live"},
				Format:  "codex",
				Created: base.Add(-2 * time.Hour),
			}}
		},
	})

	// 1. Bare CREATE LOCATION 'axql_test'; in composite resolves verified calling mux via CLI AllowCallerMux.
	var out, errBuf bytes.Buffer
	code := runQueryCommandWithService(svc, cfg, []string{"--json", "CREATE LOCATION 'axql_test';"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("CREATE preview code=%d stderr=%s", code, errBuf.String())
	}
	var cPrev service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &cPrev); err != nil || cPrev.Kind != "create" || cPrev.DestinationMux != "tmux" || cPrev.Confirm == "" || cPrev.Applied != 0 {
		t.Fatalf("unexpected CREATE preview: %s (err=%v)", out.String(), err)
	}

	// Table preview renders preview text and --confirm guidance.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"CREATE LOCATION 'axql_test';"}, nil, &out, &errBuf)
	if code != 0 || !strings.Contains(out.String(), "Preview:") || !strings.Contains(out.String(), "--confirm ") {
		t.Fatalf("table CREATE preview code=%d out=%s stderr=%s", code, out.String(), errBuf.String())
	}

	// Confirm CREATE LOCATION creates literal 'axql_test'.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--json", "--confirm", cPrev.Confirm, "CREATE LOCATION 'axql_test';"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("CREATE confirm code=%d stderr=%s", code, errBuf.String())
	}
	var cApp service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &cApp); err != nil || cApp.Applied != 1 || cApp.Destination != "axql_test" || cApp.DestinationParentID == "" {
		t.Fatalf("unexpected CREATE receipt: %s (err=%v)", out.String(), err)
	}

	// 2. UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 1;
	const placeQ = "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 1;"
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--json", placeQ}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("place preview code=%d stderr=%s", code, errBuf.String())
	}
	var pPrev service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &pPrev); err != nil || pPrev.Action != "place" || pPrev.WillMove != 1 || pPrev.Confirm == "" {
		t.Fatalf("unexpected place preview: %s (err=%v)", out.String(), err)
	}

	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--json", "--confirm", pPrev.Confirm, placeQ}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("place confirm code=%d stderr=%s", code, errBuf.String())
	}
	var pApp service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &pApp); err != nil || pApp.Applied != 1 || len(fm.placed) != 1 {
		t.Fatalf("unexpected place receipt: %s (err=%v) placed=%d", out.String(), err, len(fm.placed))
	}

	// Replay fails closed with non-zero exit code.
	out.Reset()
	errBuf.Reset()
	if code := runQueryCommandWithService(svc, cfg, []string{"--confirm", pPrev.Confirm, placeQ}, nil, &out, &errBuf); code == 0 {
		t.Fatal("expected replayed placement confirm to fail")
	}
}

func TestQueryCLIHostFlagParsingAndExecution(t *testing.T) {
	// Valid --host forms.
	var out, errBuf bytes.Buffer
	opts, code, done := parseQueryArgs([]string{"--host", "box", "SELECT id FROM sessions"}, &out, &errBuf)
	if done || code != 0 || opts.host != "box" || !opts.hostSet {
		t.Fatalf("parse --host box: opts=%+v code=%d done=%v stderr=%s", opts, code, done, errBuf.String())
	}
	opts, code, done = parseQueryArgs([]string{"--host=local", "--local", "SELECT id FROM sessions"}, &out, &errBuf)
	if done || code != 0 || opts.host != "local" || !opts.localOnly {
		t.Fatalf("parse --host=local --local: opts=%+v code=%d done=%v stderr=%s", opts, code, done, errBuf.String())
	}

	// Invalid --host combinations.
	for _, badArgs := range [][]string{
		{"--host"},
		{"--host", ""},
		{"--host", "a", "--host", "b", "SELECT id FROM sessions"},
		{"--host", "box", "--local", "SELECT id FROM sessions"},
		{"--host", "box", "--list"},
		{"--host", "box", "--edit", "foo"},
	} {
		out.Reset()
		errBuf.Reset()
		_, code, done := parseQueryArgs(badArgs, &out, &errBuf)
		if !done || code != 2 {
			t.Fatalf("parseQueryArgs(%v): code=%d done=%v, want exit 2", badArgs, code, done)
		}
	}

	// Execution passes Host on AXQLRequest (single query and --all-pages).
	svc, cfg, _, _ := newSyntheticQueryService(t)
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--json", "--host", "local", "SELECT id FROM sessions ORDER BY id"}, nil, &out, &errBuf)
	if code != 0 {
		t.Fatalf("--host local SELECT code=%d stderr=%s", code, errBuf.String())
	}
	var resp service.AXQLResponse
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil || resp.Total != 3 {
		t.Fatalf("unexpected --host local response: %s (err=%v)", out.String(), err)
	}

	// Conflicting --host and SQL ON '<host>' fails cleanly with exit 2.
	out.Reset()
	errBuf.Reset()
	code = runQueryCommandWithService(svc, cfg, []string{"--host", "box", "CREATE LOCATION 'work' ON 'other'"}, nil, &out, &errBuf)
	if code != 2 || !strings.Contains(errBuf.String(), "conflicting target hosts") {
		t.Fatalf("conflicting host code=%d stderr=%s", code, errBuf.String())
	}

	// --all-pages forwards Host: opts.host on every page request.
	var gotHosts []string
	out.Reset()
	errBuf.Reset()
	code = runQueryAllPagesWith(context.Background(), "SELECT id FROM sessions", queryCLIOptions{
		host:    "box",
		hostSet: true,
		format:  "json",
	}, &out, &errBuf, func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
		gotHosts = append(gotHosts, req.Host)
		if req.Cursor == "" {
			return service.AXQLResponse{
				Kind:        "select",
				Entity:      "sessions",
				Host:        "box",
				Columns:     []string{"id"},
				Rows:        [][]any{{"s1"}},
				Keys:        []string{"box/s1"},
				SessionKeys: []string{"box/s1"},
				Total:       2,
				NextCursor:  "c2",
				HasMore:     true,
			}, nil
		}
		return service.AXQLResponse{
			Kind:        "select",
			Entity:      "sessions",
			Host:        "box",
			Columns:     []string{"id"},
			Rows:        [][]any{{"s2"}},
			Keys:        []string{"box/s2"},
			SessionKeys: []string{"box/s2"},
			Total:       2,
		}, nil
	})
	if code != 0 || !slices.Equal(gotHosts, []string{"box", "box"}) {
		t.Fatalf("--all-pages host forwarding: code=%d gotHosts=%v stderr=%s", code, gotHosts, errBuf.String())
	}
}

func TestQueryAllPagesRelationalAggregatedJoinedActivityAndPlacements(t *testing.T) {
	snap := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// 1. Aggregated query with float AVG: preserves aggregated:true, omits session_keys, exact float in JSON & CSV.
	for _, format := range []string{"json", "csv"} {
		t.Run("aggregated_"+format, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runQueryAllPagesWith(t.Context(), "SELECT harness, COUNT(*) AS n, AVG(context_pct) AS avg_ctx FROM sessions GROUP BY harness", queryCLIOptions{
				format: format, pageSize: 1, allPages: true,
			}, &out, &stderr, func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
				if req.Cursor == "" {
					return service.AXQLResponse{
						Kind:        "select",
						Entity:      axql.EntitySessions,
						Aggregated:  true,
						Columns:     []string{"harness", "n", "avg_ctx"},
						ColumnTypes: []string{"string", "int", "float"},
						Rows:        [][]any{{"claude", int64(2), float64(42.5)}},
						Keys:        []string{"grp:claude"},
						Total:       2,
						PageSize:    1,
						HasMore:     true,
						NextCursor:  "agg-p2",
						SnapshotAt:  snap,
					}, nil
				}
				return service.AXQLResponse{
					Kind:        "select",
					Entity:      axql.EntitySessions,
					Aggregated:  true,
					Columns:     []string{"harness", "n", "avg_ctx"},
					ColumnTypes: []string{"string", "int", "float"},
					Rows:        [][]any{{"codex", int64(1), nil}},
					Keys:        []string{"grp:codex"},
					Total:       2,
					PageSize:    1,
					SnapshotAt:  snap,
				}, nil
			})
			if code != 0 || stderr.Len() != 0 {
				t.Fatalf("code=%d stderr=%q out=%q", code, stderr.String(), out.String())
			}
			if format == "json" {
				if strings.Contains(out.String(), `"session_keys"`) {
					t.Fatalf("aggregated JSON unexpectedly emitted session_keys:\n%s", out.String())
				}
				var got service.AXQLResponse
				if err := json.Unmarshal(out.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if !got.Aggregated || len(got.Rows) != 2 || got.Rows[0][2] != float64(42.5) || got.Rows[1][2] != nil || len(got.SessionKeys) != 0 {
					t.Fatalf("unexpected aggregated JSON: %+v", got)
				}
			} else {
				recs, err := csv.NewReader(&out).ReadAll()
				if err != nil || len(recs) != 3 || recs[1][2] != "42.5" || recs[2][2] != "" {
					t.Fatalf("unexpected aggregated CSV: %v err=%v", recs, err)
				}
			}
		})
	}

	// 2. Joined sessions, session_activity, and session_locations carry composite/row keys AND session_keys across pages.
	for _, tc := range []struct {
		name   string
		entity string
		keys   []string
		owners []string
	}{
		{"joined_sessions", axql.EntitySessions, []string{"s1|loc:1", "s1|loc:2"}, []string{"s1", "s1"}},
		{"session_activity", axql.EntitySessionActivity, []string{"s1", "east/s2"}, []string{"s1", "east/s2"}},
		{"session_locations", axql.EntitySessionLocations, []string{"sl:1", "sl:2"}, []string{"s1", "s1"}},
	} {
		for _, format := range []string{"json", "csv"} {
			t.Run(tc.name+"_"+format, func(t *testing.T) {
				var out, stderr bytes.Buffer
				code := runQueryAllPagesWith(t.Context(), "SELECT c FROM "+tc.entity, queryCLIOptions{
					format: format, pageSize: 1, allPages: true,
				}, &out, &stderr, func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
					idx := 0
					if req.Cursor != "" {
						idx = 1
					}
					resp := service.AXQLResponse{
						Kind:        "select",
						Entity:      tc.entity,
						Columns:     []string{"c"},
						Rows:        [][]any{{tc.keys[idx]}},
						Keys:        []string{tc.keys[idx]},
						SessionKeys: []string{tc.owners[idx]},
						Total:       2,
						PageSize:    1,
						SnapshotAt:  snap,
					}
					if idx == 0 {
						resp.HasMore = true
						resp.NextCursor = "p2"
					}
					return resp, nil
				})
				if code != 0 || stderr.Len() != 0 {
					t.Fatalf("code=%d stderr=%q out=%q", code, stderr.String(), out.String())
				}
				if format == "json" {
					var got service.AXQLResponse
					if err := json.Unmarshal(out.Bytes(), &got); err != nil {
						t.Fatal(err)
					}
					if got.Aggregated || !slices.Equal(got.Keys, tc.keys) || !slices.Equal(got.SessionKeys, tc.owners) {
						t.Fatalf("unexpected %s JSON: %+v", tc.name, got)
					}
				} else {
					recs, err := csv.NewReader(&out).ReadAll()
					if err != nil || len(recs) != 3 || recs[1][0] != tc.keys[0] || recs[2][0] != tc.keys[1] {
						t.Fatalf("unexpected %s CSV: %v err=%v", tc.name, recs, err)
					}
				}
			})
		}
	}

	// 3. Non-owning views (location_occupancy, host_summary) omit session_keys cleanly.
	for _, entity := range []string{axql.EntityLocationOccupancy, axql.EntityHostSummary} {
		var out, stderr bytes.Buffer
		code := runQueryAllPagesWith(t.Context(), "SELECT c FROM "+entity, queryCLIOptions{
			format: "json", pageSize: 1, allPages: true,
		}, &out, &stderr, func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
			if req.Cursor == "" {
				return service.AXQLResponse{
					Kind: "select", Entity: entity, Columns: []string{"c"},
					Rows: [][]any{{"r1"}}, Keys: []string{"k1"}, Total: 2, PageSize: 1, HasMore: true, NextCursor: "p2", SnapshotAt: snap,
				}, nil
			}
			return service.AXQLResponse{
				Kind: "select", Entity: entity, Columns: []string{"c"},
				Rows: [][]any{{"r2"}}, Keys: []string{"k2"}, Total: 2, PageSize: 1, SnapshotAt: snap,
			}, nil
		})
		if code != 0 || strings.Contains(out.String(), `"session_keys"`) {
			t.Fatalf("%s non-owning JSON failed or leaked session_keys: code=%d out=%s stderr=%s", entity, code, out.String(), stderr.String())
		}
	}

	// 4. Strict paging rejects missing/forged session_keys, aggregated drift, duplicate keys, bad row width, and stalls with zero stdout.
	badCases := []struct {
		name string
		fn   func(context.Context, service.AXQLRequest) (service.AXQLResponse, error)
	}{
		{
			name: "missing_session_keys_on_sessions",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s1"}}, Keys: []string{"s1"}, Total: 1}, nil
			},
		},
		{
			name: "missing_session_keys_on_session_activity",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessionActivity, Columns: []string{"name"}, Rows: [][]any{{"a"}}, Keys: []string{"s1"}, Total: 1}, nil
			},
		},
		{
			name: "missing_session_keys_on_session_locations",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessionLocations, Columns: []string{"host"}, Rows: [][]any{{"local"}}, Keys: []string{"sl:1"}, Total: 1}, nil
			},
		},
		{
			name: "empty_session_key",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s1"}}, Keys: []string{"s1"}, SessionKeys: []string{" "}, Total: 1}, nil
			},
		},
		{
			name: "forged_session_keys_on_aggregated",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessions, Aggregated: true, Columns: []string{"n"}, Rows: [][]any{{int64(2)}}, Keys: []string{"grp:1"}, SessionKeys: []string{"s1"}, Total: 1}, nil
			},
		},
		{
			name: "forged_session_keys_on_location_occupancy",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntityLocationOccupancy, Columns: []string{"path"}, Rows: [][]any{{"w/d"}}, Keys: []string{"loc:1"}, SessionKeys: []string{"s1"}, Total: 1}, nil
			},
		},
		{
			name: "aggregated_flip_mid_paging",
			fn: func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
				if req.Cursor == "" {
					return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessions, Columns: []string{"id"}, Rows: [][]any{{"s1"}}, Keys: []string{"k1"}, SessionKeys: []string{"s1"}, Total: 2, HasMore: true, NextCursor: "p2"}, nil
				}
				return service.AXQLResponse{Kind: "select", Entity: axql.EntitySessions, Aggregated: true, Columns: []string{"id"}, Rows: [][]any{{"s2"}}, Keys: []string{"k2"}, Total: 2}, nil
			},
		},
		{
			name: "duplicate_key_across_pages",
			fn: func(_ context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
				if req.Cursor == "" {
					return service.AXQLResponse{Kind: "select", Entity: axql.EntityHosts, Columns: []string{"name"}, Rows: [][]any{{"a"}}, Keys: []string{"same"}, Total: 2, HasMore: true, NextCursor: "p2"}, nil
				}
				return service.AXQLResponse{Kind: "select", Entity: axql.EntityHosts, Columns: []string{"name"}, Rows: [][]any{{"b"}}, Keys: []string{"same"}, Total: 2}, nil
			},
		},
		{
			name: "row_width_mismatch",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntityHosts, Columns: []string{"name", "status"}, Rows: [][]any{{"only-one"}}, Keys: []string{"h1"}, Total: 1}, nil
			},
		},
		{
			name: "stalled_empty_page_with_cursor",
			fn: func(_ context.Context, _ service.AXQLRequest) (service.AXQLResponse, error) {
				return service.AXQLResponse{Kind: "select", Entity: axql.EntityHosts, Columns: []string{"name"}, Rows: [][]any{}, Keys: []string{}, Total: 1, HasMore: true, NextCursor: "p2"}, nil
			},
		},
	}
	for _, tc := range badCases {
		for _, format := range []string{"json", "csv"} {
			t.Run(tc.name+"_"+format, func(t *testing.T) {
				var out, stderr bytes.Buffer
				code := runQueryAllPagesWith(t.Context(), "SELECT 1 FROM sessions", queryCLIOptions{format: format, allPages: true}, &out, &stderr, tc.fn)
				if code == 0 || out.Len() != 0 {
					t.Fatalf("%s/%s unexpectedly succeeded or leaked stdout: code=%d out=%q stderr=%q", tc.name, format, code, out.String(), stderr.String())
				}
			})
		}
	}
}

func TestQueryCLIUsageRelationalCutover(t *testing.T) {
	var out bytes.Buffer
	printQueryUsage(&out)
	help := out.String()
	for _, want := range []string{
		"press ; (keys.query)", "AX | AXQL", "e hides/shows", "a applies",
		"session_locations", "session_activity", "location_occupancy", "host_summary",
		"JOIN", "GROUP BY", "AVG", "locations (path, kind parent|concrete)", "sessions (location)",
		"SELECT id, last_user_message FROM session_activity",
	} {
		if !strings.Contains(help, want) {
			t.Fatalf("ax query --help missing %q:\n%s", want, help)
		}
	}
	for _, legacy := range []string{
		"SELECT id,last_user_message FROM sessions",
		"is_target",
		"sessions.target",
		"locations.target",
	} {
		if strings.Contains(help, legacy) {
			t.Fatalf("ax query --help still mentions legacy AXQL syntax %q:\n%s", legacy, help)
		}
	}
}
