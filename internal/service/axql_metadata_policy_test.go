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
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestAXQLSupportAndSchemaByCapabilities(t *testing.T) {
	cfg := config.Config{
		AXQL: config.AXQLConfig{
			MaxResultRows:    12000,
			MaxUpdateRows:    250,
			MaxPlacementRows: 35,
		},
	}

	mustCaps := func(scopes ...string) Capabilities {
		c, err := CapabilitiesFromScopes(scopes, false)
		if err != nil {
			t.Fatalf("CapabilitiesFromScopes(%v): %v", scopes, err)
		}
		return c
	}

	// 1. Read-only / missing batch:write / zero caps all produce read-only schemas with configured bounds.
	for name, caps := range map[string]Capabilities{
		"zero":          {},
		"read_only":     ReadOnlyCapabilities(),
		"batch_only":    mustCaps(ScopeBatchWrite),
		"metadata_only": mustCaps(ScopeMetadataWrite),
		"interact_only": mustCaps(ScopeBatchWrite, ScopeSessionInteract),
	} {
		t.Run(name, func(t *testing.T) {
			schema := AXQLSchemaInfoFor(cfg, caps)
			sup := schema.Support
			if !schema.ReadOnly || schema.AllowWrite || !sup.ReadOnly || sup.AllowWrite {
				t.Fatalf("expected read-only schema for %s: %+v", name, sup)
			}
			if sup.MaxResultRows != 12000 || sup.MaxUpdateRows != 250 || sup.MaxPlacementRows != 35 || schema.Limits.MaxLimit != 12000 {
				t.Fatalf("configured bounds not reflected for %s: support=%+v limits=%+v", name, sup, schema.Limits)
			}
			if len(sup.WritableEntities) != 0 || len(sup.WritableActions) != 0 || len(sup.AllowedUpdateFields) != 0 ||
				len(sup.AllowedUpdateStatuses) != 0 || len(sup.CreatableEntities) != 0 {
				t.Fatalf("read-only %s leaked write support: %+v", name, sup)
			}
			if !slices.Equal(sup.Scopes, caps.Scopes()) {
				t.Fatalf("Scopes = %v, want %v", sup.Scopes, caps.Scopes())
			}
			for _, e := range schema.Entities {
				if !e.ReadOnly {
					t.Errorf("entity %q should be read-only for %s", e.Name, name)
				}
				for _, f := range e.Fields {
					if f.Updatable || len(f.AllowedSet) != 0 {
						t.Errorf("field %s.%s should not be updatable for %s", e.Name, f.Name, name)
					}
				}
			}
		})
	}

	// 2. batch:write + metadata:write enables archive + metadata only.
	metaSchema := AXQLSchemaInfoFor(cfg, mustCaps(ScopeBatchWrite, ScopeMetadataWrite))
	if metaSchema.ReadOnly || !metaSchema.AllowWrite ||
		!slices.Equal(metaSchema.Support.WritableEntities, []string{"sessions"}) ||
		!slices.Equal(metaSchema.Support.WritableActions, []string{"archive", "metadata", "delete"}) ||
		!slices.Equal(metaSchema.Support.DeletableEntities, []string{"sessions"}) ||
		!slices.Equal(metaSchema.Support.AllowedUpdateFields, []string{"status", "name", "group", "labels", "archived"}) ||
		!slices.Equal(metaSchema.Support.AllowedUpdateStatuses, []string{"archived", "closed"}) ||
		len(metaSchema.Support.CreatableEntities) != 0 {
		t.Fatalf("metadata-scoped support mismatch: %+v", metaSchema.Support)
	}
	sessEnt, _ := metaSchema.Entity("sessions")
	if sessEnt.ReadOnly {
		t.Fatal("sessions should be writable with batch:write + metadata:write")
	}
	for _, fname := range []string{"status", "name", "group", "labels", "archived"} {
		f, ok := sessEnt.Field(fname)
		if !ok || !f.Updatable {
			t.Errorf("expected sessions.%s to be updatable: %+v", fname, f)
		}
	}
	if locField, ok := sessEnt.Field("location"); !ok || locField.Updatable {
		t.Errorf("sessions.location should be present and non-updatable without session:lifecycle: (%+v, %v)", locField, ok)
	}

	// 3. batch:write + session:lifecycle enables place/location only (metadata fields remain non-updatable).
	placeSchema := AXQLSchemaInfoFor(cfg, mustCaps(ScopeBatchWrite, ScopeSessionLifecycle))
	if placeSchema.ReadOnly || !placeSchema.AllowWrite ||
		!slices.Equal(placeSchema.Support.WritableEntities, []string{"sessions"}) ||
		!slices.Equal(placeSchema.Support.WritableActions, []string{"place"}) ||
		!slices.Equal(placeSchema.Support.AllowedUpdateFields, []string{"location"}) ||
		len(placeSchema.Support.AllowedUpdateStatuses) != 0 ||
		len(placeSchema.Support.CreatableEntities) != 0 {
		t.Fatalf("place-scoped support mismatch: %+v", placeSchema.Support)
	}
	placeSess, _ := placeSchema.Entity("sessions")
	if placeSess.ReadOnly {
		t.Fatal("sessions should be writable for placement with batch:write + session:lifecycle")
	}
	for _, f := range placeSess.Fields {
		if f.Name == "location" {
			continue
		}
		if f.Updatable || len(f.AllowedSet) > 0 {
			t.Errorf("sessions.%s should not be updatable without metadata:write", f.Name)
		}
	}

	// 4. Location writes never grant Session writes.
	locSchema := AXQLSchemaInfoFor(cfg, mustCaps(ScopeBatchWrite, ScopeLocationWrite))
	if locSchema.ReadOnly || !locSchema.AllowWrite ||
		!slices.Equal(locSchema.Support.WritableEntities, []string{"locations"}) ||
		!slices.Equal(locSchema.Support.DeletableEntities, []string{"locations"}) ||
		!slices.Equal(locSchema.Support.ReadOnlyEntities, []string{"sessions", "hosts", "session_locations", "location_occupancy", "host_summary"}) ||
		!slices.Equal(locSchema.Support.WritableActions, []string{"create", "delete"}) ||
		len(locSchema.Support.AllowedUpdateFields) != 0 ||
		!slices.Equal(locSchema.Support.CreatableEntities, []string{"locations"}) {
		t.Fatalf("location-scoped support mismatch: %+v", locSchema.Support)
	}
	locSess, _ := locSchema.Entity("sessions")
	if !locSess.ReadOnly {
		t.Fatal("sessions should be read-only when only location:write is granted")
	}

	// 5. AllCapabilities advertises every action, field, status, entity, and scope.
	allSchema := AXQLSchemaInfoFor(cfg, AllCapabilities())
	if !slices.Equal(allSchema.Support.Scopes, AllScopes()) ||
		!slices.Equal(allSchema.Support.WritableActions, []string{"archive", "metadata", "place", "create", "delete"}) ||
		!slices.Equal(allSchema.Support.DeletableEntities, []string{"sessions", "locations"}) ||
		!slices.Equal(allSchema.Support.AllowedUpdateFields, []string{"status", "name", "group", "labels", "archived", "location"}) ||
		!slices.Equal(allSchema.Support.AllowedUpdateStatuses, []string{"archived", "closed"}) ||
		!slices.Equal(allSchema.Support.CreatableEntities, []string{"locations"}) {
		t.Fatalf("AllCapabilities support mismatch: %+v", allSchema.Support)
	}
}

