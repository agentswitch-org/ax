package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type axqlPlaceTestMux struct {
	*fakeMux
	mu           sync.Mutex
	nextSessNum  int
	nextWinNum   int
	createdCalls []string
	placeCalls   []mux.AgentPlacement
	createErr    error
	placeErr     error
	onPlace      func(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error)
}

type axqlCompositePlaceTestMux struct {
	*axqlPlaceTestMux
	members []string
}

func (m *axqlCompositePlaceTestMux) ActiveMembers() []string {
	return slices.Clone(m.members)
}

func (m *axqlPlaceTestMux) CreateLocation(parent mux.Location, name string) (mux.Location, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createdCalls = append(m.createdCalls, parent.Instance+"|"+name)
	if m.createErr != nil {
		return mux.Location{}, m.createErr
	}
	m.nextSessNum++
	sessID := fmt.Sprintf("$%d", 10+m.nextSessNum)
	inst := parent.Instance
	if owner, rest, ok := mux.UnwrapLocation(parent); ok {
		if rest.Instance == "" {
			inst = owner + "::axql-test-" + owner
		}
	} else if inst == "" {
		inst = "axql-test-tmux"
	}
	loc := mux.Location{Instance: inst, SessionID: sessID, Session: name}
	winLoc := loc
	winLoc.WindowID = fmt.Sprintf("@%d", 10+m.nextSessNum)
	winLoc.Window = "shell"
	m.fakeMux.mu.Lock()
	if m.fakeMux.inv.Windows == nil {
		m.fakeMux.inv.Windows = map[string]mux.LocationRecord{}
	}
	m.fakeMux.inv.Windows[winLoc.Key()] = mux.LocationRecord{Location: winLoc}
	m.fakeMux.mu.Unlock()
	return loc, nil
}

