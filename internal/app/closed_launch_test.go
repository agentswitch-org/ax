package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/view"
)

type closedRexMux struct {
	targetLaunch
	inv         mux.Inventory
	reads       int
	wrongWindow bool
}

func (m *closedRexMux) Inventory() (mux.Inventory, error) {
	m.reads++
	return m.inv, nil
}

func (m *closedRexMux) PlaceAgentPane(dst mux.Location, req mux.AgentPlacement) (mux.Location, string, error) {
	m.parents = append(m.parents, dst)
	m.launches = append(m.launches, req)
	if dst.SessionID == "" {
		dst.SessionID = "new-parent"
	}
	dst.WindowID, dst.Window = "new-window", req.Title
	if m.wrongWindow {
		dst.Window = "other"
	}
	return dst, "new-block", nil
}

func (m *closedRexMux) PlaceAgent(dst mux.Location, req mux.AgentPlacement) (mux.Location, error) {
	loc, _, err := m.PlaceAgentPane(dst, req)
	return loc, err
}

func TestClosedLaunchShellRejectsWrongResult(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "mux='tern'\noffline=true\nauto_stores=false\n")
	saved := mux.Location{Instance: "tern:fixture", SessionID: "1", Session: "Orchard", WindowID: "2", Window: "review"}
	m := &closedRexMux{wrongWindow: true, inv: mux.Inventory{Scope: "tern:fixture", Complete: true, Windows: map[string]mux.LocationRecord{}}}
	records, err := mux.EditLocationHistory(m.inv.Scope, func(rows map[string]mux.LocationRecord) bool {
		rows[saved.Key()] = mux.LocationRecord{Location: saved}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := mux.PlanClosedLaunch(&m.inv, records, saved)
	if err != nil {
		t.Fatal(err)
	}
	f := &targetDialog{t: t, steps: []string{"review|Shell"}}
	a := App{find: f, mux: m}
	err = a.act(finder.Choice{New: true, Config: loadConfig(), NewLocation: plan.Parent(), ClosedLaunch: plan})
	if err == nil || err.Error() != "Client did not return the requested Location" || len(m.launches) != 1 || !m.launches[0].CreateOnly || m.launches[0].Command != "" || len(m.focuses) != 0 {
		t.Fatalf("shell result: %v, %+v", err, m)
	}
}

func TestClosedLaunchExplicitNewLocationReplacesDraft(t *testing.T) {
	isolate(t)
	writeAppCfg(t, "mux='herdr-app'\noffline=true\nauto_stores=false\n[[harness]]\nname='fixture'\nlaunch_argv=['fixture-bin']\n")
	saved := mux.Location{Instance: "core", SessionID: "s", Session: "Orchard", WindowID: "gone", Window: "review"}
	inv := mux.Inventory{Scope: "herdr-app:core", Complete: true, Windows: map[string]mux.LocationRecord{}}
	plan, err := mux.PlanClosedLaunch(&inv, map[string]mux.LocationRecord{saved.Key(): {Location: saved}}, saved)
	if err != nil {
		t.Fatal(err)
	}
	f := &targetDialog{t: t, dir: t.TempDir(), steps: []string{"review|New Location", "❯ |Design", "Design / |work", "Design / work|fixture", "dir"}}
	m := &targetLaunch{}
	a := App{find: f, mux: m, dirs: staticDirs{f.dir}}
	err = a.act(finder.Choice{New: true, Config: loadConfig(), NewLocation: plan.Parent(), ClosedLaunch: plan})
	if err != nil || len(f.steps) != 0 || !slices.Equal(m.parents, []mux.Location{{Session: "Design"}}) || len(m.launches) != 1 || m.launches[0].Title != "work" || m.launches[0].CreateOnly {
		t.Fatalf("saved draft leaked into explicit New Location: %+v, %v", m, err)
	}
}

func TestClosedLaunchNewSessionDialogs(t *testing.T) {
	for _, tc := range []struct {
		name                                        string
		steps                                       []string
		parent, survives, args, cancel, wrongWindow bool
	}{
		{name: "fresh child", steps: []string{"review|local", "review|fixture", "dir"}, survives: true},
		{name: "recreate both with args", steps: []string{"review|local", "review|fixture", "dir"}, args: true},
		{name: "closed parent", parent: true, steps: []string{"docs", "docs|local", "docs|fixture", "dir"}},
		{name: "cancel child", parent: true, steps: []string{"cancel"}, cancel: true},
		{name: "cancel host", steps: []string{"review|cancel"}, cancel: true},
		{name: "cancel harness", steps: []string{"review|local", "review|cancel"}, cancel: true},
		{name: "cancel directory", steps: []string{"review|local", "review|fixture", "cancel"}, cancel: true},
		{name: "mismatched result", steps: []string{"review|local", "review|fixture", "dir"}, wrongWindow: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			writeAppCfg(t, "mux='rex'\noffline=true\nauto_stores=false\n[[harness]]\nname='fixture'\nlaunch_argv=['fixture-bin','{newid}']\nargs='--extra'\n")
			cfg := loadConfig()
			saved := mux.Location{Instance: "rex:server", SessionID: "old-parent", Session: "Orchard", WindowID: "old-window", Window: "review"}
			parent := saved
			parent.Window, parent.WindowID = "", ""
			m := &closedRexMux{inv: mux.Inventory{Scope: "rex:fixture", Complete: true, Windows: map[string]mux.LocationRecord{}}, wrongWindow: tc.wrongWindow}
			if tc.survives {
				m.inv.Windows[parent.Key()] = mux.LocationRecord{Location: parent}
			}
			records, err := mux.EditLocationHistory(m.inv.Scope, func(rows map[string]mux.LocationRecord) bool {
				rows[saved.Key()] = mux.LocationRecord{Location: saved, Agents: []string{"stopped-omp"}}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			selected, child := saved, saved.Window
			if tc.parent {
				selected, child = parent, "docs"
			}
			plan, err := mux.PlanClosedLaunch(&m.inv, records, selected)
			if err != nil {
				t.Fatal(err)
			}
			f := &targetDialog{t: t, steps: tc.steps, dir: t.TempDir(), childLabel: "window"}
			a := App{find: f, mux: m, dirs: staticDirs{f.dir}}
			err = a.act(finder.Choice{New: !tc.args, NewArgs: tc.args, Config: cfg, NewLocation: plan.Parent(), ClosedLaunch: plan,
				Hosts: []view.HostStatus{{Name: "local", State: view.HostLocal}, {Name: "peer", State: view.HostOnline}}})
			if len(f.steps) != 0 || len(m.opens)+len(m.splits) != 0 {
				t.Fatalf("unexpected fallback or skipped dialog: %v, %+v, %v", f.steps, m, err)
			}
			if tc.cancel {
				if !errors.Is(err, context.Canceled) || m.reads+len(m.launches)+len(m.focuses) != 0 {
					t.Fatalf("cancel: %v, %+v", err, m)
				}
				return
			}
			if !tc.survives {
				parent.SessionID = ""
			}
			if (err != nil) != tc.wrongWindow || !slices.Equal(m.parents, []mux.Location{parent}) || len(m.launches) != 1 || tc.wrongWindow && len(m.focuses) > 0 || !tc.wrongWindow && !slices.Equal(m.focuses, []string{"new-block"}) {
				t.Fatalf("launch: %v, %+v", err, m)
			}
			req := m.launches[0]
			if !req.ExactTitle || !req.CreateOnly || !req.NoRelocate || req.Title != child || req.Dir != f.dir || req.Agent == "" || req.Agent == "stopped-omp" || !strings.Contains(req.Command, "fixture-bin") || strings.Contains(req.Command, "--extra") != tc.args {
				t.Fatalf("not a fresh named launch: %+v", req)
			}
			rows, err := mux.EditLocationHistory(m.inv.Scope, nil)
			if err != nil || !slices.Equal(rows[saved.Key()].Agents, []string{"stopped-omp"}) {
				t.Fatalf("history changed: %+v, %v", rows, err)
			}
		})
	}
}
