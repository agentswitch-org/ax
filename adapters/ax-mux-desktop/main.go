// Command ax-mux-desktop is a reference Layer-2 multiplexer adapter for AX
// treating desktop window managers and GUI terminals as multiplexers over AX's
// JSON-RPC 2.0 stdio adapter protocol (v1).
//
// Supported backends (--backend auto|hyprland|sway|aerospace|wt):
//   - hyprland  (Linux Wayland: hyprctl -j clients / dispatch focuswindow / closewindow / exec)
//   - sway      (Linux Sway/i3: swaymsg / i3-msg -t get_tree / focus / kill / exec)
//   - aerospace (macOS tiling WM: aerospace list-windows --json / focus / close)
//   - wt        (Windows Terminal: wt new-tab; honestly advertises "open" only)
//
// Desktop WMs advertise only the capabilities they genuinely support
// (inventory, focus, open, close for tiling WMs; open only for wt) and never
// fabricate readScreen or send support.
//
// Build and validate:
//
//	go build -o ~/.local/bin/ax-mux-desktop ./adapters/ax-mux-desktop
//	ax adapter check ~/.local/bin/ax-mux-desktop
//
// Enable alongside tmux in ~/.config/ax/config.toml:
//
//	muxes = ["tmux", "desktop"]
//
//	[[adapter]]
//	name = "desktop"
//	kind = "mux"
//	exec = ["~/.local/bin/ax-mux-desktop", "--backend", "auto"]
package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const cmdTimeout = 5 * time.Second

