package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
)

func (r rexMux) MoveWindow(id, target string) error {
	if target == "" {
		return errors.New("select a Rex destination")
	}
	inv, err := r.Inventory()
	if err != nil {
		return err
	}
	p, ok := SessionPane(inv.Panes, id)
	if !ok || p.SessionID == "" || (p.ID != id && p.SessionID != id) {
		return fmt.Errorf("no live Rex Session %q", id)
	}
	dst, err := rexOpenParent(inv, target)
	if err != nil {
		return err
	}
	_, err = r.PlaceAgent(dst, AgentPlacement{Pane: p.ID, NativePID: p.PID, Agent: p.SessionID, Endpoint: p.Endpoint})
	return err
}

func (r rexMux) moveSource(a AgentPlacement, at Location) (Location, error) {
	var verify PaneVerifier
	if a.VerifyScreen != nil || a.Agent == "" {
		verify = func(p Pane) error {
			if a.Agent == "" {
				if p.SessionID != "" {
					return errors.New("Rex block now belongs to a Session")
				}
				return nil
			}
			if p.SessionVerified {
				if p.SessionID != a.Agent {
					return errors.New("Rex Session changed")
				}
				return nil
			}
			text, err := r.ReadScreen(p.ID)
			if err != nil || !a.VerifyScreen(text, p.Cwd) {
				return ErrThreadUnverified
			}
			return nil
		}
	}
	p, err := r.checkedBlock(a.Pane, a.Agent, verify)
	if err != nil {
		return Location{}, err
	}
	if p.ID != a.Pane || p.PID != a.NativePID || p.PID <= 1 || p.Shell() || p.Dead || !p.Location.IsTarget() || p.Location.Instance != r.generation || at.IsTarget() && p.Location.Key() != at.Key() {
		return Location{}, errors.New("Rex source block or foreground process changed")
	}
	if (a.RequireEndpoint || a.Endpoint != "") && (p.Endpoint == "" || p.Endpoint != a.Endpoint) {
		return Location{}, errors.New("Rex source endpoint changed")
	}
	return p.Location, nil
}

func (w rexPlaceWindow) onlyBlock(id string) bool {
	n := 0
	for _, layer := range w.Layers {
		for _, b := range layer.Blocks {
			if b.ID != id {
				return false
			}
			n++
		}
	}
	return n == 1
}

// Rex can move a block within a session, but only whole windows across
// sessions. Extract just the requested block whenever it shares a window.
func (r rexMux) moveRex(dst Location, a AgentPlacement) (Location, error) {
	src, err := r.moveSource(a, Location{})
	if err != nil || src.Key() == dst.Key() {
		return src, err
	}
	// Discovery has already validated the caller and picker together. If
	// moving that origin itself, the temporary layer intentionally stays
	// behind. Subsequent checks must follow only the pinned native IDs.
	if a.Pane == r.origin && r.caller != r.origin {
		r.caller, r.origin = "", ""
	}
	if dst.SessionID == "" {
		var created rexCreatedSession
		if err := r.call("session.create", map[string]string{"label": dst.Session}, &created); err != nil {
			return Location{}, err
		}
		dst.SessionID = created.ID
		v, _, err := r.placeView(dst)
		if err != nil || v.Label != dst.Session || len(v.Windows) != 0 {
			return Location{}, errors.Join(errRexDestination, err)
		}
	} else if _, _, err := r.placeView(dst); err != nil {
		return Location{}, err
	}
	if src.ParentKey() == dst.ParentKey() && dst.IsTarget() {
		return r.joinRex(src, dst, a)
	}
	_, w, err := r.placeView(src)
	if err != nil {
		return Location{}, err
	}
	if !w.onlyBlock(a.Pane) {
		if dst.IsTarget() {
			a.Title = ""
		}
		src, err = r.separateRex(src, a)
		if err != nil {
			return Location{}, err
		}
	}
	if src.ParentKey() != dst.ParentKey() {
		if _, err := r.moveSource(a, src); err != nil {
			return Location{}, err
		}
		src, err = r.transferRex(src, dst, a)
		if err != nil {
			return Location{}, err
		}
		if dst.IsTarget() {
			return r.joinRex(src, dst, a)
		}
	}
	if a.ExactTitle && a.Title != "" && src.Window != a.Title {
		if _, err := r.moveSource(a, src); err != nil {
			return Location{}, err
		}
		if err := r.renameRex(src, a.Title); err != nil {
			return Location{}, err
		}
	}
	return r.moveSource(a, src)
}

