package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// RexLayout is a session.view bound to one run of the local server. Window
// and layer order matter: Rex lists layers from back to front.
type RexLayout struct {
	Revision  uint64
	window    string
	SessionID string `json:"session_id"`
	Label     string
	Windows   []RexLayoutWindow
	server    rexMux
}

type RexLayoutWindow struct {
	ID          string `json:"window_id"`
	Label       string
	Focused     string `json:"focused_block_id"`
	Zoomed      string `json:"zoomed_block_id"`
	TiledZoomed string `json:"tiled_zoomed_block_id"`
	Layers      []struct {
		Kind, State string
		Layout      RexLayoutNode
	}
}

// Rect is [x,y,width,height] relative to the window, even for a nested
// split inside a floating layer. Do not apply the layer bounds again.
type RexLayoutNode struct {
	Rect  [4]float64
	Block string `json:"block_id"`
	Split *struct {
		Direction     string
		Ratio         float64
		Before, After RexLayoutNode
	}
}

// ReadRexLayout verifies the server generation before sending native IDs.
// ax serve need not itself run inside a Rex terminal.
func ReadRexLayout(ctx context.Context, loc Location) (*RexLayout, error) {
	owner, native, _ := UnwrapLocation(loc)
	if owner != "" && owner != "rex" || !rexNativeID(native.SessionID, "session") || !rexNativeID(native.WindowID, "window") {
		return nil, errors.New("invalid Rex Location")
	}
	r, ok := probedRex()
	if !ok || r.generation != native.Instance {
		return nil, errors.New("local Rex server changed or disconnected")
	}
	view := &RexLayout{server: r, window: native.WindowID}
	if err := r.request(ctx, map[string]string{"session_id": native.SessionID}, view, "api", "call", "session.view", "-"); err != nil {
		return nil, err
	}
	if view.SessionID != native.SessionID {
		return nil, errors.New("Rex session changed")
	}
	return view, nil
}

// RexLayoutAction describes an explicit, verified Web selection. Never use
// the server's implicit focused window/block: a client may have switched it.
type RexLayoutAction struct {
	Action, Block, Other, Window string
	Direction                    string
	Ratio                        float64
	Launch                       AgentPlacement
}

// A block can be moved to another window without changing its ID. Pin the
// split tree used to resolve the gesture on the same connection as the
// operation; Rex has no window_id constraint on block-addressed actions.
const rexLayoutScript = rexAttach + `
local sid = a.params.session_id
local v = call("session.view", {session_id=sid})
assert(v.session_id == sid and v.revision == a.revision)
local function check(id)
  if id == "" then return end
  for _, w in ipairs(v.windows or {}) do
    if w.window_id == a.window then
      for _, layer in ipairs(w.layers) do
        for _, b in ipairs(layer.blocks) do
          if b.block_id == id and terminal(b) and layer.state ~= "minimized" then
            local p = process(sid, id)
            assert(not p.last_exit and p.foreground and p.foreground.user_id == a.uid)
            return
          end
        end
      end
    end
  end
  error("Rex block no longer in window")
end
check(a.block)
check(a.other)
return call(a.method, a.params)`

// CloseProcess is for a freshly verified non-agent proc-* key. Agent
// Sessions use the stricter checked harness close path.
func (v *RexLayout) CloseProcess(ctx context.Context, p Pane) error {
	owner, loc, _ := UnwrapLocation(p.Location)
	blockOwner, id, _ := UnwrapValue(p.ID)
	if owner != blockOwner || owner != "" && owner != "rex" || loc.SessionID != v.SessionID || loc.WindowID != v.window {
		return errors.New("Rex process changed Location")
	}
	p.Location, p.ID = loc, id
	return v.server.guard(ctx, p, "close", "", nil)
}

