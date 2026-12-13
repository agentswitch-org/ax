package adapter

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestAdapterHelperProcess(t *testing.T) {
	if os.Getenv("AX_ADAPTER_HELPER") != "1" {
		return
	}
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
		case MethodDescribe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": DescribeResponse{
					ProtocolVersion: ProtocolVersion,
					Name:            "fixture",
					Version:         "0.1.0",
					Kinds:           []string{KindHarness, KindMux},
					Capabilities:    []Capability{CapDiscover, CapTurns, CapIdentifyPanes, CapInventory, CapFocus},
				},
			})
		case MethodProbe:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": ProbeResponse{Available: true, Product: "fixture", Version: "0.1.0"},
			})
		case MethodHarnessList:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": HarnessListResponse{
					Conversations: []Conversation{{ID: "conv-1", Title: "Fixture Chat", Dir: "/tmp/work", Model: "test-model"}},
				},
			})
		case MethodHarnessTurns:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": HarnessTurnsResponse{
					Turns: []Turn{{Role: "user", Text: "hello"}, {Role: "assistant", Text: "world"}},
				},
			})
		case MethodHarnessIdentifyPanes:
			var p IdentifyPanesRequest
			_ = json.Unmarshal(req.Params, &p)
			var matches []PaneMatch
			for _, pane := range p.Panes {
				if pane.Cmd == "fixture" {
					matches = append(matches, PaneMatch{PaneID: pane.ID, Agent: "fixture", SessionID: "conv-1"})
				}
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": IdentifyPanesResponse{Matches: matches},
			})
		case MethodMuxInventory:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": MuxInventoryResponse{
					Scope:    "fixture:1",
					Complete: true,
					Panes: []MuxPane{{
						Location: MuxLocation{Instance: "1", SessionID: "ws1", Session: "work", WindowID: "t1", Window: "main"},
						ID:       "p1", Locator: "work:1.0", Cmd: "fixture", PID: 123,
					}},
				},
			})
		case "sleep":
			time.Sleep(500 * time.Millisecond)
			_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{}})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": fmt.Sprintf("method not found: %s", req.Method)},
			})
		}
	}
	os.Exit(0)
}

func helperSpec(t *testing.T) Spec {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Spec{
		Name:    "fixture",
		Exec:    []string{exe, "-test.run=TestAdapterHelperProcess"},
		Env:     map[string]string{"AX_ADAPTER_HELPER": "1"},
		Timeout: 3 * time.Second,
	}
}

func TestConformanceCheckPassesForValidAdapter(t *testing.T) {
	res, err := Check(context.Background(), helperSpec(t))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if res.Describe.Name != "fixture" || !res.Probe.Available || len(res.Checks) < 5 {
		t.Fatalf("unexpected conformance result: %+v", res)
	}
}

func TestClientReusesSubprocessAndEnforcesTimeout(t *testing.T) {
	c := NewClient(helperSpec(t))
	defer c.Close()

	var list HarnessListResponse
	if err := c.Call(context.Background(), MethodHarnessList, HarnessListRequest{}, &list); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if len(list.Conversations) != 1 || list.Conversations[0].ID != "conv-1" {
		t.Fatalf("unexpected list: %+v", list)
	}

	var turns HarnessTurnsResponse
	if err := c.Call(context.Background(), MethodHarnessTurns, HarnessTurnsRequest{ID: "conv-1", Limit: 5}, &turns); err != nil {
		t.Fatalf("second call on reused process: %v", err)
	}
	if len(turns.Turns) != 2 || turns.Turns[1].Text != "world" {
		t.Fatalf("unexpected turns: %+v", turns)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()
	if err := c.Call(ctx, "sleep", nil, nil); err == nil {
		t.Fatal("expected deadline error on slow adapter call")
	}
}
