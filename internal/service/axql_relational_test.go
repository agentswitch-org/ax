package service

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestAXQLRelationalSessionLocationsAndDetachSemantics(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	const secretSocket = "mux-fixture-secret-socket-901"
	locUnman := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@1", Window: "solo"}
	locPref := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@2", Window: "pref"}
	locAlt := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@3", Window: "alt"}
	locObs := mux.Location{Instance: secretSocket, SessionID: "$1", Session: "work", WindowID: "@4", Window: "obs"}

	runInfo := &broker.Info{
		ID:      "s-managed",
		RunID:   "run-1",
		Harness: "claude",
		PID:     os.Getpid(),
		Clients: []int{os.Getpid(), os.Getpid() + 1},
	}
	detachedRun := &broker.Info{
		ID:      "s-detached",
		RunID:   "run-2",
		Harness: "claude",
		PID:     os.Getpid(),
	}

	unmanPane := mux.Pane{ID: "%1", SessionID: "s-live", SessionVerified: true, PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "work:1.0", Location: locUnman}
	prefPane := mux.Pane{ID: "%2", SessionID: "s-managed", SessionVerified: true, Managed: true, PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "work:2.0", Location: locPref}
	altPane := mux.Pane{ID: "%3", SessionID: "s-managed", SessionVerified: true, Managed: true, PID: os.Getpid() + 1, Agent: "claude", Cmd: "claude", Locator: "work:3.0", Location: locAlt}
	obsPane := mux.Pane{ID: "%4", SessionID: "s-obs", SessionVerified: false, Agent: "omp", Cmd: "omp", Locator: "work:4.0", Location: locObs}

	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:rel-sloc",
			Complete: true,
			Origin:   locPref,
			Windows: map[string]mux.LocationRecord{
				locUnman.Key(): {Location: locUnman, Agents: []string{"s-live"}},
				locPref.Key():  {Location: locPref, Agents: []string{"s-managed"}},
				locAlt.Key():   {Location: locAlt, Agents: []string{"s-managed"}},
				locObs.Key():   {Location: locObs, Agents: []string{"s-obs"}},
			},
			Panes: []mux.Pane{unmanPane, prefPane, altPane, obsPane},
			LiveSessions: map[string]mux.Pane{
				"s-live":    unmanPane,
				"s-managed": prefPane,
			},
		},
	}

	peerLoc1 := mux.Location{Instance: secretSocket, SessionID: "$9", Session: "remote", WindowID: "@1", Window: "one"}
	peerLoc2 := mux.Location{Instance: secretSocket, SessionID: "$9", Session: "remote", WindowID: "@2", Window: "two"}

	svc := New(Options{
		Mux: fm,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "local-rel-node"
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{{Name: "east", Transport: "ssh east"}}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s-live", Harness: "claude"}},
				{Details: session.Details{ID: "s-managed", Harness: "claude"}, Managed: true, ManagedRun: runInfo, ManagedRunID: runInfo.RunID},
				{Details: session.Details{ID: "s-detached", Harness: "claude"}, Managed: true, ManagedRun: detachedRun, ManagedRunID: detachedRun.RunID},
				{Details: session.Details{ID: "s-stopped", Harness: "codex"}},
				{Details: session.Details{ID: "s-obs", Harness: "omp"}, ObservedOnly: true},
			}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "east-rel-node",
				Hostname:      "east",
				Sessions: []wire.Session{
					{
						Details:              session.Details{ID: "p-live", Harness: "claude"},
						Runtime:              state.Runtime{State: state.Live, ManagedRunID: "p-run"},
						Managed:              true,
						LocationKeys:         []string{peerLoc1.Key(), peerLoc2.Key()},
						PreferredLocationKey: peerLoc1.Key(),
					},
					{
						Details: session.Details{ID: "p-detached", Harness: "claude"},
						Runtime: state.Runtime{State: state.Live, ManagedRunID: "p-det"},
						Managed: true,
					},
				},
				Locations: []wire.Location{
					{Mux: "tmux", Instance: peerLoc1.Instance, SessionID: peerLoc1.SessionID, Session: peerLoc1.Session, WindowID: peerLoc1.WindowID, Window: peerLoc1.Window, Agents: []string{"p-live"}},
					{Mux: "tmux", Instance: peerLoc2.Instance, SessionID: peerLoc2.SessionID, Session: peerLoc2.Session, WindowID: peerLoc2.WindowID, Window: peerLoc2.Window, Agents: []string{"p-live"}},
				},
			}, nil
		},
	})

	res, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, session_id, location_id, host, preferred, representative FROM session_locations ORDER BY session_id, location_id",
	}, false)
	if err != nil {
		t.Fatalf("SELECT session_locations: %v", err)
	}
	if res.Entity != axql.EntitySessionLocations || res.Aggregated {
		t.Fatalf("unexpected header: entity=%q agg=%v", res.Entity, res.Aggregated)
	}
	// Expected rows: 1 (s-live) + 2 (s-managed) + 2 (east/p-live) = 5.
	// Detached (s-detached, east/p-detached), stopped (s-stopped), and observed-only (s-obs) MUST have 0 rows.
	if res.Total != 5 || len(res.Rows) != 5 || len(res.Keys) != 5 || len(res.SessionKeys) != 5 {
		t.Fatalf("unexpected session_locations counts: total=%d rows=%d keys=%d skeys=%d (%+v)", res.Total, len(res.Rows), len(res.Keys), len(res.SessionKeys), res.Rows)
	}

	rawJSON, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), secretSocket) || strings.Contains(string(rawJSON), `\u0000`) {
		t.Fatalf("session_locations leaked raw socket or NUL: %s", string(rawJSON))
	}

	// SELECT FROM session_locations must not write location history files.
	locFiles, _ := filepath.Glob(filepath.Join(stateDir, "ax", "locations*"))
	if len(locFiles) != 0 {
		t.Fatalf("SELECT FROM session_locations touched location history files: %v", locFiles)
	}

	wantUnmanLoc := AXQLLocationKey("", locUnman.Key())
	wantPrefLoc := AXQLLocationKey("", locPref.Key())
	wantAltLoc := AXQLLocationKey("", locAlt.Key())
	wantPeerLoc1 := AXQLLocationKey("east", "east::"+peerLoc1.Key())
	wantPeerLoc2 := AXQLLocationKey("east", "east::"+peerLoc2.Key())

	type slocExpect struct {
		host      any
		preferred bool
		rep       bool
	}
	want := map[string]slocExpect{
		"s-live|" + wantUnmanLoc:      {host: nil, preferred: false, rep: true},
		"s-managed|" + wantPrefLoc:    {host: nil, preferred: true, rep: true},
		"s-managed|" + wantAltLoc:     {host: nil, preferred: false, rep: false},
		"east/p-live|" + wantPeerLoc1: {host: "east", preferred: true, rep: true},
		"east/p-live|" + wantPeerLoc2: {host: "east", preferred: false, rep: false},
	}

	seenKeys := make(map[string]bool)
	for i, row := range res.Rows {
		k, _ := row[0].(string)
		sk, _ := row[1].(string)
		lk, _ := row[2].(string)
		if !isOpaqueAXQLKey(k, "sloc:", 32) || seenKeys[k] || res.Keys[i] != k {
			t.Fatalf("row[%d] key=%q (resp.Keys=%q) invalid or duplicate", i, k, res.Keys[i])
		}
		seenKeys[k] = true
		if res.SessionKeys[i] != sk {
			t.Fatalf("row[%d] SessionKeys=%q != session_id=%q", i, res.SessionKeys[i], sk)
		}
		exp, ok := want[sk+"|"+lk]
		if !ok {
			t.Fatalf("unexpected session_location row[%d]: %#v", i, row)
		}
		if row[3] != exp.host || row[4] != exp.preferred || row[5] != exp.rep {
			t.Fatalf("row[%d] (%s|%s) = %#v, want %+v", i, sk, lk, row, exp)
		}
		delete(want, sk+"|"+lk)
	}
	if len(want) != 0 {
		t.Fatalf("missing expected session_locations rows: %+v", want)
	}
}

