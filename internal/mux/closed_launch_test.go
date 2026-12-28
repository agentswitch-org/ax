package mux

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
)

func TestClosedLaunchRejectsChangedDestinations(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	cfg := config.Config{Mux: "tmux"}
	saved := Location{Instance: "101:100", SessionID: "$3", Session: "work", WindowID: "@5", Window: "review"}
	sibling := saved
	sibling.WindowID, sibling.Window = "@7", "shell"
	scope := "tmux:" + filepath.Join(t.TempDir(), "sock")
	for _, which := range []string{"unavailable", "incomplete", "new scope", "new instance", "lost parent", "renamed parent", "replaced parent", "duplicate parent", "moved window", "renamed window", "replacement window", "forgotten", "history renamed", "inactive client"} {
		t.Run(which, func(t *testing.T) {
			records, err := EditLocationHistory(scope, func(rows map[string]LocationRecord) bool {
				rows[saved.Key()] = LocationRecord{Location: saved, Agents: []string{"stopped"}}
				return true
			})
			if err != nil {
				t.Fatal(err)
			}
			m := &stubCompositeMux{active: true, hasWindows: true, inv: Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{sibling.Key(): {Location: sibling}}}}
			plan, err := PlanClosedLaunch(&m.inv, records, saved)
			if err != nil || plan.Parent().SessionID != saved.SessionID || plan.Parent().WindowID != "" {
				t.Fatalf("synthesized parent: %+v, %v", plan, err)
			}
			c := cfg
			other := sibling
			delete(m.inv.Windows, sibling.Key())
			switch which {
			case "unavailable":
				m.invErr = errors.New("offline")
			case "incomplete":
				m.inv.Complete = false
			case "new scope":
				m.inv.Scope += "-replacement"
			case "new instance":
				other.Instance = "102:111"
			case "lost parent":
				other.SessionID, other.Session = "$4", "elsewhere"
			case "renamed parent":
				other.Session = "different"
			case "duplicate parent":
				m.inv.add(sibling, "")
				fallthrough
			case "replaced parent":
				other.SessionID = "$4"
			case "moved window":
				m.inv.add(sibling, "")
				other.WindowID, other.SessionID, other.Session = saved.WindowID, "$4", "elsewhere"
			case "renamed window":
				other.WindowID = saved.WindowID
			case "replacement window":
				other.Window = saved.Window
			case "forgotten", "history renamed":
				_, err = EditLocationHistory(scope, func(rows map[string]LocationRecord) bool {
					delete(rows, saved.Key())
					if which == "history renamed" {
						r := saved
						r.Window = "renamed"
						rows[r.Key()] = LocationRecord{Location: r}
					}
					return true
				})
				if err != nil {
					t.Fatal(err)
				}
			case "inactive client":
				c.Mux = "rex"
			}
			m.inv.add(other, "")
			if err := plan.WithDestination(m, c, saved.Window, func(Location) error { t.Fatal("launched after change"); return nil }); err == nil {
				t.Fatal("did not reject changed destination")
			}
		})
	}
}

func TestClosedLaunchRequiresCompleteOwner(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	saved := Location{Instance: "rex::rex:server", SessionID: "s", Session: "work", WindowID: "w", Window: "review"}
	r := &stubCompositeMux{active: true, inv: Inventory{Scope: "rex:fixture", Windows: map[string]LocationRecord{}}}
	other := &stubCompositeMux{active: true, inv: Inventory{Scope: "tmux:other", Complete: true, Windows: map[string]LocationRecord{}}}
	m := newCompositeMembers([]compositeMember{{"tmux", other}, {"rex", r}})
	rows, err := EditLocationHistoryWithScopes("composite:tmux+rex", map[string]string{"rex": r.inv.Scope}, func(rows map[string]LocationRecord) bool {
		rows[saved.Key()] = LocationRecord{Location: saved}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := m.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PlanClosedLaunch(&inv, rows, saved); err == nil {
		t.Fatal("incomplete owning Client accepted at selection")
	}
	r.inv.Complete = true
	inv, err = m.Inventory()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := PlanClosedLaunch(&inv, rows, saved)
	if err != nil {
		t.Fatal(err)
	}
	for _, active := range []bool{true, false} {
		r.active, r.inv.Complete = active, false
		if err := plan.WithDestination(m, config.Config{}, saved.Window, func(Location) error {
			t.Fatal("launched with an unavailable or incomplete owner")
			return nil
		}); err == nil {
			t.Fatal("did not reject unverified Client")
		}
	}
}

func TestClosedLaunchRejectsUnsafeRecords(t *testing.T) {
	saved := Location{Instance: "fixture", SessionID: "s", Session: "work", WindowID: "w", Window: "review"}
	records := map[string]LocationRecord{saved.Key(): {Location: saved}}
	for _, scope := range []string{"unsupported:fixture", "composite:tmux+rex"} {
		inv := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
		if _, err := PlanClosedLaunch(&inv, records, saved); err == nil {
			t.Fatalf("accepted unsupported or unqualified destination in %s", scope)
		}
	}
	for _, loc := range []Location{
		{Instance: "rex:server", SessionID: "s", Session: "", WindowID: "w", Window: "review"},
		{Instance: "rex:server", SessionID: "s", Session: "work", WindowID: "w"},
		{Instance: "rex:server", SessionID: "s", Session: "work", WindowID: "w", Window: "review\n"},
		{Instance: "peer::rex:server", SessionID: "s", Session: "work"},
		{SessionID: "s", Session: "work"},
	} {
		inv := Inventory{Scope: "rex:fixture", Complete: true, Windows: map[string]LocationRecord{}}
		if _, err := PlanClosedLaunch(&inv, map[string]LocationRecord{loc.Key(): {Location: loc}}, loc); err == nil {
			t.Fatalf("accepted invalid Location %+v", loc)
		}
	}
}
