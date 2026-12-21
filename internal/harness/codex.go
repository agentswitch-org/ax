package harness

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type codexAdapter struct{}

func (codexAdapter) Name() string   { return "codex" }
func (codexAdapter) Format() string { return "codex" }
func (codexAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch, adapter.CapResume,
		adapter.CapIdentifyPanes, adapter.CapLiveState, adapter.CapPermissionMode,
		adapter.CapExport, adapter.CapImport,
	}
}

func (codexAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "codex")
}

func (codexAdapter) NeedsOpenFDs(p mux.Pane) bool {
	return mux.IsCodexPane(p, nil)
}

func (codexAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	for i := range panes {
		p := &panes[i]
		if !mux.IsCodexPaneForConfig(*p, nil, harnesses) || p.PID <= 0 {
			continue
		}
		for _, h := range harnesses {
			if h.Format == "codex" {
				if id := live.CodexOwnedSessionFromBatch(h, p.PID, batch); id != "" {
					p.SessionID = id
					p.SessionVerified = true
					break
				}
			}
		}
	}
}

func (codexAdapter) ResumeSupported(session.Session) error { return nil }

func (codexAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if live.CodexWriterBusy(h, s.File, s.ID) {
		return mux.ErrSessionInUse
	}
	return nil
}

func (codexAdapter) ObserveState(s session.Session, pid int, start time.Time) (StateOverlay, bool) {
	if s.BypassAt.IsZero() {
		return StateOverlay{}, false
	}
	if pid == 0 || (!start.IsZero() && !s.BypassAt.Before(start)) {
		return StateOverlay{HasYolo: true, Yolo: s.Bypass}, true
	}
	return StateOverlay{}, false
}

func (codexAdapter) StripPermissionPrefix(args []string) int {
	if len(args) > 0 && args[0] == "resume" {
		if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			return 2
		}
		return 1
	}
	return 0
}

func (codexAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if v, next, ok := matchFlagValue(args, i, "-c", "--config"); ok && (strings.HasPrefix(v, "tui.status_line=") || strings.HasPrefix(v, "check_for_update_on_startup=")) {
		return next, true
	}
	if _, next, ok := matchFlagValue(args, i, "--sandbox", "-s", "--ask-for-approval", "-a"); ok {
		return next, true
	}
	switch args[i] {
	case "--dangerously-bypass-approvals-and-sandbox", "--approve-for-me", "--last":
		return i + 1, true
	}
	return i, false
}

func (codexAdapter) PreserveExtraArg([]string, int) (int, bool) { return 0, false }
