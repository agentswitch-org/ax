package finder

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/agentswitch-org/ax/internal/wire"
)

func newPickerScopeService(local []session.Session, online bool, calls *atomic.Int32) *service.Service {
	return service.New(service.Options{Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			return config.Config{NodeID: "here", Mux: "none", Hosts: []config.Host{{Name: "east", Transport: "ssh east"}, {Name: "west", Transport: "ssh west"}}}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return slices.Clone(local) },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			if calls != nil {
				calls.Add(1)
			}
			if !online || h.Name != "east" {
				return wire.Report{}, errors.New("offline")
			}
			return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "east", Sessions: []wire.Session{{Details: session.Details{ID: "r1", Harness: "codex", Last: time.Unix(1700000000, 0)}}}, Locations: []wire.Location{{Instance: "tmux:default", SessionID: "$1", Session: "work", WindowID: "@1", Window: "remote"}}}, nil
		},
	})
}

func TestAXQLPickerScopeAvailability(t *testing.T) {
	local := []session.Session{{Details: session.Details{ID: "one", Harness: "claude", Last: time.Unix(1700000000, 0)}}}
	for _, tc := range []struct {
		name, host string
		online     bool
		want       []string
		calls      int32
	}{
		{"offline", "", false, []string{"one"}, 2}, {"mixed", "", true, []string{"east/r1", "one"}, 2}, {"local", "local", true, []string{"one"}, 0}, {"named", "east", true, []string{"east/r1"}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newAXQLFixture(t, local, nil).picker
			var calls atomic.Int32
			p.AXQL = newPickerScopeService(local, tc.online, &calls).AXQL
			p.hostFilter, p.locations.hostFilter = tc.host, tc.host
			for _, q := range []string{"select * from sessions where updated_timestamp < CURRENT_DATE()-3 limit 10;", "select * from sessions where updated_timestamp < current_date() - 3 limit 10;"} {
				openInlineAXQL(p, q)
				p.runAXQLQuery()
				resp, ok := p.axql.currentResp()
				slices.Sort(resp.Keys)
				if !ok || p.axql.errText != "" || !slices.Equal(resp.Keys, tc.want) || len(resp.Rows) != len(tc.want) {
					t.Fatalf("%s: keys=%v err=%q", q, resp.Keys, p.axql.errText)
				}
			}
			openInlineAXQL(p, "SELECT host FROM locations")
			p.runAXQLQuery()
			resp, ok := p.axql.currentResp()
			if !ok || p.axql.errText != "" || ((tc.host == "east" || tc.name == "mixed") && (resp.Total != 1 || resp.Rows[0][0] != "east")) || ((!tc.online || tc.host == "local") && resp.Total != 0) {
				t.Fatalf("locations: %+v err=%s", resp, p.axql.errText)
			}
			if calls.Load() != tc.calls {
				t.Fatalf("fetches=%d want %d", calls.Load(), tc.calls)
			}
		})
	}
	p := newAXQLFixture(t, local, nil).picker
	p.AXQL = newPickerScopeService(local, false, nil).AXQL
	p.hostFilter = "west"
	openInlineAXQL(p, "SELECT id FROM sessions")
	p.runAXQLQuery()
	if !strings.Contains(p.axql.errText, "Host: local") || p.axqlResultsActive() {
		t.Fatalf("named fallback: %s active=%v", p.axql.errText, p.axqlResultsActive())
	}
}

func applyScopeRefresh(t *testing.T, p *picker) {
	t.Helper()
	select {
	case result := <-p.axqlRefreshReady:
		if result.err != nil {
			t.Fatal(result.err)
		}
		p.applyAXQLRefresh(result)
	case <-time.After(2 * time.Second):
		t.Fatal("missing AXQL refresh")
	}
}

