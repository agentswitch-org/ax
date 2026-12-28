// Package broker connects local AX clients to a Session's private PTY owner.
package broker

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Spec is the complete prepared native launch. It crosses a pipe, never argv
// or a registry file. The ID may differ from the eventual native identity.
type Spec struct {
	ID, Harness, Format, Dir string
	LaunchKey                string       // invocation, independent of the native ID
	Origin                   ClientOrigin // filled by Start, never a credential
	Argv, Env                []string
	Cols, Rows               uint16
	Screen                   func() string `json:"-"` // supervisor only, plain visible text
}

// ViewerPicker selects a live local run without focusing a mux or resuming a
// saved Session. An empty result leaves the invoking viewer attached.
type ViewerPicker interface {
	PickViewer() (Info, error)
	ViewerOpened(id string)
}

// Info is a live observation, not authority to contact a future incarnation.
type Info struct {
	ID, LaunchID, RunID, Harness, Format, Dir string
	LaunchKey                                 string `json:"-"`
	InitialLaunch                             bool   // first start of a tracked invocation, before any native switch
	Switched                                  bool   // true once a second distinct verified native ID was observed (e.g. /new)
	NativeVerified                            bool   // true when ID is backed by verified native evidence on this observation
	PID                                       int
	SupervisorPID                             int `json:",omitempty"`
	Started                                   time.Time
	Clients                                   []int           // foreground terminal PIDs for AX discovery only
	PopupSources                              []string        // nil on supervisors without popup binding support
	Supervisor                                *SupervisorMeta `json:",omitempty"`
}

// ValidPopupSource checks an opaque host scope and per-connection nonce.
// It identifies a physical SSH viewer, not a credential or a client-history ID.
func ValidPopupSource(s string) bool {
	return len(s) == 64 && strings.Trim(s, "0123456789abcdef") == ""
}

// ErrStaged means input may already have reached the PTY. Do not retry it.
var ErrStaged = errors.New("input may already be staged; check the Session before retrying")

// ErrDeliveryUnknown means the supervisor did not confirm whether it acted.
// Unlike ErrStaged, even Enter or an interrupt might have been delivered.
var ErrDeliveryUnknown = errors.New("supervisor did not confirm delivery; check the Session before sending again")

// ErrNotReady means a guarded send, interrupt, or upgrade stop was refused
// before touching the PTY or signaling the harness.
var ErrNotReady = errors.New("Session PTY is not ready for guarded input")

// ErrStopNotExited means a guarded stop sent SIGTERM but the supervised
// harness did not exit cleanly within the shutdown window.
var ErrStopNotExited = errors.New("supervised harness did not exit cleanly")

// ErrStopUnknown means the supervisor did not confirm whether a guarded stop
// took effect. Do not launch a replacement before verifying live state.
var ErrStopUnknown = fmt.Errorf("supervisor did not confirm stop outcome: %w", ErrDeliveryUnknown)

// ErrInvalidInput reports a malformed payload rejected before any PTY write.
var ErrInvalidInput = errors.New("invalid input")

// ReadyStatus reports live PTY readiness and input accounting for one pinned
// supervisor run. Idle runtime activity alone does not prove PTY readiness.
type ReadyStatus struct {
	Info             Info
	RawMode          bool
	ForegroundOK     bool
	BracketedPaste   bool
	HasOutput        bool
	UnsubmittedDraft bool
	LastInputAt      time.Time
	InputSeq         uint64
	FeedPhase        string
}

// PTYReady reports whether the supervised TUI has initialized raw, no-echo
// input with bracketed paste on its own foreground PTY and emitted output.
func (r ReadyStatus) PTYReady() bool {
	return r.RawMode && r.ForegroundOK && r.BracketedPaste && r.HasOutput
}
