package service

import (
	"context"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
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
	writer, ok := ompJournalWriter(ctx, p.PID, report)
	if !ok {
		return session.Session{}, false, false
	}
	saved, ok := indexedOMPJournal(index(), report.Path)
	if !ok || ctx.Err() != nil {
		return session.Session{}, false, false
	}
	// Only open the trusted index entry. Pin its inode through both readers:
	// a rename or symlink swap must not redirect the header or transcript.
	f, err := os.OpenFile(saved.File, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return session.Session{}, false, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !writer.matches(info) {
		return session.Session{}, false, false
	}
	pinned := saved
	pinned.File = "/dev/fd/" + strconv.Itoa(int(f.Fd()))
	if id, title := session.OMPHeader(pinned.File); !title || id != saved.ID {
		return session.Session{}, false, false
	}
	if read != nil {
		// Darwin duplicates the fd with its current offset.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return session.Session{}, false, false
		}
		read(pinned)
	}
	if now, ok := ompJournalWriter(ctx, p.PID, report); !ok || writer != now {
		return session.Session{}, false, false
	}
	current, ok := mux.TernOMPJournal(ctx, m, p)
	report.Working = current.Working // activity can change independently of identity
	if !ok || current != report {
		return session.Session{}, false, false
	}
	if now, err := os.Lstat(saved.File); err != nil || !os.SameFile(info, now) {
		return session.Session{}, false, false
	}
	for id, owner := range live.OMPOwners() {
		if id == saved.ID || owner.PID == p.PID {
			return session.Session{}, false, false
		}
	}
	return saved, current.Working, true
}