func TestAXQLRelationalLocationOccupancyAndLocationSelfJoin(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, base)

	const inst = "tmux-occ-fixture"
	parentWork := mux.Location{Instance: inst, SessionID: "$1", Session: "work"}
	childAgent := mux.Location{Instance: inst, SessionID: "$1", Session: "work", WindowID: "@1", Window: "agent"}
	childEmpty := mux.Location{Instance: inst, SessionID: "$1", Session: "work", WindowID: "@2", Window: "empty"}
	childShell := mux.Location{Instance: inst, SessionID: "$1", Session: "work", WindowID: "@3", Window: "shell"}
	closedLoc := mux.Location{Instance: inst, SessionID: "$9", Session: "legacy", WindowID: "@9", Window: "old"}

	const scope = "tmux:rel-occ"
	if _, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
		records[closedLoc.Key()] = mux.LocationRecord{
			Location: closedLoc,
			LastSeen: base.Add(-2 * time.Hour),
			Agents:   []string{"s-old"},
		}
		return true
	}); err != nil {
		t.Fatal(err)
	}

	paneAgent := mux.Pane{ID: "%1", SessionID: "s-1", SessionVerified: true, Locator: "work:1.0", Location: childAgent, Cmd: "claude", Agent: "claude"}
	paneShell := mux.Pane{ID: "%3", Locator: "work:3.0", Location: childShell, Cmd: "zsh"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    scope,
			Complete: true,
			Origin:   childAgent,
			Windows: map[string]mux.LocationRecord{
				parentWork.Key(): {Location: parentWork, LastSeen: base},
				childAgent.Key(): {Location: childAgent, WindowIndex: 1, LastSeen: base, Agents: []string{"s-1"}},
				childEmpty.Key(): {Location: childEmpty, WindowIndex: 2, LastSeen: base},
				childShell.Key(): {Location: childShell, WindowIndex: 3, LastSeen: base},
			},
			Panes:        []mux.Pane{paneAgent, paneShell},
			LiveSessions: map[string]mux.Pane{"s-1": paneAgent},
		},
	}

	svc := New(Options{
		Mux: fm,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "local-occ-node"
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{{Name: "east", Transport: "ssh east"}}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s-1", Harness: "claude"}}}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			peerAgentLoc := mux.Location{Instance: "tmux-peer-inst", SessionID: "$2", Session: "remote", WindowID: "@1", Window: "peer-agent"}
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "east-occ-node",
				Hostname:      "east",
				Sessions: []wire.Session{
					{
						Details:      session.Details{ID: "p-1", Harness: "claude"},
						Runtime:      state.Runtime{State: state.Live},
						LocationKeys: []string{peerAgentLoc.Key()},
					},
				},
				Locations: []wire.Location{
					{Mux: "tmux", Instance: "tmux-peer-inst", SessionID: "$2", Session: "remote"},
					{Mux: "tmux", Instance: "tmux-peer-inst", SessionID: "$2", Session: "remote", WindowID: "@1", Window: "peer-agent", Agents: []string{"p-1"}},
					{Mux: "tmux", Instance: "tmux-peer-inst", SessionID: "$2", Session: "remote", WindowID: "@2", Window: "peer-shell", ShellOnly: true},
				},
			}, nil
		},
	})

	occ, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, host, mux, path, kind, live, session_count, pane_count, shell_only FROM location_occupancy ORDER BY path",
	}, false)
	if err != nil {
		t.Fatalf("SELECT location_occupancy: %v", err)
	}
	if occ.Entity != axql.EntityLocationOccupancy || occ.Total != 8 || len(occ.Rows) != 8 || len(occ.SessionKeys) != 0 {
		t.Fatalf("unexpected location_occupancy: %+v", occ)
	}
	byPath := make(map[string][]any, len(occ.Rows))
	for i, row := range occ.Rows {
		if occ.Keys[i] != row[0] || !isOpaqueAXQLKey(occ.Keys[i], "loc:", 32) {
			t.Fatalf("occupancy key mismatch at %d: row=%#v keys=%q", i, row, occ.Keys[i])
		}
		p, _ := row[3].(string)
		byPath[p] = row
	}
	// Known local live counts preserve integer 0 and positive counts.
	if r := byPath["work"]; r[4] != "parent" || r[5] != true || r[6] != int64(0) || r[7] != int64(0) || r[8] != false {
		t.Fatalf("parent occupancy = %#v", r)
	}
	if r := byPath["work / agent"]; r[4] != "concrete" || r[5] != true || r[6] != int64(1) || r[7] != int64(1) || r[8] != false {
		t.Fatalf("agent occupancy = %#v", r)
	}
	if r := byPath["work / empty"]; r[4] != "concrete" || r[5] != true || r[6] != int64(0) || r[7] != int64(0) || r[8] != false {
		t.Fatalf("empty occupancy = %#v", r)
	}
	if r := byPath["work / shell"]; r[4] != "concrete" || r[5] != true || r[6] != int64(0) || r[7] != int64(1) || r[8] != true {
		t.Fatalf("shell occupancy = %#v", r)
	}
	// Unknown counts (closed local history and remote peer reports, including
	// shell_only=true live peer Locations) MUST return NULL, never 0.
	if r := byPath["legacy / old"]; r[4] != "concrete" || r[5] != false || r[6] != int64(1) || r[7] != nil || r[8] != false {
		t.Fatalf("closed occupancy = %#v", r)
	}
	if r := byPath["remote"]; r[1] != "east" || r[4] != "parent" || r[5] != true || r[6] != int64(0) || r[7] != nil || r[8] != false {
		t.Fatalf("peer parent occupancy = %#v", r)
	}
	if r := byPath["remote / peer-agent"]; r[1] != "east" || r[4] != "concrete" || r[5] != true || r[6] != int64(1) || r[7] != nil || r[8] != false {
		t.Fatalf("peer agent occupancy = %#v", r)
	}
	if r := byPath["remote / peer-shell"]; r[1] != "east" || r[4] != "concrete" || r[5] != true || r[6] != int64(0) || r[7] != nil || r[8] != true {
		t.Fatalf("peer shell_only occupancy = %#v", r)
	}

	// Verify exact pane_count/session_count/shell_only parity between locations
	// and location_occupancy across all 8 rows (local live, closed, and peer incl shell_only=true).
	parity, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT l.path, l.pane_count, o.pane_count, l.shell_only, o.shell_only, l.session_count, o.session_count " +
			"FROM locations l JOIN location_occupancy o ON o.id = l.id ORDER BY l.path",
	}, false)
	if err != nil || parity.Total != 8 || len(parity.Rows) != 8 {
		t.Fatalf("locations JOIN location_occupancy parity = %+v err=%v", parity, err)
	}
	for _, r := range parity.Rows {
		if r[1] != r[2] || r[3] != r[4] || r[5] != r[6] {
			t.Fatalf("locations vs location_occupancy mismatch for %v: %#v", r[0], r)
		}
	}

	// Verify parent_location_id -> parent.key identity directly (required for locations self-joins).
	locsRes, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, parent_location_id, kind, name, path FROM locations ORDER BY path",
	}, false)
	if err != nil || locsRes.Total != 8 {
		t.Fatalf("SELECT locations parent_location_id check: %+v err=%v", locsRes, err)
	}
	locByPath := make(map[string][]any, len(locsRes.Rows))
	for _, r := range locsRes.Rows {
		p, _ := r[4].(string)
		locByPath[p] = r
	}
	workKey, _ := locByPath["work"][0].(string)
	remoteKey, _ := locByPath["remote"][0].(string)
	if !isOpaqueAXQLKey(workKey, "loc:", 32) || locByPath["work"][1] != nil || locByPath["work"][2] != axql.LocationKindParent {
		t.Fatalf("work parent row = %#v", locByPath["work"])
	}
	if !isOpaqueAXQLKey(remoteKey, "loc:", 32) || locByPath["remote"][1] != nil || locByPath["remote"][2] != axql.LocationKindParent {
		t.Fatalf("remote parent row = %#v", locByPath["remote"])
	}
	for _, childPath := range []string{"work / agent", "work / empty", "work / shell"} {
		cr := locByPath[childPath]
		if cr[2] != axql.LocationKindConcrete || cr[1] != workKey {
			t.Fatalf("child %q row = %#v, want kind=concrete parent_location_id=%q", childPath, cr, workKey)
		}
	}
	for _, childPath := range []string{"remote / peer-agent", "remote / peer-shell"} {
		cr := locByPath[childPath]
		if cr[2] != axql.LocationKindConcrete || cr[1] != remoteKey {
			t.Fatalf("peer child %q row = %#v, want kind=concrete parent_location_id=%q", childPath, cr, remoteKey)
		}
	}
	if cr := locByPath["legacy / old"]; cr[2] != axql.LocationKindConcrete || cr[1] == nil || cr[1] == workKey || cr[1] == remoteKey {
		t.Fatalf("closed child row = %#v, want distinct non-nil parent_location_id", cr)
	}

	// Self-join concrete children to their parent row via locations.parent_location_id = locations.id.
	t.Run("sql_self_join", func(t *testing.T) {
		selfJoin, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT c.name, p.name, c.kind, p.kind FROM locations c JOIN locations p ON c.parent_location_id = p.id ORDER BY p.name, c.name",
		}, false)
		if err != nil {
			t.Fatalf("locations self-join: %v", err)
		}
		if selfJoin.Entity != axql.EntityLocations || selfJoin.Aggregated || len(selfJoin.SessionKeys) != 0 || selfJoin.Total != 5 {
			t.Fatalf("unexpected locations self-join: %+v", selfJoin)
		}
		wantPairs := [][2]string{
			{"peer-agent", "remote"},
			{"peer-shell", "remote"},
			{"agent", "work"},
			{"empty", "work"},
			{"shell", "work"},
		}
		for i, row := range selfJoin.Rows {
			if row[0] != wantPairs[i][0] || row[1] != wantPairs[i][1] || row[2] != "concrete" || row[3] != "parent" {
				t.Fatalf("self-join row[%d] = %#v, want %v", i, row, wantPairs[i])
			}
			if !isOpaqueAXQLKey(selfJoin.Keys[i], "row:", 32) {
				t.Fatalf("self-join key[%d] = %q, want opaque row:<32-hex>", i, selfJoin.Keys[i])
			}
		}
	})
}

