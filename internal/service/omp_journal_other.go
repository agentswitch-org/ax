//go:build !darwin && !linux

package service

import (
	"context"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// No kernel-backed writer and foreground proof on these platforms.
func classifyNativeOMP(context.Context, string, []mux.Pane) {}

func nativeOMPSavedSession(context.Context, mux.Multiplexer, mux.Pane, []session.Session) (session.Session, bool, bool) {
	return session.Session{}, false, false
}
