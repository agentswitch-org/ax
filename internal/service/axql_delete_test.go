package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func deleteFixture(t *testing.T) (Options, *fakeMux, *config.Config, string) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_STATE_HOME", filepath.Join(root, "state"))
	t.Setenv("AX_CONFIG", filepath.Join(root, "config.toml"))
	for _, id := range []string{"saved", "other"} {
		data := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"fixture"}}`+"\n", id, root)
		if err := os.WriteFile(filepath.Join(root, id+".jsonl"), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Mux: "tmux", Hosts: []config.Host{{Name: "peer"}}, Harnesses: []config.Harness{{
		Name: "claude", Format: "claude", IDRe: `(?P<id>[^/\\]+)\.jsonl$`, Stores: []config.Store{{Glob: filepath.Join(root, "*.jsonl")}},
	}}}
	fm := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:fixture", Complete: true, Windows: map[string]mux.LocationRecord{}}}
	opts := Options{LoadConfig: func() (config.Config, error) { return *cfg, nil }, Mux: fm,
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			t.Error("DELETE contacted a peer")
			return wire.Report{}, errors.New("unexpected peer request")
		},
	}
	return opts, fm, cfg, filepath.Join(root, "saved.jsonl")
}

func TestAXQLDeleteSessionRediscoveryAndRecovery(t *testing.T) {
	opts, fm, cfg, file := deleteFixture(t)
	ctx := t.Context()
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if err := meta.Save("saved", meta.Meta{Name: "stored"}); err != nil {
		t.Fatal(err)
	}
	req := AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'saved' AND NOT live"}
	preview, err := New(opts).AXQL(ctx, req, true)
	if err != nil || !preview.RequiresConfirm || preview.Confirm == "" || preview.Applied != 0 || !slices.Equal(preview.Keys, []string{"saved"}) || len(preview.SessionKeys) != 0 {
		t.Fatalf("preview: %+v %v", preview, err)
	}
	if preview.Rows[0][3] != "stored" {
		t.Fatalf("preview omitted Session name: %v", preview.Rows)
	}
	if len(session.IndexSaved(*cfg)) != 2 {
		t.Fatal("preview changed indexed history")
	}
	req.Confirm = preview.Confirm
	svc := New(opts)
	got, err := svc.AXQL(ctx, req, true)
	if err != nil || got.Applied != 1 || got.Rows[0][2] != "deleted" || got.RequiresConfirm || got.Confirm != "" {
		t.Fatalf("apply: %+v %v", got, err)
	}
	if _, err := New(opts).AXQL(ctx, req, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("replay: %v", err)
	}
	if after, err := os.ReadFile(file); err != nil || string(after) != string(before) || meta.Load("saved").Name != "stored" {
		t.Fatalf("native transcript or recovery metadata changed: %v", err)
	}
	for _, rows := range [][]session.Session{session.Index(*cfg), session.IndexSaved(*cfg), IndexCatalog(*cfg, fm).Sessions} {
		if len(rows) != 1 || rows[0].ID != "other" {
			t.Fatalf("rediscovered deleted Session: %+v", rows)
		}
	}
	req.Confirm = ""
	if empty, err := New(opts).AXQL(ctx, req, true); err != nil || empty.Total != 0 || empty.RequiresConfirm || empty.Confirm != "" {
		t.Fatalf("empty selection: %+v %v", empty, err)
	}
	fm.inv.Panes = []mux.Pane{{ID: "%1", SessionID: "saved", SessionVerified: true, Agent: "claude"}}
	if rows := IndexCatalog(*cfg, fm).Sessions; len(rows) != 2 {
		t.Fatal("new live pane suppressed")
	}
	fm.inv.Panes = nil
	if err := os.WriteFile(file, append(before, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(session.IndexSaved(*cfg)) != 2 {
		t.Fatal("new generation suppressed")
	}
	// Delete the other generation and exercise manual recovery without changing native data.
	req.Query = "DELETE FROM sessions WHERE id = 'other'"
	preview, err = svc.AXQL(ctx, req, true)
	if err != nil {
		t.Fatal(err)
	}
	req.Confirm = preview.Confirm
	if got, err = svc.AXQL(ctx, req, true); err != nil || got.Applied != 1 {
		t.Fatalf("second apply: %+v %v", got, err)
	}
	if err := os.Remove(axdir.StatePath("deleted-sessions.json")); err != nil || len(session.IndexSaved(*cfg)) != 2 {
		t.Fatalf("restore: %v", err)
	}
}

func TestAXQLDeleteOpenCodeRevival(t *testing.T) {
	opts, fm, cfg, _ := deleteFixture(t)
	fm.active, cfg.Mux = false, "none"
	path := filepath.Join(t.TempDir(), "opencode.db")
	cfg.Harnesses = []config.Harness{{Name: "opencode", Format: "opencode", Stores: []config.Store{{DB: path}}}}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`
		CREATE TABLE session_v2 (id TEXT, directory TEXT, title TEXT, model TEXT, cost REAL, tokens_input INT, tokens_output INT, tokens_cache_read INT, tokens_cache_write INT, time_updated INT, time_busy INT, time_idle INT);
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_v2 (id, title, time_updated) VALUES ('ses_fixture','Review changes',1000);
		INSERT INTO session_message VALUES ('u','ses_fixture','user',1,1000,'{"text":"first"}');`); err != nil {
		t.Fatal(err)
	}
	rows := session.IndexSaved(*cfg)
	if len(rows) != 1 || rows[0].File == "" {
		t.Fatalf("missing OpenCode cache: %+v", rows)
	}
	sidecar := rows[0].File
	req := AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'ses_fixture'"}
	preview, err := New(opts).AXQL(t.Context(), req, true)
	if err != nil || preview.Confirm == "" || preview.Rows[0][3] != "Review changes" {
		t.Fatalf("OpenCode preview: %+v %v", preview, err)
	}
	edit := func(text string, updated int64) {
		t.Helper()
		if _, err := db.Exec(`UPDATE session_message SET data = json_object('text', ?) WHERE id = 'u'`, text); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE session_v2 SET time_updated = ? WHERE id = 'ses_fixture'`, updated); err != nil {
			t.Fatal(err)
		}
	}
	edit("second", 2000)
	req.Confirm = preview.Confirm
	if got, err := New(opts).AXQL(t.Context(), req, true); !errors.Is(err, ErrAXQLStaleConfirm) || got.Applied != 0 {
		t.Fatalf("same-timestamp edit accepted prior preview: %+v %v", got, err)
	}
	req.Confirm = ""
	preview, err = New(opts).AXQL(t.Context(), req, true)
	if err != nil || preview.Confirm == "" {
		t.Fatalf("edited OpenCode preview: %+v %v", preview, err)
	}
	req.Confirm = preview.Confirm
	if got, err := New(opts).AXQL(t.Context(), req, true); err != nil || got.Applied != 1 || got.Rows[0][3] != preview.Rows[0][3] {
		t.Fatalf("OpenCode apply: %+v %v", got, err)
	}
	if err := os.Remove(sidecar); err != nil {
		t.Fatal(err)
	}
	if rows := session.IndexSaved(*cfg); len(rows) != 0 {
		t.Fatalf("cache regeneration revived unchanged history: %+v", rows)
	}
	if _, err := os.Stat(sidecar); err != nil {
		t.Fatalf("cache was not rebuilt: %v", err)
	}
	t.Run("native TUI without transcript change", func(t *testing.T) {
		if live.ProcessStartedAt(os.Getpid()).IsZero() {
			t.Skip("requires verifiable process start time")
		}
		route := filepath.Join(axdir.State("opencode-tui"), strconv.Itoa(os.Getpid()))
		if err := os.WriteFile(route, []byte("ses_fixture"), 0o600); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(route)
		if rows := IndexCatalog(*cfg, fm).Sessions; len(rows) != 1 || rows[0].ID != "ses_fixture" {
			t.Fatalf("native TUI revival hidden: %+v", rows)
		}
		if got, err := New(opts).AXQL(t.Context(), AXQLRequest{Query: req.Query}, true); !errors.Is(err, ErrAXQLMutationRejected) || got.Confirm != "" {
			t.Fatalf("native owner not protected: %+v %v", got, err)
		}
	})
	if rows := session.IndexSaved(*cfg); len(rows) != 0 {
		t.Fatalf("closed unchanged Session rediscovered: %+v", rows)
	}
	edit("third", 3000)
	if rows := session.IndexSaved(*cfg); len(rows) != 1 || rows[0].Last.UnixMilli() != 1000 {
		t.Fatalf("in-place edit stayed hidden or displaced activity time: %+v", rows)
	}
	req.Confirm = ""
	preview, err = New(opts).AXQL(t.Context(), req, true)
	if err != nil || preview.Confirm == "" {
		t.Fatalf("reappeared OpenCode preview: %+v %v", preview, err)
	}
	req.Confirm = preview.Confirm
	if got, err := New(opts).AXQL(t.Context(), req, true); err != nil || got.Applied != 1 {
		t.Fatalf("reappeared OpenCode apply: %+v %v", got, err)
	}
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('u2','ses_fixture','user',2,5000,'{"text":"another message"}')`); err != nil {
		t.Fatal(err)
	}
	if rows := session.IndexSaved(*cfg); len(rows) != 1 || rows[0].Last.UnixMilli() != 5000 {
		t.Fatalf("new OpenCode activity suppressed: %+v", rows)
	}
}

func TestAXQLDeleteHarnessCollision(t *testing.T) {
	for _, phase := range []string{"before confirm", "after deletion"} {
		t.Run(phase, func(t *testing.T) {
			opts, _, cfg, file := deleteFixture(t)
			req := AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'saved'"}
			preview, err := New(opts).AXQL(t.Context(), req, true)
			if err != nil || preview.Confirm == "" {
				t.Fatalf("initial preview: %+v %v", preview, err)
			}
			req.Confirm = preview.Confirm
			if phase == "after deletion" {
				if got, err := New(opts).AXQL(t.Context(), req, true); err != nil || got.Applied != 1 {
					t.Fatalf("initial apply: %+v %v", got, err)
				}
				req = AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'saved' AND harness = 'second'"}
			}
			second := cfg.Harnesses[0]
			second.Name = "second"
			second.Stores = []config.Store{{Glob: file}}
			cfg.Harnesses = append(cfg.Harnesses, second)
			if rows := session.IndexSaved(*cfg); len(rows) != 3 {
				t.Fatalf("collision hidden: %+v", rows)
			}
			if got, err := New(opts).AXQL(t.Context(), req, true); err == nil || got.Applied != 0 || got.Confirm != "" {
				t.Fatalf("ambiguous mutation: %+v %v", got, err)
			}
			cfg.Harnesses = cfg.Harnesses[:1]
			rows := session.IndexSaved(*cfg)
			if phase == "after deletion" && (len(rows) != 1 || rows[0].ID != "other") || phase == "before confirm" && len(rows) != 2 {
				t.Fatalf("deletion record changed during collision: %+v", rows)
			}
		})
	}
}

func TestAXQLDeleteEffectiveMux(t *testing.T) {
	for _, tc := range []struct {
		name, backend string
		muxes         []string
		allowed       bool
	}{
		{"disabled list overrides backend", "tmux", []string{"none"}, true},
		{"process alias", "process", nil, true},
		{"unavailable override", "none", []string{"tmux"}, false},
		{"unavailable composite", "none", []string{"tmux", "zellij"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, fm, cfg, _ := deleteFixture(t)
			fm.active, cfg.Mux, cfg.Muxes = false, tc.backend, tc.muxes
			req := AXQLRequest{Query: "DELETE FROM sessions WHERE id = 'saved'"}
			preview, err := New(opts).AXQL(t.Context(), req, true)
			if !tc.allowed {
				if !errors.Is(err, ErrAXQLMutationRejected) || preview.Confirm != "" {
					t.Fatalf("unavailable mux accepted: %+v %v", preview, err)
				}
				return
			}
			if err != nil || preview.Confirm == "" {
				t.Fatalf("no-mux preview: %+v %v", preview, err)
			}
			req.Confirm = preview.Confirm
			if got, err := New(opts).AXQL(t.Context(), req, true); err != nil || got.Applied != 1 {
				t.Fatalf("no-mux apply: %+v %v", got, err)
			}
		})
	}
}

func TestAXQLDeleteRejectsChangedUnsafeAndPeerRequests(t *testing.T) {
	const query = "DELETE FROM sessions WHERE id IN ('saved', 'other')"
	for _, change := range []string{"live", "claim", "metadata", "file", "incomplete", "expired", "scope", "client", "query", "wrong-token", "restart", "corrupt"} {
		t.Run(change, func(t *testing.T) {
			opts, fm, _, file := deleteFixture(t)
			now := withFixedAXQLClock(t, time.Now())
			svc := New(opts)
			req := AXQLRequest{Query: query}
			preview, err := svc.AXQL(t.Context(), req, true)
			if err != nil || preview.Total != 2 || preview.Confirm == "" {
				t.Fatalf("preview: %+v %v", preview, err)
			}
			req.Confirm = preview.Confirm
			switch change {
			case "live":
				fm.inv.Panes = []mux.Pane{{ID: "%1", SessionID: "saved", Tag: "saved", SessionVerified: true, Agent: "claude", Cmd: "claude"}}
			case "claim", "restart":
				claim := live.Claim
				if change == "restart" {
					claim = live.ClaimPermissionRestart
				}
				release, err := claim("saved")
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			case "metadata":
				if err := meta.Save("saved", meta.Meta{Name: "changed"}); err != nil {
					t.Fatal(err)
				}
			case "file":
				if err := os.Remove(file); err != nil {
					t.Fatal(err)
				}
			case "incomplete":
				fm.inv.Complete = false
			case "expired":
				*now = now.Add(AXQLConfirmTTL)
			case "scope":
				req.LocalOnly = true
			case "client":
				req.ClientScope = "different"
			case "query":
				req.Query += " AND NOT live"
			case "wrong-token":
				req.Confirm = "unknown"
			case "corrupt":
				if err := os.WriteFile(filepath.Join(axdir.State("meta"), "saved.json"), []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if result, err := svc.AXQL(t.Context(), req, true); err == nil || result.Applied != 0 {
				t.Fatalf("unsafe confirmation: %+v %v", result, err)
			}
			if records, err := session.LoadDeletions(); err != nil || len(records) != 0 || len(fm.closed)+len(fm.interrup)+len(fm.opened)+len(fm.placed) != 0 {
				t.Fatalf("unexpected mutation: %v %v", records, err)
			}
		})
	}
	opts, _, cfg, _ := deleteFixture(t)
	cfg.AXQL.MaxUpdateRows = 1
	svc := New(opts)
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: query}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("bound: %v", err)
	}
	for _, req := range []AXQLRequest{{Host: "peer"}, {Peer: "peer"}, {PageSize: 1}, {Cursor: "anything"}} {
		req.Query = query
		if _, err := svc.AXQL(t.Context(), req, true); !errors.Is(err, ErrAXQLInvalid) {
			t.Fatalf("scope or paging accepted: %v", err)
		}
	}
	if reply, err := svc.LocalPeerAXQL(t.Context(), peerlink.AXQLReq{SchemaVersion: wire.AXQLSchemaVersion, Query: query}); err != nil || reply.Error == nil {
		t.Fatalf("inbound peer accepted: %+v %v", reply, err)
	}
}

func TestAXQLDeleteOnlyUnusedClosedLocations(t *testing.T) {
	for _, scenario := range []string{"apply", "parent", "live", "revived", "changed", "used", "latest", "pane", "restored", "incomplete"} {
		t.Run(scenario, func(t *testing.T) {
			opts, fm, _, _ := deleteFixture(t)
			loc := mux.Location{Instance: "fixture", SessionID: "$1", Session: "parent", WindowID: "@1", Window: "closed"}
			rec := mux.LocationRecord{Location: loc, LastSeen: time.Now().UTC()}
			switch scenario {
			case "parent":
				rec.WindowID = ""
			case "live":
				fm.inv.Windows[loc.Key()] = rec
			case "used":
				rec.Agents = []string{"saved"}
			case "latest":
				rec.Latest = []string{"saved"}
			case "pane":
				rec.Panes = []mux.PaneRecord{{SessionID: "saved"}}
			case "restored":
				rec.RestoredPanes = []string{"%2"}
			case "incomplete":
				fm.inv.Complete = false
			}
			store := func() {
				t.Helper()
				if _, err := mux.EditLocationHistory(fm.inv.Scope, func(m map[string]mux.LocationRecord) bool {
					m[rec.Key()] = rec
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			store()
			key := AXQLLocationKey("", rec.Key())
			svc := New(opts)
			if scenario == "apply" {
				discovery, err := svc.AXQL(t.Context(), AXQLRequest{LocalOnly: true, Query: "SELECT id FROM locations WHERE NOT live AND kind = 'concrete' AND session_count = 0"}, false)
				if err != nil || !slices.Equal(discovery.Keys, []string{key}) {
					t.Fatalf("cannot discover unused history: %+v %v", discovery, err)
				}
				key = discovery.Keys[0]
			}
			req := AXQLRequest{Query: "DELETE FROM locations WHERE id = '" + key + "'"}
			prev, err := svc.AXQL(t.Context(), req, true)
			if history, readErr := mux.EditLocationHistory(fm.inv.Scope, nil); readErr != nil || len(history) != 1 {
				t.Fatalf("preview changed history: %v %v", history, readErr)
			}
			if scenario == "apply" || scenario == "revived" || scenario == "changed" {
				if err != nil || !prev.RequiresConfirm || prev.Confirm == "" || prev.Total != 1 || prev.Keys[0] != key {
					t.Fatalf("preview: %+v %v", prev, err)
				}
				if scenario == "revived" {
					fm.inv.Windows[rec.Key()] = rec
				} else if scenario == "changed" {
					rec.Window = "replaced"
					store()
				}
				req.Confirm = prev.Confirm
				var receipt AXQLResponse
				receipt, err = New(opts).AXQL(t.Context(), req, true)
				if scenario == "apply" {
					if err != nil || receipt.Applied != 1 || receipt.Rows[0][2] != "deleted" {
						t.Fatalf("apply: %+v %v", receipt, err)
					}
					files, _ := filepath.Glob(axdir.StatePath("locations", "deleted", "*", "*.json"))
					var recovery map[string]mux.LocationRecord
					if len(files) != 1 || axdir.ReadJSON(files[0], &recovery) != nil || recovery[rec.Key()].Location != loc {
						t.Fatal("missing recovery copy")
					}
					if _, err := svc.AXQL(t.Context(), req, true); !errors.Is(err, ErrAXQLStaleConfirm) {
						t.Fatalf("replay: %v", err)
					}
				}
			}
			if scenario != "apply" && err == nil {
				t.Fatal("unsafe Location selection accepted")
			}
			history, err := mux.EditLocationHistory(fm.inv.Scope, nil)
			if err != nil || (len(history) == 0) != (scenario == "apply") || len(fm.closed)+len(fm.opened)+len(fm.interrup)+len(fm.placed) != 0 {
				t.Fatalf("wrong history or mux change: %v %v", history, err)
			}
		})
	}
}
