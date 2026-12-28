//go:build darwin || linux

package broker

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// A placed command may be run much later, including on mux restore. Recheck
// native writers under the live claim, without taking the caller's resume
// lock. Only veto a start here: no report identifies a client or input route.
func checkNativeStart(spec Spec, cfgCache *identityConfigCache) error {
	format := cmp.Or(spec.Format, spec.Harness)
	id := spec.ID
	var busy bool
	switch format {
	case "pi":
		busy = live.PiSessionOpen(id)
	case "omp":
		_, busy = live.OMPOwners()[id]
		// A new UUID has no saved journal. Only the native resume uses
		// the lease probe, with the store already pinned by the plan.
		if !busy && len(spec.Argv) >= 8 && spec.Argv[1] == "__ax_child" && spec.Argv[6] == "--resume" {
			return live.CheckOMPLease(id, spec.Argv[5], spec.Dir, spec.Env)
		}
	case "opencode":
		// A shared server alone is not a writer. A TUI reporting this
		// specific conversation vetoes adoption in either database mode.
		busy = live.OpenCodeSessions()[id]
	case "claude", "grok", "codex", "antigravity":
		h := identityHarness(spec, format, cfgCache)
		switch format {
		case "claude":
			busy = live.ClaudeSessionOpen(h, id)
		case "grok":
			return live.CheckGrokWriter(h, id)
		case "codex":
			busy = slices.ContainsFunc(h.Stores, func(st config.Store) bool { return live.CodexStoreWriterBusy(st, id) })
		case "antigravity":
			busy = slices.ContainsFunc(h.Stores, func(st config.Store) bool { return live.AntigravityOpen(st.DB, id) })
		}
	}
	if busy {
		return fmt.Errorf("%s already has Session %s open; refusing to start a duplicate", format, id)
	}
	return nil
}
