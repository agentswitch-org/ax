package harness

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

func TestExternalHarnessIsolationHelperProcess(t *testing.T) {
	if os.Getenv("AX_EXT_HARNESS_ISO_HELPER") != "1" {
		return
	}
	tag := os.Getenv("AX_EXT_HARNESS_TAG")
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
			caps := []adapter.Capability{
				adapter.CapDiscover,
				adapter.CapTurns,
				adapter.CapIdentifyPanes,
				adapter.CapLiveState,
				adapter.CapLaunch,
				adapter.CapResume,
			}
			if tag == "alpha" {
				caps = append(caps, adapter.CapPermissionMode)
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.DescribeResponse{
					ProtocolVersion: adapter.ProtocolVersion,
					Name:            "sharedext",
					Version:         "1.0.0",
					Kinds:           []string{adapter.KindHarness},
					Capabilities:    caps,
				},
			})
		case adapter.MethodHarnessList:
			// Intentionally return the exact same session ID across both configs.
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessListResponse{
					Conversations: []adapter.Conversation{{
						ID:    "conv-same",
						Title: "Session " + tag,
						Last:  now,
					}},
				},
			})
		case adapter.MethodHarnessTurns:
			var p adapter.HarnessTurnsRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.HarnessTurnsResponse{
					Turns: []adapter.Turn{{Role: "assistant", Text: "turn-from-" + tag + ":" + p.ID, Time: now}},
				},
			})
		case adapter.MethodHarnessIdentifyPanes:
			var p adapter.IdentifyPanesRequest
			_ = json.Unmarshal(req.Params, &p)
			var matches []adapter.PaneMatch
			for _, pane := range p.Panes {
				if pane.Cmd == "shared-cli" {
					matches = append(matches, adapter.PaneMatch{
						PaneID:    pane.ID,
						Agent:     "agent-" + tag,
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
		case adapter.MethodHarnessPlanLaunch:
			var p adapter.PlanLaunchRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: []string{"ext-" + tag, "--new"},
					Env:  map[string]string{"EXT_TAG": tag},
					Dir:  p.Dir,
				},
			})
		case adapter.MethodHarnessPlanResume:
			var p adapter.PlanResumeRequest
			_ = json.Unmarshal(req.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": adapter.LaunchPlan{
					Argv: []string{"ext-" + tag, "--resume", p.ID},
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

func TestExternalHarnessSameNameSameIDConcurrentIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Cleanup(func() {
		adapter.CloseAll()
		ClearConfiguredAdapters()
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	enabled := true
	makeAdapter := func(name, tag string, extraExec ...string) config.Adapter {
		execArgv := append([]string{exe, "-test.run=^TestExternalHarnessIsolationHelperProcess$"}, extraExec...)
		return config.Adapter{
			Name:      name,
			Kind:      adapter.KindHarness,
			Exec:      execArgv,
			Enabled:   &enabled,
			Env:       map[string]string{"AX_EXT_HARNESS_ISO_HELPER": "1", "AX_EXT_HARNESS_TAG": tag},
			TimeoutMS: 5000,
		}
	}

	// Preserve an explicit global adapter and verify config-scoped operations
	// neither clobber nor leak into it.
	SetConfiguredAdapters([]config.Adapter{makeAdapter("globalext", "global")})

	hShared := config.Harness{Name: "sharedext", Format: "adapter:sharedext"}
	hGlobal := config.Harness{Name: "globalext", Format: "adapter:globalext"}
	cfgA := config.Config{Harnesses: []config.Harness{hShared}, Adapters: []config.Adapter{makeAdapter("sharedext", "alpha")}}
	cfgB := config.Config{Harnesses: []config.Harness{hShared}, Adapters: []config.Adapter{makeAdapter("sharedext", "beta", "-test.count=1")}}
	cfgNone := config.Config{Harnesses: []config.Harness{hShared}}

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	runWorker := func(cfg config.Config, wantTag string, wantYolo bool, wantActivity string, wantPermCap bool) {
		defer wg.Done()
		for range 4 {
			rows := session.Index(cfg)
			if len(rows) != 1 || rows[0].ID != "conv-same" || rows[0].Title != "Session "+wantTag {
				errCh <- fmt.Errorf("Index(%s) = %+v", wantTag, rows)
				return
			}
			turns := session.RecentTextForSessionWithConfig(cfg, "adapter:sharedext", "conv-same", "", 5, false)
			if len(turns) != 1 || !strings.Contains(turns[0].Text, "turn-from-"+wantTag+":conv-same") {
				errCh <- fmt.Errorf("RecentTextForSessionWithConfig(%s) = %+v", wantTag, turns)
				return
			}
			traceTurns := session.RecentTurnsWithTraceForConfig(cfg, "adapter:sharedext", "conv-same", "", "", false, 5)
			if len(traceTurns) != 1 || !strings.Contains(traceTurns[0].Text, "turn-from-"+wantTag+":conv-same") {
				errCh <- fmt.Errorf("RecentTurnsWithTraceForConfig(%s) = %+v", wantTag, traceTurns)
				return
			}
			panes := []mux.Pane{{ID: "%42", Cmd: "shared-cli", PID: os.Getpid()}}
			mux.IdentifyPanesForConfig(panes, cfg)
			if panes[0].Agent != "agent-"+wantTag || panes[0].SessionID != "conv-same" {
				errCh <- fmt.Errorf("IdentifyPanesForConfig(%s) = %+v", wantTag, panes[0])
				return
			}
			key := session.Key(rows[0])
			states := state.ComputeWithConfig(cfg, rows, map[string]string{key: "%42"}, map[string]int{key: os.Getpid()})
			st := states[key]
			if st.State != state.Live || st.Yolo != wantYolo || st.Activity != wantActivity {
				errCh <- fmt.Errorf("ComputeWithConfig(%s) = %+v, want yolo=%v activity=%s", wantTag, st, wantYolo, wantActivity)
				return
			}
			plan, handled, err := PlanExternalLaunch(cfg, hShared, "/work", "", false, nil)
			if err != nil || !handled || !slices.Equal(plan.Argv, []string{"ext-" + wantTag, "--new"}) || plan.Env["EXT_TAG"] != wantTag {
				errCh <- fmt.Errorf("PlanExternalLaunch(%s) = %+v handled=%v err=%v", wantTag, plan, handled, err)
				return
			}
			rPlan, handled, err := PlanExternalResume(cfg, hShared, rows[0], false, nil)
			if err != nil || !handled || !slices.Equal(rPlan.Argv, []string{"ext-" + wantTag, "--resume", "conv-same"}) {
				errCh <- fmt.Errorf("PlanExternalResume(%s) = %+v handled=%v err=%v", wantTag, rPlan, handled, err)
				return
			}
			if gotCap := ExternalHasCapability(cfg, hShared, adapter.CapPermissionMode); gotCap != wantPermCap {
				errCh <- fmt.Errorf("ExternalHasCapability(%s, permissionMode) = %v, want %v", wantTag, gotCap, wantPermCap)
				return
			}
		}
	}

	for range 2 {
		wg.Add(3)
		go runWorker(cfgA, "alpha", true, state.Working, true)
		go runWorker(cfgB, "beta", false, state.Idle, false)
		go func() {
			defer wg.Done()
			for range 4 {
				if rows := session.Index(cfgNone); len(rows) != 0 {
					errCh <- fmt.Errorf("Index(cfgNone) leaked rows: %+v", rows)
					return
				}
				if turns := session.RecentTextForSessionWithConfig(cfgNone, "adapter:sharedext", "conv-same", "", 5, false); len(turns) != 0 {
					errCh <- fmt.Errorf("RecentTextForSessionWithConfig(cfgNone) leaked turns: %+v", turns)
					return
				}
				panes := []mux.Pane{{ID: "%42", Cmd: "shared-cli", PID: os.Getpid()}}
				mux.IdentifyPanesForConfig(panes, cfgNone)
				if panes[0].Agent != "" || panes[0].SessionID != "" {
					errCh <- fmt.Errorf("IdentifyPanesForConfig(cfgNone) leaked match: %+v", panes[0])
					return
				}
				if _, handled, err := PlanExternalLaunch(cfgNone, hShared, "/work", "", false, nil); err != nil || handled {
					errCh <- fmt.Errorf("PlanExternalLaunch(cfgNone) leaked adapter: handled=%v err=%v", handled, err)
					return
				}
				if ExternalHasCapability(cfgNone, hShared, adapter.CapDiscover) {
					errCh <- fmt.Errorf("ExternalHasCapability(cfgNone) leaked capability")
					return
				}
				plan, handled, err := PlanExternalLaunch(config.Config{}, hGlobal, "/work", "", false, nil)
				if err != nil || !handled || plan.Env["EXT_TAG"] != "global" {
					errCh <- fmt.Errorf("global PlanExternalLaunch = %+v handled=%v err=%v", plan, handled, err)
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

	// Global state must remain completely untouched.
	if _, ok := lookupExternalAdapter(adapter.KindHarness, "sharedext"); ok {
		t.Fatal("config-scoped harness leaked into global lookup")
	}
	if a, ok := lookupExternalAdapter(adapter.KindHarness, "globalext"); !ok || a.Env["AX_EXT_HARNESS_TAG"] != "global" {
		t.Fatalf("global adapter altered: ok=%v adapter=%+v", ok, a)
	}
}
