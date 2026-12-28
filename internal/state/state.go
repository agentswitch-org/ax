package state

import (
	"cmp"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

func hookStateDir() string { return axdir.State("hookstate") }

func readHookStateDir() string { return axdir.StatePath("hookstate") }

func WriteHook(id, s string) error {
	if err := axdir.ValidateSessionID(id); err != nil {
		return err
	}
	return axdir.WriteFileAtomic(filepath.Join(hookStateDir(), id), []byte(s), 0o600)
}

func RemoveHook(id string) {
	if axdir.ValidateSessionID(id) != nil {
		return
	}
	os.Remove(filepath.Join(readHookStateDir(), id))
}

func Blocked(id string) bool {
	value := readHook(id).value
	return value == "blocked" || value == "input"
}
func Terminal(id string) bool {
	value := readHook(id).value
	return value == doneState || value == failedState
}

type hookRecord struct {
	value    string
	modified time.Time
}

func readHook(id string) hookRecord {
	if axdir.ValidateSessionID(id) != nil {
		return hookRecord{}
	}
	path := filepath.Join(readHookStateDir(), id)
	f, err := os.Open(path)
	if err != nil {
		return hookRecord{}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return hookRecord{}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return hookRecord{}
	}
	return hookRecord{value: strings.TrimSpace(string(data)), modified: info.ModTime()}
}

func hookSnapshot(sessions []session.Session) map[string]hookRecord {
	entries, err := os.ReadDir(readHookStateDir())
	if os.IsNotExist(err) {
		return nil
	}
	exists := make(map[string]bool, len(entries))
	for _, e := range entries {
		exists[e.Name()] = true
	}
	hooks := make(map[string]hookRecord, len(entries))
	for _, s := range sessions {
		if _, seen := hooks[s.ID]; s.Host == "" && !seen && (err != nil || exists[s.ID]) {
			hooks[s.ID] = readHook(s.ID)
		}
	}
	return hooks
}

const (
	Live  = "live"
	Crash = "crash"

	Working = "working"
	Idle    = "idle"

	LifecycleLive      = "live"
	LifecycleConcluded = "concluded"
	LifecycleCrashed   = "crashed"
	LifecycleDormant   = "dormant"

	DisplayLiveWorking      = "live-working"
	DisplayLiveWaiting      = "live-waiting"
	DisplayLiveDoneResident = "live-done-resident"
	DisplayConcluded        = LifecycleConcluded
	DisplayCrashed          = LifecycleCrashed
	DisplayDormant          = LifecycleDormant
)

const doneState = "done"

const failedState = "failed"

type Runtime struct {
	ManagedRunID      string    `json:"managed_run_id,omitempty"`
	State             string    `json:"state"`
	Activity          string    `json:"activity"`
	DirExists         bool      `json:"dir_exists"`
	Yolo              bool      `json:"yolo,omitempty"`
	YoloPending       string    `json:"yolo_pending,omitempty"`
	YoloError         string    `json:"yolo_error,omitempty"`
	Waiting           string    `json:"waiting,omitempty"`
	SignalAt          time.Time `json:"-"`
	OwnerStartedAt    time.Time `json:"-"` // rejects stale signals; not conversation activity
	PendingPermission bool      `json:"-"` // outstanding native request, not a generic idle/blocked hint
	Done              bool      `json:"done,omitempty"`
	Failed            bool      `json:"failed,omitempty"`
	TerminalAt        time.Time `json:"terminal_at,omitzero"`
	StoppedAt         time.Time `json:"stopped_at,omitzero"` // reported turn stop or input wait, not inferred idleness
}

func Lifecycle(r Runtime) string {
	switch {
	case r.Done || r.Failed:
		return LifecycleConcluded
	case r.State == Live:
		return LifecycleLive
	case r.State == Crash:
		return LifecycleCrashed
	default:
		return LifecycleDormant
	}
}

func DisplayPhase(r Runtime) string {
	switch {
	case r.State == Live && (r.Done || r.Failed):
		return DisplayLiveDoneResident
	case r.State == Live && r.Activity == Working:
		return DisplayLiveWorking
	case r.State == Live:
		return DisplayLiveWaiting
	default:
		return Lifecycle(r)
	}
}

func Ephemeral(parent string) bool { return parent != "" }

func IsYolo(cmd string) bool {
	argv, ok := shell.FinalCommand(strings.TrimPrefix(cmd, "& "))
	return ok && yoloArgv(argv)
}

func yoloArgv(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	base := strings.ToLower(strings.TrimSuffix(filepath.Base(argv[0]), ".exe"))
	if base == "omp" {
		mode, _ := live.OMPApproval(argv[1:])
		return mode == "yolo"
	}
	openCode := base == "opencode"
	codex := base == "codex"
	claude := base == "claude"
	for i := 1; i < len(argv) && argv[i] != "--"; i++ {
		arg := argv[i]
		switch arg {
		case "--yolo", "--always-approve", "--dangerously-skip-permissions", "--dangerously-skip-permissions=true",
			"--dangerously-bypass-approvals-and-sandbox",
			"--sandbox=danger-full-access", "-s=danger-full-access", "--permission-mode=bypassPermissions":
			return true
		case "--auto", "--auto=true":
			if openCode {
				return true
			}
		case "--sandbox", "-s", "--permission-mode":
			if i+1 >= len(argv) || argv[i+1] == "--" {
				return false
			}
			if (arg == "--permission-mode" && argv[i+1] == "bypassPermissions") || ((arg == "--sandbox" || (arg == "-s" && !openCode)) && argv[i+1] == "danger-full-access") {
				return true
			}
			i++
		case "-c", "-p":
			if codex {
				if i+1 >= len(argv) || argv[i+1] == "--" {
					return false
				}
				i++
			} else if !claude {
				return false
			}
		case "--session-id", "--session", "--resume", "-r", "--conversation",
			"--system-prompt", "--append-system-prompt", "--system-prompt-file", "--append-system-prompt-file",
			"--model", "-m", "--effort", "--reasoning-effort", "--fallback-model",
			"--agent", "--agents", "--add-dir", "--tools",
			"--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools", "--allow", "--deny",
			"--project", "--config", "--cd", "-C", "--dir", "--cwd",
			"--profile", "--prompt", "--ask-for-approval", "-a",
			"--provider", "--local-provider", "--thinking", "--mode", "--approval-mode",
			"--extension", "--title", "--max-turns", "--output-format", "--input-format",
			"--mcp-config", "--settings", "--setting-sources", "--betas", "--json-schema",
			"--plugin-dir", "--image", "-i", "--output-last-message", "-o", "--color",
			"--port", "--hostname", "--log-level", "--workspace":
			if i+1 >= len(argv) || argv[i+1] == "--" {
				return false
			}
			i++
		case "--skip-git-repo-check", "--standalone", "--no-memory", "--no-subagents",
			"--disable-web-search", "--no-plan", "--search", "--no-alt-screen", "--no-daemon",
			"--debug", "--verbose", "-v", "--continue", "--print", "--full-auto",
			"--no-session-persistence", "--strict-mcp-config", "--ide", "--chrome", "--no-chrome",
			"--allow-dangerously-skip-permissions":
		default:
			if strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") {
				return false
			}
		}
	}
	return false
}