func TestAXQLRelationalHostSummaryOfflineEmptyAndStrictAliases(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	var indexCalls, peerCalls atomic.Int32
	cfg := config.Config{
		NodeID: "local-host-summary-node",
		Mux:    "none",
		Hosts: []config.Host{
			{Name: "online-busy", Transport: "ssh online-busy"},
			{Name: "online-dup", Transport: "ssh online-dup"},
			{Name: "online-empty", Transport: "ssh online-empty"},
			{Name: "offline-peer", Transport: "ssh offline-peer"},
			{Name: "self-alias", Transport: "ssh self-alias"},
			// Two IP-named peers both sanitize to hostDisplayName="peer";
			// host_summary must group strictly by raw alias before display sanitization.
			{Name: "192.0.2.10", Transport: "ssh 192.0.2.10"},
			{Name: "192.0.2.20", Transport: "ssh 192.0.2.20"},
		},
	}

	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			indexCalls.Add(1)
			return []session.Session{
				{Details: session.Details{ID: "loc-1", Harness: "claude"}},
			}
		},
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			peerCalls.Add(1)
			switch h.Name {
			case "online-busy", "online-dup":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "node-busy",
					Hostname:      "busy",
					Sessions: []wire.Session{
						{Details: session.Details{ID: "b-live", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}},
						{Details: session.Details{ID: "b-stop", Harness: "codex"}},
					},
					Locations: []wire.Location{
						{Mux: "tmux", Instance: "tmux:1", SessionID: "$1", Session: "w", WindowID: "@1", Window: "a", Agents: []string{"b-live"}},
					},
				}, nil
			case "online-empty":
				return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: "node-empty", Hostname: "empty"}, nil
			case "self-alias":
				return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: cfg.NodeID, Hostname: "self"}, nil
			case "192.0.2.10":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "node-ip-10",
					Sessions:      []wire.Session{{Details: session.Details{ID: "ip10-1", Harness: "claude"}}},
				}, nil
			case "192.0.2.20":
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "node-ip-20",
					Sessions: []wire.Session{
						{Details: session.Details{ID: "ip20-1", Harness: "claude"}},
						{Details: session.Details{ID: "ip20-2", Harness: "claude"}},
						{Details: session.Details{ID: "ip20-3", Harness: "claude"}},
					},
				}, nil
			default:
				return wire.Report{}, errors.New("offline")
			}
		},
	})

	// 1. Hosts-only query must skip session indexing (per-query planning via Sources).
	indexCalls.Store(0)
	hostsOnly, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT name, status FROM hosts ORDER BY name"}, false)
	if err != nil || indexCalls.Load() != 0 || hostsOnly.Total != 6 {
		t.Fatalf("hosts-only query: total=%d indexCalls=%d err=%v", hostsOnly.Total, indexCalls.Load(), err)
	}

	// 2. host_summary includes local, online-busy, online-empty (0/0/0), offline-peer (0/0/0),
	// and both distinct IP peers (1/0/0 and 3/0/0) while excluding suppressed self-alias and online-dup.
	summary, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, name, status, session_count, live_session_count, location_count FROM host_summary ORDER BY id",
	}, false)
	if err != nil {
		t.Fatalf("SELECT host_summary: %v", err)
	}
	if summary.Entity != axql.EntityHostSummary || summary.Aggregated || len(summary.SessionKeys) != 0 || summary.Total != 6 {
		t.Fatalf("unexpected host_summary: %+v", summary)
	}

	byKey := make(map[string][]any, len(summary.Rows))
	for i, row := range summary.Rows {
		k, _ := row[0].(string)
		if summary.Keys[i] != k {
			t.Fatalf("host_summary key mismatch at %d: %#v / %q", i, row, summary.Keys[i])
		}
		byKey[k] = row
	}
	if r := byKey["host:local"]; r[1] != "local" || r[2] != "local" || r[3] != int64(1) || r[4] != int64(0) || r[5] != int64(0) {
		t.Fatalf("local host_summary = %#v", r)
	}
	if r := byKey[hostDigest("alias", "online-busy")]; r[1] != "online-busy" || r[2] != "online" || r[3] != int64(2) || r[4] != int64(1) || r[5] != int64(1) {
		t.Fatalf("online-busy host_summary = %#v", r)
	}
	if r := byKey[hostDigest("alias", "online-empty")]; r[1] != "online-empty" || r[2] != "online" || r[3] != int64(0) || r[4] != int64(0) || r[5] != int64(0) {
		t.Fatalf("online-empty host_summary = %#v", r)
	}
	if r := byKey[hostDigest("alias", "offline-peer")]; r[1] != "offline-peer" || r[2] != "never_seen" || r[3] != int64(0) || r[4] != int64(0) || r[5] != int64(0) {
		t.Fatalf("offline-peer host_summary = %#v", r)
	}
	// Strict raw-alias grouping kept 192.0.2.10 (1 session) and 192.0.2.20 (3 sessions) separate despite shared display name "peer".
	if r := byKey[hostDigest("alias", "192.0.2.10")]; r[1] != "peer" || r[2] != "online" || r[3] != int64(1) {
		t.Fatalf("192.0.2.10 host_summary = %#v", r)
	}
	if r := byKey[hostDigest("alias", "192.0.2.20")]; r[1] != "peer" || r[2] != "online" || r[3] != int64(3) {
		t.Fatalf("192.0.2.20 host_summary = %#v", r)
	}

	// 3. Peer-scoped host_summary for an offline configured peer returns 0/0/0 cleanly; unknown peer fails.
	offSummary, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT name, status, session_count, live_session_count, location_count FROM host_summary",
		Peer:  "offline-peer",
	}, false)
	if err != nil || offSummary.Total != 1 || offSummary.Rows[0][0] != "offline-peer" || offSummary.Rows[0][2] != int64(0) {
		t.Fatalf("offline peer host_summary = %+v err=%v", offSummary, err)
	}
	if _, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT * FROM host_summary", Peer: "unknown-peer"}, false); !errors.Is(err, ErrAXQLPeerUnavailable) {
		t.Fatalf("unknown peer host_summary err = %v, want ErrAXQLPeerUnavailable", err)
	}

	// 4. LocalOnly host_summary skips peers entirely.
	peerCalls.Store(0)
	locSummary, err := svc.AXQL(t.Context(), AXQLRequest{Query: "SELECT name, session_count FROM host_summary", LocalOnly: true}, false)
	if err != nil || peerCalls.Load() != 0 || locSummary.Total != 1 || locSummary.Rows[0][0] != "local" || locSummary.Rows[0][1] != int64(1) {
		t.Fatalf("local-only host_summary = %+v peerCalls=%d err=%v", locSummary, peerCalls.Load(), err)
	}

	// 5. Historical removed peer in OwnerHistory gets 0/0/0 (never inherits local counts).
	if err := RecordHostReport(cfg, config.Host{Name: "retired", Transport: "ssh retired"}, scopeReport("node-retired"), time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	ownerSum, err := svc.AXQL(t.Context(), AXQLRequest{
		Query:        "SELECT name, status, session_count, live_session_count, location_count FROM host_summary WHERE name = 'retired'",
		OwnerHistory: true,
	}, false)
	if err != nil || ownerSum.Total != 1 || ownerSum.Rows[0][1] != "disconnected" || ownerSum.Rows[0][2] != int64(0) || ownerSum.Rows[0][3] != int64(0) || ownerSum.Rows[0][4] != int64(0) {
		t.Fatalf("retired owner host_summary = %+v err=%v", ownerSum, err)
	}
}

func TestAXQLGroupKeysAcrossPages(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	load := func() *Service {
		return New(Options{
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			Mux:        mux.New("none"),
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{
					{Details: session.Details{ID: "a", Harness: "claude"}},
					{Details: session.Details{ID: "b", Harness: "codex"}},
				}
			},
		})
	}
	for _, tc := range []struct {
		query string
		rows  [][]any
	}{
		{"SELECT harness, COUNT(*) FROM sessions GROUP BY 1", [][]any{{"claude", int64(1)}, {"codex", int64(1)}}},
		{"SELECT COUNT(*) FROM sessions GROUP BY harness", [][]any{{int64(1)}, {int64(1)}}},
	} {
		svc := load()
		req := AXQLRequest{Query: tc.query, LocalOnly: true, PageSize: 1}
		first, err := svc.AXQL(t.Context(), req, false)
		if err != nil || first.Total != 2 || first.NextCursor == "" || !first.Aggregated || len(first.SessionKeys) != 0 ||
			len(first.Keys) != 1 || !isOpaqueAXQLKey(first.Keys[0], "grp:", 32) || !slices.Equal(first.Rows[0], tc.rows[0]) {
			t.Fatalf("%s: page 1 rows=%v keys=%v err=%v", tc.query, first.Rows, first.Keys, err)
		}
		req.Cursor = first.NextCursor
		var secondKey string
		for _, reader := range []*Service{svc, load()} {
			second, err := reader.AXQL(t.Context(), req, false)
			if err != nil || second.Total != 2 || second.HasMore || !second.Aggregated || len(second.SessionKeys) != 0 ||
				len(second.Keys) != 1 || !isOpaqueAXQLKey(second.Keys[0], "grp:", 32) || second.Keys[0] == first.Keys[0] ||
				(secondKey != "" && second.Keys[0] != secondKey) || !slices.Equal(second.Rows[0], tc.rows[1]) {
				t.Fatalf("%s: page 2 rows=%v keys=%v first=%v err=%v", tc.query, second.Rows, second.Keys, first.Keys, err)
			}
			secondKey = second.Keys[0]
		}
		all, err := svc.AXQL(t.Context(), AXQLRequest{Query: tc.query, LocalOnly: true}, false)
		if err != nil || !slices.Equal(all.Keys, []string{first.Keys[0], secondKey}) {
			t.Fatalf("%s: whole result keys=%v err=%v", tc.query, all.Keys, err)
		}
	}

	// Exercise the defensive path even when SQLite supplies correct keys.
	const collision = "grp:0123456789abcdef0123456789abcdef"
	group := func(v string) axql.ResultRow {
		return axql.ResultRow{SourceKey: collision, SourceIndex: -1, Values: []any{v, int64(1)}}
	}
	rows := []axql.ResultRow{group("a"), group("b"), group("b")}
	reversed := []axql.ResultRow{group("b"), group("a")}
	distinguishAXQLGroups(axql.EntitySessions, rows)
	distinguishAXQLGroups(axql.EntitySessions, reversed)
	if rows[0].SourceKey != reversed[1].SourceKey || rows[1].SourceKey != reversed[0].SourceKey ||
		rows[0].SourceKey == rows[1].SourceKey || rows[2].SourceKey == rows[1].SourceKey || rows[2].SourceKey == rows[0].SourceKey {
		t.Fatalf("group collisions not distinguished by projection: %+v / %+v", rows, reversed)
	}
}

func TestAXQLNeutralKeysAcrossPages(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	load := func() *Service {
		return New(Options{
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			Mux:        mux.New("none"),
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}}
			},
		})
	}
	const query = `WITH sample AS (SELECT id, harness AS value FROM sessions)
		SELECT id, value FROM sample UNION ALL SELECT 'z', json_extract('[3.5]', '$[0]') UNION ALL SELECT 'z', 3.5 ORDER BY id`
	svc := load()
	all, err := svc.AXQL(t.Context(), AXQLRequest{Query: query, LocalOnly: true}, false)
	if err != nil || all.Entity != "query" || len(all.SessionKeys) != 0 || all.Total != 3 || len(all.Keys) != 3 ||
		all.Keys[1] == all.Keys[2] || !slices.Equal(all.Rows[1], []any{"z", 3.5}) || !slices.Equal(all.Rows[2], all.Rows[1]) {
		t.Fatalf("compound rows=%v keys=%v owners=%v err=%v", all.Rows, all.Keys, all.SessionKeys, err)
	}
	for _, fresh := range []bool{false, true} {
		req := AXQLRequest{Query: query, LocalOnly: true, PageSize: 1}
		for i, key := range all.Keys {
			if fresh {
				svc = load()
			}
			page, err := svc.AXQL(t.Context(), req, false)
			if err != nil || page.Entity != all.Entity || len(page.SessionKeys) != 0 || !slices.Equal(page.Keys, []string{key}) ||
				!slices.Equal(page.ColumnTypes, all.ColumnTypes) || page.ColumnTypes[1] != "unknown" ||
				!slices.Equal(page.Rows[0], all.Rows[i]) || page.HasMore != (i < len(all.Keys)-1) {
				t.Fatalf("fresh=%v row=%d rows=%v keys=%v err=%v", fresh, i, page.Rows, page.Keys, err)
			}
			req.Cursor = page.NextCursor
		}
	}
}

