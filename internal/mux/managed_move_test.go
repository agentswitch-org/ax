package mux

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestManagedMoveDestination(t *testing.T) {
	run := broker.Info{ID: "chat", RunID: "current", Harness: "fixture", Clients: []int{21, 22, 23}}
	tmuxTarget := Location{Instance: "tmux::server", SessionID: "$1", Session: "ax-review", WindowID: "@1", Window: "desk"}
	ternTarget := Location{Instance: "tern::one", SessionID: "1", Session: "review", WindowID: "2", Window: "work"}
	rexTarget := Location{Instance: "rex::server", SessionID: "session:11111111-0000-4000-8000-000000000001", Session: "Basin", WindowID: "window:11111111-0000-4000-8000-000000000002", Window: "Dock"}
	inv := Inventory{Scope: "composite:tmux+tern+rex", Complete: true, Windows: map[string]LocationRecord{},
		memberScopes: map[string]string{"tmux": "tmux:server", "tern": "tern:one", "rex": "rex:server"}, memberComplete: map[string]bool{"tmux": true, "tern": true, "rex": true}}
	for i, loc := range []Location{tmuxTarget, ternTarget, rexTarget} {
		inv.Windows[loc.Key()] = LocationRecord{Location: loc}
		inv.Panes = append(inv.Panes, Pane{Location: loc, ID: loc.WindowID, Locator: loc.WindowID, PID: run.Clients[i], Agent: run.Harness, Managed: true, SessionVerified: true, SessionID: run.ID})
	}
	resolve := func(name string, dst Location) (Location, error) {
		return inv.managedDestination(&run, "composite", "", name, dst)
	}
	for name, want := range map[string]Location{"tmux::ax-review": tmuxTarget, "tern::review": ternTarget, "rex::Basin": rexTarget, rexTarget.WindowID: rexTarget, rexTarget.SessionID: rexTarget} {
		if got, err := resolve(name, Location{}); err != nil || got != want {
			t.Fatalf("%q = %+v, %v", name, got, err)
		}
	}
	if _, err := resolve("review", Location{}); err == nil || !strings.Contains(err.Error(), "ambiguous attached Location") || !strings.Contains(err.Error(), "--location-json") {
		t.Fatalf("ambiguous selector: %v", err)
	}
	for _, name := range []string{"$999", "@888", "session:missing", "window:missing", "tern::missing", "tmux::review", "new"} {
		if _, err := resolve(name, Location{}); err == nil || !strings.Contains(err.Error(), "no matching attached Location") {
			t.Fatalf("accepted stale selector %q: %v", name, err)
		}
	}
	for _, bad := range []Location{{Session: "review"}, {Instance: "tern::old", SessionID: "1", WindowID: "2"}, {Instance: ternTarget.Instance, SessionID: "1", Window: "work"}, {Instance: ternTarget.Instance, SessionID: "1", WindowID: "9"}} {
		if _, err := resolve("", bad); err == nil {
			t.Fatalf("accepted missing or incomplete address: %+v", bad)
		}
	}
	inv.memberComplete["tern"] = false
	if _, err := resolve("", ternTarget); err == nil {
		t.Fatal("accepted partial destination inventory")
	}
	if got, err := resolve("", tmuxTarget); err != nil || got != tmuxTarget {
		t.Fatalf("unrelated incomplete inventory blocked exact Target: %+v, %v", got, err)
	}
	inv.memberComplete["tern"] = true
	inv.Panes[1].SessionID = "another"
	if got, err := resolve("review", Location{}); err != nil || got != tmuxTarget {
		t.Fatalf("tmux prefix or unrelated attachment: %+v, %v", got, err)
	}
	m := newCompositeMembers(nil)
	pane := inv.Panes[0]
	for _, managed := range []bool{false, true} {
		pane.Managed = managed
		if _, err := MoveDestination(m, config.Config{}, &inv, pane, "tern::review"); err == nil {
			t.Fatal("allowed cross-mux native placement")
		}
	}
}

func TestManagedMoveVerifiesOnlyDestination(t *testing.T) {
	run := broker.Info{ID: "task", Harness: "fixture", RunID: "current", Clients: []int{42, 43}}
	child := Location{Instance: "server", SessionID: "s", Session: "work", WindowID: "w"}
	viewer := Pane{Location: child, ID: "viewer", Locator: "rex:viewer", PID: 42, Agent: run.Harness, Managed: true, SessionVerified: true, SessionID: run.ID}
	second := viewer
	second.ID, second.PID = "other", 43
	inv := Inventory{Scope: "rex:server", Complete: true, Windows: map[string]LocationRecord{child.Key(): {Location: child}}, Panes: []Pane{viewer, second, {ID: "editor", Location: child}}}
	if got, err := inv.managedDestination(&run, "rex", "", "work", Location{}); err != nil || got != child {
		t.Fatalf("multiple attachments on one Target: %+v, %v", got, err)
	}
	inv.Panes = inv.Panes[:1]
	for _, change := range []func(*Pane){
		func(p *Pane) { p.SessionVerified = false }, func(p *Pane) { p.Managed = false }, func(p *Pane) { p.Dead = true },
		func(p *Pane) { p.Agent = "other" }, func(p *Pane) { p.SessionID = "other" }, func(p *Pane) { p.PID = 44 },
	} {
		inv.Panes[0] = viewer
		change(&inv.Panes[0])
		if _, err := inv.managedDestination(&run, "rex", "", "", child); err == nil {
			t.Fatalf("accepted stale attachment: %+v", inv.Panes[0])
		}
	}
	inv.Panes[0] = viewer
	delete(inv.Windows, child.Key())
	if _, err := inv.managedDestination(&run, "rex", "", "", child); err == nil {
		t.Fatal("accepted a vanished Target")
	}
}
