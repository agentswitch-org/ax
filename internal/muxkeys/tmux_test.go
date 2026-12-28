package muxkeys

import "testing"

func TestRefreshSessionIDValidation(t *testing.T) {
	t.Setenv("TMUX", t.TempDir()+"/default,12345,0")

	if id, ok, err := refreshSessionID([]string{"$12"}); err != nil || !ok || id != "$12" {
		t.Fatalf("explicit valid session: got (%q, %v, %v), want ($12, true, nil)", id, ok, err)
	}
	if id, ok, err := refreshSessionID([]string{""}); err != nil || ok || id != "" {
		t.Fatalf("empty hook session should retire cleanly: got (%q, %v, %v)", id, ok, err)
	}
	if id, ok, err := refreshSessionID([]string{"#{session_id}"}); err != nil || !ok || id != "$0" {
		t.Fatalf("unexpanded literal should validate TMUX env session: got (%q, %v, %v)", id, ok, err)
	}
	if id, ok, err := refreshSessionID(nil); err != nil || !ok || id != "$0" {
		t.Fatalf("no arg should validate TMUX env session: got (%q, %v, %v)", id, ok, err)
	}
	for _, bad := range [][]string{{"%4"}, {"bogus"}, {"$"}, {"$0", "$1"}} {
		if _, _, err := refreshSessionID(bad); err == nil {
			t.Errorf("refreshSessionID(%q) succeeded, want error", bad)
		}
	}

	t.Setenv("TMUX", "invalid")
	if id, ok, err := refreshSessionID(nil); err != nil || ok || id != "" {
		t.Fatalf("invalid TMUX without explicit arg should retire without guessing: got (%q, %v, %v)", id, ok, err)
	}
}