func TestAXQLRelationalJoinsSelfJoinsAggregatesAndPaging(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	secretDir := filepath.Join(t.TempDir(), "private-secret-project-dir")
	if err := os.MkdirAll(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}

	loc := mux.Location{Instance: "tmux-join-inst", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	pane := mux.Pane{ID: "%1", SessionID: "parent-1", SessionVerified: true, Locator: "work:1.0", Location: loc, Cmd: "claude", Agent: "claude"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:        "tmux:rel-joins",
			Complete:     true,
			Windows:      map[string]mux.LocationRecord{loc.Key(): {Location: loc, Agents: []string{"parent-1"}}},
			Panes:        []mux.Pane{pane},
			LiveSessions: map[string]mux.Pane{"parent-1": pane},
		},
	}

	svc := New(Options{
		Mux: fm,
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.Mux = "tmux"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "parent-1", Harness: "claude", Dir: secretDir, InTok: 100}},
				{Details: session.Details{ID: "child-1", Harness: "claude", Parent: "parent-1", Subagent: true, Dir: secretDir, InTok: 300}},
				{Details: session.Details{ID: "other-1", Harness: "codex", Dir: secretDir, InTok: 50}},
			}
		},
	})

	// Direct service-layer verification of response key opacity, ownership, and
	// aggregated flags independent of SQL parser milestone.
	t.Run("response_keys_and_ownership_contract", func(t *testing.T) {
		now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
		cols := []axql.Column{{Name: "n", Type: axql.TypeInt}, {Name: "avg_in", Type: axql.TypeFloat}}
		const engineDigest = "0123456789abcdef0123456789abcdef"

		// Engine-produced opaque grp:<32hex> is preserved directly (no double hashing).
		aggOpaque, err := buildAXQLSelectResponse(
			axql.EntitySessions,
			[]string{axql.EntitySessions},
			true,
			cols,
			[]axql.ResultRow{{Values: []any{int64(2), float64(200)}, SourceIndex: -1, SourceKey: "grp:" + engineDigest}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || !aggOpaque.Aggregated || len(aggOpaque.SessionKeys) != 0 ||
			!slices.Equal(aggOpaque.Keys, []string{"grp:" + engineDigest}) {
			t.Fatalf("engine grp: passthrough = %+v err=%v", aggOpaque, err)
		}

		// Non-opaque raw SourceKey on aggregated query is hashed to grp:<32hex> with zero leak.
		aggResp, err := buildAXQLSelectResponse(
			axql.EntitySessions,
			[]string{axql.EntitySessions},
			true,
			cols,
			[]axql.ResultRow{{Values: []any{int64(2), float64(200)}, SourceIndex: -1, SourceKey: secretDir}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || !aggResp.Aggregated || len(aggResp.SessionKeys) != 0 || len(aggResp.Keys) != 1 ||
			!isOpaqueAXQLKey(aggResp.Keys[0], "grp:", 32) || aggResp.ColumnTypes[1] != string(axql.TypeFloat) {
			t.Fatalf("aggregated fallback hash = %+v err=%v", aggResp, err)
		}
		if strings.Contains(aggResp.Keys[0], "private-secret-project-dir") || strings.Contains(aggResp.Keys[0], secretDir) {
			t.Fatalf("aggregated key leaked raw SourceKey: %q", aggResp.Keys[0])
		}

		// Multi-source join canonicalizes engine join:<32hex> -> row:<same 32hex> without double hashing.
		joinSess, err := buildAXQLSelectResponse(
			axql.EntitySessions,
			[]string{axql.EntitySessions, axql.EntityLocations},
			false,
			[]axql.Column{{Name: "id", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{"parent-1"}, SourceIndex: 0, SourceKey: "join:" + engineDigest, SessionKey: "parent-1"}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || joinSess.Aggregated || !slices.Equal(joinSess.SessionKeys, []string{"parent-1"}) ||
			!slices.Equal(joinSess.Keys, []string{"row:" + engineDigest}) {
			t.Fatalf("sessions join canonicalization = %+v err=%v", joinSess, err)
		}

		// Self-join on sessions (SourceKey join:<32hex> != SessionKey) canonicalizes to row:<same 32hex>.
		selfSess, err := buildAXQLSelectResponse(
			axql.EntitySessions,
			[]string{axql.EntitySessions},
			false,
			[]axql.Column{{Name: "id", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{"child-1"}, SourceIndex: 1, SourceKey: "join:" + engineDigest, SessionKey: "child-1"}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || selfSess.Aggregated || !slices.Equal(selfSess.SessionKeys, []string{"child-1"}) ||
			!slices.Equal(selfSess.Keys, []string{"row:" + engineDigest}) {
			t.Fatalf("sessions self-join canonicalization = %+v err=%v", selfSess, err)
		}

		// Real single-table Session ID literally shaped like join:<32hex> is preserved verbatim!
		literalJoinID := "join:" + engineDigest
		realSingle, err := buildAXQLSelectResponse(
			axql.EntitySessions,
			[]string{axql.EntitySessions},
			false,
			[]axql.Column{{Name: "id", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{literalJoinID}, SourceIndex: 0, SourceKey: literalJoinID, SessionKey: literalJoinID}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || !slices.Equal(realSingle.Keys, []string{literalJoinID}) || !slices.Equal(realSingle.SessionKeys, []string{literalJoinID}) {
			t.Fatalf("single-table literal join-shaped session ID altered: %+v err=%v", realSingle, err)
		}

		// Missing Session owner on session-owning entities is never hidden as a canonical single or passthrough join key.
		for _, tc := range []struct {
			name   string
			entity string
			srcs   []string
			srcKey string
		}{
			{"sessions_missing_owner", axql.EntitySessions, []string{axql.EntitySessions}, "parent-1"},
			{"sessions_join_missing_owner", axql.EntitySessions, []string{axql.EntitySessions, axql.EntityLocations}, "join:" + engineDigest},
			{"messages_missing_owner", axql.EntityMessages, []string{axql.EntityMessages}, "msg:" + engineDigest},
			{"session_locations_missing_owner", axql.EntitySessionLocations, []string{axql.EntitySessionLocations}, "sloc:" + engineDigest},
		} {
			missing, err := buildAXQLSelectResponse(
				tc.entity,
				tc.srcs,
				false,
				[]axql.Column{{Name: "c", Type: axql.TypeString}},
				[]axql.ResultRow{{Values: []any{"v"}, SourceIndex: 0, SourceKey: tc.srcKey, SessionKey: ""}},
				1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
			)
			if err != nil || len(missing.SessionKeys) != 0 || len(missing.Keys) != 1 ||
				!isOpaqueAXQLKey(missing.Keys[0], "row:", 32) ||
				missing.Keys[0] == tc.srcKey || missing.Keys[0] == "row:"+engineDigest {
				t.Fatalf("%s hid missing owner: %+v err=%v", tc.name, missing, err)
			}
		}

		// Legitimate non-Session entities preserve canonical keys and canonicalize self-join/join join:<32hex> -> row:<same 32hex>.
		locSingle, err := buildAXQLSelectResponse(
			axql.EntityLocations,
			[]string{axql.EntityLocations},
			false,
			[]axql.Column{{Name: "path", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{"work / dev"}, SourceIndex: 0, SourceKey: "loc:" + engineDigest}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || len(locSingle.SessionKeys) != 0 || !slices.Equal(locSingle.Keys, []string{"loc:" + engineDigest}) {
			t.Fatalf("locations single key = %+v err=%v", locSingle, err)
		}
		locSelf, err := buildAXQLSelectResponse(
			axql.EntityLocations,
			[]string{axql.EntityLocations},
			false,
			[]axql.Column{{Name: "path", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{"work / dev"}, SourceIndex: 0, SourceKey: "join:" + engineDigest}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || len(locSelf.SessionKeys) != 0 || !slices.Equal(locSelf.Keys, []string{"row:" + engineDigest}) {
			t.Fatalf("locations self-join key = %+v err=%v", locSelf, err)
		}
		joinLoc, err := buildAXQLSelectResponse(
			axql.EntityLocations,
			[]string{axql.EntityLocations, axql.EntitySessions},
			false,
			[]axql.Column{{Name: "path", Type: axql.TypeString}},
			[]axql.ResultRow{{Values: []any{"work / dev"}, SourceIndex: 0, SourceKey: "join:" + engineDigest, SessionKey: "parent-1"}},
			1, 10, 0, false, false, now, time.Time{}, "", "qh", "sh", "rh",
		)
		if err != nil || joinLoc.Aggregated || len(joinLoc.SessionKeys) != 0 || !slices.Equal(joinLoc.Keys, []string{"row:" + engineDigest}) {
			t.Fatalf("locations join response = %+v err=%v", joinLoc, err)
		}

		// -0.0 and +0.0 hash identically in cross-process cursor hashing.
		negZero := -0.0
		hPos := hashAXQLResultRows(axql.EntitySessions, true, 1, 1, cols, []axql.ResultRow{{Values: []any{int64(1), float64(0)}, SourceKey: "g1"}})
		hNeg := hashAXQLResultRows(axql.EntitySessions, true, 1, 1, cols, []axql.ResultRow{{Values: []any{int64(1), negZero}, SourceKey: "g1"}})
		hNonAgg := hashAXQLResultRows(axql.EntitySessions, false, 1, 1, cols, []axql.ResultRow{{Values: []any{int64(1), float64(0)}, SourceKey: "g1"}})
		if hPos != hNeg || hPos == hNonAgg {
			t.Fatalf("hashAXQLResultRows mismatch: pos=%q neg=%q nonAgg=%q", hPos, hNeg, hNonAgg)
		}
	})

	t.Run("sql_joins_and_aggregates", func(t *testing.T) {

		// 1. Right-side join sessions -> locations: left source is sessions -> carries SessionKeys, opaque join Keys.
		sJoinL, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT s.id, l.path, l.kind FROM sessions s JOIN locations l ON l.id = s.location_id",
		}, false)
		if err != nil || sJoinL.Entity != axql.EntitySessions || sJoinL.Aggregated || sJoinL.Total != 1 ||
			!slices.Equal(sJoinL.SessionKeys, []string{"parent-1"}) || !isOpaqueAXQLKey(sJoinL.Keys[0], "row:", 32) {
			t.Fatalf("sessions JOIN locations = %+v err=%v", sJoinL, err)
		}
		if sJoinL.Rows[0][0] != "parent-1" || sJoinL.Rows[0][1] != "work / dev" || sJoinL.Rows[0][2] != "concrete" {
			t.Fatalf("sessions JOIN locations row = %#v", sJoinL.Rows[0])
		}

		// 2. Right-side join locations -> sessions: left source is locations -> omits SessionKeys!
		lJoinS, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT l.path, s.id FROM locations l JOIN sessions s ON s.location_id = l.id",
		}, false)
		if err != nil || lJoinS.Entity != axql.EntityLocations || lJoinS.Aggregated || len(lJoinS.SessionKeys) != 0 ||
			lJoinS.Total != 1 || !isOpaqueAXQLKey(lJoinS.Keys[0], "row:", 32) {
			t.Fatalf("locations JOIN sessions = %+v err=%v", lJoinS, err)
		}

		// A subquery affects grants, not the outer row's identity. Neither
		// the projected alias nor the inner Session may become actionable.
		loc, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT 'forged' AS id, l.id AS original FROM locations l WHERE EXISTS (SELECT 1 FROM sessions s WHERE s.location_id = l.id)",
		}, false)
		if err != nil || loc.Entity != axql.EntityLocations || loc.Total != 1 || len(loc.SessionKeys) != 0 ||
			!isOpaqueAXQLKey(loc.Keys[0], "loc:", 32) || loc.Rows[0][1] != loc.Keys[0] || loc.Rows[0][0] != "forged" {
			t.Fatalf("Location owner through EXISTS = %+v err=%v", loc, err)
		}

		// 3. Self-join on sessions (child -> parent): left source is sessions -> SessionKeys=[child-1], Keys opaque row:<hex>.
		selfS, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT c.id, p.id FROM sessions c JOIN sessions p ON c.parent_id = p.id",
		}, false)
		if err != nil || selfS.Entity != axql.EntitySessions || selfS.Aggregated || selfS.Total != 1 ||
			!slices.Equal(selfS.SessionKeys, []string{"child-1"}) || !isOpaqueAXQLKey(selfS.Keys[0], "row:", 32) {
			t.Fatalf("sessions self-join = %+v err=%v", selfS, err)
		}

		// 4. Aggregated query with GROUP BY and AVG: Aggregated=true, float64 AVG, opaque grp: keys, no SessionKeys, no data leak in Keys.
		agg, err := svc.AXQL(t.Context(), AXQLRequest{
			Query:    "SELECT harness, COUNT(*) AS n, AVG(in_tokens) AS avg_in FROM sessions GROUP BY harness ORDER BY harness",
			PageSize: 1,
		}, false)
		if err != nil || agg.Entity != axql.EntitySessions || !agg.Aggregated || len(agg.SessionKeys) != 0 ||
			agg.Total != 2 || len(agg.Rows) != 1 || !agg.HasMore || agg.NextCursor == "" {
			t.Fatalf("aggregated page 1 = %+v err=%v", agg, err)
		}
		if !isOpaqueAXQLKey(agg.Keys[0], "grp:", 32) || agg.ColumnTypes[2] != "float" {
			t.Fatalf("aggregated key/type = key=%q types=%v", agg.Keys[0], agg.ColumnTypes)
		}
		if agg.Rows[0][0] != "claude" || agg.Rows[0][1] != int64(2) || agg.Rows[0][2] != float64(200) {
			t.Fatalf("aggregated row 0 = %#v", agg.Rows[0])
		}
		agg2, err := svc.AXQL(t.Context(), AXQLRequest{
			Query:  "SELECT harness, COUNT(*) AS n, AVG(in_tokens) AS avg_in FROM sessions GROUP BY harness ORDER BY harness",
			Cursor: agg.NextCursor,
		}, false)
		if err != nil || !agg2.Aggregated || len(agg2.SessionKeys) != 0 || agg2.HasMore || len(agg2.Rows) != 1 ||
			agg2.Keys[0] == agg.Keys[0] || !isOpaqueAXQLKey(agg2.Keys[0], "grp:", 32) || agg2.Rows[0][0] != "codex" {
			t.Fatalf("aggregated page 2 = %+v err=%v", agg2, err)
		}

		// Zero data exposure through keys when grouping by sensitive directory path.
		dirGroup, err := svc.AXQL(t.Context(), AXQLRequest{
			Query: "SELECT COUNT(*) AS n FROM sessions GROUP BY dir",
		}, false)
		if err != nil || !dirGroup.Aggregated || len(dirGroup.Keys) != 1 || !isOpaqueAXQLKey(dirGroup.Keys[0], "grp:", 32) {
			t.Fatalf("dir GROUP BY = %+v err=%v", dirGroup, err)
		}
		if strings.Contains(dirGroup.Keys[0], "private-secret-project-dir") || strings.Contains(dirGroup.Keys[0], secretDir) {
			t.Fatalf("GROUP BY id leaked unprojected dir value: %q", dirGroup.Keys[0])
		}
	})
}

func TestAXQLRelationalMessagesJoinGroupWindowBoundsAndCancel(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	dir := t.TempDir()
	s1Path := filepath.Join(dir, "s1.jsonl")
	const s1Body = `{"type":"user","timestamp":"2026-12-01T10:00:00Z","message":{"role":"user","content":"turn one"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:05Z","message":{"role":"assistant","content":"reply one"}}
{"type":"user","timestamp":"2026-12-01T10:00:10Z","message":{"role":"user","content":"turn two"}}
{"type":"assistant","timestamp":"2026-12-01T10:00:15Z","message":{"role":"assistant","content":"reply two"}}
`
	if err := os.WriteFile(s1Path, []byte(s1Body), 0o600); err != nil {
		t.Fatal(err)
	}

	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: dir}, File: s1Path, Format: "claude"},
			}
		},
	})
	trCaps, err := CapabilitiesFromScopes([]string{ScopeRead, ScopeTranscriptRead}, false)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("direct_multi_source_capture_and_cursor_bounds", func(t *testing.T) {
		var allPlan axqlSourcePlan
		for _, ent := range []string{
			axql.EntitySessions,
			axql.EntityLocations,
			axql.EntityHosts,
			axql.EntityMessages,
			axql.EntitySessionLocations,
			axql.EntitySessionActivity,
			axql.EntityLocationOccupancy,
			axql.EntityHostSummary,
		} {
			allPlan.add(ent)
		}
		captured, err := svc.captureAXQLSnapshotForPlan(t.Context(), AXQLRequest{}, allPlan, time.Now().UTC(), false, nil, axqlCursorPayload{})
		if err != nil {
			t.Fatalf("captureAXQLSnapshotForPlan(all 8): %v", err)
		}
		defer captured.messages.index.Close()
		if captured.axqlSnap.Count(axql.EntitySessions) != 1 ||
			captured.axqlSnap.Count(axql.EntityHosts) != 1 ||
			captured.axqlSnap.Count(axql.EntityHostSummary) != 1 ||
			captured.axqlSnap.Count(axql.EntityMessages) != 0 ||
			captured.axqlSnap.Count(axql.EntitySessionActivity) != 1 {
			t.Fatalf("unexpected 8-entity snapshot counts: sess=%d hosts=%d hsum=%d msgs=%d act=%d",
				captured.axqlSnap.Count(axql.EntitySessions),
				captured.axqlSnap.Count(axql.EntityHosts),
				captured.axqlSnap.Count(axql.EntityHostSummary),
				captured.axqlSnap.Count(axql.EntityMessages),
				captured.axqlSnap.Count(axql.EntitySessionActivity))
		}
		actRow, ok := captured.axqlSnap.Row(axql.EntitySessionActivity, 0)
		if !ok || actRow[axql.SessionActivityFieldLastUserMessage] != "turn two" || actRow[axql.SessionActivityFieldLastAssistantMessage] != "reply two" {
			t.Fatalf("single-pass messages+session_activity row = %#v (ok=%v)", actRow, ok)
		}

		src := captured.messages
		// A long history need not fit in memory: one outstanding row is
		// enough to consume the whole source, with stable sequence and keys.
		src.maxRows, src.maxBytes = 1, 400
		var keys []string
		err = src.scan(t.Context(), nil, func(row axql.Row) error {
			if row["session_id"] != "s1" || row["seq"] != int64(len(keys)+1) {
				t.Fatalf("wrong provenance: %#v", row)
			}
			keys = append(keys, row["id"].(string))
			return nil
		})
		if err != nil || len(keys) != 4 || len(slices.Compact(slices.Sorted(slices.Values(keys)))) != 4 {
			t.Fatalf("scan keys=%v err=%v", keys, err)
		}
		// A second cursor with its own filters must not inherit position.
		var probe []string
		err = src.scan(t.Context(), []axql.MessageConstraint{
			{Field: "session_id", Op: "=", Value: "s1"},
			{Field: "seq", Op: ">=", Value: int64(2)},
			{Field: "role", Op: "=", Value: "user"},
			{Field: "content", Op: "contains", Value: "two"},
		}, func(row axql.Row) error {
			probe = append(probe, row["id"].(string))
			return nil
		})
		if err != nil || !slices.Equal(probe, keys[2:3]) {
			t.Fatalf("probe=%v err=%v", probe, err)
		}
		for _, limit := range []struct{ rows, bytes int }{{1, 1000}, {2, 400}} {
			src.maxRows, src.maxBytes = limit.rows, limit.bytes
			err := src.scan(t.Context(), nil, func(axql.Row) error {
				return src.scan(t.Context(), nil, func(axql.Row) error {
					t.Fatal("second row escaped the shared cursor budget")
					return nil
				})
			})
			if !errors.Is(err, ErrAXQLLimitExceeded) || !strings.Contains(err.Error(), "materialization limit") ||
				!strings.Contains(err.Error(), "session_activity") || strings.Contains(strings.ToLower(err.Error()), "narrow") {
				t.Fatalf("limit=%+v err=%v, want accurate ErrAXQLLimitExceeded", limit, err)
			}
		}
		if got := formatAXQLByteLimit(MaxAXQLMaterializedMessageBytes); got != "64 MiB (67108864 bytes)" {
			t.Fatalf("formatAXQLByteLimit(64MiB) = %q", got)
		}

		// Hold one cursor open while another probes the same read transaction.
		// Canceling the first cursor must not cancel the snapshot or its peers.
		src.maxRows, src.maxBytes = 2, 1000
		scanCtx, cancelScan := context.WithCancel(t.Context())
		defer cancelScan()
		entered := make(chan struct{})
		done := make(chan error, 1)
		go func() {
			done <- src.scan(scanCtx, nil, func(row axql.Row) error {
				if row["seq"] != int64(1) {
					return errors.New("cursor advanced after cancellation")
				}
				close(entered)
				<-scanCtx.Done()
				return scanCtx.Err()
			})
		}()
		select {
		case <-entered:
		case err := <-done:
			t.Fatalf("cursor exited before first row: %v", err)
		}
		probe = nil
		err = src.scan(t.Context(), []axql.MessageConstraint{
			{Field: "timestamp", Op: ">=", Value: time.Date(2026, 12, 1, 10, 0, 10, 0, time.UTC)},
			{Field: "seq", Op: ">", Value: "wrong type"},
		}, func(row axql.Row) error {
			cancelScan()
			probe = append(probe, row["id"].(string))
			return nil
		})
		cancelScan()
		if stopped := <-done; !errors.Is(stopped, context.Canceled) || err != nil || !slices.Equal(probe, keys[2:]) {
			t.Fatalf("concurrent cursors: canceled=%v probe=%v err=%v", stopped, probe, err)
		}
		stop := errors.New("stop cursor")
		if err := src.scan(t.Context(), nil, func(axql.Row) error { return stop }); !errors.Is(err, stop) {
			t.Fatalf("emit error = %v", err)
		}
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := svc.captureAXQLSnapshotForPlan(canceledCtx, AXQLRequest{}, singleEntitySourcePlan(axql.EntityMessages), time.Now().UTC(), false, nil, axqlCursorPayload{}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled messages err = %v, want context.Canceled", err)
		}
	})

	t.Run("sql_messages_relational", func(t *testing.T) {
		// 1. GROUP BY sets Aggregated=true, omits SessionKeys, returns float AVG.
		grp, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT role, COUNT(*) AS n, AVG(seq) AS avg_seq FROM messages GROUP BY role ORDER BY role",
		}, trCaps)
		if err != nil || grp.Entity != axql.EntityMessages || !grp.Aggregated || len(grp.SessionKeys) != 0 || grp.Total != 2 {
			t.Fatalf("messages GROUP BY = %+v err=%v", grp, err)
		}
		if grp.Rows[0][0] != "assistant" || grp.Rows[0][1] != int64(2) || grp.Rows[1][0] != "user" || grp.Rows[1][1] != int64(2) {
			t.Fatalf("messages GROUP BY rows = %#v", grp.Rows)
		}
		if _, ok := grp.Rows[0][2].(float64); !ok {
			t.Fatalf("messages AVG(seq) type = %T (%v), want float64", grp.Rows[0][2], grp.Rows[0][2])
		}

		// 2. Join sessions -> messages -> session_activity from the same snapshot.
		joined, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT s.name, m.seq, a.last_user_message FROM sessions s JOIN messages m ON m.session_id = s.id JOIN session_activity a ON a.id = s.id ORDER BY m.seq",
		}, trCaps)
		if err != nil || joined.Entity != axql.EntitySessions || joined.Aggregated || joined.Total != 4 ||
			!slices.Equal(joined.SessionKeys, []string{"s1", "s1", "s1", "s1"}) {
			t.Fatalf("sessions JOIN messages JOIN session_activity = %+v err=%v", joined, err)
		}
		if joined.Rows[0][0] != "alpha" || joined.Rows[0][2] != "turn two" || !isOpaqueAXQLKey(joined.Keys[0], "row:", 32) {
			t.Fatalf("unexpected 3-way join row[0]: %#v key=%q", joined.Rows[0], joined.Keys[0])
		}

		// 3. Self-join on messages (consecutive turns).
		msgSelf, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT m1.seq, m2.seq FROM messages m1 JOIN messages m2 ON m1.session_id = m2.session_id AND m2.seq = m1.seq + 1 ORDER BY m1.seq",
		}, trCaps)
		if err != nil || msgSelf.Entity != axql.EntityMessages || msgSelf.Total != 3 ||
			!slices.Equal(msgSelf.SessionKeys, []string{"s1", "s1", "s1"}) || !isOpaqueAXQLKey(msgSelf.Keys[0], "row:", 32) {
			t.Fatalf("messages self-join = %+v err=%v", msgSelf, err)
		}

		// 4. Window function on messages.
		winRes, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{
			Query: "SELECT seq, ROW_NUMBER() OVER (PARTITION BY role ORDER BY seq ASC) AS rn FROM messages ORDER BY role, rn",
		}, trCaps)
		if err != nil || winRes.Entity != axql.EntityMessages || winRes.Aggregated || winRes.Total != 4 ||
			!slices.Equal(winRes.SessionKeys, []string{"s1", "s1", "s1", "s1"}) {
			t.Fatalf("messages window = %+v err=%v", winRes, err)
		}

		// 5. Limit projected rows, never the pre-filter inventory.
		bounds := &config.AXQLConfig{MaxResultRows: 1}
		for _, query := range []string{
			"SELECT role, COUNT(*) FROM messages GROUP BY role",
			"SELECT s.id FROM sessions s JOIN messages m ON m.session_id = s.id",
			"SELECT ROW_NUMBER() OVER (ORDER BY seq) AS rn FROM messages",
		} {
			if _, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: query, boundsOverride: bounds}, trCaps); !errors.Is(err, ErrAXQLLimitExceeded) {
				t.Fatalf("unbounded %q: %v", query, err)
			}
			res, err := svc.AXQLWithCapabilities(t.Context(), AXQLRequest{Query: query + " LIMIT 1", boundsOverride: bounds}, trCaps)
			if err != nil || res.Total != 1 || len(res.Rows) != 1 {
				t.Fatalf("bounded %q: %+v err=%v", query, res, err)
			}
		}
		// 6. Cancel before touching the source.
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := svc.AXQLWithCapabilities(canceledCtx, AXQLRequest{
			Query: "SELECT role, COUNT(*) FROM messages GROUP BY role",
		}, trCaps); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled messages err = %v, want context.Canceled", err)
		}
	})
}

