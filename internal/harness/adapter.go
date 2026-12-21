package harness

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// StateOverlay carries harness-specific runtime state signals (such as Grok's
// native permission stream or Codex's recorded bypass mode) into state.Compute.
type StateOverlay struct {
	HasYolo           bool
	Yolo              bool
	HasTurn           bool
	TurnState         string
	TurnAt            time.Time
	PendingPermission bool
	ClearLegacyBlock  bool
	IsLiveIsolated    bool
}

// Adapter defines a self-contained vertical harness integration. Every
// built-in harness (claude, codex, pi, omp, opencode, grok, antigravity) and every
// external JSON-RPC harness plugin implements this contract.
type Adapter interface {
	Name() string
	Format() string
	Capabilities() []adapter.Capability
}

// BinaryMatcher identifies whether a process argv[0] belongs to this harness.
type BinaryMatcher interface {
	MatchBinary(argv0 string) bool
}

// PaneMatcher enriches raw Layer-2 mux panes with live Session identity.
type PaneMatcher interface {
	NeedsOpenFDs(p mux.Pane) bool
	IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles)
}

// AttachGuard validates whether a stopped or unlocated Session can safely
// resume/attach locally (for example refusing duplicate opens on held locks).
type AttachGuard interface {
	ResumeSupported(s session.Session) error
	CheckAttachBusy(h config.Harness, s session.Session) error
}

// RuntimeObserver supplies harness-specific live turn, permission, and YOLO
// state without leaking harness conditionals into internal/state.
type RuntimeObserver interface {
	ObserveState(s session.Session, pid int, start time.Time) (StateOverlay, bool)
}

// PermissionArgFilter defines which CLI flags are stripped or preserved when
// toggling YOLO mode via a safe relaunch.
type PermissionArgFilter interface {
	StripPermissionPrefix(args []string) int
	StripPermissionArg(args []string, i int) (next int, matched bool)
	PreserveExtraArg(args []string, i int) (next int, matched bool)
}

var (
	regMu    sync.RWMutex
	regOrder []string
	byFormat = map[string]Adapter{}
	byName   = map[string]Adapter{}
)

// Register adds or replaces a harness adapter in the global registry.
func Register(a Adapter) {
	if a == nil || a.Name() == "" {
		return
	}
	regMu.Lock()
	defer regMu.Unlock()
	if _, exists := byName[a.Name()]; !exists {
		regOrder = append(regOrder, a.Name())
	}
	byName[a.Name()] = a
	if f := a.Format(); f != "" {
		byFormat[f] = a
	}
}

// Lookup resolves a harness adapter by format or name, falling back to generic.
func Lookup(formatOrName string) Adapter {
	regMu.RLock()
	defer regMu.RUnlock()
	if a, ok := byFormat[formatOrName]; ok {
		return a
	}
	if a, ok := byName[formatOrName]; ok {
		return a
	}
	return genericAdapter{}
}

// ForHarness returns the adapter registered for a config.Harness.
func ForHarness(h config.Harness) Adapter {
	if h.Format != "" {
		if a := lookupExact(h.Format); a != nil {
			return a
		}
	}
	if h.Name != "" {
		if a := lookupExact(h.Name); a != nil {
			return a
		}
	}
	return genericAdapter{}
}

func lookupExact(key string) Adapter {
	regMu.RLock()
	defer regMu.RUnlock()
	if a, ok := byFormat[key]; ok {
		return a
	}
	return byName[key]
}

// Builtins returns all registered adapters in registration order.
func Builtins() []Adapter {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]Adapter, 0, len(regOrder))
	for _, name := range regOrder {
		out = append(out, byName[name])
	}
	return out
}

func init() {
	Register(claudeAdapter{})
	Register(codexAdapter{})
	Register(piAdapter{})
	Register(ompAdapter{})
	Register(opencodeAdapter{})
	Register(grokAdapter{})
	Register(antigravityAdapter{})
	mux.SetPaneIdentifier(IdentifyPanes)
}

