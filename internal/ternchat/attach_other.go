//go:build !darwin && !linux

package ternchat

import (
	"context"
	"os"

	"github.com/agentswitch-org/ax/internal/broker"
)

type signalAction uint8

const (
	sigNone signalAction = iota
	sigResize
	sigContinue
	sigDetachClear
	sigDetachKeep
)

func classifySignal(sig os.Signal) signalAction {
	if sig == os.Interrupt {
		return sigDetachClear
	}
	return sigNone
}

func readLiveAgentFeed(_, _ string) *FeedEvent { return nil }

// Attach falls back directly to broker.Attach on platforms without Unix
// managed-session TTY supervision.
func Attach(ctx context.Context, id, runID string, pick broker.ViewerPicker) error {
	return broker.Attach(ctx, id, runID, pick)
}