// Re-read both layouts and the foreground on the mutation connection. A
// stale anchor must not pull a block to its new window, nor may a new sibling
// (including one in a floating layer) travel with an agent.
const rexMoveAt = rexPlaceGuard + `
local sid, bid = a.session, a.block
local transfer = a.to ~= sid
if transfer then
  if a.target ~= "" then window(a.to, a.target) end
else
  anchor(sid, a.target, a.anchor)
end
local found = false
for _, layer in ipairs(window(sid, a.window).layers) do
  for _, b in ipairs(layer.blocks) do
    if b.block_id == bid then
      assert(terminal(b))
      found = true
    else
      assert(not transfer)
    end
  end
end
assert(found)
local p = process(sid, bid)
assert(not p.last_exit and p.foreground.pid == a.pid and p.foreground.user_id == a.uid)
if transfer then
  return call("session.transfer_window", {session_id=sid, window_id=a.window, to_session_id=a.to, focus=false})
end
return call("session.move_block", {session_id=sid, block_id=bid, anchor_block_id=a.anchor, direction="horizontal", side="after"})`

func (r rexMux) moveAt(src, dst Location, a AgentPlacement, anchor string) error {
	args := map[string]any{
		"instance": r.generation, "session": src.SessionID, "window": src.WindowID,
		"block": a.Pane, "pid": a.NativePID, "uid": os.Getuid(),
		"to": dst.SessionID, "target": dst.WindowID, "anchor": anchor,
	}
	return r.request(context.Background(), args, nil, "do", "-e", rexMoveAt, "--args", "-")
}

func (r rexMux) transferRex(src, dst Location, a AgentPlacement) (Location, error) {
	var err error
	if a.Pane == "" {
		args := map[string]any{"session_id": src.SessionID, "window_id": src.WindowID, "to_session_id": dst.SessionID, "focus": false}
		err = r.call("session.transfer_window", args, nil)
	} else {
		err = r.moveAt(src, dst, a, "")
	}
	if err != nil {
		return Location{}, fmt.Errorf("Rex window transfer not confirmed; inspect %s before retrying: %w", src.WindowID, err)
	}
	dst.WindowID = src.WindowID
	v, w, err := r.placeView(dst)
	if err != nil {
		return Location{}, err
	}
	dst.Session, dst.Window = v.Label, w.Label
	return dst, nil
}

func (r rexMux) joinRex(src, dst Location, a AgentPlacement) (Location, error) {
	if _, err := r.moveSource(a, src); err != nil {
		return Location{}, err
	}
	_, w, err := r.placeView(dst)
	if err != nil {
		return Location{}, err
	}
	anchor, err := w.anchor()
	if err != nil {
		return Location{}, err
	}
	if err := r.moveAt(src, dst, a, anchor); err != nil {
		return Location{}, fmt.Errorf("Rex move not confirmed; inspect %s before retrying: %w", a.Pane, err)
	}
	return r.moveSource(a, dst)
}

func (r rexMux) separateRex(src Location, a AgentPlacement) (loc Location, err error) {
	// new_window requires a new block. Use a bounded, non-interactive
	// anchor and close only its returned ID, never a window or a user's shell.
	parent := src
	parent.WindowID, parent.Window = "", ""
	layout := rexShellLayout(map[string]any{"shell": "none", "login": false, "command": []string{"/bin/sleep", "60"}})
	stage, anchor, err := r.launchRex(parent, a.Title, layout)
	if err != nil {
		return Location{}, err
	}
	defer func() {
		if closeErr := r.call("block.close", map[string]string{"session_id": src.SessionID, "block_id": anchor}, nil); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("Rex temporary block %s cleanup not confirmed: %w", anchor, closeErr))
		}
	}()
	return r.joinRex(src, stage, a)
}
