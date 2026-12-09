package finder

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/keys"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

func TestToggleColExpand(t *testing.T) {
	long := session.Session{Details: session.Details{ID: "a", Dir: "/very/long/path/that/never/fits/in/thirty/cells/of/width/at/all"}}
	p := &picker{View: View{Config: config.Config{Columns: []string{"harness", "dir", "title"}},
		Sessions: []session.Session{long, {Details: session.Details{ID: "b", Dir: "/tmp"}}}}, collapsed: map[string]bool{},
		marks:  map[string]bool{},
		visual: -1,
		km:     keys.Build[[]string](nil),
	}
	p.selCol = view.ColumnIndex(p.Config, "dir")
	p.recompute()

	p.toggleColExpand()
	w := p.Config.ColWidths["dir"]
	if w <= 30 {
		t.Fatalf("expanded dir width = %d, want > default 30", w)
	}

	p.applyReindex(HostUpdate{Sessions: p.Sessions, Config: config.Config{Columns: []string{"harness", "dir", "title"}}})
	if got := p.Config.ColWidths["dir"]; got != w {
		t.Fatalf("expanded width after reindex = %d, want %d", got, w)
	}

	p.selCol = view.ColumnIndex(p.Config, "dir")
	p.toggleColExpand()
	if got, ok := p.Config.ColWidths["dir"]; ok && got != 0 {
		t.Fatalf("width override after un-snap = %d, want none", got)
	}
}
