// Command ax-mux-wezterm is a reference Layer-2 multiplexer adapter for AX
// driving WezTerm over `wezterm cli` IPC using AX's JSON-RPC 2.0 stdio
// adapter protocol (v1).
//
// Build and validate it with AX:
//
//	go build -o ~/.local/bin/ax-mux-wezterm ./adapters/ax-mux-wezterm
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
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
)

const cmdTimeout = 5 * time.Second

type runner interface {
	Run(ctx context.Context, stdin string, args ...string) (string, error)
}

type execRunner struct{ bin string }

func (r execRunner) Run(ctx context.Context, stdin string, args ...string) (string, error) {
	return adapter.RunCommand(ctx, cmdTimeout, stdin, r.bin, args...)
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

func (wp wezPane) ws() string    { return cmp.Or(strings.TrimSpace(wp.Workspace), "default") }
func (wp wezPane) tabID() string { return fmt.Sprintf("tab-%d", wp.TabID) }
func (wp wezPane) id() string    { return strconv.Itoa(wp.PaneID) }

func (wp wezPane) location(inst, fallbackWS, fallbackTitle string) adapter.MuxLocation {
	ws, tabID := cmp.Or(strings.TrimSpace(wp.Workspace), fallbackWS, "default"), wp.tabID()
	return adapter.MuxLocation{
		Instance: inst, SessionID: ws, Session: ws, WindowID: tabID,
		Window: cmp.Or(strings.TrimSpace(wp.TabTitle), fallbackTitle, tabID),
	}
}

type server struct {
	run    runner
	getenv func(string) string
	goos   string
}

func newServer(run runner) *server {
	return &server{run: run, getenv: os.Getenv, goos: runtime.GOOS}
}

func (s *server) serve(r io.Reader, w io.Writer) error {
	return adapter.ServeStdio(context.Background(), r, w, s.dispatch)
}

func (s *server) handle(ctx context.Context, req adapter.RPCRequest) adapter.RPCResponse {
	return adapter.HandleRPC(ctx, req, s.dispatch)
}

func (s *server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, error) {
	switch method {
	case adapter.MethodDescribe:
		return map[string]any{
			"protocol_version": adapter.ProtocolVersion, "name": "wezterm", "version": "0.1.0",
			"kinds":        []string{adapter.KindMux},
			"capabilities": []string{"inventory", "focus", "open", "place", "locations", "readScreen", "send", "close"},
			"description":  "AgentSwitch Client adapter for WezTerm CLI IPC",
		}, nil
	case adapter.MethodProbe:
		return s.probe(ctx), nil
	case adapter.MethodMuxInventory:
		return s.inventory(ctx)
	case adapter.MethodMuxFocus:
		return s.focus(ctx, params)
	case adapter.MethodMuxOpen:
		return s.open(ctx, params)
	case adapter.MethodMuxPlace:
		return s.place(ctx, params)
	case adapter.MethodMuxCreateLocation:
		return s.createLocation(ctx, params)
	case adapter.MethodMuxChangeLocation:
		return s.changeLocation(ctx, params)
	case adapter.MethodMuxReadScreen:
		return s.readScreen(ctx, params)
	case adapter.MethodMuxSend:
		return s.send(ctx, params)
	case adapter.MethodMuxClose:
		return s.closePane(ctx, params)
	default:
		return nil, adapter.MethodNotFoundError{Method: method}
	}
}

func decodeParams[T any](raw json.RawMessage) (T, error) {
	var v T
	return v, json.Unmarshal(raw, &v)
}

func (s *server) instance() string { return cmp.Or(s.getenv("WEZTERM_UNIX_SOCKET"), "local") }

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

func (s *server) findTabPane(ctx context.Context, tabID string) (string, error) {
	panes, err := s.listPanes(ctx)
	if err != nil {
		return "", err
	}
	for _, wp := range panes {
		if wp.tabID() == tabID {
			return wp.id(), nil
		}
	}
	return "", nil
}

func (s *server) shellCommand(cmd string) []string {
	if s.goos == "windows" {
		return []string{"cmd", "/C", cmd}
	}
	return []string{"/bin/sh", "-c", cmd}
}

func (s *server) spawn(ctx context.Context, ws, dir, cmd, title string, wsFirst bool) (string, error) {
	args := []string{"cli", "spawn"}
	if wsFirst && ws != "" {
		args = append(args, "--workspace", ws)
	}
	if dir != "" {
		args = append(args, "--cwd", dir)
	}
	if !wsFirst && ws != "" {
		args = append(args, "--workspace", ws)
	}
	if cmd != "" {
		args = append(args, append([]string{"--"}, s.shellCommand(cmd)...)...)
	}
	out, err := s.run.Run(ctx, "", args...)
	if err != nil {
		return "", err
	}
	paneID := strings.TrimSpace(out)
	if paneID != "" && title != "" {
		_, _ = s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", paneID, title)
	}
	return paneID, nil
}

func (s *server) probe(ctx context.Context) map[string]any {
	verOut, _ := s.run.Run(ctx, "", "--version")
	ver := strings.TrimSpace(verOut)
	if _, err := s.listPanes(ctx); err != nil {
		return map[string]any{"available": false, "product": "WezTerm", "version": ver, "reason": err.Error()}
	}
	return map[string]any{"available": true, "product": "WezTerm", "version": ver}
}

func (s *server) inventory(ctx context.Context) (map[string]any, error) {
	raw, err := s.listPanes(ctx)
	if err != nil {
		return nil, err
	}
	inst, originPane := s.instance(), strings.TrimSpace(s.getenv("WEZTERM_PANE"))
	var origin adapter.MuxLocation
	panes := make([]adapter.MuxPane, 0, len(raw))
	locSeen := map[string]bool{}
	var locations []adapter.MuxLocation

	for _, wp := range raw {
		paneID, tabID := wp.id(), wp.tabID()
		loc := wp.location(inst, "", strings.TrimSpace(wp.Title))
		if key := loc.SessionID + "\x00" + loc.WindowID; !locSeen[key] {
			locSeen[key] = true
			locations = append(locations, loc)
		}
		if originPane != "" && paneID == originPane {
			origin = loc
		}
		panes = append(panes, adapter.MuxPane{
			Location: loc, ID: paneID, Window: tabID,
			Locator: fmt.Sprintf("%s/%d.%d", loc.SessionID, wp.TabID, wp.PaneID),
			Cmd:     extractCmd(wp.Title), Cwd: parseFileURI(wp.Cwd),
		})
	}
	return map[string]any{
		"scope": "wezterm:" + inst, "complete": true, "origin": origin, "origin_pane": originPane,
		"locations": locations, "panes": panes, "parent_name": "workspace", "child_name": "tab",
	}, nil
}

func (s *server) focus(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	req, err := decodeParams[adapter.MuxFocusRequest](raw)
	if err != nil {
		return nil, err
	}
	paneID := strings.TrimSpace(req.Target)
	if paneID == "" {
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		for _, wp := range panes {
			if (req.Location.WindowID != "" && wp.tabID() == req.Location.WindowID) ||
				(req.Location.WindowID == "" && req.Location.SessionID != "" && wp.ws() == req.Location.SessionID) {
				paneID = wp.id()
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

func (s *server) open(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	req, err := decodeParams[adapter.MuxOpenRequest](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("wezterm open: command is required")
	}
	paneID, err := s.spawn(ctx, req.Target, req.Dir, req.Command, req.Title, false)
	if err != nil {
		return nil, err
	}
	if paneID != "" && req.Focus {
		_, _ = s.run.Run(ctx, "", "cli", "activate-pane", "--pane-id", paneID)
	}
	return map[string]any{"pane_id": paneID}, nil
}

func (s *server) place(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	req, err := decodeParams[adapter.MuxPlaceRequest](raw)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Pane) != "" {
		return nil, errors.New("wezterm adapter cannot move an existing live pane between tabs/workspaces")
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("wezterm place: command is required")
	}
	if req.Destination.WindowID != "" {
		// Split an existing pane inside the exact requested destination tab.
		targetPane, err := s.findTabPane(ctx, req.Destination.WindowID)
		if err != nil {
			return nil, err
		}
		if targetPane == "" {
			return nil, fmt.Errorf("wezterm place: destination tab %q not found", req.Destination.WindowID)
		}
		args := []string{"cli", "split-pane", "--pane-id", targetPane}
		if req.Dir != "" {
			args = append(args, "--cwd", req.Dir)
		}
		out, err := s.run.Run(ctx, "", append(args, append([]string{"--"}, s.shellCommand(req.Command)...)...)...)
		if err != nil {
			return nil, err
		}
		return map[string]any{"location": req.Destination, "pane_id": strings.TrimSpace(out)}, nil
	}
	ws := cmp.Or(req.Destination.Session, req.Destination.SessionID, "default")
	paneID, err := s.spawn(ctx, ws, req.Dir, req.Command, req.Title, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{"location": s.locatePane(ctx, paneID, ws, req.Title), "pane_id": paneID}, nil
}

func (s *server) createLocation(ctx context.Context, raw json.RawMessage) (adapter.MuxLocation, error) {
	req, err := decodeParams[adapter.MuxCreateLocationRequest](raw)
	if err != nil {
		return adapter.MuxLocation{}, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return adapter.MuxLocation{}, errors.New("wezterm createLocation: name is required")
	}
	ws := cmp.Or(req.Parent.Session, req.Parent.SessionID, name)
	title := ""
	if req.Parent.SessionID != "" || req.Parent.Session != "" {
		title = name
	}
	paneID, err := s.spawn(ctx, ws, "", "", title, true)
	if err != nil {
		return adapter.MuxLocation{}, err
	}
	return s.locatePane(ctx, paneID, ws, title), nil
}

func (s *server) changeLocation(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	req, err := decodeParams[adapter.MuxChangeLocationRequest](raw)
	if err != nil {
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
		paneID, err := s.findTabPane(ctx, req.Location.WindowID)
		if err != nil {
			return nil, err
		}
		if paneID == "" {
			return nil, fmt.Errorf("wezterm rename: tab %q not found", req.Location.WindowID)
		}
		_, err = s.run.Run(ctx, "", "cli", "set-tab-title", "--pane-id", paneID, req.Value)
		return map[string]any{"ok": err == nil}, err
	case "close":
		panes, err := s.listPanes(ctx)
		if err != nil {
			return nil, err
		}
		closed := 0
		for _, wp := range panes {
			if (req.Location.WindowID != "" && wp.tabID() == req.Location.WindowID) ||
				(req.Location.WindowID == "" && req.Location.SessionID != "" && wp.ws() == req.Location.SessionID) {
				if _, err := s.run.Run(ctx, "", "cli", "kill-pane", "--pane-id", wp.id()); err != nil {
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
	req, err := decodeParams[adapter.MuxReadScreenRequest](raw)
	if err != nil {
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
	req, err := decodeParams[adapter.MuxSendRequest](raw)
	if err != nil {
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
	req, err := decodeParams[adapter.MuxCloseRequest](raw)
	if err != nil {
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

func (s *server) locatePane(ctx context.Context, paneID, fallbackWS, fallbackTitle string) adapter.MuxLocation {
	inst := s.instance()
	if paneID != "" {
		if panes, err := s.listPanes(ctx); err == nil {
			for _, wp := range panes {
				if wp.id() == paneID {
					return wp.location(inst, fallbackWS, fallbackTitle)
				}
			}
		}
	}
	ws := cmp.Or(fallbackWS, "default")
	return adapter.MuxLocation{
		Instance: inst, SessionID: ws, Session: ws,
		WindowID: "tab-" + cmp.Or(paneID, "0"), Window: cmp.Or(fallbackTitle, "tab"),
	}
}

func parseFileURI(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !strings.HasPrefix(raw, "file://") {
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
	if fields := strings.Fields(strings.TrimSpace(title)); len(fields) > 0 {
		return filepath.Base(fields[0])
	}
	return ""
}

func main() {
	bin := cmp.Or(os.Getenv("WEZTERM_BIN"), "wezterm")
	if err := newServer(execRunner{bin: bin}).serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ax-mux-wezterm:", err)
		os.Exit(1)
	}
}
