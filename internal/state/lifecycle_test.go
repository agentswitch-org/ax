package state

import (
	"testing"
)

func TestLifecycleClassifier(t *testing.T) {
	tests := []struct {
		name string
		rt   Runtime
		want string
	}{
		{"live", Runtime{State: Live}, LifecycleLive},
		{"done beats live", Runtime{State: Live, Done: true}, LifecycleConcluded},
		{"failed beats live", Runtime{State: Live, Failed: true}, LifecycleConcluded},
		{"done", Runtime{Done: true}, LifecycleConcluded},
		{"failed", Runtime{Failed: true}, LifecycleConcluded},
		{"crashed", Runtime{State: Crash}, LifecycleCrashed},
		{"dormant", Runtime{}, LifecycleDormant},
	}
	for _, tt := range tests {
		if got := Lifecycle(tt.rt); got != tt.want {
			t.Fatalf("%s: Lifecycle = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestDisplayPhaseClassifier(t *testing.T) {
	tests := []struct {
		name string
		rt   Runtime
		want string
	}{

		{"fresh live worker not concluded", Runtime{State: Live, Activity: Working, Done: false}, DisplayLiveWorking},
		{"live working", Runtime{State: Live, Activity: Working}, DisplayLiveWorking},
		{"live waiting", Runtime{State: Live, Activity: Idle}, DisplayLiveWaiting},
		{"live done resident", Runtime{State: Live, Done: true}, DisplayLiveDoneResident},
		{"live failed resident", Runtime{State: Live, Failed: true}, DisplayLiveDoneResident},
		{"concluded", Runtime{Done: true}, DisplayConcluded},
		{"crashed", Runtime{State: Crash}, DisplayCrashed},
		{"dormant", Runtime{}, DisplayDormant},
	}
	for _, tt := range tests {
		if got := DisplayPhase(tt.rt); got != tt.want {
			t.Fatalf("%s: DisplayPhase = %q, want %q", tt.name, got, tt.want)
		}
	}
}
