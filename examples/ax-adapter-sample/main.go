// Command ax-adapter-sample is a minimal, zero-dependency reference plugin
// implementing AX's versioned JSON-RPC 2.0 stdio adapter protocol (v1) for
// both a harness and a multiplexer.
//
// Build and validate it directly with AX:
//
//	go build -o ./ax-adapter-sample ./examples/ax-adapter-sample
//	ax adapter check ./ax-adapter-sample
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func main() {
	started := time.Now().UTC()
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(os.Stdout)

	for scanner.Scan() {
		var req rpcRequest
		if err := json.Unmarshal(scanner.Bytes(), &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}

		resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
		switch req.Method {
		case "adapter/describe":
			resp.Result = map[string]any{
				"protocol_version": 1,
				"name":             "sample",
				"version":          "0.1.0",
				"kinds":            []string{"harness", "mux"},
				"capabilities": []string{
					"discover", "turns", "identifyPanes", "liveState", "launch", "resume", "permissionMode",
					"inventory", "focus", "open", "place", "locations", "readScreen", "send", "close",
				},
			}
		case "adapter/probe":
			resp.Result = map[string]any{
				"available": true,
				"product":   "ax-adapter-sample",
				"version":   "0.1.0",
			}
		case "harness/list":
			resp.Result = map[string]any{
				"conversations": []map[string]any{{
					"id":         "sample-session-1",
					"title":      "Sample external adapter conversation",
					"dir":        "/tmp",
					"model":      "sample-model",
					"last":       started,
					"turn_state": "stop",
					"turn_at":    started,
				}},
			}
		case "harness/turns":
			resp.Result = map[string]any{
				"turns": []map[string]any{
					{"role": "user", "text": "Hello from sample external harness", "time": started},
					{"role": "assistant", "text": "Adapter protocol v1 is working.", "time": started},
				},
			}
		case "harness/identifyPanes":
			resp.Result = map[string]any{"matches": []any{}}
		case "harness/observeState":
			resp.Result = map[string]any{
				"running":    false,
				"turn_state": "stop",
				"turn_at":    started,
			}
		case "harness/planLaunch":
			resp.Result = map[string]any{
				"argv": []string{"sh", "-c", "echo sample-launch"},
			}
		case "harness/planResume":
			resp.Result = map[string]any{
				"argv": []string{"sh", "-c", "echo sample-resume"},
			}
		case "harness/setPermissionMode":
			resp.Result = map[string]any{
				"applied": true,
				"message": "sample adapter acknowledged permission change",
			}
		case "mux/inventory":
			resp.Result = map[string]any{
				"scope":       "sample:local",
				"complete":    true,
				"parent_name": "workspace",
				"child_name":  "tab",
				"panes":       []any{},
			}
		case "mux/focus":
			resp.Result = map[string]any{}
		case "mux/open", "mux/changeLocation", "mux/send", "mux/close":
			resp.Result = map[string]any{}
		case "mux/place":
			resp.Result = map[string]any{
				"location": map[string]any{
					"instance":   "local",
					"session_id": "ws-1",
					"session":    "main",
					"window_id":  "tab-1",
					"window":     "sample",
				},
				"pane_id": "pane-1",
			}
		case "mux/createLocation":
			resp.Result = map[string]any{
				"instance":   "local",
				"session_id": "ws-1",
				"session":    "main",
			}
		case "mux/readScreen":
			resp.Result = map[string]any{"text": ""}
		default:
			resp.Error = &rpcError{
				Code:    -32601,
				Message: fmt.Sprintf("method not found: %s", req.Method),
			}
		}
		_ = enc.Encode(resp)
	}
}