func TestAXQLRelationalRemoteValidationWireFloatAndStrictHostAliases(t *testing.T) {
	// 1. normalizeWireAXQLRows preserves float64 for "float" columns (AVG) including whole-number floats.
	norm := normalizeWireAXQLRows(
		[][]any{{json.Number("42"), json.Number("3.5"), json.Number("3"), "2026-12-28T01:02:03Z", nil}},
		[]string{string(axql.TypeInt), "float", "float", string(axql.TypeTimestamp), "float"},
	)
	if norm[0][0] != int64(42) || norm[0][1] != float64(3.5) || norm[0][2] != float64(3) || norm[0][4] != nil {
		t.Fatalf("normalizeWireAXQLRows = %#v", norm[0])
	}
	if _, ok := norm[0][3].(time.Time); !ok {
		t.Fatalf("normalizeWireAXQLRows timestamp = %T", norm[0][3])
	}

	// 2. validTranscriptPage enforces ownership, opaqueness, uniqueness, and aggregated isolation.
	basePage := func(entity string, agg bool, keys, sessionKeys []string) AXQLResponse {
		rows := make([][]any, len(keys))
		for i := range rows {
			rows[i] = []any{"v"}
		}
		return AXQLResponse{
			Kind:        "select",
			Entity:      entity,
			Aggregated:  agg,
			Columns:     []string{"c"},
			ColumnTypes: []string{"string"},
			Rows:        rows,
			Keys:        keys,
			SessionKeys: sessionKeys,
			Total:       len(rows),
			PageSize:    10,
		}
	}
	goodMsgKey := "msg:" + strings.Repeat("a", 32)
	goodRowKey := "row:" + strings.Repeat("b", 32)
	goodGrpKey := "grp:" + strings.Repeat("c", 32)
	goodSlocKey := "sloc:" + strings.Repeat("d", 32)

	validCases := []struct {
		name string
		page AXQLResponse
	}{
		{"messages", basePage(axql.EntityMessages, false, []string{goodMsgKey}, []string{"box/s1"})},
		{"session_activity", basePage(axql.EntitySessionActivity, false, []string{"box/s1"}, []string{"box/s1"})},
		{"session_locations", basePage(axql.EntitySessionLocations, false, []string{goodSlocKey}, []string{"box/s1"})},
		{"sessions_join", basePage(axql.EntitySessions, false, []string{goodRowKey}, []string{"box/s1"})},
		{"locations_join", basePage(axql.EntityLocations, false, []string{goodRowKey}, nil)},
		{"messages_agg", basePage(axql.EntityMessages, true, []string{goodGrpKey}, nil)},
		{"neutral", basePage("query", false, []string{goodRowKey}, nil)},
	}
	for _, tc := range validCases {
		if !validTranscriptPage(tc.page, tc.page.Entity, "box", tc.page.Aggregated) {
			t.Errorf("validTranscriptPage(%s) = false, want true", tc.name)
		}
	}

	invalidCases := []struct {
		name string
		page AXQLResponse
	}{
		{"neutral_with_session", basePage("query", false, []string{goodRowKey}, []string{"box/s1"})},
		{"neutral_with_owner_key", basePage("query", false, []string{"box/s1"}, nil)},
		{"unqualified_session_key", basePage(axql.EntityMessages, false, []string{goodMsgKey}, []string{"s1"})},
		{"other_peer_session_key", basePage(axql.EntityMessages, false, []string{goodMsgKey}, []string{"other/s1"})},
		{"missing_session_keys", basePage(axql.EntitySessionActivity, false, []string{"box/s1"}, nil)},
		{"smuggled_session_keys_agg", basePage(axql.EntityMessages, true, []string{goodGrpKey}, []string{"box/s1"})},
		{"smuggled_session_keys_loc", basePage(axql.EntityLocations, false, []string{goodRowKey}, []string{"box/s1"})},
		{"navigable_key_in_agg", basePage(axql.EntitySessions, true, []string{"box/s1"}, nil)},
		{"duplicate_keys", basePage(axql.EntityMessages, true, []string{goodGrpKey, goodGrpKey}, nil)},
		{"unqualified_activity_key", basePage(axql.EntitySessionActivity, false, []string{"s1"}, []string{"box/s1"})},
		{"local_host_key_from_peer", basePage(axql.EntityHosts, false, []string{"host:local"}, nil)},
		{"loc_key_on_hosts_entity", basePage(axql.EntityHosts, false, []string{"loc:" + strings.Repeat("e", 32)}, nil)},
		{"host_key_on_locations_entity", basePage(axql.EntityLocations, false, []string{"host:" + strings.Repeat("e", 32)}, nil)},
		{"raw_join_key_on_wire", basePage(axql.EntitySessions, false, []string{"join:" + strings.Repeat("e", 32)}, []string{"box/s1"})},
	}
	for _, tc := range invalidCases {
		if validTranscriptPage(tc.page, tc.page.Entity, "box", tc.page.Aggregated) {
			t.Errorf("validTranscriptPage(%s) = true, want false", tc.name)
		}
	}

	dynamic := basePage("query", false, []string{goodRowKey}, nil)
	dynamic.ColumnTypes[0] = string(axql.TypeUnknown)
	schema := transcriptPageSchema(dynamic)
	for _, value := range []any{nil, true, int64(3), 2.5, "alpha"} {
		dynamic.Rows[0][0] = value
		if !validTranscriptPage(dynamic, "query", "box", false) || transcriptPageSchema(dynamic) != schema {
			t.Fatalf("dynamic scalar changed page schema: %v", value)
		}
	}
	dynamic.Rows[0][0] = map[string]any{"session_id": "box/s1"}
	if validTranscriptPage(dynamic, "query", "box", false) {
		t.Fatal("object in a dynamic column was accepted")
	}
	dynamic.ColumnTypes[0] = string(axql.TypeString)
	if transcriptPageSchema(dynamic) == schema {
		t.Fatal("page type drift did not invalidate schema")
	}

	// 3. Strict host alias validation rejects malformed Host, Peer, and transcriptHost pre-scan.
	var cfgCalls atomic.Int32
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			cfgCalls.Add(1)
			return config.Config{Mux: "none"}, nil
		},
		Mux: mux.New("none"),
	})
	badReqs := []AXQLRequest{
		{Query: "SELECT id FROM sessions", Peer: "local"},
		{Query: "SELECT id FROM sessions", Peer: "bad/peer"},
		{Query: "SELECT id FROM sessions", Host: "bad/host"},
		{Query: "SELECT content FROM messages", LocalOnly: true, transcriptHost: "local"},
		{Query: "SELECT content FROM messages", LocalOnly: true, transcriptHost: "bad/host"},
	}
	for i, req := range badReqs {
		cfgCalls.Store(0)
		if _, err := svc.AXQLWithCapabilities(t.Context(), req, AllCapabilities()); !errors.Is(err, ErrAXQLInvalid) || cfgCalls.Load() != 0 {
			t.Errorf("badReq[%d] (%+v): err=%v cfgCalls=%d, want pre-scan ErrAXQLInvalid", i, req, err, cfgCalls.Load())
		}
	}
}

