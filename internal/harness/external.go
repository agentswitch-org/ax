package harness

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

var (
	extAdaptersMu   sync.RWMutex
	extAdaptersSet  bool
	extAdaptersList []config.Adapter
)

// SetConfiguredAdapters caches the active config's adapter definitions so hot
// paths (pane identification, runtime observation, preview turns) avoid
// re-reading config.toml from disk on every invocation.
func SetConfiguredAdapters(adapters []config.Adapter) {
	extAdaptersMu.Lock()
	extAdaptersSet = true
	extAdaptersList = slices.Clone(adapters)
	extAdaptersMu.Unlock()
}

// ClearConfiguredAdapters resets the cached adapter list (for tests).
func ClearConfiguredAdapters() {
	extAdaptersMu.Lock()
	extAdaptersSet = false
	extAdaptersList = nil
	extAdaptersMu.Unlock()
}

func lookupExternalAdapter(kind, name string) (config.Adapter, bool) {
	extAdaptersMu.RLock()
	set := extAdaptersSet
	list := extAdaptersList
	extAdaptersMu.RUnlock()
	if set {
		for _, a := range list {
			if a.IsEnabled() && a.Kind == kind && a.Name == name {
				return a, true
			}
		}
		return config.Adapter{}, false
	}
	cfg, err := config.Load()
	if err != nil {
		return config.Adapter{}, false
	}
	return cfg.AdapterByName(kind, name)
}

func enabledExternalAdapters(kind string) []config.Adapter {
	extAdaptersMu.RLock()
	set := extAdaptersSet
	list := extAdaptersList
	extAdaptersMu.RUnlock()
	if set {
		var out []config.Adapter
		for _, a := range list {
			if a.IsEnabled() && a.Kind == kind {
				out = append(out, a)
			}
		}
		return out
	}
	cfg, err := config.Load()
	if err != nil {
		return nil
	}
	return cfg.EnabledAdapters(kind)
}

func init() {
	session.SetExternalHooks(indexExternalHarness, readExternalTurns)
	state.SetRuntimeObserver(func(s session.Session, pid int, start time.Time) (state.RuntimeOverlay, bool) {
		ov, ok := ObserveState(s, pid, start)
		if !ok {
			return state.RuntimeOverlay{}, false
		}
		return state.RuntimeOverlay{
			HasYolo:           ov.HasYolo,
			Yolo:              ov.Yolo,
			HasTurn:           ov.HasTurn,
			TurnState:         ov.TurnState,
			TurnAt:            ov.TurnAt,
			PendingPermission: ov.PendingPermission,
			ClearLegacyBlock:  ov.ClearLegacyBlock,
			IsLiveIsolated:    ov.IsLiveIsolated,
		}, true
	})
}

func clientForAdapter(a config.Adapter) *adapter.Client {
	timeout := time.Duration(a.TimeoutMS) * time.Millisecond
	return adapter.GetClient(adapter.Spec{
		Name:    a.Name,
		Exec:    a.Exec,
		Env:     a.Env,
		Timeout: timeout,
	})
}

func indexExternalHarness(cfg config.Config, adapterName string, h config.Harness) []session.Session {
	if len(cfg.Adapters) > 0 {
		SetConfiguredAdapters(cfg.Adapters)
	}
	a, ok := cfg.AdapterByName(adapter.KindHarness, adapterName)
	if !ok {
		return nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		axlog.Printf("harness adapter %q describe: %v", a.Name, err)
		return nil
	}
	if !hasCap(desc.Capabilities, adapter.CapDiscover) {
		return nil
	}
	var resp adapter.HarnessListResponse
	if err := client.Call(ctx, adapter.MethodHarnessList, adapter.HarnessListRequest{}, &resp); err != nil {
		axlog.Printf("harness adapter %q list: %v", a.Name, err)
		return nil
	}
	out := make([]session.Session, 0, len(resp.Conversations))
	for _, c := range resp.Conversations {
		out = append(out, session.Session{
			Details: session.Details{
				ID:          c.ID,
				Harness:     h.Name,
				Store:       c.Store,
				Name:        c.Name,
				Title:       c.Title,
				Dir:         c.Dir,
				Model:       c.Model,
				Parent:      c.Parent,
				Subagent:    c.Subagent,
				Last:        c.Last,
				InTok:       c.InTok,
				OutTok:      c.OutTok,
				CacheReadT:  c.CacheReadTok,
				CacheWriteT: c.CacheWriteTok,
				CtxTok:      c.CtxTok,
				CtxWindow:   c.CtxWindow,
				Cost:        c.Cost,
				HasCost:     c.HasCost,
			},
			Format:       h.Format,
			Effort:       c.Effort,
			File:         c.File,
			Database:     c.Database,
			Created:      c.Created,
			TranscriptAt: c.TranscriptAt,
			TurnState:    c.TurnState,
			TurnAt:       c.TurnAt,
			Bypass:       c.Bypass,
			BypassAt:     c.BypassAt,
		})
	}
	return out
}

