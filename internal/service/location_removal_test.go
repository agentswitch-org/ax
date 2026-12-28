//go:build !windows

package service

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
)

func TestLocationRemovalHistoryGuard(t *testing.T) {
	parent := mux.Location{Instance: "test", SessionID: "p", Session: "work"}
	a, b, keep := parent, parent, parent
	a.WindowID, b.WindowID, keep.WindowID = "a", "b", "keep"
	for _, scenario := range []string{"offline", "different mux", "reopened", "changed history", "other history", "selection"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			m := &fakeMux{active: true, inv: mux.Inventory{Scope: "tmux:test", Windows: map[string]mux.LocationRecord{}}}
			scope := m.inv.Scope
			records, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
				for _, loc := range []mux.Location{a, b, keep} {
					records[loc.Key()] = mux.LocationRecord{Location: loc}
				}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			plan := PlanLocationRemoval(&m.inv, records, []mux.Location{a, b}, false)
			switch scenario {
			case "offline":
				m.active = false
			case "different mux":
				m.inv.Scope = "tmux:other"
			case "reopened":
				m.inv.Windows[b.Key()] = records[b.Key()]
			case "changed history", "other history":
				key := b.Key()
				if scenario == "other history" {
					key = keep.Key()
				}
				if _, err := mux.EditLocationHistory(scope, func(records map[string]mux.LocationRecord) bool {
					r := records[key]
					r.Panes = []mux.PaneRecord{{SessionID: "new"}}
					records[key] = r
					return true
				}); err != nil {
					t.Fatal(err)
				}
			}
			_, err = plan.Apply(config.Config{}, m)
			wantSuccess := scenario == "selection" || scenario == "other history"
			if (err == nil) != wantSuccess || scenario == "offline" && !errors.Is(err, ErrNoMux) {
				t.Fatalf("apply: %v", err)
			}
			got, err := mux.EditLocationHistory(scope, nil)
			if err != nil || got[keep.Key()].Location != keep || (got[a.Key()].Location == a) == wantSuccess || (got[b.Key()].Location == b) == wantSuccess {
				t.Fatalf("wrong history after confirmation: %v, %v", got, err)
			}
			if scenario == "other history" && len(got[keep.Key()].Panes) != 1 || scenario == "changed history" && len(got[b.Key()].Panes) != 1 {
				t.Fatal("lost concurrent pane update")
			}
		})
	}
}

func TestLocationRemovalRefusesAmbiguousDestination(t *testing.T) {
	target := mux.Location{SessionID: "s", Session: "current", WindowID: "1", Window: "work"}
	m := &fakeMux{active: true, inv: mux.Inventory{
		Scope: "zellij:test", Windows: map[string]mux.LocationRecord{target.Key(): {Location: target}},
	}}
	stale := target
	stale.Session = "other"
	for _, loc := range []mux.Location{stale, {SessionID: stale.SessionID, Session: stale.Session}, target} {
		if loc == target {
			m.inv.Scope = "composite:tmux+zellij" // no member pinned on the row
		}
		plan := PlanLocationRemoval(&m.inv, m.inv.Windows, []mux.Location{loc}, false)
		if _, err := plan.Apply(config.Config{}, m); err == nil || !strings.Contains(err.Error(), "changed Location") {
			t.Fatalf("ambiguous destination reached native close: %+v, %v", loc, err)
		}
	}
}

func TestLocationRemovalRechecksEachTernTarget(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "ax-close-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	for _, k := range []string{"TERN_PANE", "TERN_PANE_SOCKET", "TERM_PROGRAM", "TMUX", "AX_ORIGIN_TERN_PANE"} {
		t.Setenv(k, "")
	}
	for _, k := range []string{"HOME", "PATH", "XDG_STATE_HOME"} {
		t.Setenv(k, root)
	}
	t.Setenv("AX_CONFIG", filepath.Join(root, "ax.toml"))
	t.Setenv("TERN_EXE", filepath.Join(root, "tern"))
	t.Setenv("TERN_DAEMON_SOCKET", filepath.Join(root, "d.sock"))
	ln, err := net.Listen("unix", os.Getenv("TERN_DAEMON_SOCKET"))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	// Closing tab 5 adds a split to tab 2 between the two native operations.
	cli := strings.Replace(serviceTernCLI, "case \"$1\" in", `if [ "$1" = close ] && [ "$5" = 6 ]; then /bin/mv "$HOME/new" "$HOME/split"; fi
case "$1" in`, 1)
	if err := os.WriteFile(os.Getenv("TERN_EXE"), []byte(cli), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "new"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Mux, cfg.Muxes = "all", nil
	svc := New(Options{LoadConfig: func() (config.Config, error) { return cfg, nil }})
	_, m, err := svc.configAndMux()
	if err != nil {
		t.Fatal(err)
	}
	inv, err := m.(mux.Inspector).Inventory()
	if err != nil {
		t.Fatal(err)
	}
	var a, b mux.Location
	for _, r := range inv.Windows {
		if r.Session == "ax:work" {
			switch r.WindowID {
			case "5":
				a = r.Location
			case "2":
				b = r.Location
			}
		}
	}
	if !a.IsTarget() || !b.IsTarget() {
		t.Fatal(inv.Windows)
	}
	parent := a
	parent.WindowID, parent.Window = "", ""
	overlap := PlanLocationRemoval(&inv, inv.Windows, []mux.Location{a, parent, b, parent}, false)
	if overlap.LiveCount() != 1 || overlap.live[0].loc != parent {
		t.Fatalf("overlapping selection: %+v", overlap.live)
	}
	plan := PlanLocationRemoval(&inv, inv.Windows, []mux.Location{a, b}, false)
	if _, err := plan.Apply(cfg, m); err == nil || !strings.Contains(err.Error(), "changed Location") {
		t.Fatalf("changed second Location: %v", err)
	}
	log, err := os.ReadFile(filepath.Join(root, "log"))
	if err != nil || strings.TrimSpace(string(log)) != "close --window 2 --json 6" {
		t.Fatalf("unexpected native actions: %q, %v", log, err)
	}
	now, err := m.(mux.Inspector).Inventory()
	if err != nil || overlap.live[0].matches(now) {
		t.Fatalf("parent accepted changed membership: %v", err)
	}
}