func TestAXQLRelationalPeerAttachmentsRequireExplicitVerifiedMembership(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	// Peer 1: real BuildLocalReport fixture with one unverified live pane
	// (SessionVerified=false -> empty wire Session.LocationKeys, non-empty
	// wire Location.Agents display hint) and one verified live pane.
	const liveInst = "tmux-peer-live"
	unverLoc := mux.Location{Instance: liveInst, SessionID: "$1", Session: "work", WindowID: "@1", Window: "unver"}
	verLoc := mux.Location{Instance: liveInst, SessionID: "$1", Session: "work", WindowID: "@2", Window: "ver"}
	unverPane := mux.Pane{ID: "%1", SessionID: "s-unver", SessionVerified: false, PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "work:1.0", Location: unverLoc}
	verPane := mux.Pane{ID: "%2", SessionID: "s-ver", SessionVerified: true, PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "work:2.0", Location: verLoc}
	peerSvc := New(Options{
		LocalOnly: true,
		Mux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:peer-unver",
				Complete: true,
				Windows: map[string]mux.LocationRecord{
					unverLoc.Key(): {Location: unverLoc, Agents: []string{"s-unver"}},
					verLoc.Key():   {Location: verLoc, Agents: []string{"s-ver"}},
				},
				Panes:        []mux.Pane{unverPane, verPane},
				LiveSessions: map[string]mux.Pane{"s-unver": unverPane, "s-ver": verPane},
			},
		},
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "peer-live-node"
			cfg.Mux = "tmux"
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				{Details: session.Details{ID: "s-unver", Harness: "claude"}},
				{Details: session.Details{ID: "s-ver", Harness: "claude"}},
			}
		},
	})
	liveRep, err := peerSvc.BuildLocalReport(t.Context())
	if err != nil {
		t.Fatalf("BuildLocalReport: %v", err)
	}
	// Confirm the real report reproduces the exact wire shape: s-unver has
	// empty LocationKeys on wire.Session while unverLoc.Agents includes s-unver.
	var sawUnverSess, sawUnverAgent bool
	for _, ws := range liveRep.Sessions {
		if ws.ID == "s-unver" {
			sawUnverSess = true
			if len(ws.LocationKeys) != 0 {
				t.Fatalf("expected unverified wire.Session.LocationKeys empty, got %v", ws.LocationKeys)
			}
		}
	}
	for _, wl := range liveRep.Locations {
		if wl.WindowID == "@1" && slices.Contains(wl.Agents, "s-unver") {
			sawUnverAgent = true
		}
	}
	if !sawUnverSess || !sawUnverAgent {
		t.Fatalf("repro precondition failed: sawUnverSess=%v sawUnverAgent=%v rep=%+v", sawUnverSess, sawUnverAgent, liveRep)
	}

	// Peer 2: private stub report testing legacy/empty LocationKeys, display-only
	// hints, missing native membership, foreign pre-qualified keys, and managed preference.
	const stubInst = "tmux-stub-inst"
	stubOldLoc := mux.Location{Instance: stubInst, SessionID: "$2", Session: "old", WindowID: "@1", Window: "w1"}
	stubVerLoc := mux.Location{Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@2", Window: "verified"}
	stubHintLoc := mux.Location{Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@3", Window: "hint"}
	stubNoMemLoc := mux.Location{Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@4", Window: "nomem"}
	stubMissingLoc := mux.Location{Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@5", Window: "missing"}
	stubM1 := mux.Location{Instance: stubInst, SessionID: "$3", Session: "mgr", WindowID: "@1", Window: "first"}
	stubM2 := mux.Location{Instance: stubInst, SessionID: "$3", Session: "mgr", WindowID: "@2", Window: "second"}

	stubRep := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "peer-stub-node",
		Hostname:      "stub",
		Sessions: []wire.Session{
			{
				Details: session.Details{ID: "s-old", Harness: "claude"},
				Runtime: state.Runtime{State: state.Live},
			},
			{
				Details: session.Details{ID: "s-mixed", Harness: "claude"},
				Runtime: state.Runtime{State: state.Live},
				LocationKeys: []string{
					stubVerLoc.Key(),
					stubNoMemLoc.Key(),
					stubMissingLoc.Key(),
					"stub::" + stubHintLoc.Key(),
				},
			},
			{
				Details:              session.Details{ID: "s-managed", Harness: "claude"},
				Runtime:              state.Runtime{State: state.Live, ManagedRunID: "run-m"},
				Managed:              true,
				LocationKeys:         []string{stubM1.Key(), stubM2.Key()},
				PreferredLocationKey: stubM2.Key(),
			},
		},
		Locations: []wire.Location{
			{Mux: "tmux", Instance: stubInst, SessionID: "$2", Session: "old", WindowID: "@1", Window: "w1", Agents: []string{"s-old"}},
			{Mux: "tmux", Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@2", Window: "verified", Agents: []string{"s-mixed"}},
			{Mux: "tmux", Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@3", Window: "hint", Agents: []string{"s-mixed"}},
			{Mux: "tmux", Instance: stubInst, SessionID: "$2", Session: "mix", WindowID: "@4", Window: "nomem", Agents: []string{"other-agent"}},
			{Mux: "tmux", Instance: stubInst, SessionID: "$3", Session: "mgr", WindowID: "@1", Window: "first", Agents: []string{"s-managed"}},
			{Mux: "tmux", Instance: stubInst, SessionID: "$3", Session: "mgr", WindowID: "@2", Window: "second", Agents: []string{"s-managed"}},
		},
	}

	gw := New(Options{
		Mux: mux.New("none"),
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "gw-ver-node"
			cfg.Mux = "none"
			cfg.Hosts = []config.Host{
				{Name: "live-peer", Transport: "ssh live-peer"},
				{Name: "stub", Transport: "ssh stub"},
			}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			switch h.Name {
			case "live-peer":
				return liveRep, nil
			case "stub":
				return stubRep, nil
			default:
				return wire.Report{}, errors.New("unknown peer")
			}
		},
	})

	// Query session_locations joined with locations to verify exact host-qualified keys and flags.
	res, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT sl.session_id, sl.location_id, sl.host, sl.preferred, sl.representative, l.path " +
			"FROM session_locations sl JOIN locations l ON l.id = sl.location_id " +
			"ORDER BY sl.session_id, l.path",
	}, false)
	if err != nil {
		t.Fatalf("session_locations JOIN locations: %v", err)
	}
	// Expected strictly 4 rows:
	// - live-peer/s-ver @ work / ver (preferred=false, rep=true)
	// - stub/s-managed @ mgr / first (preferred=false, rep=false)
	// - stub/s-managed @ mgr / second (preferred=true, rep=true)
	// - stub/s-mixed @ mix / verified (preferred=false, rep=true)
	// Zero rows for live-peer/s-unver, stub/s-old, or hint/nomem/missing locations!
	if res.Total != 4 || len(res.Rows) != 4 {
		t.Fatalf("unexpected verified peer attachments: total=%d rows=%#v", res.Total, res.Rows)
	}
	wantRows := []struct {
		sk   string
		lk   string
		host string
		pref bool
		rep  bool
		path string
	}{
		{"live-peer/s-ver", AXQLLocationKey("live-peer", peerLocationKeyFromLocal("live-peer", verLoc.Key())), "live-peer", false, true, "work / ver"},
		{"stub/s-managed", AXQLLocationKey("stub", peerLocationKeyFromLocal("stub", stubM1.Key())), "stub", false, false, "mgr / first"},
		{"stub/s-managed", AXQLLocationKey("stub", peerLocationKeyFromLocal("stub", stubM2.Key())), "stub", true, true, "mgr / second"},
		{"stub/s-mixed", AXQLLocationKey("stub", peerLocationKeyFromLocal("stub", stubVerLoc.Key())), "stub", false, true, "mix / verified"},
	}
	for i, w := range wantRows {
		r := res.Rows[i]
		if r[0] != w.sk || r[1] != w.lk || r[2] != w.host || r[3] != w.pref || r[4] != w.rep || r[5] != w.path {
			t.Fatalf("row[%d] = %#v, want %+v", i, r, w)
		}
	}

	// Unverified display rows must NOT be promoted via sessions.location_id or
	// counted as verified by location_occupancy.
	sessCheck, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, location_id, preferred_location_id FROM sessions ORDER BY id",
	}, false)
	if err != nil || sessCheck.Total != 5 {
		t.Fatalf("sessions location_id verification = %+v err=%v", sessCheck, err)
	}
	sessLocByKey := make(map[string][2]any, len(sessCheck.Rows))
	for _, r := range sessCheck.Rows {
		k, _ := r[0].(string)
		sessLocByKey[k] = [2]any{r[1], r[2]}
	}
	if got := sessLocByKey["live-peer/s-unver"]; got[0] != nil || got[1] != nil {
		t.Fatalf("unverified peer session promoted via sessions.location_id: %#v", got)
	}
	if got := sessLocByKey["stub/s-old"]; got[0] != nil || got[1] != nil {
		t.Fatalf("legacy peer session promoted via sessions.location_id: %#v", got)
	}
	wantMixedLoc := AXQLLocationKey("stub", peerLocationKeyFromLocal("stub", stubVerLoc.Key()))
	if got := sessLocByKey["stub/s-mixed"]; got[0] != wantMixedLoc || got[1] != nil {
		t.Fatalf("mixed peer session location_id = %#v, want verified %q", got, wantMixedLoc)
	}
	wantManagedPref := AXQLLocationKey("stub", peerLocationKeyFromLocal("stub", stubM2.Key()))
	if got := sessLocByKey["stub/s-managed"]; got[0] != wantManagedPref || got[1] != wantManagedPref {
		t.Fatalf("managed peer session location_id/preferred = %#v, want %q", got, wantManagedPref)
	}

	occCheck, err := gw.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, path, session_count FROM location_occupancy ORDER BY host, path",
	}, false)
	if err != nil {
		t.Fatalf("location_occupancy verification: %v", err)
	}
	occCount := make(map[string]int64, len(occCheck.Rows))
	for _, r := range occCheck.Rows {
		h, _ := r[0].(string)
		p, _ := r[1].(string)
		c, _ := r[2].(int64)
		occCount[h+"|"+p] = c
	}
	for _, zeroKey := range []string{"live-peer|work / unver", "stub|old / w1", "stub|mix / hint", "stub|mix / nomem"} {
		if occCount[zeroKey] != 0 {
			t.Fatalf("location_occupancy[%s].session_count = %d, want 0 (unverified display row counted)", zeroKey, occCount[zeroKey])
		}
	}
	for _, oneKey := range []string{"live-peer|work / ver", "stub|mix / verified", "stub|mgr / first", "stub|mgr / second"} {
		if occCount[oneKey] != 1 {
			t.Fatalf("location_occupancy[%s].session_count = %d, want 1", oneKey, occCount[oneKey])
		}
	}

	// Verify the same unverified-display exclusion holds locally on peerSvc itself.
	locSess, err := peerSvc.AXQL(t.Context(), AXQLRequest{Query: "SELECT id, location_id FROM sessions ORDER BY id"}, false)
	if err != nil || locSess.Total != 2 || locSess.Rows[0][0] != "s-unver" || locSess.Rows[0][1] != nil ||
		locSess.Rows[1][0] != "s-ver" || locSess.Rows[1][1] != AXQLLocationKey("", verLoc.Key()) {
		t.Fatalf("local unverified session location_id check = %+v err=%v", locSess, err)
	}
	locOcc, err := peerSvc.AXQL(t.Context(), AXQLRequest{Query: "SELECT path, session_count FROM location_occupancy ORDER BY path"}, false)
	if err != nil || locOcc.Total != 2 || locOcc.Rows[0][0] != "work / unver" || locOcc.Rows[0][1] != int64(0) ||
		locOcc.Rows[1][0] != "work / ver" || locOcc.Rows[1][1] != int64(1) {
		t.Fatalf("local unverified location_occupancy check = %+v err=%v", locOcc, err)
	}
	_ = stubOldLoc
}

