// Command ax-mux-wezterm is a reference Layer-2 multiplexer adapter for AX
// driving WezTerm over `wezterm cli` IPC using AX's JSON-RPC 2.0 stdio
// adapter protocol (v1).
//
// Build and validate it with AX:
//
//	go build -o ~/.local/bin/ax-mux-wezterm ./examples/ax-mux-wezterm
//	ax adapter check ~/.local/bin/ax-mux-wezterm
//
// Then enable it in ~/.config/ax/config.toml:
//
//	[[adapter]]
//	name = "wezterm"
//	kind = "mux"
//	exec = ["~/.local/bin/ax-mux-wezterm"]
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const cmdTimeout = 5 * time.Second

type runner interface {
	Run(ctx context.Context, stdin string, args ...string) (string, error)
}

type execRunner struct {
	bin string
}

func (r execRunner) Run(ctx context.Context, stdin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.bin, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%s %s: %w: %s", r.bin, strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("%s %s: %w", r.bin, strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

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

type wezPane struct {
	WindowID  int    `json:"window_id"`
	TabID     int    `json:"tab_id"`
	PaneID    int    `json:"pane_id"`
	Workspace string `json:"workspace"`
	Title     string `json:"title"`
	TabTitle  string `json:"tab_title"`
	Cwd       string `json:"cwd"`
	IsActive  bool   `json:"is_active"`
}

type muxLocation struct {
	Instance  string `json:"instance,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Session   string `json:"session,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	Window    string `json:"window,omitempty"`
}

type muxPane struct {
	Location muxLocation `json:"location"`
	ID       string      `json:"id"`
	Window   string      `json:"window,omitempty"`
	Locator  string      `json:"locator,omitempty"`
	Cmd      string      `json:"cmd,omitempty"`
	Cwd      string      `json:"cwd,omitempty"`
}

type server struct {
	run    runner
	getenv func(string) string
	goos   string
}

func newServer(run runner) *server {
	return &server{
		run:    run,
		getenv: os.Getenv,
		goos:   runtime.GOOS,
	}
}

func (s *server) serve(r io.Reader, w io.Writer) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 4<<20)
	enc := json.NewEncoder(w)

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req rpcRequest
		if err := json.Unmarshal(line, &req); err != nil {
			_ = enc.Encode(rpcResponse{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error"},
			})
			continue
		}
		resp := s.handle(context.Background(), req)
		if err := enc.Encode(resp); err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *server) handle(ctx context.Context, req rpcRequest) rpcResponse {
	resp := rpcResponse{JSONRPC: "2.0", ID: req.ID}
	var (
		res any
		err error
	)
	switch req.Method {
	case "adapter/describe":
		res = map[string]any{
			"protocol_version": 1,
			"name":             "wezterm",
			"version":          "0.1.0",
			"kinds":            []string{"mux"},
			"capabilities":     []string{"inventory", "focus", "open", "place", "locations", "readScreen", "send", "close"},
			"description":      "WezTerm CLI IPC multiplexer adapter for AgentSwitch",
		}
	case "adapter/probe":
		res = s.probe(ctx)
	case "mux/inventory":
		res, err = s.inventory(ctx)
	case "mux/focus":
		res, err = s.focus(ctx, req.Params)
	case "mux/open":
		res, err = s.open(ctx, req.Params)
	case "mux/place":
		res, err = s.place(ctx, req.Params)
	case "mux/createLocation":
		res, err = s.createLocation(ctx, req.Params)
	case "mux/changeLocation":
		res, err = s.changeLocation(ctx, req.Params)
	case "mux/readScreen":
		res, err = s.readScreen(ctx, req.Params)
	case "mux/send":
		res, err = s.send(ctx, req.Params)
	case "mux/close":
		res, err = s.closePane(ctx, req.Params)
	default:
		resp.Error = &rpcError{Code: -32601, Message: fmt.Sprintf("method %q not found", req.Method)}
		return resp
	}
	if err != nil {
		resp.Error = &rpcError{Code: -32000, Message: err.Error()}
		return resp
	}
	resp.Result = res
	return resp
}

