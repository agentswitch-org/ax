package broker

import (
	"os"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestClientHistoryIndexRefresh(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var idx ClientHistoryIndex
	idx.Refresh()
	if _, err := os.Stat(axdir.StatePath("clients")); !os.IsNotExist(err) {
		t.Fatalf("empty refresh created client state: %v", err)
	}
	write := func(harness, id, location string) {
		t.Helper()
		origin := ClientOrigin{Kind: "tty", ID: "client", Location: location}
		r := ClientRegistry{ClientCount: 1, ConnectedCount: 1, UnknownConnections: 1,
			Clients: []ClientRecord{{ClientOrigin: origin, Connected: true}}, LastVisit: &ClientEvent{ClientOrigin: origin, Type: "visit"}}
		if err := axdir.WriteJSON(registryPath(harness, id), &r); err != nil {
			t.Fatal(err)
		}
	}
	write("pi", "same", "pane:1")
	idx.Refresh()
	write("omp", "same", "pane:2")
	// The new file already exists, but this inventory pass has no entry for
	// it. A per-row filesystem fallback would find it and mix generations.
	if idx.Lookup("omp", "same") != nil || idx.Lookup("pi", "SAME") != nil || idx.Lookup("pi", "host/same") != nil {
		t.Fatal("unindexed or non-local Session resolved")
	}
	first := idx.Lookup("pi", "same")
	if first == nil || len(first.Clients) != 1 || first.Clients[0].Location != "pane:1" || first.Clients[0].Connected || first.ConnectedCount != 0 || first.UnknownConnections != 0 {
		t.Fatalf("persisted hints claimed a live connection or lost a Location: %+v", first)
	}
	idx.Refresh()
	other := idx.Lookup("omp", "same")
	if other == nil || other.LastVisit == nil || other.LastVisit.Location != "pane:2" || idx.Lookup("pi", "same") != first {
		t.Fatalf("unrelated update invalidated cached history or crossed harnesses: %+v", other)
	}
	write("pi", "same", "pane:3")
	idx.Refresh()
	updated := idx.Lookup("pi", "same")
	if updated == nil || updated.LastVisit.Location != "pane:3" || first.LastVisit.Location != "pane:1" || idx.Lookup("omp", "same") != other {
		t.Fatalf("atomic update lost or previous snapshot mutated: %+v", updated)
	}
	if err := os.Remove(registryPath("pi", "same")); err != nil {
		t.Fatal(err)
	}
	idx.Refresh()
	if idx.Lookup("pi", "same") != nil || idx.Lookup("omp", "same") != other {
		t.Fatal("removal left stale hints or evicted an unrelated history")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	idx.Refresh()
	if idx.Lookup("omp", "same") != nil {
		t.Fatal("history crossed state roots")
	}
}

func TestClientHistoryIndexSkipsUnreadableHistory(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	path := registryPath("pi", "session")
	if err := axdir.WriteFileExclusive(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	var idx ClientHistoryIndex
	idx.Refresh()
	if idx.Lookup("pi", "session") != nil {
		t.Fatal("malformed client data returned hints")
	}
	if err := axdir.WriteJSON(path, &ClientRegistry{LastInteraction: &ClientEvent{Type: "send", RunID: "previous"}}); err != nil {
		t.Fatal(err)
	}
	idx.Refresh()
	if r := idx.Lookup("pi", "session"); r == nil || r.LastInteraction == nil || r.LastInteraction.RunID != "previous" {
		t.Fatalf("repair not discovered: %+v", r)
	}
}
