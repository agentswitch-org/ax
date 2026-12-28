package harness

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func capsWith(extra ...adapter.Capability) []adapter.Capability {
	return append([]adapter.Capability{adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch, adapter.CapResume}, extra...)
}

var (
	capsWithPanesPermExport = capsWith(adapter.CapIdentifyPanes, adapter.CapPermissionMode, adapter.CapExport, adapter.CapImport)
	capsWithLiveExport      = capsWith(adapter.CapIdentifyPanes, adapter.CapLiveState, adapter.CapPermissionMode, adapter.CapExport, adapter.CapImport)
)

type baseAdapter struct {
	name, format string
	caps         []adapter.Capability
}

func (b baseAdapter) Name() string                       { return b.name }
func (b baseAdapter) Format() string                     { return b.format }
func (b baseAdapter) Capabilities() []adapter.Capability { return slices.Clone(b.caps) }
func (b baseAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), b.name)
}
func (b baseAdapter) NeedsOpenFDs(mux.Pane, []config.Harness) bool { return false }
func (b baseAdapter) ResumeSupported(session.Session) error        { return nil }

type permFilter struct {
	stripVal, stripBool []string
	keepVal, keepBool   []string
}

func (permFilter) StripPermissionPrefix([]string) int { return 0 }

func (f permFilter) StripPermissionArg(args []string, i int) (int, bool) {
	if len(f.stripVal) > 0 {
		if _, next, ok := matchFlagValue(args, i, f.stripVal...); ok {
			return next, true
		}
	}
	if slices.Contains(f.stripBool, args[i]) {
		return i + 1, true
	}
	return i, false
}

func (f permFilter) PreserveExtraArg(args []string, i int) (int, bool) {
	if len(f.keepVal) > 0 {
		if _, next, ok := matchFlagValue(args, i, f.keepVal...); ok {
			return next, true
		}
	}
	if slices.Contains(f.keepBool, args[i]) {
		return i + 1, true
	}
	return i, false
}

// genericAdapter handles user-configured declarative [[harness]] TOML profiles
// that do not require custom Go code or an external plugin process.
type genericAdapter struct{}

func (genericAdapter) Name() string                       { return "generic" }
func (genericAdapter) Format() string                     { return "" }
func (genericAdapter) Capabilities() []adapter.Capability { return capsWith() }

func builtinAdapters() []Adapter {
	return []Adapter{
		claudeAdapter{
			baseAdapter: baseAdapter{name: "claude", format: "claude", caps: capsWithPanesPermExport},
			permFilter: permFilter{
				stripVal:  []string{"--resume", "-r", "--session-id", "--permission-mode"},
				stripBool: []string{"--continue", "-c", "--dangerously-skip-permissions", "--allow-dangerously-skip-permissions"},
			},
		},
		codexAdapter{
			baseAdapter: baseAdapter{name: "codex", format: "codex", caps: capsWithLiveExport},
			permFilter: permFilter{
				stripVal:  []string{"--sandbox", "-s", "--ask-for-approval", "-a"},
				stripBool: []string{"--dangerously-bypass-approvals-and-sandbox", "--approve-for-me", "--last"},
			},
		},
		piAdapter{baseAdapter: baseAdapter{name: "pi", format: "pi", caps: capsWith(adapter.CapIdentifyPanes, adapter.CapExport, adapter.CapImport)}},
		ompAdapter{baseAdapter: baseAdapter{name: "omp", format: "omp", caps: capsWith(adapter.CapIdentifyPanes, adapter.CapExport, adapter.CapImport, adapter.CapPermissionMode)}},
		opencodeAdapter{
			baseAdapter: baseAdapter{name: "opencode", format: "opencode", caps: capsWith(adapter.CapPermissionMode, adapter.CapExport, adapter.CapImport)},
			permFilter: permFilter{
				stripVal:  []string{"--session", "-s"},
				stripBool: []string{"--continue", "-c", "--standalone", "--auto", "--auto=true", "--auto=false"},
			},
		},
		grokAdapter{
			baseAdapter: baseAdapter{name: "grok", format: "grok", caps: capsWithLiveExport},
			permFilter: permFilter{
				stripVal:  []string{"--resume", "-r", "--session-id", "-s", "--permission-mode"},
				stripBool: []string{"--continue", "-c", "--always-approve"},
				keepVal:   []string{"--sandbox"},
			},
		},
		antigravityAdapter{
			baseAdapter: baseAdapter{name: "agy", format: "antigravity", caps: capsWithPanesPermExport},
			permFilter: permFilter{
				stripVal:  []string{"--conversation", "--resume", "-r"},
				stripBool: []string{"--continue", "-c", "--dangerously-skip-permissions", "--dangerously-skip-permissions=true", "--dangerously-skip-permissions=false"},
				keepBool:  []string{"--sandbox"},
			},
		},
	}
}

