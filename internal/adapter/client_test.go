package adapter

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
					Conversations: []Conversation{{ID: "conv-1", Title: "Fixture Chat", Dir: "/work", Model: "test-model"}},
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

func TestServeStdioAndSampleDecoupling(t *testing.T) {
	input := strings.Join([]string{
		"",
		"not-json",
		`{"jsonrpc":"2.0","id":1,"method":"ok","params":{"v":7}}`,
		`{"jsonrpc":"2.0","id":2,"method":"missing"}`,
		`{"jsonrpc":"2.0","id":3,"method":"custom"}`,
		`{"jsonrpc":"2.0","id":4,"method":"boom"}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	err := ServeStdio(context.Background(), strings.NewReader(input), &out, func(_ context.Context, method string, params json.RawMessage) (any, error) {
		switch method {
		case "ok":
			return map[string]any{"echo": string(params)}, nil
		case "custom":
			return nil, &RPCError{Code: -32602, Message: "bad params"}
		case "boom":
			return nil, errors.New("backend failure")
		default:
			return nil, MethodNotFoundError{Method: method}
		}
	})
	if err != nil {
		t.Fatalf("ServeStdio failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 5 JSON-RPC responses, got %d: %s", len(lines), out.String())
	}
	var resps []RPCResponse
	for _, l := range lines {
		var r RPCResponse
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("decode response %q: %v", l, err)
		}
		resps = append(resps, r)
	}
	if resps[0].Error == nil || resps[0].Error.Code != -32700 {
		t.Fatalf("parse error response = %+v", resps[0])
	}
	if resps[1].Error != nil || string(resps[1].ID) != "1" {
		t.Fatalf("ok response = %+v", resps[1])
	}
	if resps[2].Error == nil || resps[2].Error.Code != -32601 || string(resps[2].ID) != "2" {
		t.Fatalf("method not found response = %+v", resps[2])
	}
	if resps[3].Error == nil || resps[3].Error.Code != -32602 || resps[3].Error.Message != "bad params" {
		t.Fatalf("custom error response = %+v", resps[3])
	}
	if resps[4].Error == nil || resps[4].Error.Code != -32000 || resps[4].Error.Message != "backend failure" {
		t.Fatalf("generic error response = %+v", resps[4])
	}

	// Sample plugin must remain zero-dependency (never import internal/adapter).
	samplePath := filepath.Join("..", "..", "adapters", "ax-adapter-sample", "main.go")
	sampleSrc, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatalf("read sample adapter: %v", err)
	}
	if strings.Contains(string(sampleSrc), "internal/adapter") {
		t.Fatal("ax-adapter-sample must remain decoupled from internal/adapter")
	}
}

func TestGetClientIsolatesSameNameDifferentSpecsAndReusesIdenticalSpecs(t *testing.T) {
	t.Cleanup(CloseAll)
	base := helperSpec(t)

	c1 := GetClient(base)
	c1Again := GetClient(base)
	if c1 != c1Again {
		t.Fatal("expected identical Spec to reuse pooled Client")
	}

	// Same Name, different Env must get a distinct Client without closing c1.
	diffEnv := base
	diffEnv.Env = map[string]string{"AX_ADAPTER_HELPER": "1", "AX_EXTRA": "beta"}
	cEnv := GetClient(diffEnv)
	if cEnv == c1 {
		t.Fatal("different Env reused the same pooled Client")
	}

	// Same Name, different Exec must get a distinct Client without closing c1.
	diffExec := base
	diffExec.Exec = append(append([]string(nil), base.Exec...), "-test.count=1")
	cExec := GetClient(diffExec)
	if cExec == c1 || cExec == cEnv {
		t.Fatal("different Exec reused an existing pooled Client")
	}

	// Same Name, different Timeout must get a distinct Client.
	diffTimeout := base
	diffTimeout.Timeout = 4 * time.Second
	cTimeout := GetClient(diffTimeout)
	if cTimeout == c1 {
		t.Fatal("different Timeout reused the same pooled Client")
	}

	// All clients stay usable concurrently after later registrations.
	for label, client := range map[string]*Client{"base": c1, "env": cEnv, "exec": cExec, "timeout": cTimeout} {
		var list HarnessListResponse
		if err := client.Call(context.Background(), MethodHarnessList, HarnessListRequest{}, &list); err != nil {
			t.Fatalf("%s client failed after concurrent GetClient calls: %v", label, err)
		}
		if len(list.Conversations) != 1 || list.Conversations[0].ID != "conv-1" {
			t.Fatalf("%s unexpected list: %+v", label, list)
		}
	}
}

func TestPoolComparesSpecFieldsExactly(t *testing.T) {
	t.Cleanup(CloseAll)
	a := Spec{Name: "fixture", Exec: []string{"tool", "a\x00b"}, Env: map[string]string{"K": "a=b"}}
	b := a
	b.Exec = []string{"tool", "a", "b"}
	c := a
	c.Env = map[string]string{"K=a": "b"}
	client := GetClient(a)
	if GetClient(b) == client || GetClient(c) == client {
		t.Fatal("argument or environment boundaries collapsed")
	}
	snapshot := client.Spec()
	snapshot.Exec[0], snapshot.Env["K"] = "other", "changed"
	a.Timeout = defaultCallTimeout
	if GetClient(a) != client {
		t.Fatal("spec inspection or explicit default timeout changed pool identity")
	}
}

func TestPoolRetiresColdHelpersAndReusesHeldHandles(t *testing.T) {
	CloseAll()
	t.Cleanup(CloseAll)
	base := helperSpec(t)
	cold := GetClient(base)
	if _, err := cold.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	hotSpec := helperSpec(t)
	hotSpec.Env["TAG"] = "hot"
	hot := GetClient(hotSpec)
	if _, err := hot.Probe(t.Context()); err != nil {
		t.Fatal(err)
	}
	warm := hot.cmd
	for i := range 2 * maxPooledClients {
		spec := helperSpec(t)
		spec.Env["TAG"] = fmt.Sprint(i)
		GetClient(spec)
		if GetClient(hotSpec) != hot || hot.cmd != warm {
			t.Fatal("same-name config churn displaced the active helper")
		}
	}
	if cold.cmd != nil {
		t.Fatal("retired subprocess still running")
	}
	if resp, err := cold.Probe(t.Context()); err != nil || !resp.Available {
		t.Fatalf("retained mux handle: %+v, %v", resp, err)
	}
	current := GetClient(base)
	if current.cmd == nil || cold.cmd != nil {
		t.Fatal("retired handle restarted an unpooled helper")
	}
	CloseAll()
	if hot.cmd != nil || current.cmd != nil {
		t.Fatal("pooled subprocess survived CloseAll")
	}
}
