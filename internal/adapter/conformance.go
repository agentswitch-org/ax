package adapter

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// CheckResult reports the outcome of running the AX adapter protocol
// conformance checks against an external adapter executable.
type CheckResult struct {
	Describe DescribeResponse
	Probe    ProbeResponse
	Checks   []string
	Warnings []string
}

// Check runs the v1 protocol conformance suite against an external adapter
// executable without mutating user state (read-only probes only).
func Check(ctx context.Context, spec Spec) (CheckResult, error) {
	if spec.Timeout <= 0 {
		spec.Timeout = 5 * time.Second
	}
	client := NewClient(spec)
	defer client.Close()

	var res CheckResult
	desc, err := client.Describe(ctx)
	if err != nil {
		return res, fmt.Errorf("adapter/describe failed: %w", err)
	}
	if desc.Name == "" {
		return res, errors.New("adapter/describe returned empty name")
	}
	if len(desc.Kinds) == 0 {
		return res, errors.New("adapter/describe returned no kinds (want harness and/or mux)")
	}
	for _, k := range desc.Kinds {
		if k != KindHarness && k != KindMux {
			return res, fmt.Errorf("adapter/describe returned unknown kind %q", k)
		}
	}
	res.Describe = desc
	res.Checks = append(res.Checks, fmt.Sprintf("describe ok: name=%s version=%s kinds=%v caps=%v", desc.Name, desc.Version, desc.Kinds, desc.Capabilities))

	probe, err := client.Probe(ctx)
	if err != nil {
		return res, fmt.Errorf("adapter/probe failed: %w", err)
	}
	res.Probe = probe
	res.Checks = append(res.Checks, fmt.Sprintf("probe ok: available=%v product=%s version=%s", probe.Available, probe.Product, probe.Version))

	// Verify unknown methods return a structured JSON-RPC error instead of crashing.
	var dummy any
	err = client.Call(ctx, "adapter/__unknown_conformance_probe__", map[string]any{}, &dummy)
	var rerr *rpcError
	if !errors.As(err, &rerr) {
		return res, fmt.Errorf("unknown method should return JSON-RPC error object, got: %v", err)
	}
	res.Checks = append(res.Checks, fmt.Sprintf("unknown method returned JSON-RPC error (%d)", rerr.Code))

	effectiveCaps := desc.Capabilities
	if len(probe.Capabilities) > 0 {
		effectiveCaps = probe.Capabilities
	}

	if slices.Contains(desc.Kinds, KindHarness) && slices.Contains(effectiveCaps, CapDiscover) {
		var list HarnessListResponse
		if err := client.Call(ctx, MethodHarnessList, HarnessListRequest{}, &list); err != nil {
			return res, fmt.Errorf("harness/list failed: %w", err)
		}
		for _, conv := range list.Conversations {
			if conv.ID == "" {
				return res, errors.New("harness/list returned a conversation with empty id")
			}
		}
		res.Checks = append(res.Checks, fmt.Sprintf("harness/list ok: %d conversations", len(list.Conversations)))
	}

	if slices.Contains(desc.Kinds, KindHarness) && slices.Contains(effectiveCaps, CapIdentifyPanes) {
		var matched IdentifyPanesResponse
		if err := client.Call(ctx, MethodHarnessIdentifyPanes, IdentifyPanesRequest{Panes: []PaneInfo{}}, &matched); err != nil {
			return res, fmt.Errorf("harness/identifyPanes failed: %w", err)
		}
		res.Checks = append(res.Checks, "harness/identifyPanes ok (empty pane batch)")
	}

	if slices.Contains(desc.Kinds, KindMux) && slices.Contains(effectiveCaps, CapInventory) {
		if !probe.Available {
			res.Warnings = append(res.Warnings, "mux adapter reported available=false; skipping mux/inventory call")
		} else {
			var inv MuxInventoryResponse
			if err := client.Call(ctx, MethodMuxInventory, map[string]any{}, &inv); err != nil {
				return res, fmt.Errorf("mux/inventory failed: %w", err)
			}
			if inv.Scope == "" {
				return res, errors.New("mux/inventory returned empty scope")
			}
			res.Checks = append(res.Checks, fmt.Sprintf("mux/inventory ok: scope=%s panes=%d", inv.Scope, len(inv.Panes)))
		}
	}

	return res, nil
}
