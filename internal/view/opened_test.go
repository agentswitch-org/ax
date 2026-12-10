package view

import (
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestLastOpenedColumn(t *testing.T) {
	cfg := config.Config{Columns: []string{"opened"}}
	if got := StripANSI(Columns(cfg, -1, -1, false)); got != "Opened     │" {
		t.Fatalf("header = %q", got)
	}
	for _, tc := range []struct {
		ago  time.Duration
		want string
	}{
		{0, "now"}, {3 * time.Minute, "3m ago"}, {2 * time.Hour, "2h ago"}, {72 * time.Hour, "3d ago"},
	} {
		s := session.Session{LastOpened: time.Now().Add(-tc.ago)}
		if got := StripANSI(Row(cfg, nil, s, RowMeta{}, 0)); got != tc.want {
			t.Fatalf("age %v = %q, want %q", tc.ago, got, tc.want)
		}
		if got := StripANSI(previewHeader(s, nil)); !strings.Contains(got, s.LastOpened.Local().Format("2006-01-02 15:04:05 MST")) {
			t.Fatalf("preview has no exact opening: %q", got)
		}
	}
	ss := []session.Session{{Details: session.Details{ID: "unknown"}}, {Details: session.Details{ID: "recent"}, LastOpened: time.Now()}}
	Sort(cfg, ss, nil, 0, true, nil)
	if ss[0].ID != "recent" || openedAge(time.Time{}) != "?" {
		t.Fatal("unknown opening confused with recent activity")
	}
}