func readExternalTurns(adapterName, id, file string, limit int, includeTools bool) ([]session.Turn, bool) {
	a, ok := lookupExternalAdapter(adapter.KindHarness, adapterName)
	if !ok {
		return nil, true
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil || !hasCap(desc.Capabilities, adapter.CapTurns) {
		return nil, true
	}
	var resp adapter.HarnessTurnsResponse
	if err := client.Call(ctx, adapter.MethodHarnessTurns, adapter.HarnessTurnsRequest{
		ID: id, File: file, Limit: limit, Tools: includeTools,
	}, &resp); err != nil {
		axlog.Printf("harness adapter %q turns: %v", a.Name, err)
		return nil, true
	}
	out := make([]session.Turn, len(resp.Turns))
	for i, t := range resp.Turns {
		out[i] = session.Turn{Role: t.Role, Text: t.Text, Time: t.Time}
	}
	return out, true
}

func identifyExternalPanes(panes []mux.Pane, harnesses []config.Harness) {
	hasExternal := false
	for _, h := range harnesses {
		if strings.HasPrefix(h.Format, "adapter:") {
			hasExternal = true
			break
		}
	}
	if !hasExternal {
		return
	}
	ext := enabledExternalAdapters(adapter.KindHarness)
	if len(ext) == 0 {
		return
	}
	reqPanes := make([]adapter.PaneInfo, len(panes))
	byID := make(map[string]int, len(panes))
	for i, p := range panes {
		reqPanes[i] = adapter.PaneInfo{
			ID: p.ID, PID: p.PID, Cmd: p.Cmd, Agent: p.Agent,
			Cwd: p.Cwd, Start: p.Start, Tag: p.Tag,
		}
		byID[p.ID] = i
	}
	ctx := context.Background()
	for _, a := range ext {
		client := clientForAdapter(a)
		desc, err := client.Describe(ctx)
		if err != nil || !hasCap(desc.Capabilities, adapter.CapIdentifyPanes) {
			continue
		}
		var resp adapter.IdentifyPanesResponse
		if err := client.Call(ctx, adapter.MethodHarnessIdentifyPanes, adapter.IdentifyPanesRequest{Panes: reqPanes}, &resp); err != nil {
			axlog.Printf("harness adapter %q identifyPanes: %v", a.Name, err)
			continue
		}
		for _, m := range resp.Matches {
			idx, ok := byID[m.PaneID]
			if !ok {
				continue
			}
			if m.Agent != "" {
				if panes[idx].Agent != "" && panes[idx].Agent != m.Agent {
					panes[idx].SessionVerified = false
				}
				panes[idx].Agent = m.Agent
			}
			if m.SessionID != "" {
				if panes[idx].SessionID != m.SessionID {
					panes[idx].SessionVerified = false
				}
				panes[idx].SessionID = m.SessionID
			}
		}
	}
}

func observeExternalState(s session.Session, pid int, start time.Time) (StateOverlay, bool) {
	adapterName, ok := strings.CutPrefix(s.Format, "adapter:")
	if !ok {
		return StateOverlay{}, false
	}
	a, ok := lookupExternalAdapter(adapter.KindHarness, adapterName)
	if !ok {
		return StateOverlay{}, false
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil || !hasCap(desc.Capabilities, adapter.CapLiveState) {
		return StateOverlay{}, false
	}
	var resp adapter.StateObservation
	if err := client.Call(ctx, adapter.MethodHarnessObserveState, adapter.ObserveStateRequest{
		ID: s.ID, File: s.File, PID: pid, StartAt: start, Database: s.Database,
	}, &resp); err != nil {
		return StateOverlay{}, false
	}
	return StateOverlay{
		HasYolo:           resp.HasYolo,
		Yolo:              resp.Yolo,
		HasTurn:           resp.TurnState != "",
		TurnState:         resp.TurnState,
		TurnAt:            resp.TurnAt,
		PendingPermission: resp.PendingPermission,
		IsLiveIsolated:    resp.Running,
	}, true
}

func resolveExternalHarness(cfg config.Config, adapterName string) (config.Adapter, bool) {
	if len(cfg.Adapters) > 0 {
		return cfg.AdapterByName(adapter.KindHarness, adapterName)
	}
	return lookupExternalAdapter(adapter.KindHarness, adapterName)
}

// ExternalHasCapability checks whether an external harness adapter advertises
// the requested capability. Results rely on Client.Describe's cached handshake.
func ExternalHasCapability(cfg config.Config, h config.Harness, want adapter.Capability) bool {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return false
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return false
	}
	desc, err := clientForAdapter(a).Describe(context.Background())
	if err != nil {
		return false
	}
	return hasCap(desc.Capabilities, want)
}

// PlanExternalLaunch asks an external harness adapter for launch argv/env.
func PlanExternalLaunch(cfg config.Config, h config.Harness, dir, model string, yolo bool, extra []string) (adapter.LaunchPlan, bool, error) {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return adapter.LaunchPlan{}, false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return adapter.LaunchPlan{}, false, nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return adapter.LaunchPlan{}, true, err
	}
	if !hasCap(desc.Capabilities, adapter.CapLaunch) {
		return adapter.LaunchPlan{}, false, nil
	}
	var plan adapter.LaunchPlan
	err = client.Call(ctx, adapter.MethodHarnessPlanLaunch, adapter.PlanLaunchRequest{
		Dir: dir, Model: model, Yolo: yolo, Args: extra,
	}, &plan)
	return plan, true, err
}