// IdentifyPanes resolves live session ownership across all registered built-in
// and enabled external harness adapters using a single batched FD snapshot.
func IdentifyPanes(panes []mux.Pane, harnesses []config.Harness) {
	if len(panes) == 0 {
		return
	}
	adapters := Builtins()
	var fdPIDs []int
	for i := range panes {
		p := panes[i]
		if p.PID <= 0 {
			continue
		}
		for _, a := range adapters {
			if pm, ok := a.(PaneMatcher); ok && pm.NeedsOpenFDs(p) {
				fdPIDs = append(fdPIDs, p.PID)
				break
			}
		}
	}
	batch := live.BatchOpenFiles(fdPIDs)
	for _, a := range adapters {
		if pm, ok := a.(PaneMatcher); ok {
			prevIDs := make([]string, len(panes))
			for i := range panes {
				prevIDs[i] = panes[i].SessionID
			}
			pm.IdentifyPanes(panes, harnesses, batch)
			// These matchers verify the newly reported identity themselves.
			// Other ID changes invalidate any earlier verification.
			if a.Format() != "codex" && a.Format() != "pi" && a.Format() != "omp" {
				for i := range panes {
					if panes[i].SessionID != prevIDs[i] {
						panes[i].SessionVerified = false
					}
				}
			}
		}
	}
	identifyExternalPanes(panes, harnesses)
}

// MatchBinary checks whether argv0 belongs to harness h.
func MatchBinary(argv0 string, h config.Harness) bool {
	base := filepath.Base(argv0)
	trimmed := strings.TrimSuffix(base, ".exe")
	if len(h.ResumeArgv) > 0 {
		want := strings.TrimSuffix(filepath.Base(h.ResumeArgv[0]), ".exe")
		if strings.EqualFold(trimmed, want) {
			return true
		}
	}
	if bm, ok := ForHarness(h).(BinaryMatcher); ok {
		return bm.MatchBinary(argv0)
	}
	return strings.EqualFold(trimmed, h.Name)
}

// ResumeSupported checks whether harness h supports resuming session s directly.
func ResumeSupported(h config.Harness, s session.Session) error {
	if g, ok := ForHarness(h).(AttachGuard); ok {
		return g.ResumeSupported(s)
	}
	return nil
}

// CheckAttachBusy checks whether harness h already owns an active unlocated
// writer for session s (preventing duplicate concurrent resumes).
func CheckAttachBusy(h config.Harness, s session.Session) error {
	if g, ok := ForHarness(h).(AttachGuard); ok {
		return g.CheckAttachBusy(h, s)
	}
	return nil
}

// ObserveState queries the harness adapter for live runtime signals.
func ObserveState(s session.Session, pid int, start time.Time) (StateOverlay, bool) {
	format := cmp.Or(s.Format, s.Harness)
	if obs, ok := Lookup(format).(RuntimeObserver); ok {
		return obs.ObserveState(s, pid, start)
	}
	return observeExternalState(s, pid, start)
}

// FilterPermissionArgs strips identity and previous permission-mode flags while
// preserving safe interactive flags across a permission toggle relaunch.
func FilterPermissionArgs(format string, args, skipWords, guardedWords []string) ([]string, bool) {
	var filter PermissionArgFilter
	if pf, ok := Lookup(format).(PermissionArgFilter); ok {
		filter = pf
	}
	var preserved []string
	i := 0
	if filter != nil {
		i = filter.StripPermissionPrefix(args)
	}
	for i < len(args) {
		if matchExactSequence(args, i, skipWords) {
			i += len(skipWords)
			continue
		}
		if matchExactSequence(args, i, guardedWords) {
			i += len(guardedWords)
			continue
		}
		if filter != nil {
			if next, ok := filter.StripPermissionArg(args, i); ok {
				i = next
				continue
			}
		}
		if _, next, ok := matchFlagValue(args, i,
			"--model", "-m",
			"--effort", "--reasoning-effort",
			"--agent", "--add-dir", "--tools",
			"--allowedTools", "--allowed-tools", "--allow",
			"--project",
		); ok {
			preserved = append(preserved, args[i:next]...)
			i = next
			continue
		}
		if filter != nil {
			if next, ok := filter.PreserveExtraArg(args, i); ok {
				preserved = append(preserved, args[i:next]...)
				i = next
				continue
			}
		}
		switch args[i] {
		case "--no-memory", "--no-subagents", "--disable-web-search", "--no-plan",
			"--search", "--no-alt-screen", "--no-daemon", "--worktree",
			"--debug", "--verbose":
			preserved = append(preserved, args[i])
			i++
			continue
		}
		return nil, false
	}
	return preserved, true
}

func matchFlagValue(args []string, i int, names ...string) (val string, next int, matched bool) {
	a := args[i]
	for _, name := range names {
		if a == name {
			if i+1 < len(args) {
				return args[i+1], i + 2, true
			}
			return "", i, false
		}
		if v, ok := strings.CutPrefix(a, name+"="); ok {
			return v, i + 1, true
		}
	}
	return "", i, false
}

func matchExactSequence(args []string, i int, seq []string) bool {
	if len(seq) == 0 || i+len(seq) > len(args) {
		return false
	}
	return slices.Equal(args[i:i+len(seq)], seq)
}
