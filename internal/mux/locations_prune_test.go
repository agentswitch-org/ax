package mux

import "testing"

func TestRememberLocationsAutoPrunesEmptyClosedAcrossMuxes(t *testing.T) {
	for _, scope := range []string{"tmux:/tmp/sock", "zellij:/tmp/z", "herdr:/tmp/h.sock", "herdr-app:/tmp/hc.sock"} {
		t.Run(scope, func(t *testing.T) {
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			used := Location{Instance: "inst", SessionID: "s1", Session: "work", WindowID: "w1", Window: "agent"}
			empty := Location{Instance: "inst", SessionID: "s1", Session: "work", WindowID: "w2", Window: "zsh"}
			legacyEmpty := Location{Instance: "inst", SessionID: "s2", Session: "old", WindowID: "w9", Window: "nvim"}

			// Seed a legacy empty closed record on disk.
			if _, err := EditLocationHistory(scope, func(records map[string]LocationRecord) bool {
				records[legacyEmpty.Key()] = LocationRecord{Location: legacyEmpty, Dirs: []string{"/tmp"}}
				return true
			}); err != nil {
				t.Fatal(err)
			}

			// Complete snapshot with both live windows (one with a Session, one empty shell).
			inv := Inventory{
				Scope:    scope,
				Complete: true,
				Windows: map[string]LocationRecord{
					used.Key():  {Location: used, Agents: []string{"sess-1"}, Latest: []string{"sess-1"}},
					empty.Key(): {Location: empty, Dirs: []string{"/tmp"}},
				},
			}
			merged, err := RememberLocations(inv)
			if err != nil {
				t.Fatal(err)
			}
			// Both live windows appear in the returned lens map, while legacyEmpty was pruned.
			if _, ok := merged[used.Key()]; !ok {
				t.Fatal("missing live Session-bearing window")
			}
			if _, ok := merged[empty.Key()]; !ok {
				t.Fatal("missing live empty window from lens view")
			}
			if _, ok := merged[legacyEmpty.Key()]; ok {
				t.Fatal("legacy empty closed window was not auto-pruned")
			}

			// Disk history must NOT persist the empty live window either.
			onDisk, err := EditLocationHistory(scope, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(onDisk) != 1 || onDisk[used.Key()].Location != used {
				t.Fatalf("unexpected persisted history while live: %+v", onDisk)
			}

			// Now close both windows: used stays in closed history, empty vanishes cleanly.
			closedInv := Inventory{Scope: scope, Complete: true, Windows: map[string]LocationRecord{}}
			merged, err = RememberLocations(closedInv)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := merged[used.Key()]; !ok {
				t.Fatal("closed window with Session history disappeared")
			}
			if _, ok := merged[empty.Key()]; ok {
				t.Fatal("closed empty window lingered in history")
			}
		})
	}
}
