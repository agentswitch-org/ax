package service

import (
	"context"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// Bracket all writer checks with two independent metadata snapshots. A busy
// window must not spend the shared deadline repeatedly listing every block.
// Each writer still gets its own foreground, descriptor and birth checks.
func batchTernOMP(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, candidates []ompView, probe ompViewProbe) (ompViewProbe, func()) {
	if len(candidates) < 2 {
		return probe, nil
	}
	var panes []mux.Pane
	for _, v := range candidates {
		p := inv.LiveSessions[v.nativeID]
		if locationViewMux("", p.Location.Instance, nil) == "tern" {
			panes = append(panes, p)
		}
	}
	if len(panes) < 2 {
		return probe, nil
	}
	before := mux.TernOMPJournalReports(ctx, m, panes)
	if before == nil {
		return probe, nil
	}
	check := func(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (session.Session, bool, bool) {
		if locationViewMux("", p.Location.Instance, nil) != "tern" {
			return probe(ctx, m, p, indexed)
		}
		report := before[p.ID]
		if !report.Foreground(ctx) {
			return session.Session{}, false, false
		}
		source := journalSource{managedDir: report.ManagedDir, reported: report.Path}
		saved, ok := checkedOMPJournal(ctx, p.PID, source, indexed, nil, func() bool {
			return report.Foreground(ctx)
		})
		return saved, report.Working, ok
	}
	finish := func() {
		after := mux.TernOMPJournalReports(ctx, m, panes)
		for i := range candidates {
			v := &candidates[i]
			if v.savedID == "" {
				continue
			}
			id := inv.LiveSessions[v.nativeID].ID
			if report, ok := before[id]; ok {
				now := after[id]
				report.Working = now.Working
				if report != now {
					v.savedID = ""
				}
				v.working = now.Working
			}
		}
	}
	return check, finish
}

// ternOMPSavedSession is display evidence only. Never persist a link, route
// input, grant media access or mutate a pane on the strength of this lookup.
func ternOMPSavedSession(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (saved session.Session, working bool, ok bool) {
	return withTernOMPJournal(ctx, m, p, indexed, nil)
}

func (s *Service) ternOMPHistory(ctx context.Context, cfg config.Config, m mux.Multiplexer, p mux.Pane, opts TurnOptions) []session.Turn {
	if locationViewMux("", p.Location.Instance, nil) != "tern" {
		return nil
	}
	// Finish the store scan before starting the two-sided native proof.
	indexed := s.indexForTurns(ctx, cfg)
	var turns []session.Turn
	_, _, ok := withTernOMPJournal(ctx, m, p, indexed, func(saved session.Session) {
		turns = recentSessionTurns(cfg, saved, opts)
	})
	if !ok {
		return nil
	}
	return turns
}

func withTernOMPJournal(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session, read func(session.Session)) (session.Session, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	report, ok := mux.TernOMPJournal(ctx, m, p)
	if !ok {
		return session.Session{}, false, false
	}
	source := journalSource{managedDir: report.ManagedDir, reported: report.Path}
	saved, ok := checkedOMPJournal(ctx, p.PID, source, indexed, read, func() bool {
		current, ok := mux.TernOMPJournal(ctx, m, p)
		report.Working = current.Working // activity can change independently of identity
		return ok && current == report
	})
	return saved, ok && report.Working, ok
}