func TestAXQLWithCapabilitiesPreScanEnforcement(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var scans atomic.Int32
	svc := New(Options{
		LoadConfig: func() (config.Config, error) {
			scans.Add(1)
			return config.Config{Mux: "none"}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			scans.Add(1)
			return nil
		},
	})

	mustCaps := func(scopes ...string) Capabilities {
		c, err := CapabilitiesFromScopes(scopes, false)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	cases := []struct {
		name  string
		caps  Capabilities
		query string
	}{
		{"zero_select", Capabilities{}, "SELECT id FROM sessions"},
		{"ro_archive", ReadOnlyCapabilities(), "UPDATE sessions SET status = 'archived' WHERE id = 's1'"},
		{"ro_metadata", ReadOnlyCapabilities(), "UPDATE sessions SET name = 'x' WHERE id = 's1'"},
		{"ro_place", ReadOnlyCapabilities(), "UPDATE sessions SET location = 'work' WHERE id = 's1'"},
		{"ro_create", ReadOnlyCapabilities(), "CREATE LOCATION 'work'"},
		{"ro_delete", ReadOnlyCapabilities(), "DELETE FROM sessions WHERE id = 's1'"},
		{"delete_no_batch", mustCaps(ScopeMetadataWrite), "DELETE FROM sessions WHERE id = 's1'"},
		{"batch_meta_forbids_delete_location", mustCaps(ScopeBatchWrite, ScopeMetadataWrite), "DELETE FROM locations WHERE id = 'loc:123'"},
		{"batch_loc_forbids_delete_session", mustCaps(ScopeBatchWrite, ScopeLocationWrite), "DELETE FROM sessions WHERE id = 's1'"},
		{"meta_no_batch", mustCaps(ScopeMetadataWrite), "UPDATE sessions SET name = 'x' WHERE id = 's1'"},
		{"place_no_batch", mustCaps(ScopeSessionLifecycle), "UPDATE sessions SET location = 'work' WHERE id = 's1'"},
		{"create_no_batch", mustCaps(ScopeLocationWrite), "CREATE LOCATION 'work'"},
		{"batch_meta_forbids_create", mustCaps(ScopeBatchWrite, ScopeMetadataWrite), "CREATE LOCATION 'work'"},
		{"batch_meta_forbids_place", mustCaps(ScopeBatchWrite, ScopeMetadataWrite), "UPDATE sessions SET location = 'work' WHERE id = 's1'"},
		{"batch_loc_forbids_meta", mustCaps(ScopeBatchWrite, ScopeLocationWrite), "UPDATE sessions SET group = 'g1' WHERE id = 's1'"},
		{"batch_loc_forbids_archive", mustCaps(ScopeBatchWrite, ScopeLocationWrite), "UPDATE sessions SET status = 'archived' WHERE id = 's1'"},
		{"batch_loc_forbids_place", mustCaps(ScopeBatchWrite, ScopeLocationWrite), "UPDATE sessions SET location = 'work' WHERE id = 's1'"},
		{"batch_life_forbids_meta", mustCaps(ScopeBatchWrite, ScopeSessionLifecycle), "UPDATE sessions SET labels = 'a=1' WHERE id = 's1'"},
		{"batch_life_forbids_archive", mustCaps(ScopeBatchWrite, ScopeSessionLifecycle), "UPDATE sessions SET status = 'archived' WHERE id = 's1'"},
		{"batch_life_forbids_create", mustCaps(ScopeBatchWrite, ScopeSessionLifecycle), "CREATE LOCATION 'work'"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			scans.Store(0)
			_, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: tc.query}, tc.caps)
			if !errors.Is(err, ErrAXQLReadOnly) {
				t.Fatalf("got %v, want ErrAXQLReadOnly", err)
			}
			_, status, _, ok := ClassifyAXQLErr(err)
			if !ok || status != http.StatusForbidden {
				t.Fatalf("ClassifyAXQLErr = (%d, %v), want 403", status, ok)
			}
			if scans.Load() != 0 {
				t.Fatalf("refused query scanned service %d times; must reject pre-scan", scans.Load())
			}
		})
	}
}