func ComputeAll(sessions []session.Session, locators map[string]string) map[string]Runtime {
	return ComputeWithOwners(sessions, locators, nil)
}

func ComputeWithOwners(sessions []session.Session, locators map[string]string, panePIDs map[string]int) map[string]Runtime {
	cfg, _ := config.Load()
	return ComputeWithConfig(cfg, sessions, locators, panePIDs)
}

func ComputeWithConfig(cfg config.Config, sessions []session.Session, locators map[string]string, panePIDs map[string]int) map[string]Runtime {
	harnesses := make(map[string]*config.Harness, len(cfg.Harnesses))
	for i := range cfg.Harnesses {
		h := &cfg.Harnesses[i]
		harnesses[h.Name] = h
	}
	snap := live.Snapshot()
	// A stale or conflicting registration must not light up saved history
	// beside a managed child or a writer already shown under a pane handle.
	ownerIDs := map[int]string{}
	for i := range sessions {
		s := &sessions[i]
		if s.Host != "" {
			continue
		}
		if run := s.ManagedRun; run != nil {
			ownerIDs[run.PID] = run.ID
		} else if pid := panePIDs[s.ID]; s.LivePane != "" && pid > 0 {
			ownerIDs[pid] = s.ID
		}
		if format := snap[s.ID].RouteFormat; format != "" && format != cmp.Or(s.Format, s.Harness) {
			delete(snap, s.ID) // The same UUID in another harness isn't this conversation.
		}
	}
	pendingYolo := live.PermissionRestartModes()
	permErrors := live.RecentPermissionErrors(time.Now().Add(-20 * time.Second))
	var openCode map[string]bool
	hooks := hookSnapshot(sessions)
	dirOK := map[string]bool{}
	out := make(map[string]Runtime, len(sessions))
	for _, s := range sessions {
		if s.Host != "" {
			continue
		}
		var r Runtime
		if s.Dir != "" {
			ok, seen := dirOK[s.Dir]
			if !seen {
				ok = config.DirExists(s.Dir)
				dirOK[s.Dir] = ok
			}
			r.DirExists = ok
		}
		e, beat := snap[s.ID]
		run := s.ManagedRun
		running := beat && (run == nil || e.PID == run.PID) && (ownerIDs[e.PID] == "" || ownerIDs[e.PID] == s.ID) && live.Running(e)
		h := harnesses[s.Harness]
		r.Yolo = h != nil && h.AlwaysYOLO && h.GuardedPermissions == "" || running && IsYolo(e.Cmd)
		r.YoloPending = pendingYolo[s.ID]
		if r.YoloPending == "" {
			r.YoloError = permErrors[s.ID]
		}
		pid := panePIDs[s.ID]
		if running {
			pid = e.PID
		}
		var start time.Time
		if run != nil {
			pid, start = run.PID, run.Started
			r.ManagedRunID = run.RunID
		} else if pid > 0 {
			start = live.ProcessStartedAt(pid)
		}
		format := cmp.Or(s.Format, s.Harness)
		// OMP route records contain only the binary name, never prompt text.
		if pid > 0 && (running && e.RouteFormat == "omp" || !running && (run != nil || locators[s.ID] != "")) {
			if run == nil || run.Harness != s.Harness {
				h = nil // Never infer a Node script from an unverified pane.
			}
			r.Yolo = r.Yolo || yoloArgv(live.ForegroundPermissionArgs(pid, format, h))
		}
		// Consult the registered harness adapter for harness-specific runtime
		// signals (e.g. Codex bypass records, Grok permission streams, external
		// adapter live state).
		overlay, hasOverlay := observeRuntime(cfg, s, pid, start)
		if hasOverlay && overlay.HasYolo && format == "codex" {
			r.Yolo = overlay.Yolo
		}
		hook := hooks[s.ID]
		if run == nil && s.Isolated && openCode == nil {
			openCode = live.OpenCodeSessions()
		}
		if run != nil || running || locators[s.ID] != "" || s.Isolated && openCode[s.ID] || (hasOverlay && overlay.IsLiveIsolated) {
			if hook.modified.Before(start) && (run != nil || hook.value != doneState && hook.value != failedState) {
				hook = hookRecord{}
			}
			// Use native turn events even without installed AX hooks. A model
			// change or a token-count update is not a new turn or an input wait.
			turn, at := s.TurnState, s.TurnAt
			legacyIdle := hook.value == "blocked" && (format == "claude" || format == "grok") && turn == "stop"
			if hasOverlay {
				if overlay.HasYolo && format != "codex" {
					r.Yolo = overlay.Yolo
				}
				if overlay.ClearLegacyBlock && hook.value == "blocked" {
					legacyIdle = true
				}
				// A parallel tool can keep streaming while a permission is
				// outstanding. Only its answer or a later turn end clears it.
				if overlay.HasTurn && (!overlay.TurnAt.Before(at) || overlay.TurnState == "blocked" && turn != "stop") {
					turn, at = overlay.TurnState, overlay.TurnAt
					r.PendingPermission = overlay.PendingPermission
				}
			}
			if turn != "" && !at.Before(start) && (r.PendingPermission || at.After(hook.modified) || legacyIdle || hook.value == Idle && turn == "blocked") {
				hook = hookRecord{value: turn, modified: at}
			}
			r.OwnerStartedAt, r.SignalAt = start, hook.modified
			r.State = Live
			r.Activity = activityOf(s, hook)
			if hook.value == "" && s.Last.Before(start) {
				r.Activity = Idle
			}
			switch hook.value {
			case "blocked", "input":
				r.Waiting, r.Activity = "input", Idle
			case "stop", doneState, failedState:
				r.Activity = Idle
			}
		}
		r.Done, r.Failed = hook.value == doneState, hook.value == failedState
		if r.Done || r.Failed {
			r.TerminalAt = hook.modified
		}
		if hook.value == "stop" || r.Waiting == "input" {
			r.StoppedAt = hook.modified
		}

		out[s.ID] = r
	}
	return out
}

const HookFresh = 15 * time.Minute

func activityOf(s session.Session, hook hookRecord) string {
	if cmp.Or(s.Format, s.Harness) == "codex" && s.TurnState == Working && hook.value == Working && s.Last.After(hook.modified) {
		hook.modified = s.Last
	}
	if !hook.modified.IsZero() && time.Since(hook.modified) <= HookFresh {
		if hook.value == Working {
			return Working
		}
		return Idle
	}
	// A terminal redraw is useful for Updated, but is not a working signal.
	if s.LivePane != "" {
		return Idle
	}
	if !s.Last.IsZero() {
		if recent(s.Last) {
			return Working
		}
		return Idle
	}
	if info, err := os.Stat(s.File); err == nil && recent(info.ModTime()) {
		return Working
	}
	return Idle
}

func recent(t time.Time) bool { return !t.IsZero() && time.Since(t) < live.Active }
