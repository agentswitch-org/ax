package service

import (
	"context"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func zellijOMPSavedSession(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (session.Session, bool, bool) {
	id := mux.ZellijOMPView(ctx, m, p)
	if id != "" {
		for i := range indexed {
			if indexed[i].Host == "" && indexed[i].ID == id {
				saved, ok := indexedOMPJournal(indexed, indexed[i].File)
				if ok && saved.ID == id {
					return saved, false, true
				}
				break
			}
		}
	}
	return session.Session{}, false, false
}
