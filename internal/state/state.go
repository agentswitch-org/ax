package state

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

func hookStateDir() string { return axdir.State("hookstate") }

func readHookStateDir() string { return axdir.StatePath("hookstate") }

func WriteHook(id, s string) error {
	return axdir.WriteFileAtomic(filepath.Join(hookStateDir(), id), []byte(s), 0o600)
}

func RemoveHook(id string) { os.Remove(filepath.Join(readHookStateDir(), id)) }

func Blocked(id string) bool { return readHook(id).value == "blocked" }
func Terminal(id string) bool {
	value := readHook(id).value
	return value == doneState || value == failedState
}

type hookRecord struct {
	value    string
	modified time.Time
}

func readHook(id string) hookRecord {
	path := filepath.Join(readHookStateDir(), id)
	data, err := os.ReadFile(path)
	if err != nil {
		return hookRecord{}
	}
	record := hookRecord{value: strings.TrimSpace(string(data))}
	if info, err := os.Stat(path); err == nil {
		record.modified = info.ModTime()
	}
	return record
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
	State      string    `json:"state"`
	Activity   string    `json:"activity"`
	DirExists  bool      `json:"dir_exists"`
	Yolo       bool      `json:"yolo,omitempty"`
	Waiting    string    `json:"waiting,omitempty"`
	Done       bool      `json:"done,omitempty"`
	Failed     bool      `json:"failed,omitempty"`
	TerminalAt time.Time `json:"terminal_at,omitempty,omitzero"`
	StoppedAt  time.Time `json:"stopped_at,omitempty,omitzero"` // reported turn stop or input wait, not inferred idleness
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

var yoloFlags = []string{"--dangerously-", "--yolo", "--full-auto", "danger-full-access", "bypassPermissions"}

func IsYolo(cmd string) bool {
	cmd = stripQuoted(cmd)
	for _, f := range yoloFlags {
		if strings.Contains(cmd, f) {
			return true
		}
	}
	return false
}

func stripQuoted(s string) string {
	s = strings.ReplaceAll(s, `'\''`, "\x00")
	var b strings.Builder
	in := false
	for _, r := range s {
		if r == '\'' {
			in = !in
			continue
		}
		if !in {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func ComputeAll(sessions []session.Session, locators map[string]string) map[string]Runtime {
	snap := live.Snapshot()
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
		running := beat && live.Running(e)
		hook := hooks[s.ID]
		if running || locators[s.ID] != "" {
			r.State = Live
			r.Activity = activityOf(s, hook)
			if hook.value == "blocked" {
				r.Waiting = "input"
			}
		}
		r.Yolo = running && IsYolo(e.Cmd)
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
	if !hook.modified.IsZero() && time.Since(hook.modified) <= HookFresh {
		if hook.value == Working {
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
