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

	"github.com/agentswitch-org/ax/internal/adapter"
)

const cmdTimeout = 5 * time.Second

type runner interface {
	Run(ctx context.Context, bin string, args ...string) (string, error)
	LookPath(bin string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, bin string, args ...string) (string, error) {
	return adapter.RunCommand(ctx, cmdTimeout, "", bin, args...)
}

func (execRunner) LookPath(bin string) (string, error) { return exec.LookPath(bin) }

type server struct {
	requestedBackend string
	run              runner
	getenv           func(string) string
	goos             string
}

func newServer(backend string, run runner) *server {
	return &server{requestedBackend: strings.ToLower(strings.TrimSpace(backend)), run: run, getenv: os.Getenv, goos: runtime.GOOS}
}

func (s *server) hasBin(bin string) bool { _, err := s.run.LookPath(bin); return err == nil }

func (s *server) wtBinary() (string, bool) {
	for _, bin := range []string{"wt", "wt.exe"} {
		if s.hasBin(bin) {
			return bin, true
		}
	}
	return "", false
}

func (s *server) detectBackend() string {
	switch s.requestedBackend {
	case "hyprland", "sway", "aerospace", "wt":
		return s.requestedBackend
	}
	switch {
	case s.getenv("HYPRLAND_INSTANCE_SIGNATURE") != "" && s.hasBin("hyprctl"):
		return "hyprland"
	case s.getenv("SWAYSOCK") != "" && s.hasBin("swaymsg"):
		return "sway"
	case s.getenv("I3SOCK") != "" && s.hasBin("i3-msg"):
		return "sway"
	case s.goos == "darwin" && s.hasBin("aerospace"):
		return "aerospace"
	case s.getenv("WT_SESSION") != "" || s.goos == "windows":
		if _, ok := s.wtBinary(); ok {
			return "wt"
		}
	}
	return ""
}

func (s *server) capabilities(backend string) []string {
	if backend == "wt" {
		return []string{"open"}
	}
	return []string{"inventory", "focus", "open", "close"}
}

func (s *server) swayBinary() string {
	if s.getenv("SWAYSOCK") != "" {
		return "swaymsg"
	}
	if s.getenv("I3SOCK") != "" {
		return "i3-msg"
	}
	if s.hasBin("swaymsg") {
		return "swaymsg"
	}
	return "i3-msg"
}

func (s *server) serve(r io.Reader, w io.Writer) error {
	return adapter.ServeStdio(context.Background(), r, w, s.dispatch)
}

func (s *server) handle(ctx context.Context, req adapter.RPCRequest) adapter.RPCResponse {
	return adapter.HandleRPC(ctx, req, s.dispatch)
}

func (s *server) dispatch(ctx context.Context, method string, params json.RawMessage) (any, error) {
	backend := s.detectBackend()
	switch method {
	case adapter.MethodDescribe:
		return map[string]any{
			"protocol_version": adapter.ProtocolVersion, "name": "desktop", "version": "0.1.0",
			"kinds": []string{adapter.KindMux}, "capabilities": s.capabilities(backend),
			"description": "AgentSwitch Client adapter for desktop window managers and GUI terminals (Hyprland, Sway/i3, AeroSpace, Windows Terminal)",
		}, nil
	case adapter.MethodProbe:
		return s.probe(ctx, backend), nil
	case adapter.MethodMuxInventory:
		return s.inventory(ctx, backend)
	case adapter.MethodMuxFocus:
		return s.focus(ctx, backend, params)
	case adapter.MethodMuxOpen:
		return s.open(ctx, backend, params)
	case adapter.MethodMuxClose:
		return s.closeWindow(ctx, backend, params)
	default:
		return nil, adapter.MethodNotFoundError{Method: method}
	}
}

func (s *server) probe(ctx context.Context, backend string) map[string]any {
	probeCheck := func(product, bin string, checkArgs, verArgs []string) map[string]any {
		if _, err := s.run.Run(ctx, bin, checkArgs...); err != nil {
			return map[string]any{"available": false, "product": product, "reason": err.Error()}
		}
		res := map[string]any{"available": true, "product": product, "capabilities": s.capabilities(backend)}
		if len(verArgs) > 0 {
			ver, _ := s.run.Run(ctx, bin, verArgs...)
			res["version"] = firstLine(ver)
		}
		return res
	}
	switch backend {
	case "hyprland":
		return probeCheck("Hyprland", "hyprctl", []string{"-j", "clients"}, []string{"version"})
	case "sway":
		bin := s.swayBinary()
		return probeCheck(cmp.Or(bin, "sway"), bin, []string{"-t", "get_tree"}, nil)
	case "aerospace":
		return probeCheck("AeroSpace", "aerospace", []string{"list-windows", "--all", "--json"}, []string{"--version"})
	case "wt":
		wtBin, ok := s.wtBinary()
		if !ok {
			return map[string]any{"available": false, "product": "Windows Terminal", "reason": "wt not found in PATH"}
		}
		return map[string]any{"available": true, "product": "Windows Terminal (" + wtBin + ")", "capabilities": s.capabilities("wt")}
	default:
		return map[string]any{"available": false, "product": "desktop", "reason": "no supported desktop WM detected (hyprland, sway/i3, aerospace, wt)"}
	}
}

type desktopInventory struct {
	scope, instance string
	origin          adapter.MuxLocation
	originPane      string
	locations       []adapter.MuxLocation
	panes           []adapter.MuxPane
}

func (inv *desktopInventory) add(wsID, wsName, winID, title, cmd string, pid int, focused bool) {
	loc := adapter.MuxLocation{Instance: inv.instance, SessionID: wsID, Session: wsName, WindowID: winID, Window: title}
	inv.locations = append(inv.locations, loc)
	if focused {
		inv.origin, inv.originPane = loc, winID
	}
	inv.panes = append(inv.panes, adapter.MuxPane{
		Location: loc, ID: winID, Window: winID, Locator: wsName + "/" + winID, Cmd: cmd, PID: pid,
	})
}

func (inv *desktopInventory) build() map[string]any {
	return map[string]any{
		"scope": inv.scope, "complete": true, "origin": inv.origin, "origin_pane": inv.originPane,
		"locations": inv.locations, "panes": inv.panes, "parent_name": "workspace", "child_name": "window",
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

func (s *server) hyprlandInventory(ctx context.Context) (map[string]any, error) {
	out, err := s.run.Run(ctx, "hyprctl", "-j", "clients")
	if err != nil {
		return nil, err
	}
	var clients []struct {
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
	if err := json.Unmarshal([]byte(out), &clients); err != nil {
		return nil, fmt.Errorf("parse hyprctl clients: %w", err)
	}
	inst := cmp.Or(s.getenv("HYPRLAND_INSTANCE_SIGNATURE"), "local")
	inv := desktopInventory{scope: "desktop:hyprland:" + inst, instance: "hyprland:" + inst}
	for _, c := range clients {
		if c.Address == "" {
			continue
		}
		wsID := strconv.Itoa(c.Workspace.ID)
		wsName := cmp.Or(strings.TrimSpace(c.Workspace.Name), "ws-"+wsID)
		title := cmp.Or(strings.TrimSpace(c.Title), strings.TrimSpace(c.Class), c.Address)
		inv.add(wsID, wsName, c.Address, title, strings.TrimSpace(c.Class), c.PID, c.FocusHistoryID == 0 && inv.originPane == "")
	}
	return inv.build(), nil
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
	inv := desktopInventory{scope: "desktop:sway:" + inst, instance: "sway:" + inst}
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
			inv.add(wsID, wsName, conID, cmp.Or(strings.TrimSpace(node.Name), cmd, conID), cmd, node.PID, node.Focused)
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
	return inv.build(), nil
}

func (s *server) aerospaceInventory(ctx context.Context) (map[string]any, error) {
	type aeroWindow struct {
		WindowID    int    `json:"window-id"`
		Workspace   string `json:"workspace"`
		AppName     string `json:"app-name"`
		WindowTitle string `json:"window-title"`
		AppPID      int    `json:"app-pid"`
	}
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
	inv := desktopInventory{scope: "desktop:aerospace:local", instance: "aerospace:local"}
	for _, w := range wins {
		winID := strconv.Itoa(w.WindowID)
		ws := cmp.Or(strings.TrimSpace(w.Workspace), "default")
		title := cmp.Or(strings.TrimSpace(w.WindowTitle), strings.TrimSpace(w.AppName), winID)
		inv.add(ws, ws, winID, title, strings.TrimSpace(w.AppName), w.AppPID, focusedID != "" && winID == focusedID)
	}
	return inv.build(), nil
}

func (s *server) windowAction(ctx context.Context, backend, target string, closeWin bool) error {
	switch backend {
	case "hyprland":
		op := "focuswindow"
		if closeWin {
			op = "closewindow"
		}
		_, err := s.run.Run(ctx, "hyprctl", "dispatch", op, "address:"+target)
		return err
	case "sway":
		op := "focus"
		if closeWin {
			op = "kill"
		}
		_, err := s.run.Run(ctx, s.swayBinary(), fmt.Sprintf("[con_id=%s] %s", target, op))
		return err
	case "aerospace":
		op := "focus"
		if closeWin {
			op = "close"
		}
		_, err := s.run.Run(ctx, "aerospace", op, "--window-id", target)
		return err
	default:
		if closeWin {
			return fmt.Errorf("desktop backend %q does not support closing windows", backend)
		}
		return fmt.Errorf("desktop backend %q does not support focusing windows", backend)
	}
}

func (s *server) focus(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req adapter.MuxFocusRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	target := cmp.Or(strings.TrimSpace(req.Target), strings.TrimSpace(req.Location.WindowID))
	if target == "" {
		return nil, errors.New("desktop focus: window target or location.window_id required")
	}
	if err := s.windowAction(ctx, backend, target, false); err != nil {
		return nil, err
	}
	return map[string]any{"pane_id": target}, nil
}

func (s *server) closeWindow(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req adapter.MuxCloseRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	target := strings.TrimSpace(req.Target)
	if target == "" {
		return nil, errors.New("desktop close: window target required")
	}
	if err := s.windowAction(ctx, backend, target, true); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func cdShellCmd(dir, cmd string) string {
	if dir != "" {
		return fmt.Sprintf("cd %s && %s", shellQuote(dir), cmd)
	}
	return cmd
}

func (s *server) open(ctx context.Context, backend string, raw json.RawMessage) (map[string]any, error) {
	var req adapter.MuxOpenRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("desktop open: command is required")
	}
	if strings.TrimSpace(req.Target) != "" {
		return nil, fmt.Errorf("desktop backend %q does not support targeting %q", backend, req.Target)
	}
	var err error
	switch backend {
	case "wt":
		wtBin, ok := s.wtBinary()
		if !ok {
			wtBin = "wt.exe"
		}
		args := []string{"-w", "0", "new-tab"}
		if req.Dir != "" {
			args = append(args, "-d", req.Dir)
		}
		if req.Title != "" {
			args = append(args, "--title", req.Title)
		}
		_, err = s.run.Run(ctx, wtBin, append(args, "cmd", "/C", req.Command)...)
	case "hyprland":
		_, err = s.run.Run(ctx, "hyprctl", "dispatch", "exec", s.linuxTerminalCommand(req.Dir, req.Command))
	case "sway":
		_, err = s.run.Run(ctx, s.swayBinary(), "exec", s.linuxTerminalCommand(req.Dir, req.Command))
	case "aerospace":
		shellCmd := cdShellCmd(req.Dir, req.Command)
		termBin := cmp.Or(strings.TrimSpace(s.getenv("AX_DESKTOP_TERMINAL")), "ghostty")
		if s.hasBin(termBin) {
			_, err = s.run.Run(ctx, termBin, "-e", "/bin/sh", "-c", shellCmd)
		} else {
			_, err = s.run.Run(ctx, "open", "-a", "Terminal", "--args", "/bin/sh", "-c", shellCmd)
		}
	default:
		return nil, fmt.Errorf("desktop backend %q cannot open terminal windows", backend)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true}, nil
}

func (s *server) linuxTerminalCommand(dir, cmd string) string {
	term := cmp.Or(strings.TrimSpace(s.getenv("AX_DESKTOP_TERMINAL")), strings.TrimSpace(s.getenv("TERMINAL")))
	if term == "" {
		for _, candidate := range []string{"ghostty", "kitty", "alacritty", "wezterm", "foot"} {
			if s.hasBin(candidate) {
				term = candidate
				break
			}
		}
	}
	return fmt.Sprintf("%s -e /bin/sh -c %s", shellQuote(cmp.Or(term, "x-terminal-emulator")), shellQuote(cdShellCmd(dir, cmd)))
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(line)
}

func main() {
	backend := flag.String("backend", cmp.Or(os.Getenv("AX_DESKTOP_BACKEND"), "auto"), "desktop WM backend: auto, hyprland, sway, aerospace, or wt")
	flag.Parse()

	if err := newServer(*backend, execRunner{}).serve(os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "ax-mux-desktop:", err)
		os.Exit(1)
	}
}
