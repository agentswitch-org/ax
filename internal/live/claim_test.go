package live

import (
	"errors"
	"testing"
	"time"
)

func TestClaimPermissionRestartMode(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	if got := PermissionRestartMode("sess-1"); got != "" {
		t.Fatalf("unexpected initial mode: %q", got)
	}
	release, err := ClaimPermissionRestartMode("sess-1", "on")
	if err != nil {
		t.Fatal(err)
	}
	if !PermissionRestartPending("sess-1") {
		t.Fatal("expected pending restart while claimed")
	}
	if got := PermissionRestartMode("sess-1"); got != "on" {
		t.Fatalf("PermissionRestartMode = %q, want %q", got, "on")
	}
	modes := PermissionRestartModes()
	if modes["sess-1"] != "on" {
		t.Fatalf("PermissionRestartModes = %v, want on", modes)
	}
	if _, err := ClaimPermissionRestartMode("sess-1", "off"); err == nil {
		t.Fatal("expected second claim to fail while locked")
	}
	release()
	if PermissionRestartPending("sess-1") {
		t.Fatal("expected pending cleared after release")
	}
	if got := PermissionRestartMode("sess-1"); got != "" {
		t.Fatalf("mode after release = %q, want empty", got)
	}
	if modes := PermissionRestartModes(); len(modes) != 0 {
		t.Fatalf("modes after release = %v, want empty", modes)
	}
}

func TestRecentPermissionErrors(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	start := time.Now()
	WritePermissionError("sess-2", errors.New("pane disappeared"))
	errs := RecentPermissionErrors(start.Add(-time.Second))
	if errs["sess-2"] != "pane disappeared" {
		t.Fatalf("RecentPermissionErrors = %v, want pane disappeared", errs)
	}
	ClearPermissionError("sess-2")
	if errs := RecentPermissionErrors(start.Add(-time.Second)); len(errs) != 0 {
		t.Fatalf("expected errors cleared, got %v", errs)
	}
}