func TestAXQLRelationalDuplicatePeerReportAndLocalIdentityConflictIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("AX_CONFIG", filepath.Join(t.TempDir(), "config.toml"))

	const (
		localInst  = "tmux-local-iso"
		badInst    = "tmux-bad-peer"
		localDupID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
		localOkID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
		sharedID   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"
	)

	localSameLoc := mux.Location{Instance: localInst, SessionID: "$1", Session: "work", WindowID: "@10", Window: "same"}
	localPane := mux.Pane{ID: "%1", SessionID: localOkID, SessionVerified: true, PID: os.Getpid(), Agent: "claude", Cmd: "claude", Locator: "work:1.0", Location: localSameLoc}

	badGoodLoc := mux.Location{Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@1", Window: "good"}
	badDupLoc := mux.Location{Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@2", Window: "dup"}

	badReport := wire.Report{
		SchemaVersion: wire.SchemaVersion,
		NodeID:        "bad-peer-node",
		Hostname:      "bad",
		Sessions: []wire.Session{
			// Duplicate Session ID on bad peer (must drop both, never pick winner or invent suffix).
			{Details: session.Details{ID: sharedID, Harness: "claude", Title: "dup-copy-1"}, Runtime: state.Runtime{State: state.Live}, LocationKeys: []string{badGoodLoc.Key()}},
			{Details: session.Details{ID: sharedID, Harness: "codex", Title: "dup-copy-2"}, Runtime: state.Runtime{State: state.Live}, LocationKeys: []string{badGoodLoc.Key()}},
			// Clean verified live Session on bad peer.
			{Details: session.Details{ID: "good-s", Harness: "claude"}, Runtime: state.Runtime{State: state.Live}, LocationKeys: []string{badGoodLoc.Key()}},
			// Clean Session pointing to a duplicate Location key (Session stays, attachment/location fails closed).
			{Details: session.Details{ID: "at-dup-loc", Harness: "claude"}, Runtime: state.Runtime{State: state.Live, ManagedRunID: "r1"}, Managed: true, LocationKeys: []string{badDupLoc.Key()}, PreferredLocationKey: badDupLoc.Key()},
		},
		Locations: []wire.Location{
			// Valid unique concrete Location.
			{Mux: "tmux", Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@1", Window: "good", Agents: []string{"good-s", sharedID}},
			// Duplicate native Location key (must drop both, no winner picked, no cross-matches).
			{Mux: "tmux", Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@2", Window: "dup-first", Agents: []string{"at-dup-loc"}},
			{Mux: "tmux", Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@2", Window: "dup-second", Agents: []string{"at-dup-loc"}},
			// Collapsing native keys ("" and "mux" both map to bad::mux -> must drop both).
			{Mux: "tmux", Instance: "", SessionID: "$3", Session: "col", WindowID: "@1", Window: "c1"},
			{Mux: "tmux", Instance: "mux", SessionID: "$3", Session: "col", WindowID: "@1", Window: "c2"},
			// Two DISTINCT same-name Locations (different WindowIDs @10 vs @11 -> BOTH preserved!).
			{Mux: "tmux", Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@10", Window: "same"},
			{Mux: "tmux", Instance: badInst, SessionID: "$1", Session: "work", WindowID: "@11", Window: "same"},
		},
	}

	svc := New(Options{
		Mux: &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:        "tmux:local-iso",
				Complete:     true,
				Windows:      map[string]mux.LocationRecord{localSameLoc.Key(): {Location: localSameLoc, Agents: []string{localOkID}}},
				Panes:        []mux.Pane{localPane},
				LiveSessions: map[string]mux.Pane{localOkID: localPane},
			},
		},
		LoadConfig: func() (config.Config, error) {
			cfg := config.Default()
			cfg.NodeID = "local-iso-node"
			cfg.Mux = "tmux"
			cfg.Hosts = []config.Host{{Name: "bad", Transport: "ssh bad"}}
			return cfg, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{
				// Authorized local Session sharing raw ID with bad peer's duplicate -> MUST be preserved!
				{Details: session.Details{ID: sharedID, Harness: "claude", Title: "authorized-local"}},
				{Details: session.Details{ID: localOkID, Harness: "claude", Title: "local-ok"}},
				// Duplicate local ID -> omitted on SELECT discovery, fail-closed rejected on UPDATE!
				{Details: session.Details{ID: localDupID, Harness: "claude", Title: "local-dup-1"}},
				{Details: session.Details{ID: localDupID, Harness: "claude", Title: "local-dup-2"}},
			}
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return badReport, nil
		},
	})

	// 1. sessions discovery enforces unique keys, omits conflicted peer & local duplicates,
	// preserves authorized local sharedID/localOkID and clean bad peer sessions.
	sessRes, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, host, title, location_id, preferred_location_id FROM sessions ORDER BY id",
	}, false)
	if err != nil {
		t.Fatalf("SELECT sessions: %v", err)
	}
	wantSessKeys := []string{localOkID, sharedID, "bad/at-dup-loc", "bad/good-s"}
	if !slices.Equal(sessRes.Keys, wantSessKeys) || sessRes.Total != 4 {
		t.Fatalf("sessions keys = %v (total=%d), want %v", sessRes.Keys, sessRes.Total, wantSessKeys)
	}
	for _, r := range sessRes.Rows {
		if r[0] == sharedID && (r[1] != nil || r[2] != "authorized-local") {
			t.Fatalf("authorized local sharedID corrupted: %#v", r)
		}
		if r[0] == "bad/at-dup-loc" && (r[3] != nil || r[4] != nil) {
			t.Fatalf("session pointing to conflicted Location retained location/preferred keys: %#v", r)
		}
	}

	// 2. locations & location_occupancy drop duplicate/collapsing keys while preserving
	// distinct same-name Locations (@10 and @11 on bad + local @10).
	occRes, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT id, host, path FROM location_occupancy ORDER BY host, path, id",
	}, false)
	if err != nil {
		t.Fatalf("SELECT location_occupancy: %v", err)
	}
	// Expected 4 unique locations:
	// - local: "work / same" (1)
	// - bad: "work / good" (1) + two distinct "work / same" (@10, @11) (2)
	if occRes.Total != 4 || len(occRes.Rows) != 4 {
		t.Fatalf("location_occupancy = %+v, want 4 unique rows", occRes)
	}
	seenOcc := map[string]bool{}
	sameNameBadCount := 0
	for i, r := range occRes.Rows {
		k, _ := r[0].(string)
		if seenOcc[k] || occRes.Keys[i] != k {
			t.Fatalf("duplicate or mismatched occupancy key %q", k)
		}
		seenOcc[k] = true
		if r[1] == "bad" && r[2] == "work / same" {
			sameNameBadCount++
		}
	}
	if sameNameBadCount != 2 {
		t.Fatalf("distinct same-name Locations on bad peer = %d, want 2 (%#v)", sameNameBadCount, occRes.Rows)
	}

	// 3. Joins have zero accidental Cartesian cross-matches.
	locOccJoin, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT l.id, o.id FROM locations l JOIN location_occupancy o ON o.id = l.id",
	}, false)
	if err != nil || locOccJoin.Total != 4 {
		t.Fatalf("locations JOIN location_occupancy total=%d err=%v, want 4 (no cross-matches)", locOccJoin.Total, err)
	}
	sessLocJoin, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT s.id, l.path FROM sessions s JOIN locations l ON l.id = s.location_id ORDER BY s.id",
	}, false)
	if err != nil || sessLocJoin.Total != 2 ||
		sessLocJoin.Rows[0][0] != localOkID || sessLocJoin.Rows[1][0] != "bad/good-s" {
		t.Fatalf("sessions JOIN locations = %+v err=%v, want exact 2 rows", sessLocJoin, err)
	}
	slocRes, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT session_id, location_id FROM session_locations ORDER BY session_id",
	}, false)
	if err != nil || slocRes.Total != 2 ||
		!slices.Equal(slocRes.SessionKeys, []string{localOkID, "bad/good-s"}) {
		t.Fatalf("session_locations = %+v err=%v", slocRes, err)
	}

	// 4. Aggregations and host_summary agree on conflict-free counts.
	aggSess, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT host, COUNT(*) AS n FROM sessions GROUP BY host ORDER BY host",
	}, false)
	if err != nil || aggSess.Total != 2 {
		t.Fatalf("sessions GROUP BY host = %+v err=%v", aggSess, err)
	}
	hsum, err := svc.AXQL(t.Context(), AXQLRequest{
		Query: "SELECT name, session_count, live_session_count, location_count FROM host_summary ORDER BY name",
	}, false)
	if err != nil || hsum.Total != 2 {
		t.Fatalf("host_summary = %+v err=%v", hsum, err)
	}
	// bad: 2 sessions (good-s, at-dup-loc), 2 live, 3 locations (good + 2 same-name)
	// local: 2 sessions (local-ok, sharedID), 1 live, 1 location (work / same)
	if hsum.Rows[0][0] != "bad" || hsum.Rows[0][1] != int64(2) || hsum.Rows[0][2] != int64(2) || hsum.Rows[0][3] != int64(3) {
		t.Fatalf("bad host_summary = %#v, want [bad 2 2 3]", hsum.Rows[0])
	}
	if hsum.Rows[1][0] != "local" || hsum.Rows[1][1] != int64(2) || hsum.Rows[1][2] != int64(1) || hsum.Rows[1][3] != int64(1) {
		t.Fatalf("local host_summary = %#v, want [local 2 1 1]", hsum.Rows[1])
	}

	// 5. Explicit write safety & existing local duplicate protections remain intact:
	// UPDATE targeting localDupID MUST fail closed with ErrAXQLMutationRejected (never silently 0 rows).
	_, updErr := svc.AXQL(t.Context(), AXQLRequest{
		Query: "UPDATE sessions SET status = 'archived' WHERE id = '" + localDupID + "'",
	}, true)
	if ae, ok := AsAXQLError(updErr); !errors.Is(updErr, ErrAXQLMutationRejected) || !ok || !slices.Contains(ae.Rejected, localDupID) {
		t.Fatalf("UPDATE duplicate local ID err = %v (ae=%+v), want ErrAXQLMutationRejected rejecting %s", updErr, ae, localDupID)
	}
}
