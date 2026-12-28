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
// paths without an explicit Config avoid re-reading config.toml from disk.
func SetConfiguredAdapters(adapters []config.Adapter) {
	extAdaptersMu.Lock()
	extAdaptersSet = true
	extAdaptersList = config.CloneAdapters(adapters)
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
	set, list := extAdaptersSet, extAdaptersList
	extAdaptersMu.RUnlock()
	if set {
		for _, a := range list {
			if a.IsEnabled() && a.Kind == kind && a.Name == name {
				return a.Clone(), true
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

func init() {
	session.SetExternalHooks(indexExternalHarness, readExternalTurns)
	state.SetRuntimeObserver(func(cfg config.Config, s session.Session, pid int, start time.Time) (state.RuntimeOverlay, bool) {
		ov, ok := ObserveStateWithConfig(cfg, s, pid, start)
		return state.RuntimeOverlay(ov), ok
	})
}

func clientForAdapter(a config.Adapter) *adapter.Client {
	return adapter.GetClient(adapter.Spec{
		Name: a.Name, Exec: a.Exec, Env: a.Env,
		Timeout: time.Duration(a.TimeoutMS) * time.Millisecond,
	})
}

func resolveExternalHarness(cfg config.Config, adapterName string) (config.Adapter, bool) {
	if cfg.Adapters != nil || len(cfg.Harnesses) > 0 {
		return cfg.AdapterByName(adapter.KindHarness, adapterName)
	}
	return lookupExternalAdapter(adapter.KindHarness, adapterName)
}

func callAdapter[Resp any](a config.Adapter, capWant adapter.Capability, method string, req any) (Resp, bool, bool, error) {
	var zero Resp
	client, ctx := clientForAdapter(a), context.Background()
	desc, err := client.Describe(ctx)
	if err != nil {
		return zero, true, true, err
	}
	if !slices.Contains(desc.Capabilities, capWant) {
		return zero, false, false, nil
	}
	var resp Resp
	err = client.Call(ctx, method, req, &resp)
	return resp, true, false, err
}

func callExternal[Resp any](cfg config.Config, format string, capWant adapter.Capability, method string, req any) (Resp, bool, error) {
	var zero Resp
	adapterName, ok := strings.CutPrefix(format, "adapter:")
	if !ok {
		return zero, false, nil
	}
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return zero, false, nil
	}
	resp, handled, _, err := callAdapter[Resp](a, capWant, method, req)
	return resp, handled, err
}

func indexExternalHarness(cfg config.Config, adapterName string, h config.Harness) []session.Session {
	a, ok := cfg.AdapterByName(adapter.KindHarness, adapterName)
	if !ok {
		return nil
	}
	resp, handled, descErr, err := callAdapter[adapter.HarnessListResponse](a, adapter.CapDiscover, adapter.MethodHarnessList, adapter.HarnessListRequest{})
	if err != nil {
		op := "list"
		if descErr {
			op = "describe"
		}
		axlog.Printf("harness adapter %q %s: %v", a.Name, op, err)
		return nil
	}
	if !handled {
		return nil
	}
	out := make([]session.Session, 0, len(resp.Conversations))
	for _, c := range resp.Conversations {
		out = append(out, session.Session{
			Details: session.Details{
				ID: c.ID, Harness: h.Name, Store: c.Store, Name: c.Name, Title: c.Title,
				Dir: c.Dir, Model: c.Model, Parent: c.Parent, Subagent: c.Subagent, Last: c.Last,
				InTok: c.InTok, OutTok: c.OutTok, CacheReadT: c.CacheReadTok, CacheWriteT: c.CacheWriteTok,
				CtxTok: c.CtxTok, CtxWindow: c.CtxWindow, Cost: c.Cost, HasCost: c.HasCost,
			},
			Format: h.Format, Effort: c.Effort, File: c.File, Database: c.Database,
			Created: c.Created, TranscriptAt: c.TranscriptAt, TurnState: c.TurnState,
			TurnAt: c.TurnAt, Bypass: c.Bypass, BypassAt: c.BypassAt,
		})
	}
	return out
}

func readExternalTurns(cfg config.Config, adapterName, id, file string, limit int, includeTools bool) ([]session.Turn, bool) {
	a, ok := resolveExternalHarness(cfg, adapterName)
	if !ok {
		return nil, true
	}
	resp, handled, descErr, err := callAdapter[adapter.HarnessTurnsResponse](a, adapter.CapTurns, adapter.MethodHarnessTurns,
		adapter.HarnessTurnsRequest{ID: id, File: file, Limit: limit, Tools: includeTools})
	if err != nil {
		if !descErr {
			axlog.Printf("harness adapter %q turns: %v", a.Name, err)
		}
		return nil, true
	}
	if !handled {
		return nil, true
	}
	out := make([]session.Turn, len(resp.Turns))
	for i, t := range resp.Turns {
		out[i] = session.Turn{Role: t.Role, Text: t.Text, Time: t.Time}
	}
	return out, true
}

func identifyExternalPanes(panes []mux.Pane, harnesses []config.Harness, cfg *config.Config) {
	var ext []config.Adapter
	seen := map[string]bool{}
	for _, h := range harnesses {
		adapterName, ok := strings.CutPrefix(h.Format, "adapter:")
		if !ok || adapterName == "" || seen[adapterName] {
			continue
		}
		seen[adapterName] = true
		var a config.Adapter
		var found bool
		if cfg != nil {
			a, found = cfg.AdapterByName(adapter.KindHarness, adapterName)
		} else {
			a, found = lookupExternalAdapter(adapter.KindHarness, adapterName)
		}
		if found {
			ext = append(ext, a)
		}
	}
	if len(ext) == 0 {
		return
	}
	reqPanes := make([]adapter.PaneInfo, len(panes))
	byID := make(map[string]int, len(panes))
	for i, p := range panes {
		reqPanes[i] = adapter.PaneInfo{ID: p.ID, PID: p.PID, Cmd: p.Cmd, Agent: p.Agent, Cwd: p.Cwd, Start: p.Start, Tag: p.Tag}
		byID[p.ID] = i
	}
	for _, a := range ext {
		resp, handled, descErr, err := callAdapter[adapter.IdentifyPanesResponse](a, adapter.CapIdentifyPanes, adapter.MethodHarnessIdentifyPanes, adapter.IdentifyPanesRequest{Panes: reqPanes})
		if err != nil {
			if !descErr {
				axlog.Printf("harness adapter %q identifyPanes: %v", a.Name, err)
			}
			continue
		}
		if !handled {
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

func observeExternalState(cfg config.Config, s session.Session, pid int, start time.Time) (StateOverlay, bool) {
	resp, handled, err := callExternal[adapter.StateObservation](cfg, s.Format, adapter.CapLiveState, adapter.MethodHarnessObserveState,
		adapter.ObserveStateRequest{ID: s.ID, File: s.File, PID: pid, StartAt: start, Database: s.Database})
	if !handled || err != nil {
		return StateOverlay{}, false
	}
	return StateOverlay{
		HasYolo: resp.HasYolo, Yolo: resp.Yolo, HasTurn: resp.TurnState != "",
		TurnState: resp.TurnState, TurnAt: resp.TurnAt,
		PendingPermission: resp.PendingPermission, IsLiveIsolated: resp.Running,
	}, true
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
	return err == nil && slices.Contains(desc.Capabilities, want)
}

// PlanExternalLaunch asks an external harness adapter for launch argv/env.
func PlanExternalLaunch(cfg config.Config, h config.Harness, dir, model string, yolo bool, extra []string) (adapter.LaunchPlan, bool, error) {
	return callExternal[adapter.LaunchPlan](cfg, h.Format, adapter.CapLaunch, adapter.MethodHarnessPlanLaunch,
		adapter.PlanLaunchRequest{Dir: dir, Model: model, Yolo: yolo, Args: extra})
}

// PlanExternalResume asks an external harness adapter for exact resume argv/env.
func PlanExternalResume(cfg config.Config, h config.Harness, s session.Session, yolo bool, extra []string) (adapter.LaunchPlan, bool, error) {
	return callExternal[adapter.LaunchPlan](cfg, h.Format, adapter.CapResume, adapter.MethodHarnessPlanResume,
		adapter.PlanResumeRequest{ID: s.ID, File: s.File, Dir: s.Dir, Yolo: yolo, Args: extra})
}

// SetExternalPermissionMode invokes harness/setPermissionMode on an external
// harness adapter when it advertises CapPermissionMode.
func SetExternalPermissionMode(cfg config.Config, h config.Harness, s session.Session, mode string) (bool, error) {
	resp, handled, err := callExternal[adapter.SetPermissionModeResponse](cfg, h.Format, adapter.CapPermissionMode, adapter.MethodHarnessSetPermissionMode,
		adapter.SetPermissionModeRequest{ID: s.ID, File: s.File, Mode: mode})
	if err != nil || !handled {
		return false, err
	}
	return resp.Applied, nil
}

// ExportExternalSession invokes harness/export on an external harness adapter
// when it advertises CapExport.
func ExportExternalSession(cfg config.Config, h config.Harness, req adapter.HarnessExportRequest) (adapter.HarnessExportResponse, bool, error) {
	return callExternal[adapter.HarnessExportResponse](cfg, h.Format, adapter.CapExport, adapter.MethodHarnessExport, req)
}

// ImportExternalSession invokes harness/import on an external harness adapter
// when it advertises CapImport.
func ImportExternalSession(cfg config.Config, h config.Harness, req adapter.HarnessImportRequest) (adapter.HarnessImportResponse, bool, error) {
	return callExternal[adapter.HarnessImportResponse](cfg, h.Format, adapter.CapImport, adapter.MethodHarnessImport, req)
}
