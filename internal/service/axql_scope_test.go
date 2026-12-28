package service

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func scopeService(t *testing.T, fetch PeerReportFetcher) *Service {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", t.TempDir()+"/config.toml")
	return New(Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{NodeID: "here", Mux: "none", Hosts: []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}}, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "one", Harness: "claude"}},
				{Details: session.Details{ID: "two", Harness: "codex"}},
				{Host: "west", Details: session.Details{ID: "unverified", Harness: "codex"}},
			}
		}, FetchPeer: fetch,
	})
}

func scopeReport(name string) wire.Report {
	return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: name, Hostname: name,
		Sessions:  []wire.Session{{Details: session.Details{ID: "one", Harness: "claude"}}, {Details: session.Details{ID: "other", Harness: "claude"}}},
		Locations: []wire.Location{{Instance: "tmux:default", SessionID: "$1", Session: "work", WindowID: "@1", Window: name}},
	}
}

func TestAXQLScopeLocalNamedAndPinnedPages(t *testing.T) {
	var east, west atomic.Int32
	svc := scopeService(t, func(_ context.Context, h config.Host) (wire.Report, error) {
		if h.Name == "east" {
			east.Add(1)
		} else {
			west.Add(1)
		}
		return scopeReport(h.Name), nil
	})
	ctx := t.Context()
	const query = "SELECT id FROM sessions ORDER BY id"
	local := AXQLRequest{Query: query, LocalOnly: true, PageSize: 1}
	first, err := svc.AXQL(nil, local, false)
	if err != nil || first.NextCursor == "" || first.Total != 2 || !slices.Equal(first.Keys, []string{"one"}) {
		t.Fatalf("local: %+v %v", first, err)
	}
	local.Cursor = first.NextCursor
	if page, err := svc.AXQL(ctx, local, false); err != nil || !slices.Equal(page.Keys, []string{"two"}) {
		t.Fatalf("local page 2: %+v %v", page, err)
	}
	if _, err := svc.AXQL(ctx, AXQLRequest{Query: query, Cursor: first.NextCursor}, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("scope changed: %v", err)
	}
	if loc, err := svc.AXQL(ctx, AXQLRequest{Query: "SELECT * FROM locations", LocalOnly: true}, false); err != nil || loc.Total != 0 {
		t.Fatalf("local locations: %+v %v", loc, err)
	}
	if east.Load()+west.Load() != 0 {
		t.Fatal("local or mismatched page contacted peers")
	}

	named := AXQLRequest{Query: query, Peer: "east", PageSize: 1}
	page, err := svc.AXQL(ctx, named, false)
	if err != nil || page.Total != 2 || !slices.Equal(page.Keys, []string{"east/one"}) {
		t.Fatalf("east: %+v %v", page, err)
	}
	named.Cursor = page.NextCursor
	if next, err := svc.AXQL(ctx, named, false); err != nil || !slices.Equal(next.Keys, []string{"east/other"}) {
		t.Fatalf("east page 2: %+v %v", next, err)
	}
	named.Peer = "west"
	if _, err := svc.AXQL(ctx, named, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("peer changed: %v", err)
	}
	if _, err := svc.AXQL(ctx, AXQLRequest{Query: query, Peer: "unknown"}, false); !errors.Is(err, ErrAXQLPeerUnavailable) {
		t.Fatalf("unknown peer: %v", err)
	}
	if loc, err := svc.AXQL(ctx, AXQLRequest{Query: "SELECT host FROM locations", Peer: "east"}, false); err != nil || loc.Total != 1 || loc.Rows[0][0] != "east" {
		t.Fatalf("east locations: %+v %v", loc, err)
	}
	if east.Load() != 1 || west.Load() != 0 {
		t.Fatalf("unexpected fetches east=%d west=%d", east.Load(), west.Load())
	}
	svc.localOnly = true
	if _, err := svc.AXQL(ctx, AXQLRequest{Query: query, Peer: "east"}, false); !errors.Is(err, ErrAXQLInvalid) {
		t.Fatalf("peer bypassed local policy: %v", err)
	}
	if all, err := svc.AXQL(ctx, AXQLRequest{Query: query}, false); err != nil || !slices.Equal(all.Keys, []string{"one", "two"}) {
		t.Fatalf("policy: %+v %v", all, err)
	}
}

func TestAXQLScopeDropsExpiredAndUnverifiedReports(t *testing.T) {
	var expired atomic.Bool
	svc := scopeService(t, func(ctx context.Context, h config.Host) (wire.Report, error) {
		rep := scopeReport(h.Name)
		if h.Name == "west" {
			rep.SchemaVersion = 0
		} else if expired.Load() {
			<-ctx.Done()
			return rep, ctx.Err()
		}
		return rep, nil
	})
	req := AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id", PageSize: 1}
	first, err := svc.AXQL(t.Context(), req, false)
	if err != nil || first.Total != 4 || first.NextCursor == "" {
		t.Fatalf("initial: %+v %v", first, err)
	}
	expired.Store(true)
	svc.peers.mu.Lock()
	svc.peers.entries["east"].nextRefresh = time.Time{}
	svc.peers.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), axqlPeerWait+time.Second)
	defer cancel()
	got, err := svc.AXQL(ctx, AXQLRequest{Query: req.Query}, false)
	if err != nil || !slices.Equal(got.Keys, []string{"one", "two"}) {
		t.Fatalf("expired report: %+v %v", got, err)
	}
	svc.peers.mu.Lock()
	e := svc.peers.entries["east"]
	done := e.refreshDone
	svc.peers.mu.Unlock()
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("peer wait did not cancel")
		}
	}
	svc.peers.mu.Lock()
	applyPeerReportLocked(e, "east", wire.Report{}, errors.New("offline"), time.Now())
	svc.peers.mu.Unlock()
	req.Cursor = first.NextCursor
	if _, err := svc.AXQL(t.Context(), req, false); !errors.Is(err, ErrAXQLStaleCursor) {
		t.Fatalf("cached peer page after disconnect: %v", err)
	}
	if loc, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT * FROM locations"}, false); err != nil || loc.Total != 0 {
		t.Fatalf("stale locations: %+v %v", loc, err)
	}
	if rows, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT id FROM sessions WHERE host = 'east'"}, false); err != nil || rows.Total != 0 {
		t.Fatalf("offline WHERE: %+v %v", rows, err)
	}
}