type runner interface {
	Run(ctx context.Context, bin string, args ...string) (string, error)
	LookPath(bin string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, bin string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg != "" {
			return "", fmt.Errorf("%s %s: %w: %s", bin, strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("%s %s: %w", bin, strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func (execRunner) LookPath(bin string) (string, error) {
	return exec.LookPath(bin)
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
	PID      int         `json:"pid,omitempty"`
}

type server struct {
	requestedBackend string
	run              runner
	getenv           func(string) string
	goos             string
}

func newServer(backend string, run runner) *server {
	return &server{
		requestedBackend: strings.ToLower(strings.TrimSpace(backend)),
		run:              run,
		getenv:           os.Getenv,
		goos:             runtime.GOOS,
	}
}

func (s *server) detectBackend() string {
	switch s.requestedBackend {
	case "hyprland", "sway", "aerospace", "wt":
		return s.requestedBackend
	}
	if s.getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" {
		if _, err := s.run.LookPath("hyprctl"); err == nil {
			return "hyprland"
		}
	}
	if s.getenv("SWAYSOCK") != "" {
		if _, err := s.run.LookPath("swaymsg"); err == nil {
			return "sway"
		}
	}
	if s.getenv("I3SOCK") != "" {
		if _, err := s.run.LookPath("i3-msg"); err == nil {
			return "sway"
		}
	}
	if s.goos == "darwin" {
		if _, err := s.run.LookPath("aerospace"); err == nil {
			return "aerospace"
		}
	}
	if s.getenv("WT_SESSION") != "" || s.goos == "windows" {
		if _, err := s.run.LookPath("wt"); err == nil {
			return "wt"
		}
		if _, err := s.run.LookPath("wt.exe"); err == nil {
			return "wt"
		}
	}
	return ""
}

func (s *server) capabilities(backend string) []string {
	switch backend {
	case "hyprland", "sway", "aerospace":
		return []string{"inventory", "focus", "open", "close"}
	case "wt":
		return []string{"open"}
	default:
		return []string{"inventory", "focus", "open", "close"}
	}
}

func (s *server) swayBinary() string {
	if s.getenv("SWAYSOCK") != "" {
		return "swaymsg"
	}
	if s.getenv("I3SOCK") != "" {
		return "i3-msg"
	}
	if _, err := s.run.LookPath("swaymsg"); err == nil {
		return "swaymsg"
	}
	return "i3-msg"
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
	backend := s.detectBackend()
	var (
		res any
		err error
	)
	switch req.Method {
	case "adapter/describe":
		res = map[string]any{
			"protocol_version": 1,
			"name":             "desktop",
			"version":          "0.1.0",
			"kinds":            []string{"mux"},
			"capabilities":     s.capabilities(backend),
			"description":      "Desktop window manager / GUI terminal Layer-2 multiplexer adapter for AgentSwitch (Hyprland, Sway/i3, AeroSpace, Windows Terminal)",
		}
	case "adapter/probe":
		res = s.probe(ctx, backend)
	case "mux/inventory":
		res, err = s.inventory(ctx, backend)
	case "mux/focus":
		res, err = s.focus(ctx, backend, req.Params)
	case "mux/open":
		res, err = s.open(ctx, backend, req.Params)
	case "mux/close":
		res, err = s.closeWindow(ctx, backend, req.Params)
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

func (s *server) probe(ctx context.Context, backend string) map[string]any {
	switch backend {
	case "hyprland":
		if _, err := s.run.Run(ctx, "hyprctl", "-j", "clients"); err != nil {
			return map[string]any{"available": false, "product": "Hyprland", "reason": err.Error()}
		}
		ver, _ := s.run.Run(ctx, "hyprctl", "version")
		return map[string]any{
			"available":    true,
			"product":      "Hyprland",
			"version":      firstLine(ver),
			"capabilities": s.capabilities("hyprland"),
		}
	case "sway":
		bin := s.swayBinary()
		if _, err := s.run.Run(ctx, bin, "-t", "get_tree"); err != nil {
			return map[string]any{"available": false, "product": bin, "reason": err.Error()}
		}
		return map[string]any{
			"available":    true,
			"product":      cmp.Or(bin, "sway"),
			"capabilities": s.capabilities("sway"),
		}
	case "aerospace":
		if _, err := s.run.Run(ctx, "aerospace", "list-windows", "--all", "--json"); err != nil {
			return map[string]any{"available": false, "product": "AeroSpace", "reason": err.Error()}
		}
		ver, _ := s.run.Run(ctx, "aerospace", "--version")
		return map[string]any{
			"available":    true,
			"product":      "AeroSpace",
			"version":      firstLine(ver),
			"capabilities": s.capabilities("aerospace"),
		}
	case "wt":
		wtBin := "wt"
		if _, err := s.run.LookPath("wt"); err != nil {
			if _, err2 := s.run.LookPath("wt.exe"); err2 != nil {
				return map[string]any{"available": false, "product": "Windows Terminal", "reason": "wt not found in PATH"}
			}
			wtBin = "wt.exe"
		}
		return map[string]any{
			"available":    true,
			"product":      "Windows Terminal (" + wtBin + ")",
			"capabilities": s.capabilities("wt"),
		}
	default:
		return map[string]any{
			"available": false,
			"product":   "desktop",
			"reason":    "no supported desktop WM detected (hyprland, sway/i3, aerospace, wt)",
		}
	}
}

func (s *server) inventory(ctx context.Context, backend string) (map[string]any, error) {
	switch backend {
	case "hyprland":
		return s.hyprlandInventory(ctx)
	case "sway":
		return s.swayInventory(ctx)
	case "aerospace":
		return s.aerospaceInventory(ctx)
	case "wt":
		return nil, errors.New("Windows Terminal does not expose a live window/pane inventory IPC")
	default:
		return nil, errors.New("no active desktop WM backend available")
	}
}

type hyprClient struct {
	Address        string `json:"address"`
	PID            int    `json:"pid"`
	Class          string `json:"class"`
	Title          string `json:"title"`
	FocusHistoryID int    `json:"focusHistoryID"`
	Workspace      struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"workspace"`
}

func (s *server) hyprlandInventory(ctx context.Context) (map[string]any, error) {
	out, err := s.run.Run(ctx, "hyprctl", "-j", "clients")
	if err != nil {
		return nil, err
	}
	var clients []hyprClient
	if err := json.Unmarshal([]byte(out), &clients); err != nil {
		return nil, fmt.Errorf("parse hyprctl clients: %w", err)
	}
	inst := cmp.Or(s.getenv("HYPRLAND_INSTANCE_SIGNATURE"), "local")
	var (
		origin     muxLocation
		originPane string
		locations  []muxLocation
		panes      []muxPane
	)
	for _, c := range clients {
		if c.Address == "" {
			continue
		}
		wsID := strconv.Itoa(c.Workspace.ID)
		wsName := cmp.Or(strings.TrimSpace(c.Workspace.Name), "ws-"+wsID)
		title := cmp.Or(strings.TrimSpace(c.Title), strings.TrimSpace(c.Class), c.Address)
		loc := muxLocation{
			Instance:  "hyprland:" + inst,
			SessionID: wsID,
			Session:   wsName,
			WindowID:  c.Address,
			Window:    title,
		}
		locations = append(locations, loc)
		if c.FocusHistoryID == 0 && originPane == "" {
			origin = loc
			originPane = c.Address
		}
		panes = append(panes, muxPane{
			Location: loc,
			ID:       c.Address,
			Window:   c.Address,
			Locator:  wsName + "/" + c.Address,
			Cmd:      strings.TrimSpace(c.Class),
			PID:      c.PID,
		})
	}
	return map[string]any{
		"scope":       "desktop:hyprland:" + inst,
		"complete":    true,
		"origin":      origin,
		"origin_pane": originPane,
		"locations":   locations,
		"panes":       panes,
		"parent_name": "workspace",
		"child_name":  "window",
	}, nil
}

type swayNode struct {
	ID               int64      `json:"id"`
	Type             string     `json:"type"`
	Name             string     `json:"name"`
	PID              int        `json:"pid"`
	AppID            string     `json:"app_id"`
	Focused          bool       `json:"focused"`
	Nodes            []swayNode `json:"nodes"`
	FloatingNodes    []swayNode `json:"floating_nodes"`
	WindowProperties struct {
		Class string `json:"class"`
	} `json:"window_properties"`
}

func (s *server) swayInventory(ctx context.Context) (map[string]any, error) {
	bin := s.swayBinary()
	out, err := s.run.Run(ctx, bin, "-t", "get_tree")
	if err != nil {
		return nil, err
	}
	var root swayNode
	if err := json.Unmarshal([]byte(out), &root); err != nil {
		return nil, fmt.Errorf("parse %s get_tree: %w", bin, err)
	}
	inst := cmp.Or(s.getenv("SWAYSOCK"), s.getenv("I3SOCK"), "local")
	var (
		origin     muxLocation
		originPane string
		locations  []muxLocation
		panes      []muxPane
	)
	var walk func(node swayNode, wsID, wsName string)
	walk = func(node swayNode, wsID, wsName string) {
		if node.Type == "workspace" {
			wsID = strconv.FormatInt(node.ID, 10)
			wsName = cmp.Or(strings.TrimSpace(node.Name), wsID)
		}
		isLeaf := len(node.Nodes) == 0 && len(node.FloatingNodes) == 0 &&
			(node.Type == "con" || node.Type == "floating_con") &&
			(node.PID > 0 || node.AppID != "" || node.WindowProperties.Class != "")
		if isLeaf && wsID != "" {
			conID := strconv.FormatInt(node.ID, 10)
			cmd := cmp.Or(strings.TrimSpace(node.AppID), strings.TrimSpace(node.WindowProperties.Class))
			title := cmp.Or(strings.TrimSpace(node.Name), cmd, conID)
			loc := muxLocation{
				Instance:  "sway:" + inst,
				SessionID: wsID,
				Session:   wsName,
				WindowID:  conID,
				Window:    title,
			}
			locations = append(locations, loc)
			if node.Focused {
				origin = loc
				originPane = conID
			}
			panes = append(panes, muxPane{
				Location: loc,
				ID:       conID,
				Window:   conID,
				Locator:  wsName + "/" + conID,
				Cmd:      cmd,
				PID:      node.PID,
			})
			return
		}
		for _, child := range node.Nodes {
			walk(child, wsID, wsName)
		}
		for _, child := range node.FloatingNodes {
			walk(child, wsID, wsName)
		}
	}
	walk(root, "", "")
	return map[string]any{
		"scope":       "desktop:sway:" + inst,
		"complete":    true,
		"origin":      origin,
		"origin_pane": originPane,
		"locations":   locations,
		"panes":       panes,
		"parent_name": "workspace",
		"child_name":  "window",
	}, nil
}

type aeroWindow struct {
	WindowID    int    `json:"window-id"`
	Workspace   string `json:"workspace"`
	AppName     string `json:"app-name"`
	WindowTitle string `json:"window-title"`
	AppPID      int    `json:"app-pid"`
}

func (s *server) aerospaceInventory(ctx context.Context) (map[string]any, error) {
	out, err := s.run.Run(ctx, "aerospace", "list-windows", "--all", "--json", "--format", "%{window-id}%{workspace}%{app-name}%{window-title}%{app-pid}")
	if err != nil {
		return nil, err
	}
	var wins []aeroWindow
	if err := json.Unmarshal([]byte(out), &wins); err != nil {
		return nil, fmt.Errorf("parse aerospace windows: %w", err)
	}
	focusedID := ""
	if focOut, err := s.run.Run(ctx, "aerospace", "list-windows", "--focused", "--json", "--format", "%{window-id}"); err == nil {
		var foc []aeroWindow
		if json.Unmarshal([]byte(focOut), &foc) == nil && len(foc) > 0 {
			focusedID = strconv.Itoa(foc[0].WindowID)
		}
	}
	var (
		origin     muxLocation
		originPane string
		locations  []muxLocation
		panes      []muxPane
	)
	for _, w := range wins {
		winID := strconv.Itoa(w.WindowID)
		ws := cmp.Or(strings.TrimSpace(w.Workspace), "default")
		title := cmp.Or(strings.TrimSpace(w.WindowTitle), strings.TrimSpace(w.AppName), winID)
		loc := muxLocation{
			Instance:  "aerospace:local",
			SessionID: ws,
			Session:   ws,
			WindowID:  winID,
			Window:    title,
		}
		locations = append(locations, loc)
		if focusedID != "" && winID == focusedID {
			origin = loc
			originPane = winID
		}
		panes = append(panes, muxPane{
			Location: loc,
			ID:       winID,
			Window:   winID,
			Locator:  ws + "/" + winID,
			Cmd:      strings.TrimSpace(w.AppName),
			PID:      w.AppPID,
		})
	}
	return map[string]any{
		"scope":       "desktop:aerospace:local",
		"complete":    true,
		"origin":      origin,
		"origin_pane": originPane,
		"locations":   locations,
		"panes":       panes,
		"parent_name": "workspace",
		"child_name":  "window",
	}, nil
}

func (s *server) focus(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target   string      `json:"target"`
		Location muxLocation `json:"location"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	target := cmp.Or(strings.TrimSpace(req.Target), strings.TrimSpace(req.Location.WindowID))
	if target == "" {
		return nil, errors.New("desktop focus: window target or location.window_id required")
	}
	switch backend {
	case "hyprland":
		if _, err := s.run.Run(ctx, "hyprctl", "dispatch", "focuswindow", "address:"+target); err != nil {
			return nil, err
		}
		return map[string]any{"pane_id": target}, nil
	case "sway":
		if _, err := s.run.Run(ctx, s.swayBinary(), fmt.Sprintf("[con_id=%s] focus", target)); err != nil {
			return nil, err
		}
		return map[string]any{"pane_id": target}, nil
	case "aerospace":
		if _, err := s.run.Run(ctx, "aerospace", "focus", "--window-id", target); err != nil {
			return nil, err
		}
		return map[string]any{"pane_id": target}, nil
	default:
		return nil, fmt.Errorf("desktop backend %q does not support focusing windows", backend)
	}
}

func (s *server) closeWindow(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Target string `json:"target"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return nil, errors.New("desktop close: window target required")
	}
	switch backend {
	case "hyprland":
		if _, err := s.run.Run(ctx, "hyprctl", "dispatch", "closewindow", "address:"+target); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "sway":
		if _, err := s.run.Run(ctx, s.swayBinary(), fmt.Sprintf("[con_id=%s] kill", target)); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "aerospace":
		if _, err := s.run.Run(ctx, "aerospace", "close", "--window-id", target); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, fmt.Errorf("desktop backend %q does not support closing windows", backend)
	}
}

func (s *server) open(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req struct {
		Dir     string `json:"dir"`
		Title   string `json:"title"`
		Command string `json:"command"`
		Target  string `json:"target"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("desktop open: command is required")
	}
	if strings.TrimSpace(req.Target) != "" {
		return nil, fmt.Errorf("desktop backend %q does not support targeting %q", backend, req.Target)
	}
	switch backend {
	case "wt":
		wtBin := "wt"
		if _, err := s.run.LookPath("wt"); err != nil {
			wtBin = "wt.exe"
		}
		args := []string{"-w", "0", "new-tab"}
		if req.Dir != "" {
			args = append(args, "-d", req.Dir)
		}
		if req.Title != "" {
			args = append(args, "--title", req.Title)
		}
		args = append(args, "cmd", "/C", req.Command)
		if _, err := s.run.Run(ctx, wtBin, args...); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "hyprland":
		termCmd := s.linuxTerminalCommand(req.Dir, req.Command)
		if _, err := s.run.Run(ctx, "hyprctl", "dispatch", "exec", termCmd); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "sway":
		termCmd := s.linuxTerminalCommand(req.Dir, req.Command)
		if _, err := s.run.Run(ctx, s.swayBinary(), "exec", termCmd); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	case "aerospace":
		shellCmd := req.Command
		if req.Dir != "" {
			shellCmd = fmt.Sprintf("cd %s && %s", shellQuote(req.Dir), req.Command)
		}
		termBin := strings.TrimSpace(s.getenv("AX_DESKTOP_TERMINAL"))
		if termBin == "" {
			termBin = "ghostty"
		}
		if _, err := s.run.LookPath(termBin); err == nil {
			if _, err := s.run.Run(ctx, termBin, "-e", "/bin/sh", "-c", shellCmd); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		}
		if _, err := s.run.Run(ctx, "open", "-a", "Terminal", "--args", "/bin/sh", "-c", shellCmd); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil
	default:
		return nil, fmt.Errorf("desktop backend %q cannot open terminal windows", backend)
	}
}

func (s *server) linuxTerminalCommand(dir, cmd string) string {
	shellCmd := cmd
	if dir != "" {
		shellCmd = fmt.Sprintf("cd %s && %s", shellQuote(dir), cmd)
	}
	term := strings.TrimSpace(s.getenv("AX_DESKTOP_TERMINAL"))
	if term == "" {
		term = strings.TrimSpace(s.getenv("TERMINAL"))
	}
	if term == "" {
		for _, candidate := range []string{"ghostty", "kitty", "alacritty", "wezterm", "foot"} {
			if _, err := s.run.LookPath(candidate); err == nil {
				term = candidate
				break
			}
		}
	}
	if term == "" {
		term = "x-terminal-emulator"
	}
	return fmt.Sprintf("%s -e /bin/sh -c %s", shellQuote(term), shellQuote(shellCmd))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if line, _, ok := strings.Cut(s, "\n"); ok {
		return strings.TrimSpace(line)
	}
	return s
}

func main() {
	backend := flag.String("backend", cmp.Or(os.Getenv("AX_DESKTOP_BACKEND"), "auto"), "desktop WM backend: auto, hyprland, sway, aerospace, or wt")
	flag.Parse()

	srv := newServer(*backend, execRunner{})
	if err := srv.serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ax-mux-desktop:", err)
		os.Exit(1)
	}
}