func TestAXQLConfigurableBoundsExecution(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	// Tight custom bounds: MaxResultRows=3, MaxUpdateRows=2, MaxPlacementRows=2.
	var indexScans atomic.Int32
	tightCfg := config.Config{
		Mux: "none",
		AXQL: config.AXQLConfig{
			MaxResultRows:    3,
			MaxUpdateRows:    2,
			MaxPlacementRows: 2,
		},
	}
	tightSvc := New(Options{
		LoadConfig: func() (config.Config, error) { return tightCfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			indexScans.Add(1)
			rows := make([]session.Session, 4)
			for i := range rows {
				rows[i] = session.Session{
					Details: session.Details{
						ID:      fmt.Sprintf("11111111-1111-4111-8111-11111111110%d", i+1),
						Harness: "claude",
						Title:   fmt.Sprintf("sess-%d", i+1),
					},
				}
			}
			return rows
		},
	})

	// SELECT exceeding configured MaxResultRows fails loudly.
	if _, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions"}, false); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("expected ErrAXQLLimitExceeded for 4 > MaxResultRows(3), got %v", err)
	}
	// Explicit SELECT LIMIT > configured MaxResultRows fails BEFORE scanning sessions.
	indexScans.Store(0)
	if _, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id LIMIT 4"}, false); !errors.Is(err, ErrAXQLLimitExceeded) || indexScans.Load() != 0 {
		t.Fatalf("expected pre-scan ErrAXQLLimitExceeded for LIMIT 4 > 3, got err=%v scans=%d", err, indexScans.Load())
	}
	// Explicit SELECT LIMIT <= configured MaxResultRows succeeds.
	okRes, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id LIMIT 3"}, false)
	if err != nil || okRes.Total != 3 || len(okRes.Rows) != 3 {
		t.Fatalf("SELECT LIMIT 3 failed: resp=%+v err=%v", okRes, err)
	}
	// Archive UPDATE matching 4 > MaxUpdateRows(2) fails.
	if _, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "UPDATE sessions SET status = 'archived' WHERE harness = 'claude'"}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("expected ErrAXQLLimitExceeded for archive 4 > 2, got %v", err)
	}
	// Metadata UPDATE matching 4 > MaxUpdateRows(2) fails.
	if _, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "UPDATE sessions SET group = 'g1' WHERE harness = 'claude'"}, true); !errors.Is(err, ErrAXQLLimitExceeded) {
		t.Fatalf("expected ErrAXQLLimitExceeded for metadata 4 > 2, got %v", err)
	}
	// Placement LIMIT 3 > MaxPlacementRows(2) fails BEFORE scanning sessions.
	indexScans.Store(0)
	if _, err := tightSvc.AXQL(context.Background(), AXQLRequest{Query: "UPDATE sessions SET location = 'work' ORDER BY id ASC LIMIT 3"}, true); !errors.Is(err, ErrAXQLLimitExceeded) || indexScans.Load() != 0 {
		t.Fatalf("expected pre-scan ErrAXQLLimitExceeded for placement LIMIT 3 > 2, got err=%v scans=%d", err, indexScans.Load())
	}

	// Higher custom MaxResultRows allows LIMIT > default 5000.
	wideCfg := config.Config{
		Mux:  "none",
		AXQL: config.AXQLConfig{MaxResultRows: 6000},
	}
	wideSvc := New(Options{
		LoadConfig: func() (config.Config, error) { return wideCfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s1", Harness: "claude"}}}
		},
	})
	wideRes, err := wideSvc.AXQL(context.Background(), AXQLRequest{Query: "SELECT id FROM sessions ORDER BY id LIMIT 5500"}, false)
	if err != nil || wideRes.Total != 1 {
		t.Fatalf("SELECT LIMIT 5500 under MaxResultRows=6000 failed: resp=%+v err=%v", wideRes, err)
	}
}

