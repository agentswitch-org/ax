package mux

import (
	"sync/atomic"
	"testing"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

type stubConfigInspector struct {
	inv           Inventory
	cfgCalls      atomic.Int64
	nativeCalls   atomic.Int64
	fallbackCalls atomic.Int64
}

func (s *stubConfigInspector) Inventory() (Inventory, error) {
	s.fallbackCalls.Add(1)
	return s.inv, nil
}

func (s *stubConfigInspector) nativeInventory() (Inventory, error) {
	s.nativeCalls.Add(1)
	return s.inv, nil
}

func (s *stubConfigInspector) nativeInventoryWithConfig(cfg config.Config) (Inventory, error) {
	s.cfgCalls.Add(1)
	inv := s.inv
	inv.harnesses = cfg.Harnesses
	return inv, nil
}

type stubPlainInspector struct {
	inv   Inventory
	calls atomic.Int64
}

func (s *stubPlainInspector) Inventory() (Inventory, error) {
	s.calls.Add(1)
	return s.inv, nil
}

func TestInventoryWithUsesConfigAndSharedBrokerRuns(t *testing.T) {
	loc := Location{Instance: "1:1", SessionID: "$1", WindowID: "@1"}
	ci := &stubConfigInspector{
		inv: Inventory{
			Scope:   "tmux:stub",
			Windows: map[string]LocationRecord{loc.Key(): {Location: loc}},
			Panes:   []Pane{{ID: "%1", Location: loc, Cmd: "zsh", PID: 42}},
		},
	}
	var runCalls atomic.Int64
	cfg := config.Default()
	inv, err := InventoryWith(ci, cfg, func() []broker.Info {
		runCalls.Add(1)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if ci.cfgCalls.Load() != 1 || ci.nativeCalls.Load() != 0 || ci.fallbackCalls.Load() != 0 {
		t.Fatalf("unexpected inspector dispatch: cfg=%d native=%d fallback=%d", ci.cfgCalls.Load(), ci.nativeCalls.Load(), ci.fallbackCalls.Load())
	}
	if broker.Available() && runCalls.Load() != 1 {
		t.Fatalf("shared broker runs calls = %d, want 1", runCalls.Load())
	}
	if len(inv.Harnesses()) != len(cfg.Harnesses) {
		t.Fatalf("Inventory.Harnesses len = %d, want %d", len(inv.Harnesses()), len(cfg.Harnesses))
	}

	// Plain Inspector mocks (e.g. test doubles) still take Inventory().
	plain := &stubPlainInspector{inv: ci.inv}
	if _, err := InventoryWith(plain, cfg, nil); err != nil || plain.calls.Load() != 1 {
		t.Fatalf("plain Inspector fallback: calls=%d err=%v", plain.calls.Load(), err)
	}
}