func TestAXQLPickerScopePinnedThroughRefreshAndConfirm(t *testing.T) {
	local := []session.Session{{Details: session.Details{ID: "one", Harness: "claude"}}, {Details: session.Details{ID: "two", Harness: "codex"}}}
	p := newAXQLFixture(t, local, nil).picker
	var calls atomic.Int32
	p.AXQL = newPickerScopeService(local, true, &calls).AXQL
	p.axqlRefreshReady = make(chan axqlRefreshResult, 1)
	p.axqlPageSize = 1
	p.hostFilter = "local"
	openInlineAXQL(p, "SELECT id FROM sessions ORDER BY id")
	p.runAXQLQuery()
	p.hostFilter = ""
	p.nextAXQLPage()
	if resp, ok := p.axql.currentResp(); !ok || !slices.Equal(resp.Keys, []string{"two"}) || !p.applyAXQLFilterFromResults() {
		t.Fatalf("page/apply: %+v %s", resp, p.axql.errText)
	}
	p.kickAXQLRefresh(true)
	applyScopeRefresh(t, p)
	p.refreshAfterAXQLMutation()
	if !slices.Equal(p.axqlFilter.keyOrder, []string{"one", "two"}) || calls.Load() != 0 {
		t.Fatalf("refresh escaped scope: %v calls=%d", p.axqlFilter.keyOrder, calls.Load())
	}
	openInlineAXQL(p, "UPDATE sessions SET status = 'archived' WHERE id = 'one'")
	p.runAXQLQuery()
	if rs := p.axql.activeResult(); rs == nil || rs.pendingToken == "" || meta.Load("one").Archived {
		t.Fatalf("preview: %s", p.axql.errText)
	}
	p.confirmFn = func(string) bool { return true }
	p.hostFilter = "east"
	p.confirmAXQLUpdate()
	if !meta.Load("one").Archived || meta.Load("two").Archived || calls.Load() != 0 {
		t.Fatalf("confirmation escaped scope: %s calls=%d", p.axql.errText, calls.Load())
	}
}

func TestAXQLPickerRefreshVisibleChangesAndClock(t *testing.T) {
	p := newAXQLFixture(t, []session.Session{{Details: session.Details{ID: "one", Harness: "claude", Last: time.Unix(1700000000, 0)}}}, map[string]view.RowMeta{"one": {}}).picker
	p.axqlRefreshReady = make(chan axqlRefreshResult, 1)
	p.applyAXQLFilter("SELECT id FROM sessions", "", "local", nil)
	for _, change := range []func(*session.Session, *view.RowMeta){
		func(_ *session.Session, m *view.RowMeta) { m.Unread = true },
		func(_ *session.Session, m *view.RowMeta) { m.PendingPermission = true },
		func(_ *session.Session, m *view.RowMeta) { m.Yolo = true },
		func(_ *session.Session, m *view.RowMeta) { m.ManagedRunID = "run" },
		func(s *session.Session, _ *view.RowMeta) { s.ManagedRunID = "next" },
		func(s *session.Session, _ *view.RowMeta) { s.Last = s.Last.Add(time.Second) },
	} {
		m := p.Meta["one"]
		change(&p.Sessions[0], &m)
		p.Meta["one"] = m
		p.axqlLastRefresh = time.Now()
		p.kickAXQLRefresh(false)
		if !p.axqlRefreshDirty || p.axqlRefreshInFlight {
			t.Fatal("change was missed or not throttled")
		}
		p.axqlLastRefresh = time.Now().Add(-p.axqlRefreshMinEvery())
		p.tickAXQLRefresh(time.Now())
		applyScopeRefresh(t, p)
		if !p.axqlFilter.keys["one"] {
			t.Fatal("refresh lost match")
		}
	}
	for _, fn := range []string{"current_date() - 3", "CURRENT_DATETIME()-3", "now() - 3", "ago('3d')"} {
		// Simulate the previously empty set just before a relative cutoff.
		p.applyAXQLFilter("SELECT id FROM sessions WHERE updated_timestamp < "+fn, "", "local", nil)
		p.tickAXQLRefresh(p.axqlLastRefresh.Add(time.Millisecond))
		if p.axqlRefreshInFlight {
			t.Fatal("quiet refresh was not throttled")
		}
		p.tickAXQLRefresh(p.axqlLastRefresh.Add(p.axqlRefreshMinEvery()))
		p.tickAXQLRefresh(p.axqlLastRefresh.Add(p.axqlRefreshMinEvery()))
		applyScopeRefresh(t, p)
		if !p.axqlFilter.keys["one"] || p.axqlRefreshDirty || p.axqlRefreshInFlight {
			t.Fatalf("%s: quiet cutoff did not refresh exactly once", fn)
		}
	}
}
