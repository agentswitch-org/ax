package finder

import (
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestApplyReindexKeepsSortColumnByKey(t *testing.T) {
	sessions := []session.Session{{Details: session.Details{ID: "a", Last: time.Now().Add(-time.Hour)}}, {Details: session.Details{ID: "b", Last: time.Now()}}}
	p := &picker{View: View{Config: config.Config{Columns: []string{"harness", "status", "age", "title"}},
		Sessions: sessions}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
	}
	p.sortCol = view.ColumnIndex(p.Config, "age")
	p.sortDesc = true
	p.selCol = p.sortCol
	if p.sortCol != 2 {
		t.Fatalf("setup: age at %d, want 2", p.sortCol)
	}
	p.recompute()

	grown := config.Config{Columns: []string{"harness", "status", "yolo", "tags", "age", "title"}}
	p.applyReindex(HostUpdate{Sessions: sessions, Config: grown})

	if got := view.ColumnKey(p.Config, p.sortCol); got != "age" {
		t.Fatalf("sort column after reindex = %q (index %d), want age", got, p.sortCol)
	}
	if got := view.ColumnKey(p.Config, p.selCol); got != "age" {
		t.Fatalf("selected column after reindex = %q (index %d), want age", got, p.selCol)
	}

	shrunk := config.Config{Columns: []string{"harness", "status", "title"}}
	p.applyReindex(HostUpdate{Sessions: sessions, Config: shrunk})
	if p.sortCol != -1 || p.selCol < 0 || p.selCol >= view.NumCols(p.Config) || p.Sessions[0].ID != "b" {
		t.Fatalf("hidden recency sort lost after shrink: sorted=%d selected=%d first=%s", p.sortCol, p.selCol, p.Sessions[0].ID)
	}
}
