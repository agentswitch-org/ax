package session

import (
	"sync"

	"github.com/agentswitch-org/ax/internal/config"
)

// ExternalIndexer indexes sessions from an explicitly configured external
// harness adapter plugin ("adapter:<name>").
type ExternalIndexer func(cfg config.Config, adapterName string, h config.Harness) []Session

// ExternalTurnReader fetches recent conversation turns from an external harness
// adapter plugin for previews and transcript inspection.
type ExternalTurnReader func(cfg config.Config, adapterName, id, file string, limit int, includeTools bool) ([]Turn, bool)

var (
	extHooksMu         sync.RWMutex
	externalIndexer    ExternalIndexer
	externalTurnReader ExternalTurnReader
)

// SetExternalHooks registers the harness-layer callbacks for external plugins.
func SetExternalHooks(indexer ExternalIndexer, turns ExternalTurnReader) {
	extHooksMu.Lock()
	externalIndexer = indexer
	externalTurnReader = turns
	extHooksMu.Unlock()
}

func indexExternalHarness(cfg config.Config, adapterName string, h config.Harness) []Session {
	extHooksMu.RLock()
	fn := externalIndexer
	extHooksMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(cfg, adapterName, h)
}

func readExternalTurns(cfg config.Config, adapterName, id, file string, limit int, includeTools bool) ([]Turn, bool) {
	extHooksMu.RLock()
	fn := externalTurnReader
	extHooksMu.RUnlock()
	if fn == nil {
		return nil, false
	}
	return fn(cfg, adapterName, id, file, limit, includeTools)
}
