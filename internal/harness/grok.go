package harness

import (
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

type grokAdapter struct{}

func (grokAdapter) Name() string   { return "grok" }
func (grokAdapter) Format() string { return "grok" }
func (grokAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch, adapter.CapResume,
		adapter.CapIdentifyPanes, adapter.CapLiveState, adapter.CapPermissionMode,
		adapter.CapExport, adapter.CapImport,
	}
}

func (grokAdapter) MatchBinary(argv0 string) bool {
	return live.IsGrokBinary(filepath.Base(argv0))
}

func (grokAdapter) NeedsOpenFDs(mux.Pane) bool { return false }

func (grokAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	if !slices.ContainsFunc(panes, func(p mux.Pane) bool { return p.Agent == "grok" }) {
		return
	}
	owners := live.ReadGrokOwners(harnesses)
	for i, p := range panes {
		if p.Agent == "grok" {
			panes[i].SessionID = owners.SessionFor(p.PID, live.ProcessStartedAt(p.PID).UnixMicro())
		}
	}
}

func (grokAdapter) ResumeSupported(session.Session) error { return nil }

func (grokAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if live.ReadGrokOwners([]config.Harness{h}).Running(s.ID) {
		return errors.New("Grok has this Session open but no unique pane was verified; refusing to launch a duplicate")
	}
	return nil
}

func (grokAdapter) ObserveState(s session.Session, _ int, start time.Time) (StateOverlay, bool) {
	status, event, mode := session.GrokTurnSignal(s)
	var out StateOverlay
	any := false
	if !start.IsZero() && !mode.At.Before(start) {
		out.HasYolo = true
		out.Yolo = mode.Enabled
		any = true
	}
	if status != "" && !event.Before(start) {
		out.ClearLegacyBlock = true
		out.HasTurn = true
		out.TurnState = status
		out.TurnAt = event
		out.PendingPermission = status == "blocked"
		any = true
	}
	return out, any
}

func (grokAdapter) StripPermissionPrefix([]string) int { return 0 }

func (grokAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if _, next, ok := matchFlagValue(args, i, "--resume", "-r", "--session-id", "-s", "--permission-mode"); ok {
		return next, true
	}
	switch args[i] {
	case "--continue", "-c", "--always-approve":
		return i + 1, true
	}
	return i, false
}

func (grokAdapter) PreserveExtraArg(args []string, i int) (int, bool) {
	if _, next, ok := matchFlagValue(args, i, "--sandbox"); ok {
		return next, true
	}
	return i, false
}