// PlanExternalResume asks an external harness adapter for exact resume argv/env.
func PlanExternalResume(cfg config.Config, h config.Harness, s session.Session, yolo bool, extra []string) (adapter.LaunchPlan, bool, error) {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return adapter.LaunchPlan{}, false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return adapter.LaunchPlan{}, false, nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return adapter.LaunchPlan{}, true, err
	}
	if !hasCap(desc.Capabilities, adapter.CapResume) {
		return adapter.LaunchPlan{}, false, nil
	}
	var plan adapter.LaunchPlan
	err = client.Call(ctx, adapter.MethodHarnessPlanResume, adapter.PlanResumeRequest{
		ID: s.ID, File: s.File, Dir: s.Dir, Yolo: yolo, Args: extra,
	}, &plan)
	return plan, true, err
}

// SetExternalPermissionMode invokes harness/setPermissionMode on an external
// harness adapter when it advertises CapPermissionMode.
func SetExternalPermissionMode(cfg config.Config, h config.Harness, s session.Session, mode string) (bool, error) {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return false, nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return false, err
	}
	if !hasCap(desc.Capabilities, adapter.CapPermissionMode) {
		return false, nil
	}
	var resp adapter.SetPermissionModeResponse
	if err := client.Call(ctx, adapter.MethodHarnessSetPermissionMode, adapter.SetPermissionModeRequest{
		ID: s.ID, File: s.File, Mode: mode,
	}, &resp); err != nil {
		return false, err
	}
	return resp.Applied, nil
}

// ExportExternalSession invokes harness/export on an external harness adapter
// when it advertises CapExport.
func ExportExternalSession(cfg config.Config, h config.Harness, req adapter.HarnessExportRequest) (adapter.HarnessExportResponse, bool, error) {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return adapter.HarnessExportResponse{}, false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return adapter.HarnessExportResponse{}, false, nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return adapter.HarnessExportResponse{}, true, err
	}
	if !hasCap(desc.Capabilities, adapter.CapExport) {
		return adapter.HarnessExportResponse{}, false, nil
	}
	var resp adapter.HarnessExportResponse
	err = client.Call(ctx, adapter.MethodHarnessExport, req, &resp)
	return resp, true, err
}

// ImportExternalSession invokes harness/import on an external harness adapter
// when it advertises CapImport.
func ImportExternalSession(cfg config.Config, h config.Harness, req adapter.HarnessImportRequest) (adapter.HarnessImportResponse, bool, error) {
	adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
	if !ok {
		return adapter.HarnessImportResponse{}, false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return adapter.HarnessImportResponse{}, false, nil
	}
	client := clientForAdapter(a)
	ctx := context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return adapter.HarnessImportResponse{}, true, err
	}
	if !hasCap(desc.Capabilities, adapter.CapImport) {
		return adapter.HarnessImportResponse{}, false, nil
	}
	var resp adapter.HarnessImportResponse
	err = client.Call(ctx, adapter.MethodHarnessImport, req, &resp)
	return resp, true, err
}

func hasCap(caps []adapter.Capability, want adapter.Capability) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}