func TestAXQLMetadataUpdateLifecycleLiveAndStopped(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	liveID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa1"
	stopID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa2"
	sameID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa3"

	// Seed existing disk metadata including unrelated fields that MUST be preserved.
	if err := meta.Save(liveID, meta.Meta{
		Name:         "old-live",
		Mode:         "plan",
		Effort:       "high",
		RestoredFrom: "origin-1",
	}); err != nil {
		t.Fatal(err)
	}
	if err := meta.Save(stopID, meta.Meta{
		Group:  "legacy",
		Mode:   "auto",
		Labels: []string{"old=1"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := meta.Save(sameID, meta.Meta{
		Name:     "Renamed",
		Group:    "wave1",
		Labels:   []string{"env=prod", "team=ops"},
		Archived: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Register liveID as a running live session.
	if err := live.StartDirect(liveID, os.Getpid(), "codex"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { live.Remove(liveID) })

	loc := mux.Location{Instance: "tmux-meta-test", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	fm := &fakeMux{
		active: true,
		inv: mux.Inventory{
			Scope:    "tmux:meta-test",
			Complete: true,
			Windows:  map[string]mux.LocationRecord{loc.Key(): {Location: loc}},
			Panes: []mux.Pane{{
				ID: "%1", Locator: "tmux:work:1.0", Location: loc, PID: os.Getpid(),
				Cmd: "codex", Agent: "codex", SessionID: liveID, SessionVerified: true, Tag: liveID,
			}},
		},
	}

	svc := New(Options{
		Mux:        fm,
		LoadConfig: func() (config.Config, error) { return config.Config{Mux: "tmux"}, nil },
		IndexSessions: func(config.Config) []session.Session {
			rows := []session.Session{
				{Details: session.Details{ID: liveID, Harness: "codex", Title: "live task"}},
				{Details: session.Details{ID: stopID, Harness: "codex", Title: "stopped task"}},
				{Details: session.Details{ID: sameID, Harness: "codex", Title: "already matching"}},
			}
			session.ApplyMetadata(rows)
			return rows
		},
	})

	metaCaps, err := CapabilitiesFromScopes([]string{ScopeBatchWrite, ScopeMetadataWrite}, false)
	if err != nil {
		t.Fatal(err)
	}

	// Verify SET status = 'archived' STILL refuses the live session!
	if _, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{
		Query: fmt.Sprintf("UPDATE sessions SET status = 'archived' WHERE id = '%s'", liveID),
	}, metaCaps); !errors.Is(err, ErrAXQLMutationRejected) {
		t.Fatalf("SET status on live session = %v, want ErrAXQLMutationRejected", err)
	}

	// 1. Metadata preview across live, stopped, and already-matching sessions.
	const query = `UPDATE sessions SET name = 'Renamed', group = 'wave1', labels = 'team=ops, env=prod, team=ops', archived = TRUE WHERE harness = 'codex'`
	prev, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: query}, metaCaps)
	if err != nil {
		t.Fatalf("metadata preview failed: %v", err)
	}
	wantCols := []string{"id", "status", "action", "name", "group", "labels", "archived"}
	wantTypes := []string{"string", "string", "string", "string", "string", "string", "bool"}
	if prev.Kind != "update" || prev.Entity != "sessions" || prev.Action != "metadata" ||
		!slices.Equal(prev.Columns, wantCols) || !slices.Equal(prev.ColumnTypes, wantTypes) ||
		!slices.Equal(prev.Keys, []string{liveID, stopID, sameID}) ||
		prev.Total != 3 || prev.Applied != 0 || !prev.RequiresConfirm || prev.Confirm == "" {
		t.Fatalf("unexpected metadata preview: %+v", prev)
	}
	if prev.Rows[0][2] != "update_metadata" || prev.Rows[1][2] != "update_metadata" || prev.Rows[2][2] != "unchanged" {
		t.Fatalf("unexpected preview row actions: %v / %v / %v", prev.Rows[0], prev.Rows[1], prev.Rows[2])
	}
	if prev.Rows[0][3] != "Renamed" || prev.Rows[0][4] != "wave1" || prev.Rows[0][5] != "env=prod team=ops" || prev.Rows[0][6] != true {
		t.Fatalf("unexpected preview row[0] values: %v", prev.Rows[0])
	}
	// Preview must not mutate disk metadata.
	if meta.Load(liveID).Name != "old-live" || meta.Load(stopID).Group != "legacy" {
		t.Fatal("preview mutated disk metadata")
	}

	// 2. Confirm applies edits to both live and stopped sessions and preserves unrelated meta fields.
	app, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: query, Confirm: prev.Confirm}, metaCaps)
	if err != nil {
		t.Fatalf("metadata confirm failed: %v", err)
	}
	if app.Kind != "update" || app.Entity != "sessions" || app.Action != "metadata" ||
		!slices.Equal(app.Columns, wantCols) || !slices.Equal(app.ColumnTypes, wantTypes) ||
		!slices.Equal(app.Keys, []string{liveID, stopID, sameID}) ||
		app.Total != 3 || app.Applied != 2 || app.RequiresConfirm || app.Confirm != "" {
		t.Fatalf("unexpected metadata receipt: %+v", app)
	}
	if app.Rows[0][2] != "updated_metadata" || app.Rows[1][2] != "updated_metadata" || app.Rows[2][2] != "unchanged" {
		t.Fatalf("unexpected receipt row actions: %v / %v / %v", app.Rows[0], app.Rows[1], app.Rows[2])
	}

	gotLive := meta.Load(liveID)
	if gotLive.Name != "Renamed" || gotLive.Group != "wave1" || !slices.Equal(gotLive.Labels, []string{"env=prod", "team=ops"}) ||
		!gotLive.Archived || gotLive.ArchivedAt.IsZero() || gotLive.ArchiveEdit.IsZero() ||
		gotLive.Mode != "plan" || gotLive.Effort != "high" || gotLive.RestoredFrom != "origin-1" {
		t.Fatalf("live session disk meta mismatch: %+v", gotLive)
	}
	gotStop := meta.Load(stopID)
	if gotStop.Name != "Renamed" || gotStop.Group != "wave1" || !slices.Equal(gotStop.Labels, []string{"env=prod", "team=ops"}) ||
		!gotStop.Archived || gotStop.Mode != "auto" {
		t.Fatalf("stopped session disk meta mismatch: %+v", gotStop)
	}

	// 3. Replay of consumed token MUST fail with ErrAXQLStaleConfirm.
	if _, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: query, Confirm: prev.Confirm}, metaCaps); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("replayed metadata confirm = %v, want ErrAXQLStaleConfirm", err)
	}

	// 4. Re-running preview when all rows already match requires no confirmation.
	noop, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: query}, metaCaps)
	if err != nil || noop.RequiresConfirm || noop.Confirm != "" || noop.Applied != 0 || noop.Total != 3 {
		t.Fatalf("unexpected no-op preview: resp=%+v err=%v", noop, err)
	}
	for i, row := range noop.Rows {
		if row[2] != "unchanged" {
			t.Fatalf("no-op row[%d] action = %v, want unchanged", i, row[2])
		}
	}

	// 5. Clearing fields with NULL and unarchiving works cleanly while preserving unrelated fields.
	clearQ := fmt.Sprintf("UPDATE sessions SET name = NULL, group = NULL, labels = NULL, archived = FALSE WHERE id = '%s'", liveID)
	clearPrev, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: clearQ}, metaCaps)
	if err != nil || !clearPrev.RequiresConfirm || clearPrev.Rows[0][3] != nil || clearPrev.Rows[0][4] != nil || clearPrev.Rows[0][5] != nil || clearPrev.Rows[0][6] != false {
		t.Fatalf("clear preview mismatch: resp=%+v err=%v", clearPrev, err)
	}
	clearApp, err := svc.AXQLWithCapabilities(context.Background(), AXQLRequest{Query: clearQ, Confirm: clearPrev.Confirm}, metaCaps)
	if err != nil || clearApp.Applied != 1 || clearApp.Rows[0][2] != "updated_metadata" {
		t.Fatalf("clear confirm failed: resp=%+v err=%v", clearApp, err)
	}
	cleared := meta.Load(liveID)
	if cleared.Name != "" || cleared.Group != "" || len(cleared.Labels) != 0 || cleared.Archived || !cleared.ArchivedAt.IsZero() ||
		cleared.Mode != "plan" || cleared.Effort != "high" || cleared.RestoredFrom != "origin-1" {
		t.Fatalf("cleared disk meta unexpected: %+v", cleared)
	}
}

