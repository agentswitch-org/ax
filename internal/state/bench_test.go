package state

import (
	"fmt"
	"testing"

	"github.com/agentswitch-org/ax/internal/session"
)

func BenchmarkComputeAll(b *testing.B) {
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	dir := b.TempDir()
	sessions := make([]session.Session, 2000)
	for i := range sessions {
		sessions[i] = session.Session{Details: session.Details{ID: fmt.Sprintf("session-%04d", i), Dir: dir}}
		if i%20 == 0 {
			if err := WriteHook(sessions[i].ID, "done"); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.ResetTimer()
	for b.Loop() {
		ComputeAll(sessions, nil)
	}
}
