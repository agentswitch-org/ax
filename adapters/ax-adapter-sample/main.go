// Command ax-adapter-sample is a minimal, zero-dependency reference plugin
// implementing AX's versioned JSON-RPC 2.0 stdio adapter protocol (v1) for
// both a harness and a multiplexer.
//
// Build and validate it directly with AX:
//
//	go build -o ./ax-adapter-sample ./adapters/ax-adapter-sample
//	ax adapter check ./ax-adapter-sample
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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

type sampleSession struct {
	ID       string            `json:"id"`
	Dir      string            `json:"dir,omitempty"`
	Title    string            `json:"title,omitempty"`
	Model    string            `json:"model,omitempty"`
	Created  time.Time         `json:"created,omitzero"`
	Last     time.Time         `json:"last,omitzero"`
	Messages []json.RawMessage `json:"messages"`
	Native   json.RawMessage   `json:"native,omitempty"`
}

func main() {
	started := time.Now().UTC()
	sessions := map[string]sampleSession{
		"sample-session-1": {
			ID:      "sample-session-1",
			Dir:     os.TempDir(),
			Title:   "Sample external adapter conversation",
			Model:   "sample-model",
			Created: started,
			Last:    started,
			Messages: []json.RawMessage{
				json.RawMessage(`{"role":"user","parts":[{"kind":"text","text":"Hello from sample external harness"}]}`),
				json.RawMessage(`{"role":"assistant","model":"sample-model","parts":[{"kind":"text","text":"Adapter protocol v1 is working."}]}`),
			},
		},
	}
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
					"export", "import",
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
		case "harness/import":
			var p struct {
				ID        string            `json:"id"`
				Dir       string            `json:"dir"`
				Title     string            `json:"title"`
				Model     string            `json:"model"`
				Created   time.Time         `json:"created"`
				Last      time.Time         `json:"last"`
				Messages  []json.RawMessage `json:"messages"`
				Native    json.RawMessage   `json:"native"`
				ConfigDir string            `json:"config_dir"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				resp.Error = &rpcError{Code: -32602, Message: err.Error()}
				break
			}
			if strings.TrimSpace(p.ID) == "" {
				p.ID = fmt.Sprintf("sample-imported-%d", time.Now().UnixNano())
			}
			rec := sampleSession{
				ID:       p.ID,
				Dir:      p.Dir,
				Title:    p.Title,
				Model:    p.Model,
				Created:  p.Created,
				Last:     p.Last,
				Messages: p.Messages,
				Native:   p.Native,
			}
			sessions[p.ID] = rec
			var outPath string
			if strings.TrimSpace(p.ConfigDir) != "" {
				outPath = filepath.Join(p.ConfigDir, p.ID+".json")
				if raw, err := json.Marshal(rec); err == nil {
					_ = os.MkdirAll(p.ConfigDir, 0o700)
					_ = os.WriteFile(outPath, raw, 0o600)
				}
			}
			resp.Result = map[string]any{
				"id":          p.ID,
				"path":        outPath,
				"messages":    len(p.Messages),
				"used_native": len(p.Native) > 0,
			}
		case "harness/export":
			var p struct {
				ID        string `json:"id"`
				File      string `json:"file"`
				ConfigDir string `json:"config_dir"`
			}
			if err := json.Unmarshal(req.Params, &p); err != nil {
				resp.Error = &rpcError{Code: -32602, Message: err.Error()}
				break
			}
			rec, ok := sessions[p.ID]
			if !ok && strings.TrimSpace(p.File) != "" {
				if raw, err := os.ReadFile(p.File); err == nil {
					ok = json.Unmarshal(raw, &rec) == nil
				}
			}
			if !ok && strings.TrimSpace(p.ConfigDir) != "" {
				if raw, err := os.ReadFile(filepath.Join(p.ConfigDir, p.ID+".json")); err == nil {
					ok = json.Unmarshal(raw, &rec) == nil
				}
			}
			if !ok {
				resp.Error = &rpcError{Code: -32004, Message: fmt.Sprintf("session %q not found", p.ID)}
				break
			}
			resp.Result = rec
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
