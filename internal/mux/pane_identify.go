package mux

import (
	"sync"

	"github.com/agentswitch-org/ax/internal/config"
)

// PaneIdentifier enriches raw Layer-2 mux panes with harness/session ownership
// (for example via open file descriptors, active registries, or extension routes).
// Registered by the harness layer so mux drivers remain strictly harness-blind.
type PaneIdentifier func(panes []Pane, harnesses []config.Harness)

// ConfigPaneIdentifier enriches raw Layer-2 mux panes using an explicit Config
// so external harness adapters resolve without reading process-global state.
type ConfigPaneIdentifier func(panes []Pane, cfg config.Config)

var (
	paneIdentifierMu       sync.RWMutex
	paneIdentifier         PaneIdentifier
	configPaneIdentifier   ConfigPaneIdentifier
	externalPaneIdentifier ConfigPaneIdentifier
)

// SetPaneIdentifier registers the harness-layer pane identification hook used
// when finalizing mux inventories.
func SetPaneIdentifier(fn PaneIdentifier) {
	paneIdentifierMu.Lock()
	paneIdentifier = fn
	paneIdentifierMu.Unlock()
}

// SetConfigPaneIdentifier registers config-scoped full and external-only pane
// identification hooks.
func SetConfigPaneIdentifier(full, external ConfigPaneIdentifier) {
	paneIdentifierMu.Lock()
	configPaneIdentifier = full
	externalPaneIdentifier = external
	paneIdentifierMu.Unlock()
}

func hasPaneIdentifier() bool {
	paneIdentifierMu.RLock()
	fn := paneIdentifier
	cfgFn := configPaneIdentifier
	paneIdentifierMu.RUnlock()
	return fn != nil || cfgFn != nil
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

// IdentifyPanesForConfig invokes the config-scoped harness-layer pane
// identifier when registered, falling back to IdentifyPanes otherwise.
func IdentifyPanesForConfig(panes []Pane, cfg config.Config) {
	if len(panes) == 0 {
		return
	}
	paneIdentifierMu.RLock()
	fn := configPaneIdentifier
	fallback := paneIdentifier
	paneIdentifierMu.RUnlock()
	if fn != nil {
		fn(panes, cfg)
		return
	}
	if fallback != nil {
		fallback(panes, cfg.Harnesses)
	}
}

func identifyExternalPanesForConfig(panes []Pane, cfg config.Config) {
	if len(panes) == 0 {
		return
	}
	paneIdentifierMu.RLock()
	fn := externalPaneIdentifier
	paneIdentifierMu.RUnlock()
	if fn != nil {
		fn(panes, cfg)
	}
}