func (m *axqlPlaceTestMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func (m *axqlPlaceTestMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.mu.Lock()
	m.placeCalls = append(m.placeCalls, req)
	hook := m.onPlace
	perr := m.placeErr
	m.nextWinNum++
	winNum := 20 + m.nextWinNum
	m.mu.Unlock()

	if hook != nil {
		return hook(dst, req)
	}
	if perr != nil {
		return mux.Location{}, "", perr
	}
	owner, _, wrapped := mux.UnwrapLocation(dst)
	loc := mux.Location{
		Instance:  dst.Instance,
		SessionID: dst.SessionID,
		Session:   dst.Session,
		WindowID:  fmt.Sprintf("@%d", winNum),
		Window:    req.Title,
	}
	paneID := fmt.Sprintf("%%%d", winNum)
	if req.Pane != "" {
		paneID = req.Pane
	} else if wrapped && owner != "" {
		paneID = owner + "::" + paneID
	}

	m.fakeMux.mu.Lock()
	if m.fakeMux.inv.Windows == nil {
		m.fakeMux.inv.Windows = map[string]mux.LocationRecord{}
	}
	m.fakeMux.inv.Windows[loc.Key()] = mux.LocationRecord{Location: loc}
	updated := false
	for i := range m.fakeMux.inv.Panes {
		if m.fakeMux.inv.Panes[i].ID == paneID {
			m.fakeMux.inv.Panes[i].Location = loc
			updated = true
			break
		}
	}
	if !updated {
		m.fakeMux.inv.Panes = append(m.fakeMux.inv.Panes, mux.Pane{
			ID:              paneID,
			Location:        loc,
			PID:             os.Getpid(),
			Cmd:             req.Harness,
			Agent:           req.Harness,
			SessionID:       req.Agent,
			SessionVerified: true,
			Tag:             req.Agent,
		})
	}
	m.fakeMux.mu.Unlock()
	return loc, paneID, nil
}

func TestAXQLCreateLocationValidationAndCompositeOrigin(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	// 1. Pre-scan rejections (read-only, cursor, page_size, peer).
	var scans atomic.Int32
	roSvc := New(Options{
		LoadConfig: func() (config.Config, error) {
			scans.Add(1)
			return config.Config{Mux: "tmux"}, nil
		},
	})
	for _, tc := range []struct {
		name       string
		req        AXQLRequest
		allowWrite bool
		wantErr    error
		wantStatus int
	}{
		{"read_only", AXQLRequest{Query: "CREATE LOCATION 'axql_test';"}, false, ErrAXQLReadOnly, http.StatusForbidden},
		{"cursor_rejected", AXQLRequest{Query: "CREATE LOCATION 'axql_test';", Cursor: "axqlc1.a.b"}, true, ErrAXQLInvalid, http.StatusBadRequest},
		{"page_size_rejected", AXQLRequest{Query: "CREATE LOCATION 'axql_test';", PageSize: 5}, true, ErrAXQLInvalid, http.StatusBadRequest},
		{"remote_peer_rejected", AXQLRequest{Query: "CREATE LOCATION 'axql_test';", Peer: "devbox"}, true, ErrAXQLMutationRejected, http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scans.Store(0)
			_, err := roSvc.AXQL(context.Background(), tc.req, tc.allowWrite)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			_, status, _, ok := ClassifyAXQLErr(err)
			if !ok || status != tc.wantStatus {
				t.Fatalf("status=%d ok=%v, want %d", status, ok, tc.wantStatus)
			}
			if scans.Load() != 0 {
				t.Fatalf("expected zero scans, got %d", scans.Load())
			}
		})
	}

	// 2. Support metadata advertises placement actions only when writable.
	roSup := AXQLSupportInfo(false)
	if len(roSup.WritableActions) != 0 || len(roSup.AllowedUpdateFields) != 0 || len(roSup.CreatableEntities) != 0 || roSup.MaxPlacementRows != MaxAXQLPlacementRows {
		t.Fatalf("unexpected read-only support: %+v", roSup)
	}
	rwSup := AXQLSupportInfo(true)
	if !slices.Equal(rwSup.WritableActions, []string{"archive", "metadata", "place", "create", "delete"}) ||
		!slices.Equal(rwSup.AllowedUpdateFields, []string{"status", "name", "group", "labels", "archived", "location"}) ||
		!slices.Equal(rwSup.CreatableEntities, []string{"locations"}) ||
		rwSup.MaxPlacementRows != MaxAXQLPlacementRows {
		t.Fatalf("unexpected writable support: %+v", rwSup)
	}

	// 3. Single tmux backend: preview -> confirm -> replay blocked -> duplicate blocked -> invalid name blocked.
	rawSock := filepath.Join(t.TempDir(), "tmux-secret-501", "default")
	workWin := mux.Location{Instance: rawSock, SessionID: "$1", Session: "work", WindowID: "@1", Window: "main"}
	tm := &axqlPlaceTestMux{
		fakeMux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:" + rawSock,
				Complete: true,
				Windows:  map[string]mux.LocationRecord{workWin.Key(): {Location: workWin}},
			},
		},
	}
	svc := New(Options{
		Mux:        tm,
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
	})

	// Invalid tmux name rejected before confirmation.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'bad.name';"}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("expected invalid tmux name rejection, got %v", err)
	}

	prev, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: true}, true)
	if err != nil {
		t.Fatalf("CREATE preview failed: %v", err)
	}
	if prev.Kind != "create" || prev.Entity != "locations" || prev.Action != "create" ||
		prev.Destination != "axql_test" || prev.DestinationMux != "tmux" ||
		!strings.HasPrefix(prev.DestinationInstance, "inst:") || strings.Contains(prev.DestinationInstance, rawSock) ||
		!slices.Equal(prev.Keys, []string{"tmux::axql_test"}) ||
		prev.Total != 1 || prev.Applied != 0 || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("unexpected CREATE preview: %+v", prev)
	}
	if len(tm.createdCalls) != 0 {
		t.Fatalf("preview must not create location: %v", tm.createdCalls)
	}

	applied, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_test';", Confirm: prev.Confirm, AllowCallerMux: true}, true)
	if err != nil {
		t.Fatalf("CREATE confirm failed: %v", err)
	}
	if applied.Applied != 1 || applied.Destination != "axql_test" || applied.DestinationMux != "tmux" ||
		applied.DestinationParentID == "" || !slices.Equal(applied.Keys, []string{"tmux::axql_test"}) ||
		!strings.HasPrefix(applied.DestinationInstance, "inst:") {
		t.Fatalf("unexpected CREATE receipt: %+v", applied)
	}
	if len(tm.createdCalls) != 1 || !strings.HasSuffix(tm.createdCalls[0], "|axql_test") {
		t.Fatalf("expected exact literal 'axql_test' (no ax- prefix), got %v", tm.createdCalls)
	}

	// Single-use confirmation replay must fail with ErrAXQLStaleConfirm.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_test';", Confirm: prev.Confirm, AllowCallerMux: true}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected replay ErrAXQLStaleConfirm, got %v", err)
	}
	// Duplicate live parent must be rejected.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: true}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("expected duplicate rejection, got %v", err)
	}

	// Raw socket path redaction on backend failure.
	tm.createErr = fmt.Errorf("connect %s failed", rawSock)
	prev2, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_fail';", AllowCallerMux: true}, true)
	if err != nil {
		t.Fatalf("preview2 failed: %v", err)
	}
	_, err = svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_fail';", Confirm: prev2.Confirm, AllowCallerMux: true}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) || strings.Contains(err.Error(), rawSock) {
		t.Fatalf("expected redacted socket error, got: %v", err)
	}
	tm.createErr = nil

	// 4. Composite mux=all (tmux + rex + tern): verified caller origin vs stale origin vs HTTP vs explicit backend.
	originWin := mux.Location{Instance: "tmux::" + rawSock, SessionID: "$1", Session: "work", WindowID: "@1", Window: "main"}
	comp := &axqlCompositePlaceTestMux{
		members: []string{"tmux", "rex", "tern"},
		axqlPlaceTestMux: &axqlPlaceTestMux{
			fakeMux: &fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:      "composite:tmux+rex+tern",
					Complete:   true,
					Origin:     originWin,
					OriginPane: "tmux::%1",
					Windows:    map[string]mux.LocationRecord{originWin.Key(): {Location: originWin}},
					Panes:      []mux.Pane{{ID: "tmux::%1", Location: originWin, PID: os.Getpid(), Dead: false}},
				},
			},
		},
	}
	compSvc := New(Options{
		Mux:        comp,
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "all"}, nil },
	})

	// Local CLI with verified live origin resolves bare CREATE LOCATION to calling mux (tmux).
	cliPrev, err := compSvc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: true}, true)
	if err != nil || cliPrev.DestinationMux != "tmux" || !slices.Equal(cliPrev.Keys, []string{"tmux::axql_test"}) {
		t.Fatalf("composite CLI verified origin failed: resp=%+v err=%v", cliPrev, err)
	}

	// HTTP caller must NEVER infer from server terminal even when Origin/OriginPane are live!
	httpCtx := broker.WithClientOrigin(context.Background(), broker.ClientOrigin{Kind: "http", ID: "browser-1"})
	_, err = compSvc.AXQL(httpCtx, AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: false, ClientScope: "u:write"}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "tmux::axql_test") {
		t.Fatalf("expected HTTP composite ambiguity guidance, got %v", err)
	}
	// Even if AllowCallerMux were accidentally set, HTTP ClientOrigin/ClientScope still blocks inference.
	_, err = compSvc.AXQL(httpCtx, AXQLRequest{Query: "CREATE LOCATION 'axql_test';", AllowCallerMux: true}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("expected HTTP origin guard to block inference, got %v", err)
	}

	// Explicit backend works from HTTP and CLI.
	expPrev, err := compSvc.AXQL(httpCtx, AXQLRequest{Query: "CREATE LOCATION 'tmux::axql_test';", ClientScope: "u:write"}, true)
	if err != nil || expPrev.DestinationMux != "tmux" || expPrev.Destination != "axql_test" || !slices.Equal(expPrev.Keys, []string{"tmux::axql_test"}) {
		t.Fatalf("explicit qualified CREATE over HTTP failed: resp=%+v err=%v", expPrev, err)
	}
	expApplied, err := compSvc.AXQL(httpCtx, AXQLRequest{Query: "CREATE LOCATION 'tmux::axql_test';", ClientScope: "u:write", Confirm: expPrev.Confirm}, true)
	if err != nil || expApplied.Applied != 1 || expApplied.Destination != "axql_test" || expApplied.DestinationMux != "tmux" {
		t.Fatalf("explicit qualified CREATE confirm failed: resp=%+v err=%v", expApplied, err)
	}

	// Stale (dead) OriginPane on local CLI must refuse bare CREATE and guide explicit syntax.
	comp.fakeMux.inv.Panes[0].Dead = true
	_, err = compSvc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'axql_other';", AllowCallerMux: true}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "tmux::axql_other") {
		t.Fatalf("expected stale origin to refuse bare CREATE with guidance, got %v", err)
	}
}

