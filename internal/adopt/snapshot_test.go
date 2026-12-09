package adopt

import (
	"testing"

	"github.com/agentswitch-org/ax/internal/mux"
)

type snapshotMux struct {
	mux.Multiplexer
	reads int
}

func (m *snapshotMux) Active() bool { return true }

func (m *snapshotMux) Panes() []mux.Pane {
	m.reads++
	return []mux.Pane{{ID: "%1", SessionID: "chat", Tag: "chat", Locator: "work:0.1"}}
}

func TestLocatorsUsesOnePaneSnapshot(t *testing.T) {
	m := &snapshotMux{}
	got := Locators(m, nil, nil)
	if m.reads != 1 || got["chat"] != "work:0.1" {
		t.Fatalf("pane discovery: reads=%d locators=%v", m.reads, got)
	}
}