// --- Claude ---

type claudeAdapter struct {
	baseAdapter
	permFilter
}

func (claudeAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	for i := range panes {
		p := &panes[i]
		if (p.Agent != "claude" && p.Cmd != "claude") || p.PID <= 0 || strings.Contains(p.Tag, "/") {
			continue
		}
		birth := live.ProcessStartedAt(p.PID)
		for _, h := range harnesses {
			if h.Format == "claude" {
				if id := live.ClaudeSession(h, p.PID, birth); id != "" {
					p.SessionID = id
					break
				}
			}
		}
	}
}

func (claudeAdapter) ResumeSupported(s session.Session) error {
	if !s.Subagent {
		return nil
	}
	if s.Parent == "" {
		return fmt.Errorf("Claude subagent %s must be resumed from its parent session; the transcript does not identify the parent", s.ID)
	}
	return fmt.Errorf("Claude subagents resume within their parent session; open %s and ask Claude to resume agent %s", s.Parent, s.ID)
}

func (claudeAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if live.ClaudeSessionOpen(h, s.ID) {
		return errors.New("Claude has this Session open; refusing to resume a duplicate")
	}
	return nil
}

// --- Codex ---

type codexAdapter struct {
	baseAdapter
	permFilter
}

func (codexAdapter) NeedsOpenFDs(p mux.Pane, harnesses []config.Harness) bool {
	return mux.IsCodexPaneForConfig(p, nil, harnesses)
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
					p.SessionID, p.SessionVerified = id, true
					break
				}
			}
		}
	}
}

func (codexAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if live.CodexWriterBusy(h, s.File, s.ID) {
		return mux.ErrSessionInUse
	}
	return nil
}

