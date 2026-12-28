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
	Panes []ternJournalPane
}

type ternJournalPane struct {
	Pane                uint64
	Hibernated, Working bool
	Exited              *int
	File                string `json:"omp_session_file"`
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
	window           ternMux
	instance         string
	block            uint64
	pid              int
}

func TernOMPJournal(ctx context.Context, m Multiplexer, p Pane) (TernJournalReport, bool) {
	report := TernOMPJournalReports(ctx, m, []Pane{p})[p.ID]
	return report, report.Foreground(ctx)
}

// TernOMPJournalReports takes one daemon inspection and one ls per window.
// The result is for one side of a single observation only. It is not proof
// without per-block Foreground checks and a second, independent snapshot.
func TernOMPJournalReports(ctx context.Context, m Multiplexer, panes []Pane) map[string]TernJournalReport {
	if ctx.Err() != nil {
		return nil
	}
	composite, wrapped := m.(*compositeMux)
	if wrapped {
		member, ok := composite.memberByName("tern")
		if !ok {
			return nil
		}
		m = member.backend
	}
	birth := make(map[string]time.Time, len(panes))
	for _, p := range panes {
		if _, duplicate := birth[p.ID]; duplicate || p.Agent != "omp" || p.Dead || p.Shell() || p.PID <= 1 || p.SessionVerified || p.SessionID != "" || p.Tag != "" || !p.Location.IsTarget() {
			birth[p.ID] = time.Time{}
			continue
		}
		birth[p.ID] = live.ProcessStartedAt(p.PID)
	}
	var windows []ternMux
	var raw []byte
	var err error
	switch backend := m.(type) {
	case ternMux:
		windows = []ternMux{backend}
		raw, err = backend.output(ctx, "inspect")
	case *probedTern:
		windows, raw, err = backend.inspect(ctx)
	default:
		return nil
	}
	reports := make(map[string]TernJournalReport, len(panes))
	var info ternJournalInspection
	if err != nil || json.Unmarshal(raw, &info) != nil {
		return reports
	}
	byBlock := make(map[uint64]ternJournalPane, len(info.Panes))
	for _, pane := range info.Panes {
		if _, duplicate := byBlock[pane.Pane]; duplicate || pane.Hibernated || pane.Exited != nil ||
			!filepath.IsAbs(pane.File) || filepath.Clean(pane.File) != pane.File {
			byBlock[pane.Pane] = ternJournalPane{}
			continue
		}
		byBlock[pane.Pane] = pane
	}
	type windowSnapshot struct {
		t ternMux
		s *ternSnapshot
	}
	snapshots := make(map[string]windowSnapshot)
	for _, p := range panes {
		if ctx.Err() != nil {
			return nil
		}
		id := p.ID
		started := birth[id]
		if started.IsZero() {
			continue
		}
		if wrapped {
			owner, loc, ok := unwrapCompositeLocation(p.Location)
			if !ok || owner != "tern" || !strings.HasPrefix(p.ID, "tern"+compositeSep) {
				continue
			}
			p.Location, p.ID = loc, strings.TrimPrefix(p.ID, "tern"+compositeSep)
		}
		instance := p.Location.Instance
		if !strings.HasPrefix(instance, "tern:") {
			continue
		}
		w, found := snapshots[instance]
		if !found {
			if t, err := resolveTernWindow(windows, instance); err == nil {
				w.t = t
				w.s, _ = t.snapshotContext(ctx)
			}
			snapshots[instance] = w
		}
		if w.s == nil || w.s.instance != instance {
			continue
		}
		loc, block, err := w.s.find(p.ID)
		pane := byBlock[block.ID]
		if err != nil || loc.Key() != p.Location.Key() || pane.File == "" {
			continue
		}
		if !started.Equal(live.ProcessStartedAt(p.PID)) {
			continue
		}
		reports[id] = TernJournalReport{
			Path: pane.File, Working: pane.Working, ManagedDir: filepath.Join(filepath.Dir(w.t.socket), "omp"),
			started: started, window: w.t, instance: instance, block: block.ID, pid: p.PID,
		}
	}
	return reports
}

// Foreground never shares a process result between panes or across a read.
func (r TernJournalReport) Foreground(ctx context.Context) bool {
	if r.started.IsZero() || ctx.Err() != nil {
		return false
	}
	raw, err := r.window.output(ctx, "process", ternID(r.block))
	var proc struct {
		Pane       uint64
		Group      int
		Foreground struct{ PID int }
	}
	if err != nil || json.Unmarshal(raw, &proc) != nil || proc.Pane != r.block || proc.Group != r.pid || proc.Foreground.PID != r.pid {
		return false
	}
	inst, err := r.window.instance()
	return err == nil && inst == r.instance && r.started.Equal(live.ProcessStartedAt(r.pid)) && ctx.Err() == nil
}
