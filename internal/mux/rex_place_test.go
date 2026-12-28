package mux

import "testing"

func TestRexPlacementClientSelection(t *testing.T) {
	const first = "client:01234567-89ab-cdef-0123-456789abcde1"
	const second = "client:01234567-89ab-cdef-0123-456789abcde2"
	app := rexPlaceClient{ID: first, State: "connected", Sessions: []string{"origin", "other"}}
	app.Info.Kind, app.Info.Label = "app", "desk"
	peer := app
	peer.ID = second
	apps := []rexPlaceClient{app, peer}
	for _, tc := range []struct{ owner, explicit, want string }{
		{"", "", ""}, {second, "", second}, {"", first, first}, {"", "desk", ""},
		{"client:missing", "", ""}, {"", "client:missing", ""}, {first, second, second},
	} {
		got, err := rexSelectClient(apps, "origin", tc.owner, tc.explicit)
		if got != tc.want || (err != nil) != (tc.want == "") {
			t.Fatalf("owner=%q explicit=%q: got %q, %v", tc.owner, tc.explicit, got, err)
		}
	}
	peer.State = "lost"
	if _, err := rexSelectClient([]rexPlaceClient{app, peer}, "origin", "", second); err == nil {
		t.Fatal("redirected a disconnected picker to another app")
	}
	peer.State = "connected"
	peer.Sessions = []string{"other"}
	peer.Info.Label = first
	if got, err := rexSelectClient([]rexPlaceClient{peer, app}, "origin", "", ""); err != nil || got != first {
		t.Fatalf("did not select the source app: %q, %v", got, err)
	}
	if _, err := rexSelectClient([]rexPlaceClient{peer}, "other", "", first); err == nil {
		t.Fatal("followed a stale client ID to a label")
	}
}

func TestRexPlacementIdentity(t *testing.T) {
	r := rexMux{generation: "rex:current"}
	parent := Location{Instance: r.generation, SessionID: "session:01234567-89ab-cdef-0123-456789abcde1", Session: "work"}
	win := parent
	win.WindowID, win.Window = "window:01234567-89ab-cdef-0123-456789abcde2", "review"
	inv := Inventory{Scope: "rex:history", Windows: map[string]LocationRecord{}}
	inv.add(parent, "")
	inv.add(win, "")
	resolved, err := r.placeDestination(inv, Location{Session: "work"}, "review", false)
	if err != nil || resolved != win {
		t.Fatalf("named path: %+v %v", resolved, err)
	}
	if got, err := r.placeDestination(inv, parent, "", false); err != nil || got != parent {
		t.Fatalf("parent-only launch reused a child: %+v %v", got, err)
	}
	stale := win
	stale.Instance = inv.Scope
	if _, err := r.placeDestination(inv, stale, "review", false); err == nil {
		t.Fatal("accepted history scope as a server generation")
	}
	other := win
	other.WindowID = "window:01234567-89ab-cdef-0123-456789abcde3"
	inv.add(other, "")
	if _, err := r.placeDestination(inv, parent, "review", false); err == nil {
		t.Fatal("guessed between same-named windows")
	}
	delete(inv.Windows, win.Key())
	if _, err := r.placeDestination(inv, win, "review", false); err == nil {
		t.Fatal("followed a closed window to a replacement with the same name")
	}
}