func (codexAdapter) ObserveState(s session.Session, pid int, start time.Time) (StateOverlay, bool) {
	if !s.BypassAt.IsZero() && (pid == 0 || (!start.IsZero() && !s.BypassAt.Before(start))) {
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

func (c codexAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if v, next, ok := matchFlagValue(args, i, "-c", "--config"); ok &&
		(strings.HasPrefix(v, "tui.status_line=") || strings.HasPrefix(v, "check_for_update_on_startup=")) {
		return next, true
	}
	return c.permFilter.StripPermissionArg(args, i)
}

// --- Antigravity ---

type antigravityAdapter struct {
	baseAdapter
	permFilter
}

func (antigravityAdapter) NeedsOpenFDs(p mux.Pane, _ []config.Harness) bool {
	return mux.IsAntigravityPane(p)
}

func (antigravityAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, batch map[int]live.ProcOpenFiles) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	for i := range panes {
		p := &panes[i]
		if !mux.IsAntigravityPane(*p) {
			continue
		}
		// Without a foreground PID (e.g. Zellij), retain explicit resume IDs.
		// A real agy process must never be paired by working directory alone.
		p.Agent = "agy"
		if p.PID > 0 {
			p.SessionID = live.AntigravitySessionFromBatch(harnesses, p.PID, batch)
		}
	}
}

func (antigravityAdapter) CheckAttachBusy(_ config.Harness, s session.Session) error {
	if live.AntigravityOpen(s.Database, s.ID) {
		return errors.New("Antigravity has this Session open but no pane was verified; refusing to launch a duplicate")
	}
	return nil
}

func (a antigravityAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if v, next, ok := matchFlagValue(args, i, "--mode"); ok && v == "plan" {
		return next, true
	}
	return a.permFilter.StripPermissionArg(args, i)
}

// --- Grok ---

type grokAdapter struct {
	baseAdapter
	permFilter
}

func (grokAdapter) MatchBinary(argv0 string) bool { return live.IsGrokBinary(filepath.Base(argv0)) }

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

func (grokAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	return live.CheckGrokWriter(h, s.ID)
}

func (grokAdapter) ObserveState(s session.Session, _ int, start time.Time) (StateOverlay, bool) {
	status, event, mode := session.GrokTurnSignal(s)
	var out StateOverlay
	any := false
	if !start.IsZero() && !mode.At.Before(start) {
		out.HasYolo, out.Yolo, any = true, mode.Enabled, true
	}
	if status != "" && !event.Before(start) {
		out.ClearLegacyBlock, out.HasTurn, out.TurnState, out.TurnAt = true, true, status, event
		out.PendingPermission, any = status == "blocked", true
	}
	return out, any
}

// --- OpenCode ---

type opencodeAdapter struct {
	baseAdapter
	permFilter
}

func (opencodeAdapter) CheckAttachBusy(_ config.Harness, s session.Session) error {
	if live.OpenCodeSessions()[s.ID] {
		return errors.New("OpenCode has this Session open but no Location was verified; refusing to launch a duplicate")
	}
	return nil
}

// --- Pi ---

// PiRouteAllowed excludes non-interactive invocations and arguments that
// override the conversation AX asked Pi to open.
func PiRouteAllowed(extra []string) bool {
	for i, arg := range extra {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--" {
			break
		}
		if flag == "--mode" && textMode(extra, i) {
			continue
		}
		switch flag {
		case "--no-extensions", "-ne", "--no-session", "--print", "-p", "--mode", "--session-id", "--session", "--continue", "-c", "--resume", "-r":
			return false
		}
	}
	return true
}

type piAdapter struct{ baseAdapter }

func (piAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if live.PiSessionOpen(s.ID) {
		return errors.New("Pi has this Session open; refusing to resume a duplicate")
	}
	if _, saved := h.TranscriptStore(s.File); saved {
		if id, omp := session.OMPHeader(s.File); omp || id == "" || id != s.ID {
			return errors.New("cannot verify the saved Pi Session header; refresh and check its transcript")
		}
	}
	return nil
}

func (piAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	identifyPiPanesForConfig(panes, harnesses)
}

func identifyPiPanes(panes []mux.Pane) { identifyPiPanesForConfig(panes, nil) }

func identifyPiPanesForConfig(panes []mux.Pane, harnesses []config.Harness) {
	routes := map[string]string{}
	for i := range panes {
		p := &panes[i]
		if !mux.IsPiPaneForConfig(*p, nil, harnesses) || strings.Contains(p.Tag, "/") {
			continue
		}
		launch, active := live.PiRoute(p.PID)
		if launch == "" {
			continue // No AX extension: leave existing explicit resume routes alone.
		}
		p.SessionID, p.SessionVerified = "", false
		if active == "" || (p.Tag != "" && p.Tag != launch && p.Tag != active) {
			continue
		}
		if active != launch && live.LaunchPendingOrRunning(active) {
			continue // Another AX process already owns the selected Session.
		}
		p.SessionID, p.SessionVerified, routes[active] = active, true, p.ID
	}
	if len(routes) == 0 {
		return
	}
	// Two clients may select the same conversation. A linked tmux window
	// has multiple addresses but the same pane ID; that is not a conflict.
	for _, p := range panes {
		if pane, ok := routes[p.SessionID]; ok && pane != p.ID {
			routes[p.SessionID] = ""
		}
	}
	for i, p := range panes {
		if pane, ok := routes[p.SessionID]; ok && pane == "" {
			panes[i].SessionID, panes[i].SessionVerified = "", false
		}
	}
}