func TestAXQLPlaceDestinationResolutionAndIneligibleBatchAndLiveMove(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	workDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-scan bounds check: LIMIT > MaxAXQLPlacementRows fails before scanning sessions/muxes,
	// and LIMIT > MaxAllowedAXQLPlacementRows fails before even loading config.
	var cfgLoads, indexScans atomic.Int32
	boundSvc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfgLoads.Add(1)
			return config.Config{Mux: "tmux"}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			indexScans.Add(1)
			return nil
		},
	})
	_, err := boundSvc.AXQL(context.Background(), AXQLRequest{
		Query: fmt.Sprintf("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT %d", MaxAXQLPlacementRows+1),
	}, true)
	if !errors.Is(err, ErrAXQLLimitExceeded) || indexScans.Load() != 0 {
		t.Fatalf("expected pre-scan ErrAXQLLimitExceeded, got err=%v indexScans=%d", err, indexScans.Load())
	}
	cfgLoads.Store(0)
	_, err = boundSvc.AXQL(context.Background(), AXQLRequest{
		Query: fmt.Sprintf("UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT %d", config.MaxAllowedAXQLPlacementRows+1),
	}, true)
	if !errors.Is(err, ErrAXQLLimitExceeded) || cfgLoads.Load() != 0 || indexScans.Load() != 0 {
		t.Fatalf("expected pre-config ErrAXQLLimitExceeded, got err=%v cfgLoads=%d indexScans=%d", err, cfgLoads.Load(), indexScans.Load())
	}

	// 2. Composite destination resolution: unique bare name works; duplicate across muxes requires qualification.
	tmuxDest := mux.Location{Instance: "tmux::tmux-inst", SessionID: "$2", Session: "axql_test", WindowID: "@2", Window: "sh"}
	rexDest := mux.Location{Instance: "rex::rex:gen1", SessionID: "session:11111111-1111-4111-8111-111111111111", Session: "axql_test", WindowID: "window:22222222-2222-4222-8222-222222222222", Window: "w1"}
	workSrc := mux.Location{Instance: "tmux::tmux-inst", SessionID: "$1", Session: "work", WindowID: "@1", Window: "codex"}

	compMux := &axqlCompositePlaceTestMux{
		members: []string{"tmux", "rex", "tern"},
		axqlPlaceTestMux: &axqlPlaceTestMux{
			fakeMux: &fakeMux{
				active: true,
				inv: mux.Inventory{
					Scope:    "composite:tmux+rex+tern",
					Complete: true,
					Windows: map[string]mux.LocationRecord{
						tmuxDest.Key(): {Location: tmuxDest},
						workSrc.Key():  {Location: workSrc},
					},
					Panes: []mux.Pane{
						{
							ID:              "tmux::%11",
							Locator:         "tmux:work:1.0",
							Location:        workSrc,
							PID:             os.Getpid(),
							Cmd:             "codex",
							Agent:           "codex",
							SessionID:       "sess-live-1",
							SessionVerified: true,
							Tag:             "sess-live-1",
						},
					},
				},
			},
		},
	}

	sessRows := []session.Session{
		{Details: session.Details{ID: "sess-live-1", Harness: "codex", Dir: workDir}, Format: "codex", Created: base.Add(-4 * time.Hour)},
		{Details: session.Details{ID: "sess-bad-dir", Harness: "pi", Dir: filepath.Join(root, "missing-dir")}, Format: "pi", File: filepath.Join(root, "s2.jsonl"), Created: base.Add(-3 * time.Hour)},
		{Details: session.Details{ID: "sess-good-3", Harness: "codex", Dir: workDir}, Format: "codex", Created: base.Add(-2 * time.Hour)},
	}
	if err := os.WriteFile(filepath.Join(root, "s2.jsonl"), []byte(`{"type":"session","id":"sess-bad-dir"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Mux = "all"
	svc := New(Options{
		Mux:           compMux,
		LoadConfig:    func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session { return slices.Clone(sessRows) },
	})

	// Missing destination rejects with CREATE LOCATION hint.
	_, err = svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'missing_loc' ORDER BY created_timestamp ASC LIMIT 1",
	}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "CREATE LOCATION 'missing_loc'") {
		t.Fatalf("expected missing destination guidance, got %v", err)
	}

	// Ineligible batch (2nd oldest has missing dir) must reject ENTIRE batch without skipping to sess-good-3!
	_, err = svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 2",
	}, true)
	if ae, ok := AsAXQLError(err); !errors.Is(err, ErrAXQLMutationRejected) || !ok || !slices.Equal(ae.Rejected, []string{"sess-bad-dir"}) {
		t.Fatalf("expected ineligible batch rejection on sess-bad-dir without skipping, got err=%v ae=%+v", err, ae)
	}
	if len(compMux.placeCalls) != 0 {
		t.Fatalf("rejected batch must not place any session: %v", compMux.placeCalls)
	}

	// Duplicate literal name across tmux + rex rejects bare SET location and guides explicit backend.
	compMux.fakeMux.inv.Windows[rexDest.Key()] = mux.LocationRecord{Location: rexDest}
	_, err = svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'axql_test' WHERE id = 'sess-live-1'",
	}, true)
	if !errors.Is(err, ErrAXQLMutationRejected) || !strings.Contains(err.Error(), "::axql_test") {
		t.Fatalf("expected ambiguous destination guidance, got %v", err)
	}

	// Explicit backend resolves directly to tmux's axql_test, previews move of live unmanaged pane.
	prev, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'tmux::axql_test' WHERE id = 'sess-live-1'",
	}, true)
	if err != nil {
		t.Fatalf("live move preview failed: %v", err)
	}
	wantPlaceCols := []string{"id", "status", "action", "harness", "description", "created_timestamp", "location", "destination"}
	if !slices.Equal(prev.Columns, wantPlaceCols) {
		t.Fatalf("placement preview columns = %v, want %v", prev.Columns, wantPlaceCols)
	}
	if prev.Action != "place" || prev.Destination != "axql_test" || prev.DestinationMux != "tmux" ||
		prev.DestinationParentID != "$2" || prev.WillMove != 1 || prev.Applied != 0 || !prev.RequiresConfirm ||
		!slices.Equal(prev.Keys, []string{"sess-live-1"}) {
		t.Fatalf("unexpected live move preview: %+v", prev)
	}
	if gotAction := prev.Rows[0][2]; gotAction != "move" {
		t.Fatalf("expected preview action 'move', got %v", gotAction)
	}

	// Stale pane PID change between preview and confirm must abort with ErrAXQLStaleConfirm.
	compMux.fakeMux.inv.Panes[0].PID = os.Getpid() + 1000
	if _, err := svc.AXQL(context.Background(), AXQLRequest{
		Query:   "UPDATE sessions SET location = 'tmux::axql_test' WHERE id = 'sess-live-1'",
		Confirm: prev.Confirm,
	}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected stale confirm on pane PID change, got %v", err)
	}
	if len(compMux.placeCalls) != 0 {
		t.Fatalf("stale confirm must not call PlaceAgent: %v", compMux.placeCalls)
	}

	// Fresh preview -> confirm moves the live pane into tmux::axql_test.
	compMux.fakeMux.inv.Panes[0].PID = os.Getpid()
	delete(compMux.fakeMux.inv.Windows, rexDest.Key()) // Now bare 'axql_test' is unique again!
	prev2, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'axql_test' WHERE id = 'sess-live-1'",
	}, true)
	if err != nil || prev2.Confirm == "" || prev2.DestinationMux != "tmux" {
		t.Fatalf("unique bare placement preview failed: resp=%+v err=%v", prev2, err)
	}
	applied, err := svc.AXQL(context.Background(), AXQLRequest{
		Query:   "UPDATE sessions SET location = 'axql_test' WHERE id = 'sess-live-1'",
		Confirm: prev2.Confirm,
	}, true)
	if err != nil {
		t.Fatalf("live move confirm failed: %v", err)
	}
	if !slices.Equal(applied.Columns, wantPlaceCols) {
		t.Fatalf("placement receipt columns = %v, want %v", applied.Columns, wantPlaceCols)
	}
	if applied.Applied != 1 || applied.Rows[0][2] != "moved" || len(compMux.placeCalls) != 1 || compMux.placeCalls[0].Pane != "tmux::%11" {
		t.Fatalf("unexpected live move receipt: %+v calls=%+v", applied, compMux.placeCalls)
	}

	// Re-previewing the now-placed solo pane reports already_placed with no confirmation required.
	already, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET location = 'axql_test' WHERE id = 'sess-live-1'",
	}, true)
	if err != nil || already.AlreadyPlaced != 1 || already.RequiresConfirm || already.Confirm != "" || already.Rows[0][2] != "already_placed" {
		t.Fatalf("expected already_placed preview, got resp=%+v err=%v", already, err)
	}

	// Cross-action safety: archive UPDATE still rejects live sessions and rejects LIMIT/missing WHERE.
	if _, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET status = 'archived' WHERE id = 'sess-live-1'",
	}, true); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("archive UPDATE must still reject live session, got %v", err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{
		Query: "UPDATE sessions SET status = 'archived' ORDER BY created_timestamp ASC LIMIT 1",
	}, true); !errors.Is(err, ErrAXQLInvalid) {
		t.Fatalf("archive UPDATE must still reject missing WHERE/LIMIT, got %v", err)
	}

	// Cross-action token rejection: a CREATE token cannot confirm an archive or placement UPDATE.
	createPrev, err := svc.AXQL(context.Background(), AXQLRequest{Query: "CREATE LOCATION 'tmux::other_loc';"}, true)
	if err != nil || createPrev.Confirm == "" {
		t.Fatalf("create preview failed: %v", err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{
		Query:   "UPDATE sessions SET location = 'axql_test' WHERE id = 'sess-live-1'",
		Confirm: createPrev.Confirm,
	}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected cross-action token rejection, got %v", err)
	}
	_ = meta.Load("sess-live-1")
}