func TestAXQLScopeHostReplacementAndUnrelatedActivity(t *testing.T) {
	for _, change := range []string{"transport", "executable", "identity", "activity"} {
		t.Run(change, func(t *testing.T) {
			svc := scopeService(t, func(_ context.Context, h config.Host) (wire.Report, error) {
				return scopeReport(h.Name), nil
			})
			read := AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id", PageSize: 1}
			page, err := svc.AXQL(t.Context(), read, false)
			if err != nil || page.NextCursor == "" {
				t.Fatalf("page: %+v %v", page, err)
			}
			update := AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 'two'"}
			preview, err := svc.AXQL(t.Context(), update, true)
			if err != nil || preview.Confirm == "" {
				t.Fatalf("preview: %+v %v", preview, err)
			}
			switch change {
			case "transport", "executable":
				cfg, err := svc.loadCfg()
				if err != nil {
					t.Fatal(err)
				}
				if change == "transport" {
					cfg.Hosts[0].Transport = "ssh replacement"
				} else {
					cfg.Hosts[0].Ax = "other-ax"
				}
				svc.loadCfg = func() (config.Config, error) { return cfg, nil }
			case "identity", "activity":
				rep := scopeReport("east")
				if change == "identity" {
					rep.NodeID = "replacement"
				} else {
					rep.Sessions[0].Last = time.Now()
				}
				svc.peers.mu.Lock()
				applyPeerReportLocked(svc.peers.entries["east"], "east", rep, nil, time.Now())
				svc.peers.mu.Unlock()
			}
			read.Cursor, update.Confirm = page.NextCursor, preview.Confirm
			next, pageErr := svc.AXQL(t.Context(), read, false)
			got, confirmErr := svc.AXQL(t.Context(), update, true)
			if change == "activity" {
				if pageErr != nil || len(next.Keys) != 1 || confirmErr != nil || got.Applied != 1 {
					t.Fatalf("unrelated activity: page=%v confirm=%v applied=%d", pageErr, confirmErr, got.Applied)
				}
			} else if !errors.Is(pageErr, ErrAXQLStaleCursor) || !errors.Is(confirmErr, ErrAXQLStaleConfirm) || meta.Load("two").Archived {
				t.Fatalf("replacement: page=%v confirm=%v applied=%d", pageErr, confirmErr, got.Applied)
			}
		})
	}
}

func TestAXQLScopePreviewAndConfirmation(t *testing.T) {
	var calls atomic.Int32
	svc := scopeService(t, func(_ context.Context, h config.Host) (wire.Report, error) {
		calls.Add(1)
		if h.Name == "east" {
			return scopeReport(h.Name), nil
		}
		return wire.Report{}, errors.New("offline")
	})
	ctx := t.Context()
	req := AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 'one'", LocalOnly: true}
	preview, err := svc.AXQL(ctx, req, true)
	if err != nil || preview.Confirm == "" || !slices.Equal(preview.Keys, []string{"one"}) || meta.Load("one").Archived {
		t.Fatalf("local preview: %+v %v", preview, err)
	}
	req.Confirm, req.LocalOnly = preview.Confirm, false
	if _, err := svc.AXQL(ctx, req, true); !errors.Is(err, ErrAXQLStaleConfirm) || meta.Load("one").Archived {
		t.Fatalf("changed scope: %v", err)
	}
	req.LocalOnly = true
	if got, err := svc.AXQL(ctx, req, true); err != nil || got.Applied != 1 || !meta.Load("one").Archived || calls.Load() != 0 {
		t.Fatalf("local confirm: %+v %v calls=%d", got, err, calls.Load())
	}
	req = AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE id = 'two'"}
	preview, err = svc.AXQL(ctx, req, true)
	if err != nil || preview.Confirm == "" || meta.Load("two").Archived {
		t.Fatalf("default preview: %+v %v", preview, err)
	}
	svc.peers.mu.Lock()
	applyPeerReportLocked(svc.peers.entries["east"], "east", wire.Report{}, errors.New("offline"), time.Now())
	svc.peers.mu.Unlock()
	req.Confirm = preview.Confirm
	if got, err := svc.AXQL(ctx, req, true); err != nil || got.Applied != 1 || !meta.Load("two").Archived {
		t.Fatalf("unrelated disconnect: %+v %v", got, err)
	}
}