func (s *server) instance() string {
	return cmp.Or(s.getenv("WEZTERM_UNIX_SOCKET"), "local")
}

func (s *server) listPanes(ctx context.Context) ([]wezPane, error) {
	out, err := s.run.Run(ctx, "", "cli", "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	var panes []wezPane
	if err := json.Unmarshal([]byte(out), &panes); err != nil {
		return nil, fmt.Errorf("parse wezterm cli list output: %w", err)
	}
	return panes, nil
}

func (s *server) probe(ctx context.Context) map[string]any {
	verOut, _ := s.run.Run(ctx, "", "--version")
	ver := strings.TrimSpace(verOut)
	if _, err := s.listPanes(ctx); err != nil {
		return map[string]any{
			"available": false,
			"product":   "WezTerm",
			"version":   ver,
			"reason":    err.Error(),
		}
	}
	return map[string]any{
		"available": true,
		"product":   "WezTerm",
		"version":   ver,
	}
}

func (s *server) inventory(ctx context.Context) (map[string]any, error) {
	raw, err := s.listPanes(ctx)
	if err != nil {
		return nil, err
	}
	inst := s.instance()
	originPane := strings.TrimSpace(s.getenv("WEZTERM_PANE"))
	var origin muxLocation
	panes := make([]muxPane, 0, len(raw))
	locSeen := map[string]bool{}
	var locations []muxLocation

	for _, wp := range raw {
		ws := cmp.Or(strings.TrimSpace(wp.Workspace), "default")
		tabID := fmt.Sprintf("tab-%d", wp.TabID)
		tabName := cmp.Or(strings.TrimSpace(wp.TabTitle), strings.TrimSpace(wp.Title), tabID)
		paneID := strconv.Itoa(wp.PaneID)
		loc := muxLocation{
			Instance:  inst,
			SessionID: ws,
			Session:   ws,
			WindowID:  tabID,
			Window:    tabName,
		}
		locKey := loc.SessionID + "\x00" + loc.WindowID
		if !locSeen[locKey] {
			locSeen[locKey] = true
			locations = append(locations, loc)
		}
		if originPane != "" && paneID == originPane {
			origin = loc
		}
		panes = append(panes, muxPane{
			Location: loc,
			ID:       paneID,
			Window:   tabID,
			Locator:  fmt.Sprintf("%s/%d.%d", ws, wp.TabID, wp.PaneID),
			Cmd:      extractCmd(wp.Title),
			Cwd:      parseFileURI(wp.Cwd),
		})
	}

	return map[string]any{
		"scope":       "wezterm:" + inst,
		"complete":    true,
		"origin":      origin,
		"origin_pane": originPane,
		"locations":   locations,
		"panes":       panes,
		"parent_name": "workspace",
		"child_name":  "tab",
	}, nil
}

func (s *server) focus(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target   string      `json:"target"`
		Location muxLocation `json:"location"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	paneID := strings.TrimSpace(req.Target)
	if paneID == "" {
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		for _, wp := range panes {
			tabID := fmt.Sprintf("tab-%d", wp.TabID)
			ws := cmp.Or(strings.TrimSpace(wp.Workspace), "default")
			if req.Location.WindowID != "" && tabID == req.Location.WindowID {
				paneID = strconv.Itoa(wp.PaneID)
				break
			}
			if req.Location.WindowID == "" && req.Location.SessionID != "" && ws == req.Location.SessionID {
				paneID = strconv.Itoa(wp.PaneID)
				break
			}
		}
	}
	if paneID == "" {
		return nil, errors.New("wezterm focus: target pane or location not found")
	}
	if _, err := s.run.Run(ctx, "", "cli", "activate-pane", "--pane-id", paneID); err != nil {
		return nil, err
	}
	return map[string]any{"pane_id": paneID}, nil
}

func (s *server) shellCommand(cmd string) []string {
	if s.goos == "windows" {
		return []string{"cmd", "/C", cmd}
	}
	return []string{"/bin/sh", "-c", cmd}
}

func (s *server) open(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Dir       string `json:"dir"`
		Title     string `json:"title"`
		Command   string `json:"command"`
		SessionID string `json:"session_id"`
		Target    string `json:"target"`
		Focus     bool   `json:"focus"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("wezterm open: command is required")
	}
	args := []string{"cli", "spawn"}
	if req.Dir != "" {
		args = append(args, "--cwd", req.Dir)
	}
	if req.Target != "" {
		args = append(args, "--workspace", req.Target)
	}
	args = append(args, "--")
	args = append(args, s.shellCommand(req.Command)...)

	out, err := s.run.Run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	paneID := strings.TrimSpace(out)
	if paneID != "" && req.Title != "" {
		_, _ = s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", paneID, req.Title)
	}
	if paneID != "" && req.Focus {
		_, _ = s.run.Run(ctx, "", "cli", "activate-pane", "--pane-id", paneID)
	}
	return map[string]any{"pane_id": paneID}, nil
}