// Apply returns the window and block IDs created by new_window or new_split.
func (v *RexLayout) Apply(ctx context.Context, a RexLayoutAction) (window, block string, err error) {
	args := map[string]any{"session_id": v.SessionID}
	var method string
	var created rexCreatedWindow
	var result any
	switch a.Action {
	case "split_h", "split_v", "new_target":
		layout, err := rexTerminalLayout(a.Launch)
		if err != nil {
			return "", "", err
		}
		method = "session.new_window"
		args["layout"], args["focus"] = layout, true
		if a.Action != "new_target" {
			method = "session.new_split"
			args["anchor_id"], args["side"], args["direction"] = a.Block, "after", "horizontal"
			if a.Action == "split_v" {
				args["direction"] = "vertical"
			}
		}
		result = &created
	case "focus_pane":
		method, args["block_id"] = "session.focus_block", a.Block
	case "resize_pane":
		method = "session.resize_pane"
		args["before_block_id"], args["after_block_id"] = a.Block, a.Other
		args["direction"], args["ratio"] = a.Direction, a.Ratio
	case "swap_pane":
		method = "session.swap_blocks"
		args["block_id"], args["other_block_id"] = a.Block, a.Other
	case "zoom_pane":
		method, args["block_id"] = "session.zoom_block", a.Block
	case "next_target", "prev_target":
		method, args["window_id"] = "session.focus_window", a.Window
	default:
		return "", "", fmt.Errorf("unsupported Rex action %q", a.Action)
	}
	req := map[string]any{
		"instance": v.server.generation, "revision": v.Revision, "window": v.window,
		"block": a.Block, "other": a.Other, "uid": os.Getuid(), "method": method, "params": args,
	}
	if err := v.server.request(ctx, req, result, "do", "-e", rexLayoutScript, "--args", "-"); err != nil {
		if result != nil {
			return "", "", rexLaunchError(method, err)
		}
		return "", "", fmt.Errorf("Rex %s not confirmed; inspect before retrying: %w", method, err)
	}
	if result == nil {
		return "", "", nil
	}
	if len(created.Blocks) != 1 || !rexNativeID(created.Blocks[0], "block") ||
		(a.Action == "new_target" && !rexNativeID(created.ID, "window")) ||
		(a.Action != "new_target" && created.Anchor != a.Block) {
		return "", "", errRexLaunch
	}
	return created.ID, created.Blocks[0], nil
}

type rexShellProcess struct {
	Child, Foreground rexProcess
	Ancestors         []rexProcess
	Exit              any `json:"last_exit"`
}

func (p *rexShellProcess) ownsTerminal() bool {
	fg := p.Foreground
	if fg.PID <= 1 || fg.UID != os.Getuid() || (!isInteractiveShell(fg.Name) && fg.Name != filepath.Base(os.Getenv("SHELL"))) {
		return false
	}
	// On macOS the PTY child is login, and the login shell is its direct
	// child. A shell started by a profile has another ancestor in between.
	if p.Child.Name == "login" {
		return p.Child.PID > 1 && len(p.Ancestors) == 1 && p.Ancestors[0].PID == p.Child.PID
	}
	return p.Child.PID == fg.PID && p.Child.Name == fg.Name
}

// WaitShell observes only the block returned by new_split/new_window. A
// login shell can briefly be foreground before handing the PTY to profile
// helpers. Require the same top-level owner across a quiet interval.
func (v *RexLayout) WaitShell(ctx context.Context, loc Location, id string) (Pane, error) {
	owner, raw, _ := UnwrapLocation(loc)
	if owner != "" && owner != "rex" || raw.Instance != v.server.generation || raw.SessionID != v.SessionID || !rexNativeID(id, "block") {
		return Pane{}, errors.New("Rex shell Location changed")
	}
	args := map[string]string{"session_id": v.SessionID, "block_id": id}
	var candidate rexProcess
	var since time.Time
	for {
		var p rexShellProcess
		if err := v.server.request(ctx, args, &p, "api", "call", "com.superlogical.terminal.process", "-"); err != nil {
			return Pane{}, err
		}
		if p.Exit != nil {
			return Pane{}, errors.New("terminal exited")
		}
		fg := p.Foreground
		switch {
		case !p.ownsTerminal():
			since = time.Time{}
		case since.IsZero() || candidate.PID != fg.PID || candidate.Name != fg.Name:
			candidate, since = fg, time.Now()
		case time.Since(since) >= 120*time.Millisecond:
			pane := Pane{ID: id, Location: raw, PID: fg.PID, Cmd: fg.Name, Cwd: fg.Cwd, rootPID: p.Child.PID}
			if owner != "" {
				pane = wrapCompositePane(owner, pane)
			}
			return pane, nil
		}
		select {
		case <-ctx.Done():
			return Pane{}, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
}
