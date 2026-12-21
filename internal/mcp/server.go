// Package mcp implements a zero-dependency Model Context Protocol (MCP)
// JSON-RPC 2.0 stdio server backed by internal/service.
package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/service"
)

const ProtocolVersion = "2024-11-05"

// Options configures an MCP stdio Server.
type Options struct {
	Service  *service.Service
	ReadOnly bool
}

// Server serves MCP requests over an io.Reader / io.Writer pair.
type Server struct {
	svc      *service.Service
	readOnly bool
}

// New constructs an MCP Server.
func New(opts Options) (*Server, error) {
	if opts.Service == nil {
		return nil, errors.New("mcp: service is required")
	}
	return &Server{svc: opts.Service, readOnly: opts.ReadOnly}, nil
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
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

type toolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

// Serve runs the newline-delimited JSON-RPC 2.0 loop until r reaches EOF or ctx
// is cancelled.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	type scanMsg struct {
		line []byte
		err  error
		eof  bool
	}
	lines := make(chan scanMsg)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 64*1024), 4<<20)
		for sc.Scan() {
			b := append([]byte(nil), sc.Bytes()...)
			select {
			case lines <- scanMsg{line: b}:
			case <-ctx.Done():
				return
			}
		}
		select {
		case lines <- scanMsg{err: sc.Err(), eof: true}:
		case <-ctx.Done():
		}
	}()

	enc := json.NewEncoder(w)
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-lines:
			if msg.eof {
				return msg.err
			}
			if len(msg.line) == 0 {
				continue
			}
			var req rpcRequest
			if err := json.Unmarshal(msg.line, &req); err != nil {
				_ = enc.Encode(rpcResponse{
					JSONRPC: "2.0",
					ID:      json.RawMessage("null"),
					Error:   &rpcError{Code: -32700, Message: "parse error"},
				})
				continue
			}
			// Notifications have no ID and expect no response.
			if len(req.ID) == 0 || string(req.ID) == "null" {
				continue
			}
			resp := s.handle(ctx, req)
			if err := enc.Encode(resp); err != nil {
				return err
			}
		}
	}
}

func (s *Server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	switch req.Method {
	case "initialize":
		resp.Result = map[string]any{
			"protocolVersion": ProtocolVersion,
			"capabilities": map[string]any{
				"tools": map[string]any{},
			},
			"serverInfo": map[string]any{
				"name":    "ax",
				"version": build.Display(),
			},
		}
	case "ping":
		resp.Result = map[string]any{}
	case "tools/list":
		resp.Result = map[string]any{"tools": s.tools()}
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			resp.Error = &rpcError{Code: -32602, Message: "invalid params"}
			return resp
		}
		res, isErr := s.callTool(ctx, p.Name, p.Arguments)
		resp.Result = map[string]any{
			"content": []map[string]any{{"type": "text", "text": res}},
			"isError": isErr,
		}
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("method not found: %s", req.Method)}
	}
	return resp
}

func (s *Server) tools() []toolDef {
	list := []toolDef{
		{
			Name:        "ax_list_sessions",
			Description: "List coding-agent Sessions across all configured harnesses with live status, Locations, context usage, and cost.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"archived": map[string]any{"type": "boolean", "description": "Include archived sessions."},
					"harness":  map[string]any{"type": "string", "description": "Filter by harness name (e.g. claude, codex, grok, agy, pi, opencode)."},
					"state":    map[string]any{"type": "string", "description": "Filter by state: live, working, waiting, or dormant."},
					"location": map[string]any{"type": "string", "description": "Filter by Layer-2 Location key."},
				},
			},
		},
		{
			Name:        "ax_search_transcripts",
			Description: "Full-text search across saved coding-agent conversation transcripts, titles, and directories.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query": map[string]any{"type": "string", "description": "Search query string."},
					"limit": map[string]any{"type": "integer", "description": "Max hits to return (default 50)."},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "ax_read_turns",
			Description: "Read recent user/assistant/tool conversation turns from a Session.",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":            map[string]any{"type": "string", "description": "Session key (host/id for peers) or unique local ID prefix."},
					"limit":         map[string]any{"type": "integer", "description": "Number of recent turns (default 20)."},
					"include_tools": map[string]any{"type": "boolean", "description": "Include tool outputs (default true)."},
				},
				"required": []string{"id"},
			},
		},
		{
			Name:        "ax_list_locations",
			Description: "List live and retained closed Layer-2 multiplexer Locations.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "ax_list_adapters",
			Description: "List built-in and external harness and multiplexer adapters.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			Name:        "ax_metrics",
			Description: "Report per-session token counts, duration, and cost metrics.",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		},
	}
	if !s.readOnly {
		list = append(list,
			toolDef{
				Name:        "ax_focus_session",
				Description: "Focus the active multiplexer Target running a live Session.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id": map[string]any{"type": "string", "description": "Local Session key or unique ID prefix."},
					},
					"required": []string{"id"},
				},
			},
			toolDef{
				Name:        "ax_send_message",
				Description: "Send text input or Ctrl-C interrupt to a live coding-agent Session through its multiplexer.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":        map[string]any{"type": "string", "description": "Local Session key or unique ID prefix."},
						"text":      map[string]any{"type": "string", "description": "Text to send."},
						"enter":     map[string]any{"type": "boolean", "description": "Press Enter after sending text (default true)."},
						"interrupt": map[string]any{"type": "boolean", "description": "Send Ctrl-C interrupt first."},
					},
					"required": []string{"id"},
				},
			},
			toolDef{
				Name:        "ax_update_metadata",
				Description: "Rename, group, label, or archive/unarchive a Session without touching transcripts.",
				InputSchema: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"id":            map[string]any{"type": "string", "description": "Local Session key or unique ID prefix."},
						"name":          map[string]any{"type": "string"},
						"group":         map[string]any{"type": "string"},
						"add_labels":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"remove_labels": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"archived":      map[string]any{"type": "boolean"},
					},
					"required": []string{"id"},
				},
			},
		)
	}
	return list
}