func TestAXQLMetadataUpdateSafetyGuards(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)
	t0 := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	clock := withFixedAXQLClock(t, t0)

	validID1 := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1"
	validID2 := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb2"
	obsID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb3"
	dupID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb4"

	cfg := config.Config{
		Mux:   "none",
		Hosts: []config.Host{{Name: "box", Transport: "ssh box"}},
	}
	svc := New(Options{
		Mux:        mux.New("none"),
		LoadConfig: func() (config.Config, error) { return cfg, nil },
		IndexSessions: func(config.Config) []session.Session {
			rows := []session.Session{
				{Details: session.Details{ID: validID1, Harness: "claude", Title: "ok1"}},
				{Details: session.Details{ID: validID2, Harness: "claude", Title: "ok2"}},
				{Details: session.Details{ID: "pane-tmux-9", Harness: "claude", Title: "native"}, LivePane: "%9"},
				{Details: session.Details{ID: obsID, Harness: "omp", Title: "obs"}, ObservedOnly: true},
				{Details: session.Details{ID: dupID, Harness: "pi", Title: "dup-a"}},
				{Details: session.Details{ID: dupID, Harness: "pi", Title: "dup-b"}},
			}
			session.ApplyMetadata(rows)
			return rows
		},
		FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: wire.SchemaVersion,
				NodeID:        "peer-node-1",
				Sessions: []wire.Session{{
					Details: session.Details{ID: "rem-1", Harness: "codex", Title: "remote"},
				}},
			}, nil
		},
	})

	// 1. Atomic rejection of remote, native, observed-only, ambiguous, and explicit peer queries.
	for _, tc := range []struct {
		name  string
		req   AXQLRequest
		wantK string
	}{
		{"remote_row", AXQLRequest{Query: "UPDATE sessions SET group = 'x' WHERE harness = 'codex'"}, "box/rem-1"},
		{"native_row", AXQLRequest{Query: "UPDATE sessions SET group = 'x' WHERE harness = 'claude'", LocalOnly: true}, "pane-tmux-9"},
		{"observed_only", AXQLRequest{Query: "UPDATE sessions SET group = 'x' WHERE harness = 'omp'", LocalOnly: true}, obsID},
		{"ambiguous_dup", AXQLRequest{Query: "UPDATE sessions SET group = 'x' WHERE harness = 'pi'", LocalOnly: true}, dupID},
		{"explicit_peer", AXQLRequest{Query: "UPDATE sessions SET group = 'x' WHERE id = 'rem-1'", Peer: "box"}, "box"},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := svc.AXQL(context.Background(), tc.req, true)
			if !errors.Is(err, ErrAXQLMutationRejected) {
				t.Fatalf("got %v, want ErrAXQLMutationRejected", err)
			}
			ae, ok := AsAXQLError(err)
			if !ok || !slices.Contains(ae.Rejected, tc.wantK) {
				t.Fatalf("expected rejected key %q, got %+v", tc.wantK, ae)
			}
		})
	}
	if meta.Load(validID1).Group != "" || meta.Load(validID2).Group != "" {
		t.Fatal("rejected batches must not modify valid sessions")
	}

	// 2. Concurrent disk-meta edit invalidates preview confirmation (ErrAXQLStaleConfirm).
	const q1 = `UPDATE sessions SET group = 'team-a' WHERE id = 'bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbb1'`
	prev1, err := svc.AXQL(context.Background(), AXQLRequest{Query: q1, LocalOnly: true}, true)
	if err != nil || !prev1.RequiresConfirm {
		t.Fatalf("prev1 failed: resp=%+v err=%v", prev1, err)
	}
	if err := meta.Update(validID1, func(m *meta.Meta) { m.Mode = "concurrent-edit" }); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: q1, LocalOnly: true, Confirm: prev1.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after concurrent disk meta edit, got %v", err)
	}
	if meta.Load(validID1).Group != "" || meta.Load(validID1).Mode != "concurrent-edit" {
		t.Fatalf("stale confirm mutated metadata: %+v", meta.Load(validID1))
	}

	// 3. Expired confirm token fails with ErrAXQLStaleConfirm.
	prevExp, err := svc.AXQL(context.Background(), AXQLRequest{Query: q1, LocalOnly: true}, true)
	if err != nil || !prevExp.RequiresConfirm {
		t.Fatalf("prevExp failed: resp=%+v err=%v", prevExp, err)
	}
	*clock = t0.Add(AXQLConfirmTTL + time.Second)
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: q1, LocalOnly: true, Confirm: prevExp.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm after expiry, got %v", err)
	}
	*clock = t0

	// 4. Cross-action confirm token (archive token used on metadata query) fails with ErrAXQLStaleConfirm.
	archPrev, err := svc.AXQL(context.Background(), AXQLRequest{
		Query:     fmt.Sprintf("UPDATE sessions SET status = 'archived' WHERE id = '%s'", validID1),
		LocalOnly: true,
	}, true)
	if err != nil || !archPrev.RequiresConfirm {
		t.Fatalf("archPrev failed: resp=%+v err=%v", archPrev, err)
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: q1, LocalOnly: true, Confirm: archPrev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("expected ErrAXQLStaleConfirm for cross-action confirm token, got %v", err)
	}

	// 5. Partial write failure reports ErrAXQLPartial with Applied=1, Failed=[validID2], no path leak, and blocks replay.
	batchQ := fmt.Sprintf("UPDATE sessions SET group = 'batch-ok' WHERE id IN ('%s', '%s')", validID1, validID2)
	batchPrev, err := svc.AXQL(context.Background(), AXQLRequest{Query: batchQ, LocalOnly: true}, true)
	if err != nil || !batchPrev.RequiresConfirm || batchPrev.Total != 2 {
		t.Fatalf("batchPrev failed: resp=%+v err=%v", batchPrev, err)
	}
	if err := os.MkdirAll(filepath.Join(axdir.State("meta"), validID2+".json"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = svc.AXQL(context.Background(), AXQLRequest{Query: batchQ, LocalOnly: true, Confirm: batchPrev.Confirm}, true)
	if !errors.Is(err, ErrAXQLPartial) {
		t.Fatalf("expected ErrAXQLPartial, got %v", err)
	}
	ae, ok := AsAXQLError(err)
	if !ok || ae.Category != AXQLErrPartial || ae.HTTPStatus != http.StatusConflict ||
		ae.Applied != 1 || !slices.Equal(ae.Failed, []string{validID2}) {
		t.Fatalf("unexpected partial error details: %+v", ae)
	}
	if strings.Contains(ae.Message, stateDir) {
		t.Fatalf("partial error message leaked filesystem path: %q", ae.Message)
	}
	if meta.Load(validID1).Group != "batch-ok" {
		t.Fatalf("expected validID1 to be updated before validID2 failed: %+v", meta.Load(validID1))
	}
	if _, err := svc.AXQL(context.Background(), AXQLRequest{Query: batchQ, LocalOnly: true, Confirm: batchPrev.Confirm}, true); !errors.Is(err, ErrAXQLStaleConfirm) {
		t.Fatalf("replay after partial failure = %v, want ErrAXQLStaleConfirm", err)
	}
}

func TestAXQLMetadataConfirmCompetingMetaUpdateAndLockFreePeerWarm(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t0 := time.Date(2026, 12, 27, 18, 0, 0, 0, time.UTC)
	withFixedAXQLClock(t, t0)

	const targetID = "cccccccc-cccc-4ccc-8ccc-ccccccccccc1"
	if err := meta.Save(targetID, meta.Meta{Name: "initial", Mode: "plan"}); err != nil {
		t.Fatal(err)
	}

	// Subtest 1: synchronized competing meta.Update during confirmation fails cleanly
	// with ErrAXQLStaleConfirm without clobbering the concurrent edit.
	t.Run("competing_writer_atomic_cas", func(t *testing.T) {
		var injectRace atomic.Bool
		writerLocked := make(chan struct{})
		releaseWriter := make(chan struct{})
		writerDone := make(chan error, 1)

		svc := New(Options{
			Mux:        mux.New("none"),
			LoadConfig: func() (config.Config, error) { return config.Config{Mux: "none"}, nil },
			IndexSessions: func(config.Config) []session.Session {
				if injectRace.CompareAndSwap(true, false) {
					// Simulate a competing cross-process/goroutine meta.Update acquiring
					// <id>.json.lock right as confirmation re-indexes.
					go func() {
						writerDone <- meta.Update(targetID, func(m *meta.Meta) {
							close(writerLocked)
							<-releaseWriter
							m.Mode = "concurrent-winner"
						})
					}()
					<-writerLocked
				}
				rows := []session.Session{{Details: session.Details{ID: targetID, Harness: "claude", Title: "race"}}}
				session.ApplyMetadata(rows)
				return rows
			},
		})

		const q = "UPDATE sessions SET group = 'axql-loser' WHERE id = '" + targetID + "'"
		prev, err := svc.AXQL(t.Context(), AXQLRequest{Query: q, LocalOnly: true}, true)
		if err != nil || !prev.RequiresConfirm {
			t.Fatalf("preview: %+v, %v", prev, err)
		}

		injectRace.Store(true)
		_, err = svc.AXQL(t.Context(), AXQLRequest{Query: q, LocalOnly: true, Confirm: prev.Confirm}, true)
		close(releaseWriter)
		if wErr := <-writerDone; wErr != nil {
			t.Fatalf("competing meta.Update: %v", wErr)
		}
		if !errors.Is(err, ErrAXQLStaleConfirm) {
			t.Fatalf("confirm under competing meta.Update = %v, want ErrAXQLStaleConfirm", err)
		}
		got := meta.Load(targetID)
		if got.Mode != "concurrent-winner" || got.Group != "" {
			t.Fatalf("competing edit was clobbered or lost: %+v", got)
		}
	})

	// Subtest 2: peer warming during metadata confirm NEVER holds confirm.lock or s.lockSession.
	t.Run("zero_peer_io_under_locks", func(t *testing.T) {
		var (
			svc         *Service
			checkLocks  atomic.Bool
			checkedOnce atomic.Bool
			lockErr     atomic.Value
		)
		cfg := config.Config{
			Mux:   "none",
			Hosts: []config.Host{{Name: "peer-warm", Transport: "ssh peer-warm"}},
		}
		svc = New(Options{
			Mux:        mux.New("none"),
			LoadConfig: func() (config.Config, error) { return cfg, nil },
			IndexSessions: func(config.Config) []session.Session {
				rows := []session.Session{{Details: session.Details{ID: targetID, Harness: "claude", Title: "warm"}}}
				session.ApplyMetadata(rows)
				return rows
			},
			FetchPeer: func(context.Context, config.Host) (wire.Report, error) {
				if checkLocks.Load() {
					checkedOnce.Store(true)
					// 1. confirm.lock MUST NOT be held during peer warming.
					l, err := axdir.AcquireLock(axqlConfirmLockPath(), false)
					if err != nil {
						lockErr.Store(fmt.Errorf("confirm.lock held during peer warm: %w", err))
					} else {
						l.Close()
					}
					// 2. s.lockSession(targetID) MUST NOT be held during peer warming.
					unlock := svc.lockSession(targetID)
					unlock()
				}
				return wire.Report{
					SchemaVersion: wire.SchemaVersion,
					NodeID:        "peer-warm-node-1",
				}, nil
			},
		})
		defer svc.peers.refreshes.Wait()

		const q = "UPDATE sessions SET group = 'warm-ok' WHERE id = '" + targetID + "'"
		prev, err := svc.AXQL(t.Context(), AXQLRequest{Query: q}, true)
		if err != nil || !prev.RequiresConfirm {
			t.Fatalf("warm preview: %+v, %v", prev, err)
		}

		// Expire cached peer so confirm MUST invoke warmAXQLPeers -> FetchPeer.
		svc.peers.mu.Lock()
		if e := svc.peers.entries["peer-warm"]; e != nil {
			e.nextRefresh = time.Time{}
		}
		svc.peers.mu.Unlock()
		checkLocks.Store(true)

		app, err := svc.AXQL(t.Context(), AXQLRequest{Query: q, Confirm: prev.Confirm}, true)
		if err != nil || app.Applied != 1 {
			t.Fatalf("warm confirm: %+v, %v", app, err)
		}
		if !checkedOnce.Load() {
			t.Fatal("FetchPeer was not called during confirm peer warming")
		}
		if v := lockErr.Load(); v != nil {
			t.Fatal(v)
		}
		if meta.Load(targetID).Group != "warm-ok" {
			t.Fatalf("metadata not updated: %+v", meta.Load(targetID))
		}
	})
}
