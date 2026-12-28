package state

import (
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

// RuntimeOverlay holds harness-adapter-supplied live state overrides (such as
// bypass mode, active turn state, or pending permission prompts).
type RuntimeOverlay struct {
	HasYolo           bool
	Yolo              bool
	HasTurn           bool
	TurnState         string
	TurnAt            time.Time
	PendingPermission bool
	ClearLegacyBlock  bool
	IsLiveIsolated    bool
}

// RuntimeObserver inspects harness-specific live signals for a Session.
type RuntimeObserver func(cfg config.Config, s session.Session, pid int, start time.Time) (RuntimeOverlay, bool)

var (
	runtimeObserverMu sync.RWMutex
	runtimeObserver   RuntimeObserver
)

// SetRuntimeObserver registers the harness-layer runtime state observer.
func SetRuntimeObserver(fn RuntimeObserver) {
	runtimeObserverMu.Lock()
	runtimeObserver = fn
	runtimeObserverMu.Unlock()
}

func observeRuntime(cfg config.Config, s session.Session, pid int, start time.Time) (RuntimeOverlay, bool) {
	runtimeObserverMu.RLock()
	fn := runtimeObserver
	runtimeObserverMu.RUnlock()
	if fn == nil {
		return RuntimeOverlay{}, false
	}
	return fn(cfg, s, pid, start)
}
