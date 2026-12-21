package update

import (
	"fmt"
	"os"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"golang.org/x/mod/semver"
)

const (
	checkInterval = 24 * time.Hour
	retryInterval = time.Hour
	stateFileName = "update-state.json"
)

// Status records the outcome of the last local update check or installation so
// the TUI, CLI, and Web UI can surface update notices without blocking on the
// network.
type Status struct {
	CheckedAt time.Time `json:"checked_at,omitempty"`
	Current   string    `json:"current,omitempty"`
	Latest    string    `json:"latest,omitempty"`
	Installed string    `json:"installed,omitempty"`
	State     string    `json:"state,omitempty"`
	Message   string    `json:"message,omitempty"`
	ManagedBy string    `json:"managed_by,omitempty"`
}

// NoticeInfo is a concise, read-only update banner payload for TUI and Web UI.
type NoticeInfo struct {
	Kind    string `json:"kind"` // "available" or "updated"
	Current string `json:"current"`
	Latest  string `json:"latest"`
	Message string `json:"message"`
}

func statePath() string { return axdir.StatePath(stateFileName) }

func LoadStatus() (Status, bool) {
	var s Status
	if err := axdir.ReadJSON(statePath(), &s); err != nil {
		return Status{}, false
	}
	return s, true
}

func SaveStatus(s Status) error {
	if s.CheckedAt.IsZero() {
		s.CheckedAt = time.Now().UTC()
	}
	return axdir.WriteJSON(statePath(), s)
}

func lastCheckTime() (time.Time, string, bool) {
	if s, ok := LoadStatus(); ok && !s.CheckedAt.IsZero() {
		return s.CheckedAt, s.State, true
	}
	// Honor the legacy empty stamp file if present so upgrades don't double-check.
	if fi, err := os.Stat(axdir.StatePath("update-check")); err == nil {
		return fi.ModTime(), "", true
	}
	return time.Time{}, "", false
}

// Notice returns a user-facing update notice derived purely from local state.
// Never performs network I/O and never prompts source/dev builds.
func Notice() *NoticeInfo {
	s, ok := LoadStatus()
	if !ok {
		return nil
	}
	return noticeFor(Current(), s)
}

func noticeFor(cur Info, s Status) *NoticeInfo {
	if cur.Distribution != "release" || !stable(cur.Version) {
		return nil
	}
	if stable(s.Installed) && semver.Compare(s.Installed, cur.Version) > 0 {
		return &NoticeInfo{
			Kind:    "updated",
			Current: cur.Version,
			Latest:  s.Installed,
			Message: fmt.Sprintf("Updated to %s · restart ax to use it", s.Installed),
		}
	}
	if stable(s.Latest) && semver.Compare(s.Latest, cur.Version) > 0 {
		if stable(cur.Paused) && semver.Compare(cur.Paused, s.Latest) >= 0 {
			return nil
		}
		return &NoticeInfo{
			Kind:    "available",
			Current: cur.Version,
			Latest:  s.Latest,
			Message: fmt.Sprintf("%s available · run ax update", s.Latest),
		}
	}
	return nil
}

func recordLocalResult(cur Info, r result, err error) {
	if cur.Distribution != "release" {
		return
	}
	s := Status{
		CheckedAt: time.Now().UTC(),
		Current:   cur.Version,
		Latest:    r.Latest,
		State:     r.Status,
		Message:   r.Message,
		ManagedBy: cur.ManagedBy,
	}
	if err != nil {
		s.State = "error"
		s.Message = err.Error()
		// Preserve previously known latest/installed version across transient errors.
		if prev, ok := LoadStatus(); ok {
			if s.Latest == "" {
				s.Latest = prev.Latest
			}
			s.Installed = prev.Installed
		}
	} else if r.Status == "updated" && stable(r.Current.Version) {
		s.Installed = r.Current.Version
		if s.Latest == "" {
			s.Latest = r.Current.Version
		}
	} else if r.Status == "rolled_back" || r.Status == "current" || r.Status == "ahead" {
		s.Installed = ""
	}
	_ = SaveStatus(s)
}
