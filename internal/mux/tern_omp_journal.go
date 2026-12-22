package mux

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

type ternJournalQuery struct {
	ctx  context.Context
	file string
}

type ternJournalInspection struct {
	Panes []struct {
		Pane                uint64
		Hibernated, Working bool
		Exited              *int
		File                string `json:"omp_session_file"`
	}
}

// TernOMPReadInventory narrows foreground probes for display only. A native
// handle includes the PID, so try all reporting blocks; a saved journal can
// also filter by exact path. Keep other backends for competing UUID claims.
// Neither this partial inventory nor OSC metadata proves ownership.
func TernOMPReadInventory(ctx context.Context, m Multiplexer, file string) *Inventory {
	if c, ok := m.(*compositeMux); ok {
		member, found := c.memberByName("tern")
		if !found || !member.backend.Active() {
			return nil
		}
	}
	q := ternJournalQuery{ctx, file}
	inv, err := q.inventory(m)
	if err != nil {
		return nil
	}
	return &inv
}

func (q *ternJournalQuery) inventory(m Multiplexer) (Inventory, error) {
	var windows []ternMux
	var raw []byte
	var err error
	switch t := m.(type) {
	case *compositeMux:
		return t.inventory(q)
	case ternMux:
		raw, err = t.output(q.ctx, "inspect")
	case *probedTern:
		windows, raw, err = t.inspect(q.ctx)
	default:
		return Inventory{}, errors.New("not a Tern backend")
	}
	if err != nil {
		return Inventory{}, err
	}
	var info ternJournalInspection
	if json.Unmarshal(raw, &info) != nil || info.Panes == nil {
		return Inventory{}, errors.New("invalid Tern pane inspection")
	}
	blocks := make(map[uint64]bool)
	for _, p := range info.Panes {
		if !p.Hibernated && p.Exited == nil && filepath.IsAbs(p.File) && (q.file == "" || p.File == q.file) {
			blocks[p.Pane] = true
		}
	}
	if len(blocks) == 0 {
		return Inventory{}, nil
	}
	if direct, ok := m.(ternMux); ok {
		return direct.inventory(q.ctx, blocks)
	}
	return ternWindowsInventory(q.ctx, windows, blocks)
}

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
	// inspect is daemon-wide. Resolve the window and journal from the same
	// response, then bind its block via window-specific ls and process.
	started := live.ProcessStartedAt(p.PID)
	if started.IsZero() {
		return TernJournalReport{}, false
	}
	var t ternMux
	var raw []byte
	switch backend := m.(type) {
	case ternMux:
		t = backend
	case *probedTern:
		windows, inspection, err := backend.inspect(ctx)
		if err != nil {
			return TernJournalReport{}, false
		}
		t, err = resolveTernWindow(windows, p.Location.Instance)
		if err != nil {
			return TernJournalReport{}, false
		}
		raw = inspection
	default:
		return TernJournalReport{}, false
	}
	s, err := t.snapshotContext(ctx)
	if err != nil {
		return TernJournalReport{}, false
	}
	loc, block, err := s.find(p.ID)
	if err != nil || loc.Key() != p.Location.Key() {
		return TernJournalReport{}, false
	}
	if raw == nil {
		raw, err = t.output(ctx, "inspect")
		if err != nil {
			return TernJournalReport{}, false
		}
	}
	var info ternJournalInspection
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