func (s *server) place(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Destination muxLocation `json:"destination"`
		Pane        string      `json:"pane"`
		Title       string      `json:"title"`
		Dir         string      `json:"dir"`
		Command     string      `json:"command"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Pane) != "" {
		return nil, errors.New("wezterm adapter cannot move an existing live pane between tabs/workspaces")
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("wezterm place: command is required")
	}
	ws := cmp.Or(req.Destination.Session, req.Destination.SessionID, "default")
	if req.Destination.WindowID != "" {
		// Split an existing pane inside the exact requested destination tab.
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		var targetPane string
		for _, wp := range panes {
			if fmt.Sprintf("tab-%d", wp.TabID) == req.Destination.WindowID {
				targetPane = strconv.Itoa(wp.PaneID)
				break
			}
		}
		if targetPane == "" {
			return nil, fmt.Errorf("wezterm place: destination tab %q not found", req.Destination.WindowID)
		}
		args := []string{"cli", "split-pane", "--pane-id", targetPane}
		if req.Dir != "" {
			args = append(args, "--cwd", req.Dir)
		}
		args = append(args, "--")
		args = append(args, s.shellCommand(req.Command)...)
		out, err := s.run.Run(ctx, "", args...)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"location": req.Destination,
			"pane_id":  strings.TrimSpace(out),
		}, nil
	}

	args := []string{"cli", "spawn", "--workspace", ws}
	if req.Dir != "" {
		args = append(args, "--cwd", req.Dir)
	}
	args = append(args, "--")
	args = append(args, s.shellCommand(req.Command)...)
	out, err := s.run.Run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	paneID := strings.TrimSpace(out)
	if paneID != "" && req.Title != "" {
		_, _ = s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", paneID, req.Title)
	}
	loc := s.locatePane(ctx, paneID, ws, req.Title)
	return map[string]any{"location": loc, "pane_id": paneID}, nil
}

func (s *server) createLocation(ctx context.Context, raw json.RawMessage) (muxLocation, error) {
	var req struct {
		Parent muxLocation `json:"parent"`
		Name   string      `json:"name"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return muxLocation{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return muxLocation{}, errors.New("wezterm createLocation: name is required")
	}
	ws := cmp.Or(req.Parent.Session, req.Parent.SessionID, name)
	args := []string{"cli", "spawn", "--workspace", ws}
	out, err := s.run.Run(ctx, "", args...)
	if err != nil {
		return muxLocation{}, err
	}
	paneID := strings.TrimSpace(out)
	if req.Parent.SessionID != "" || req.Parent.Session != "" {
		if paneID != "" {
			_, _ = s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", paneID, name)
		}
		return s.locatePane(ctx, paneID, ws, name), nil
	}
	return s.locatePane(ctx, paneID, ws, ""), nil
}

