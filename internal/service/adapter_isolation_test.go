package service

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestServiceConcurrentAdapterIsolationHelper(t *testing.T) {
	if os.Getenv("AX_SVC_ISO_HELPER") != "1" {
		return
	}
	kind := os.Getenv("AX_SVC_ISO_KIND")
	tag := os.Getenv("AX_SVC_ISO_TAG")
	now := time.Now().UTC().Add(time.Second)
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.Unmarshal(sc.Bytes(), &req); err != nil {
			continue
		}
		switch req.Method {
		case adapter.MethodDescribe:
			caps := []adapter.Capability{adapter.CapInventory, adapter.CapPlace, adapter.CapOpen}
			if kind == adapter.KindHarness {
				caps = []adapter.Capability{
					adapter.CapDiscover,
					adapter.CapTurns,
					adapter.CapIdentifyPanes,
					adapter.CapLiveState,
					adapter.CapLaunch,
				}
				if tag == "alpha" {
					caps = append(caps, adapter.CapPermissionMode)
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "iso-" + kind,
					Version:         "1.0.0",
					Kinds:           []string{kind},
					Capabilities:    caps,
				},
			})
		case adapter.MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.ProbeResponse{Available: true, Product: "iso-" + kind, Version: "1.0.0"},
			})
		case adapter.MethodMuxInventory:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.MuxInventoryResponse{
					Scope:      "isomux:" + tag,
					Complete:   true,
					ParentName: "space-" + tag,
					ChildName:  "tab-" + tag,
					Origin:     adapter.MuxLocation{Instance: "inst-same", SessionID: "s1", Session: "ws", WindowID: "w1", Window: "win"},
					Panes: []adapter.MuxPane{{
						Location: adapter.MuxLocation{Instance: "inst-same", SessionID: "s1", Session: "ws", WindowID: "w1", Window: "win"},
						ID:       "%1",
						Locator:  "ws:1.0",
						Cmd:      "shared-cli-" + tag,
						PID:      os.Getpid(),
					}},
				},
			})
		case adapter.MethodHarnessList:
			// Intentionally use the exact same conversation ID across both services.
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessListResponse{
					Conversations: []adapter.Conversation{{
						ID:    "conv-same",
						Title: "Conv " + tag,
						Last:  now,
					}},
				},
			})
		case adapter.MethodHarnessIdentifyPanes:
			var p adapter.IdentifyPanesRequest
			_ = json.Unmarshal(req.Params, &p)
			var matches []adapter.PaneMatch
			for _, pane := range p.Panes {
				if pane.Cmd == "shared-cli-"+tag {
					matches = append(matches, adapter.PaneMatch{
						PaneID:    pane.ID,
						Agent:     "isoharness",
						SessionID: "conv-same",
					})
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.IdentifyPanesResponse{Matches: matches},
			})
		case adapter.MethodHarnessObserveState:
			turnState := "idle"
			yolo := false
			if tag == "alpha" {
				turnState = "working"
				yolo = true
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.StateObservation{
					HasYolo:   true,
					Yolo:      yolo,
					TurnState: turnState,
					TurnAt:    now,
					Running:   true,
				},
			})
		case adapter.MethodHarnessTurns:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessTurnsResponse{
					Turns: []adapter.Turn{{Role: "assistant", Text: "reply-" + tag, Time: now}},
				},
			})
		case adapter.MethodHarnessPlanLaunch:
			var p adapter.PlanLaunchRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: []string{"cli-" + tag, "--new"},
					Env:  map[string]string{"ISO_TAG": tag},
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessSetPermissionMode:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.SetPermissionModeResponse{Applied: tag == "alpha"},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("unknown %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func TestServiceInstancesIsolateSameNameSameIDAdaptersConcurrently(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() {
		adapter.CloseAll()
		harness.ClearConfiguredAdapters()
		mux.ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	makeCfg := func(tag string, extraExec ...string) config.Config {
		execArgv := append([]string{exe, "-test.run=^TestServiceConcurrentAdapterIsolationHelper$"}, extraExec...)
		return config.Config{
			Mux: "isomux",
			Harnesses: []config.Harness{{
				Name:   "isoharness",
				Format: "adapter:isoharness",
			}},
			Adapters: []config.Adapter{
				{
					Name:      "isomux",
					Kind:      adapter.KindMux,
					Exec:      execArgv,
					Enabled:   &enabled,
					Env:       map[string]string{"AX_SVC_ISO_HELPER": "1", "AX_SVC_ISO_KIND": adapter.KindMux, "AX_SVC_ISO_TAG": tag},
					TimeoutMS: 5000,
				},
				{
					Name:      "isoharness",
					Kind:      adapter.KindHarness,
					Exec:      execArgv,
					Enabled:   &enabled,
					Env:       map[string]string{"AX_SVC_ISO_HELPER": "1", "AX_SVC_ISO_KIND": adapter.KindHarness, "AX_SVC_ISO_TAG": tag},
					TimeoutMS: 5000,
				},
			},
		}
	}

	// Pre-populate process-wide global adapters to prove Service instances never
	// clobber them when loading distinct configurations.
	mux.SetConfiguredAdapters([]config.Adapter{{Name: "keepglobal", Kind: adapter.KindMux, Exec: []string{"true"}, Enabled: &enabled}})
	harness.SetConfiguredAdapters([]config.Adapter{{Name: "keepglobalh", Kind: adapter.KindHarness, Exec: []string{"true"}, Enabled: &enabled}})

	cfgAlpha := makeCfg("alpha")
	cfgBeta := makeCfg("beta", "-test.count=1")
	cfgNone := config.Config{
		Mux:       "none",
		Harnesses: []config.Harness{{Name: "isoharness", Format: "adapter:isoharness"}},
	}

	svcA := New(Options{LoadConfig: func() (config.Config, error) { return cfgAlpha, nil }})
	svcB := New(Options{LoadConfig: func() (config.Config, error) { return cfgBeta, nil }})
	svcNone := New(Options{LoadConfig: func() (config.Config, error) { return cfgNone, nil }})

	// Also test non-external muxes (fakeMux) with identical pane IDs to verify
	// Inventory.IdentifyExternalPanes isolates pane identification per Service.
	sharedLoc := mux.Location{Instance: "1:1", SessionID: "$1", Session: "work", WindowID: "@1", Window: "dev"}
	makeFakeMux := func(tag string) *fakeMux {
		return &fakeMux{
			active: true,
			inv: mux.Inventory{
				Scope:    "tmux:fake",
				Complete: true,
				Windows:  map[string]mux.LocationRecord{sharedLoc.Key(): {Location: sharedLoc}},
				Panes:    []mux.Pane{{ID: "%1", Locator: "work:1.0", Cmd: "shared-cli-" + tag, PID: os.Getpid(), Location: sharedLoc}},
			},
		}
	}
	svcFakeA := New(Options{Mux: makeFakeMux("alpha"), LoadConfig: func() (config.Config, error) { return cfgAlpha, nil }})
	svcFakeB := New(Options{Mux: makeFakeMux("beta"), LoadConfig: func() (config.Config, error) { return cfgBeta, nil }})

	ctx := t.Context()
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	checkSvc := func(svc *Service, cfg config.Config, tag string, wantYolo bool, wantActivity string, wantPermCap bool) {
		defer wg.Done()
		for range 3 {
			snap, err := svc.Snapshot(ctx, ListOptions{IncludeArchived: true})
			if err != nil {
				errCh <- fmt.Errorf("Snapshot(%s): %w", tag, err)
				return
			}
			if snap.Mux != "isomux" || snap.Scope != "isomux:"+tag {
				errCh <- fmt.Errorf("Snapshot(%s) mux=%q scope=%q", tag, snap.Mux, snap.Scope)
				return
			}
			if snap.Controls.ParentName != "space-"+tag || snap.Controls.ChildName != "tab-"+tag {
				errCh <- fmt.Errorf("Snapshot(%s) controls=%+v", tag, snap.Controls)
				return
			}
			if snap.MuxControls["isomux"] != snap.Controls {
				errCh <- fmt.Errorf("Snapshot(%s) MuxControls mismatch: %+v vs %+v", tag, snap.MuxControls["isomux"], snap.Controls)
				return
			}
			if len(snap.Sessions) != 1 {
				errCh <- fmt.Errorf("Snapshot(%s) sessions=%+v", tag, snap.Sessions)
				return
			}
			sv := snap.Sessions[0]
			if sv.ID != "conv-same" || sv.Title != "Conv "+tag || sv.PaneID != "%1" || sv.State != state.Live || sv.Yolo != wantYolo || sv.Activity != wantActivity {
				errCh <- fmt.Errorf("Snapshot(%s) sv=%+v, want title=Conv %s pane=%%1 yolo=%v activity=%s", tag, sv, tag, wantYolo, wantActivity)
				return
			}
			turns, err := svc.Turns(ctx, "conv-same", 5, false)
			if err != nil || len(turns) != 1 || !strings.Contains(turns[0].Text, "reply-"+tag) {
				errCh <- fmt.Errorf("Turns(%s) turns=%+v err=%v", tag, turns, err)
				return
			}
			traceTurns, err := svc.Turns(ctx, "conv-same", 5, true)
			if err != nil || len(traceTurns) != 1 || !strings.Contains(traceTurns[0].Text, "reply-"+tag) {
				errCh <- fmt.Errorf("Turns(tools,%s) turns=%+v err=%v", tag, traceTurns, err)
				return
			}
			prev, err := ReadLocalPreview(cfg, nil, nil, session.Session{
				Details: session.Details{ID: "conv-same", Harness: "isoharness"},
				Format:  "adapter:isoharness",
			}, "", false)
			if err != nil || len(prev.Turns) != 1 || !strings.Contains(prev.Turns[0].Text, "reply-"+tag) {
				errCh <- fmt.Errorf("ReadLocalPreview(%s) = %+v err=%v", tag, prev, err)
				return
			}
			reader := eventReader{svc: svc, key: "conv-same", id: "conv-same"}
			history, err := reader.readLocal(ctx, nil)
			if err != nil || len(history.Turns) != 1 || history.Turns[0].Text != "reply-"+tag {
				errCh <- fmt.Errorf("event tail(%s) = %+v, %v", tag, history, err)
				return
			}
			if _, err := svc.ReadHistoryPage(ctx, "conv-same", "0", 1); !errors.Is(err, ErrInvalidInput) {
				errCh <- fmt.Errorf("adapter preview accepted for forward history(%s): %v", tag, err)
				return
			}
			conv, err := svc.ExportForkIRLocal(ctx, "conv-same", "")
			if err != nil || len(conv.Messages) != 1 || len(conv.Messages[0].Parts) != 1 || conv.Messages[0].Parts[0].Text != "reply-"+tag {
				errCh <- fmt.Errorf("fork export(%s) = %+v, %v", tag, conv.Messages, err)
				return
			}
			if gotCap := harness.ExternalHasCapability(cfg, cfg.Harnesses[0], adapter.CapPermissionMode); gotCap != wantPermCap {
				errCh <- fmt.Errorf("ExternalHasCapability(%s) = %v, want %v", tag, gotCap, wantPermCap)
				return
			}
			plan, handled, err := harness.PlanExternalLaunch(cfg, cfg.Harnesses[0], "/work", "", false, nil)
			if err != nil || !handled || plan.Env["ISO_TAG"] != tag {
				errCh <- fmt.Errorf("PlanExternalLaunch(%s) = %+v handled=%v err=%v", tag, plan, handled, err)
				return
			}
		}
	}

	checkFakeMux := func(svc *Service, tag string, wantYolo bool, wantActivity string) {
		defer wg.Done()
		for range 3 {
			snap, err := svc.Snapshot(ctx, ListOptions{IncludeArchived: true})
			if err != nil {
				errCh <- fmt.Errorf("fakeMux Snapshot(%s): %w", tag, err)
				return
			}
			if len(snap.Sessions) != 1 {
				errCh <- fmt.Errorf("fakeMux Snapshot(%s) sessions=%+v", tag, snap.Sessions)
				return
			}
			sv := snap.Sessions[0]
			if sv.ID != "conv-same" || sv.Title != "Conv "+tag || sv.PaneID != "%1" || sv.Yolo != wantYolo || sv.Activity != wantActivity {
				errCh <- fmt.Errorf("fakeMux Snapshot(%s) sv=%+v", tag, sv)
				return
			}
		}
	}

	for range 2 {
		wg.Add(5)
		go checkSvc(svcA, cfgAlpha, "alpha", true, state.Working, true)
		go checkSvc(svcB, cfgBeta, "beta", false, state.Idle, false)
		go checkFakeMux(svcFakeA, "alpha", true, state.Working)
		go checkFakeMux(svcFakeB, "beta", false, state.Idle)
		go func() {
			defer wg.Done()
			for range 3 {
				snap, err := svcNone.Snapshot(ctx, ListOptions{IncludeArchived: true})
				if err != nil {
					errCh <- fmt.Errorf("Snapshot(none): %w", err)
					return
				}
				if snap.Mux != "none" || len(snap.Sessions) != 0 {
					errCh <- fmt.Errorf("Snapshot(none) leaked state: mux=%q sessions=%+v", snap.Mux, snap.Sessions)
					return
				}
				prev, err := ReadLocalPreview(cfgNone, nil, nil, session.Session{
					Details: session.Details{ID: "conv-same", Harness: "isoharness"},
					Format:  "adapter:isoharness",
				}, "", false)
				if err != nil || len(prev.Turns) != 0 {
					errCh <- fmt.Errorf("ReadLocalPreview(none) leaked turns: %+v err=%v", prev, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}

	// Process-global adapter defaults must remain intact.
	if got := mux.EffectiveName("keepglobal"); got != "keepglobal" {
		t.Fatalf("global mux adapter clobbered: EffectiveName(keepglobal) = %q", got)
	}
	if got := mux.Controls("isomux"); got != (mux.LocationControls{}) {
		t.Fatalf("service external mux controls leaked globally: %+v", got)
	}
}
