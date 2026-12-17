package mux

import (
	"sync"

	"github.com/agentswitch-org/ax/internal/config"
)

// PaneIdentifier enriches raw Layer-2 mux panes with harness/session ownership
// (for example via open file descriptors, active registries, or extension routes).
// Registered by the harness layer so mux drivers remain strictly harness-blind.
type PaneIdentifier func(panes []Pane, harnesses []config.Harness)

var (
	paneIdentifierMu sync.RWMutex
	paneIdentifier   PaneIdentifier
)

// SetPaneIdentifier registers the harness-layer pane identification hook used
// when finalizing mux inventories.
func SetPaneIdentifier(fn PaneIdentifier) {
	paneIdentifierMu.Lock()
	paneIdentifier = fn
	paneIdentifierMu.Unlock()
}

func hasPaneIdentifier() bool {
	paneIdentifierMu.RLock()
	fn := paneIdentifier
	paneIdentifierMu.RUnlock()
	return fn != nil
}

// IdentifyPanes invokes the registered harness-layer pane identifier if set.
func IdentifyPanes(panes []Pane, harnesses []config.Harness) {
	if len(panes) == 0 {
		return
	}
	paneIdentifierMu.RLock()
	fn := paneIdentifier
	paneIdentifierMu.RUnlock()
	if fn != nil {
		fn(panes, harnesses)
	}
}
