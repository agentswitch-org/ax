//go:build !darwin

package service

import (
	"context"
	"io"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

func batchTernOMP(_ context.Context, _ mux.Multiplexer, _ *mux.Inventory, _ []ompView, probe ompViewProbe) (ompViewProbe, func()) {
	return probe, nil
}

// Tern journal observations require Darwin's foreground and writer proof.
func WatchTernOMP(context.Context, string) error { return ErrObservedOnly }

func ServeTernObserver(context.Context, []string, io.Writer) error { return ErrObservedOnly }

// Without native writer verification, retain the normal screen fallback.
func ternOMPSavedSession(context.Context, mux.Multiplexer, mux.Pane, []session.Session) (session.Session, bool, bool) {
	return session.Session{}, false, false
}

func (*Service) ternOMPHistory(context.Context, config.Config, mux.Multiplexer, mux.Pane, TurnOptions) []session.Turn {
	return nil
}
