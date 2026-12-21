package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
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

	if slices.Contains(desc.Kinds, KindHarness) && slices.Contains(effectiveCaps, CapExport) && slices.Contains(effectiveCaps, CapImport) {
		tmpDir, err := os.MkdirTemp("", "ax-adapter-backup-check-*")
		if err != nil {
			return res, fmt.Errorf("create temp dir for backup conformance: %w", err)
		}
		defer os.RemoveAll(tmpDir)

		now := time.Now().UTC().Truncate(time.Second)
		fixture := HarnessImportRequest{
			ID:        "ax-conformance-backup-1",
			Dir:       tmpDir,
			Title:     "AX backup conformance fixture",
			Model:     "conformance-model",
			Created:   now,
			Last:      now,
			ConfigDir: tmpDir,
			Messages: []BackupMessage{
				{
					Role:  "user",
					Time:  now,
					Parts: []BackupPart{{Kind: "text", Text: "Run backup conformance check."}},
				},
				{
					Role:  "assistant",
					Model: "conformance-model",
					Time:  now.Add(time.Second),
					Parts: []BackupPart{
						{Kind: "text", Text: "Checking tool round-trip."},
						{Kind: "call", ID: "call_conf_1", Name: "read_file", Arguments: json.RawMessage(`{"path":"README.md"}`)},
					},
				},
				{
					Role:   "tool",
					CallID: "call_conf_1",
					Tool:   "read_file",
					Time:   now.Add(2 * time.Second),
					Parts:  []BackupPart{{Kind: "text", Text: "ok: README contents"}},
				},
				{
					Role:  "assistant",
					Model: "conformance-model",
					Time:  now.Add(3 * time.Second),
					Parts: []BackupPart{{Kind: "text", Text: "Backup conformance passed."}},
				},
			},
		}
		var imp HarnessImportResponse
		if err := client.Call(ctx, MethodHarnessImport, fixture, &imp); err != nil {
			return res, fmt.Errorf("harness/import conformance failed: %w", err)
		}
		if strings.TrimSpace(imp.ID) == "" {
			return res, errors.New("harness/import returned empty id")
		}
		if imp.Messages == 0 {
			return res, errors.New("harness/import returned zero messages")
		}
		var exp HarnessExportResponse
		if err := client.Call(ctx, MethodHarnessExport, HarnessExportRequest{
			ID:            imp.ID,
			File:          imp.Path,
			Database:      imp.Database,
			ConfigDir:     tmpDir,
			IncludeNative: true,
		}, &exp); err != nil {
			return res, fmt.Errorf("harness/export conformance failed: %w", err)
		}
		if len(exp.Messages) < 2 {
			return res, fmt.Errorf("harness/export returned too few messages (%d) after import", len(exp.Messages))
		}
		var sawUser, sawAssistant bool
		for _, m := range exp.Messages {
			for _, p := range m.Parts {
				if m.Role == "user" && strings.Contains(p.Text, "Run backup conformance check.") {
					sawUser = true
				}
				if m.Role == "assistant" && strings.Contains(p.Text, "Backup conformance passed.") {
					sawAssistant = true
				}
			}
		}
		if !sawUser || !sawAssistant {
			return res, fmt.Errorf("harness/export did not preserve imported user/assistant messages (user=%v assistant=%v)", sawUser, sawAssistant)
		}
		res.Checks = append(res.Checks, fmt.Sprintf("harness/import+export round-trip ok: id=%s messages=%d", imp.ID, len(exp.Messages)))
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
