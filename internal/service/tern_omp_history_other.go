//go:build !darwin

package service

import (
	"context"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// Without native writer verification, retain the normal screen fallback.
func ternOMPSavedSession(context.Context, mux.Multiplexer, mux.Pane, []session.Session) (session.Session, bool, bool) {
	return session.Session{}, false, false
}

func (*Service) ternOMPHistory(context.Context, config.Config, mux.Multiplexer, mux.Pane, TurnOptions) []session.Turn {
	return nil
}