func (s *server) changeLocation(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Location muxLocation `json:"location"`
		Verb     string      `json:"verb"`
		Value    string      `json:"value"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	switch req.Verb {
	case "rename":
		if req.Location.WindowID == "" {
			ws := cmp.Or(req.Location.Session, req.Location.SessionID)
			if ws == "" || strings.TrimSpace(req.Value) == "" {
				return nil, errors.New("wezterm rename workspace: source and new name required")
			}
			_, err := s.run.Run(ctx, "", "cli", "rename-workspace", "--workspace", ws, req.Value)
			return map[string]any{"ok": err == nil}, err
		}
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		for _, wp := range panes {
			if fmt.Sprintf("tab-%d", wp.TabID) == req.Location.WindowID {
				_, err := s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", strconv.Itoa(wp.PaneID), req.Value)
				return map[string]any{"ok": err == nil}, err
			}
		}
		return nil, fmt.Errorf("wezterm rename: tab %q not found", req.Location.WindowID)
	case "close":
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		closed := 0
		for _, wp := range panes {
			ws := cmp.Or(strings.TrimSpace(wp.Workspace), "default")
			tabID := fmt.Sprintf("tab-%d", wp.TabID)
			match := (req.Location.WindowID != "" && tabID == req.Location.WindowID) ||
				(req.Location.WindowID == "" && req.Location.SessionID != "" && ws == req.Location.SessionID)
			if match {
				if _, err := s.run.Run(ctx, "", "cli", "kill-pane", "--pane-id", strconv.Itoa(wp.PaneID)); err != nil {
					return nil, err
				}
				closed++
			}
		}
		if closed == 0 {
			return nil, fmt.Errorf("wezterm close: location %q not found", req.Location.WindowID)
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, fmt.Errorf("wezterm does not support location action %q", req.Verb)
	}
}

func (s *server) readScreen(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Target) == "" {
		return nil, errors.New("wezterm readScreen: target pane_id required")
	}
	out, err := s.run.Run(ctx, "", "cli", "get-text", "--pane-id", req.Target)
	if err != nil {
		return nil, err
	}
	return map[string]any{"text": out}, nil
}

func (s *server) send(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target string `json:"target"`
		Text   string `json:"text"`
		Enter  bool   `json:"enter"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Target) == "" {
		return nil, errors.New("wezterm send: target pane_id required")
	}
	payload := req.Text
	if req.Enter {
		payload += "\r"
	}
	if _, err := s.run.Run(ctx, payload, "cli", "send-text", "--pane-id", req.Target, "--no-paste"); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (s *server) closePane(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Target) == "" {
		return nil, errors.New("wezterm close: target pane_id required")
	}
	if _, err := s.run.Run(ctx, "", "cli", "kill-pane", "--pane-id", req.Target); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (s *server) locatePane(ctx context.Context, paneID, fallbackWS, fallbackTitle string) muxLocation {
	inst := s.instance()
	if paneID != "" {
		if panes, err := s.listPanes(ctx); err == nil {
			for _, wp := range panes {
				if strconv.Itoa(wp.PaneID) == paneID {
					ws := cmp.Or(strings.TrimSpace(wp.Workspace), fallbackWS, "default")
					tabID := fmt.Sprintf("tab-%d", wp.TabID)
					return muxLocation{
						Instance:  inst,
						SessionID: ws,
						Session:   ws,
						WindowID:  tabID,
						Window:    cmp.Or(strings.TrimSpace(wp.TabTitle), fallbackTitle, tabID),
					}
				}
			}
		}
	}
	ws := cmp.Or(fallbackWS, "default")
	return muxLocation{
		Instance:  inst,
		SessionID: ws,
		Session:   ws,
		WindowID:  "tab-" + cmp.Or(paneID, "0"),
		Window:    cmp.Or(fallbackTitle, "tab"),
	}
}

func parseFileURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.HasPrefix(raw, "file://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	path := u.Path
	// Handle file:///C:/Users/... on Windows.
	if len(path) >= 3 && path[0] == '/' && path[2] == ':' {
		path = path[1:]
	}
	return filepath.ToSlash(filepath.Clean(path))
}

func extractCmd(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	fields := strings.Fields(title)
	if len(fields) == 0 {
		return ""
	}
	return filepath.Base(fields[0])
}

func main() {
	bin := cmp.Or(os.Getenv("WEZTERM_BIN"), "wezterm")
	srv := newServer(execRunner{bin: bin})
	if err := srv.serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ax-mux-wezterm:", err)
		os.Exit(1)
	}
}
