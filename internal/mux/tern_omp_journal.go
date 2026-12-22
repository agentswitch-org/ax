package mux

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

// TernJournalReport is untrusted OSC metadata, not a path to open or a
// Session binding. The reader must independently verify the index, running
// executable and writable file descriptor, then recheck the native Target.
type TernJournalReport struct {
	Path, ManagedDir string
	Working          bool
	started          time.Time
}

func TernOMPJournal(ctx context.Context, m Multiplexer, p Pane) (TernJournalReport, bool) {
	if ctx.Err() != nil || p.Agent != "omp" || p.Dead || p.Shell() || p.PID <= 1 || p.SessionVerified || p.SessionID != "" || p.Tag != "" || !p.Location.IsTarget() {
		return TernJournalReport{}, false
	}
	if c, ok := m.(*compositeMux); ok {
		owner, loc, ok := unwrapCompositeLocation(p.Location)
		member, found := c.memberByName(owner)
		if !ok || owner != "tern" || !found || !strings.HasPrefix(p.ID, "tern"+compositeSep) {
			return TernJournalReport{}, false
		}
		m, p.Location, p.ID = member.backend, loc, strings.TrimPrefix(p.ID, "tern"+compositeSep)
	}
	if !strings.HasPrefix(p.Location.Instance, "tern:") {
		return TernJournalReport{}, false
	}
	var t ternMux
	switch backend := m.(type) {
	case ternMux:
		t = backend
	case *probedTern:
		var err error
		t, err = backend.resolve(p.Location.Instance)
		if err != nil {
			return TernJournalReport{}, false
		}
	default:
		return TernJournalReport{}, false
	}
	// inspect is daemon-wide. Bind its numeric pane to the live block via
	// ls and process, both using the explicit (possibly empty) window key.
	started := live.ProcessStartedAt(p.PID)
	if started.IsZero() {
		return TernJournalReport{}, false
	}
	s, err := t.snapshot()
	if err != nil {
		return TernJournalReport{}, false
	}
	loc, block, err := s.find(p.ID)
	if err != nil || loc.Key() != p.Location.Key() {
		return TernJournalReport{}, false
	}
	raw, err := t.output(ctx, "inspect")
	if err != nil {
		return TernJournalReport{}, false
	}
	var info struct {
		Panes []struct {
			Pane                uint64
			Hibernated, Working bool
			Exited              *int
			File                string `json:"omp_session_file"`
		}
	}
	if json.Unmarshal(raw, &info) != nil {
		return TernJournalReport{}, false
	}
	var report TernJournalReport
	for _, pane := range info.Panes {
		if pane.Pane != block.ID {
			continue
		}
		if report.Path != "" || pane.Hibernated || pane.Exited != nil || !filepath.IsAbs(pane.File) || filepath.Clean(pane.File) != pane.File {
			return TernJournalReport{}, false
		}
		report.Path, report.Working = pane.File, pane.Working
	}
	if report.Path == "" {
		return TernJournalReport{}, false
	}
	raw, err = t.output(ctx, "process", ternID(block.ID))
	var proc struct {
		Pane       uint64
		Group      int
		Foreground struct{ PID int }
	}
	if err != nil || json.Unmarshal(raw, &proc) != nil || proc.Pane != block.ID || proc.Group != p.PID || proc.Foreground.PID != p.PID {
		return TernJournalReport{}, false
	}
	if inst, err := t.instance(); err != nil || inst != s.instance || !started.Equal(live.ProcessStartedAt(p.PID)) || ctx.Err() != nil {
		return TernJournalReport{}, false
	}
	report.started = started
	report.ManagedDir = filepath.Join(filepath.Dir(t.socket), "omp")
	return report, true
}
