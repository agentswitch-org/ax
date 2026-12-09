package app

import (
	"os"
	"testing"

	"github.com/agentswitch-org/ax/internal/live"
)

func writeNativeLive(t *testing.T, id, cmd string) {
	t.Helper()
	if err := live.StartDirect(id, os.Getpid(), cmd); err != nil {
		t.Fatal(err)
	}
}
