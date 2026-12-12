package retention

import (
	"github.com/agentswitch-org/ax/internal/session"
	"slices"
)

type ArchiveFilter int

const (
	ActiveOnly ArchiveFilter = iota
	All
	ArchivedOnly
)

func FilterSessions(sessions []session.Session, f ArchiveFilter) []session.Session {
	if f == All {
		return slices.Clone(sessions)
	}
	return slices.DeleteFunc(slices.Clone(sessions), func(s session.Session) bool { return s.Archived != (f == ArchivedOnly) })
}