func (s *Server) callTool(ctx context.Context, name string, raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	switch name {
	case "ax_list_sessions":
		var a struct {
			Archived bool   `json:"archived"`
			Harness  string `json:"harness"`
			State    string `json:"state"`
			Location string `json:"location"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		snap, err := s.svc.Snapshot(ctx, service.ListOptions{
			IncludeArchived: a.Archived,
			ExcludeNonAgent: true,
			Harness:         a.Harness,
			State:           a.State,
			LocationKey:     a.Location,
		})
		return marshalResult(snap, err)

	case "ax_search_transcripts":
		var a struct {
			Query string `json:"query"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		hits, err := s.svc.Search(ctx, a.Query, a.Limit)
		return marshalResult(hits, err)

	case "ax_read_turns":
		var a struct {
			ID           string `json:"id"`
			Limit        int    `json:"limit"`
			IncludeTools *bool  `json:"include_tools"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		tools := true
		if a.IncludeTools != nil {
			tools = *a.IncludeTools
		}
		turns, err := s.svc.Turns(ctx, a.ID, a.Limit, tools)
		return marshalResult(turns, err)

	case "ax_list_locations":
		locs, err := s.svc.Locations(ctx)
		return marshalResult(locs, err)

	case "ax_list_adapters":
		ad, err := s.svc.Adapters(ctx)
		return marshalResult(ad, err)

	case "ax_metrics":
		m, err := s.svc.Metrics(ctx)
		return marshalResult(m, err)

	case "ax_focus_session":
		if s.readOnly {
			return "mcp server is running in read-only mode", true
		}
		var a struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		return marshalResult(map[string]any{"ok": true}, s.svc.Focus(ctx, a.ID))

	case "ax_send_message":
		if s.readOnly {
			return "mcp server is running in read-only mode", true
		}
		var a struct {
			ID        string `json:"id"`
			Text      string `json:"text"`
			Enter     *bool  `json:"enter"`
			Interrupt bool   `json:"interrupt"`
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		enter := true
		if a.Enter != nil {
			enter = *a.Enter
		}
		err := s.svc.Send(ctx, service.SendOptions{ID: a.ID, Text: a.Text, Enter: enter, Interrupt: a.Interrupt})
		return marshalResult(map[string]any{"ok": true}, err)

	case "ax_update_metadata":
		if s.readOnly {
			return "mcp server is running in read-only mode", true
		}
		var a struct {
			ID string `json:"id"`
			service.MetaPatch
		}
		if err := json.Unmarshal(raw, &a); err != nil {
			return err.Error(), true
		}
		return marshalResult(map[string]any{"ok": true}, s.svc.UpdateMeta(ctx, a.ID, a.MetaPatch))

	default:
		return fmt.Sprintf("unknown tool %q", name), true
	}
}

func marshalResult(v any, err error) (string, bool) {
	if err != nil {
		return err.Error(), true
	}
	b, mErr := json.Marshal(v)
	if mErr != nil {
		return mErr.Error(), true
	}
	return string(b), false
}
