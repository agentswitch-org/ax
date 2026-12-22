package service

import (
	"context"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// ternOMPSavedSession is display evidence only. Never persist a link, route
// input, grant media access or mutate a pane on the strength of this lookup.
func ternOMPSavedSession(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (saved session.Session, working bool, ok bool) {
	return withTernOMPJournal(ctx, m, p, func() []session.Session { return indexed }, nil)
}

func (s *Service) ternOMPHistory(ctx context.Context, cfg config.Config, m mux.Multiplexer, p mux.Pane, limit int, tools bool) []session.Turn {
	var turns []session.Turn
	_, _, ok := withTernOMPJournal(ctx, m, p, func() []session.Session { return s.indexFn(cfg) }, func(saved session.Session) {
		turns = recentSessionTurns(saved, limit, tools)
	})
	if !ok {
		return nil
	}
	return turns
}

func withTernOMPJournal(ctx context.Context, m mux.Multiplexer, p mux.Pane, index func() []session.Session, read func(session.Session)) (session.Session, bool, bool) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	report, ok := mux.TernOMPJournal(ctx, m, p)
	if !ok {
		return session.Session{}, false, false
	}
	source := journalSource{managedDir: report.ManagedDir, reported: report.Path}
	saved, ok := checkedOMPJournal(ctx, p.PID, source, index, read, func() bool {
		current, ok := mux.TernOMPJournal(ctx, m, p)
		report.Working = current.Working // activity can change independently of identity
		return ok && current == report
	})
	return saved, ok && report.Working, ok
}
