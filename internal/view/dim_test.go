package view

import (
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestRowKeepsSavedSessionsReadable(t *testing.T) {
	cfg := config.Config{Columns: []string{"name", "title"}}
	db := models.DB{}
	s := session.Session{Details: session.Details{Name: "alpha", Title: "some work"}}
	const dim = "\x1b[2m"

	live := Row(cfg, db, s, RowMeta{Runtime: state.Runtime{State: state.Live}}, 0)
	if strings.HasPrefix(live, dim) {
		t.Errorf("live row was dimmed: %q", live)
	}

	nonLive := []struct {
		name string
		m    RowMeta
	}{
		{"crash", RowMeta{Runtime: state.Runtime{State: state.Crash}}},
		{"done", RowMeta{Runtime: state.Runtime{Done: true}}},
		{"inactive", RowMeta{Runtime: state.Runtime{State: ""}}},
	}
	for _, c := range nonLive {
		got := Row(cfg, db, s, c.m, 0)
		if strings.HasPrefix(got, dim) {
			t.Errorf("%s row was dimmed: %q", c.name, got)
		}

		if StripANSI(got) != StripANSI(live) {
			t.Errorf("%s row text differs from live row: %q vs %q", c.name, StripANSI(got), StripANSI(live))
		}
	}
	if got := Row(cfg, db, s, RowMeta{Archived: true}, 0); !strings.HasPrefix(got, dim) || StripANSI(got) != StripANSI(live) {
		t.Fatalf("archived row lost its distinction or content: %q", got)
	}
}
