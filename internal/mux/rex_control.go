package mux

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

// Recheck the exact native Target and process on the same connection as
// the operation. In particular, never issue an unqualified CLI send or
// client.key (which runs user key bindings). A paste is one literal event.
const rexGuardScript = rexAttach + `
local sid, bid = a.session, a.block
local function check()
  local v = call("session.view", {session_id=sid})
  assert(v.session_id == sid)
  for _, w in ipairs(v.windows or {}) do
    if w.window_id == a.window then
      for _, layer in ipairs(w.layers) do
        for _, b in ipairs(layer.blocks) do
          if b.block_id == bid and terminal(b) then
            local p = process(sid, bid)
            local fg = assert(p.foreground)
            assert(not p.last_exit and fg.pid == a.pid and fg.user_id == a.uid and fg.name == a.cmd)
            return
          end
        end
      end
    end
  end
  error("Rex Target changed")
end
check()
local op = a.op
local result = {block=bid}
if op == "capture" then
  local data = call("com.superlogical.terminal.format", {session_id=sid, block_id=bid,
    args={format="text", trim=true, max_bytes=65536}})
  if data.id then
    assert(data.id > 0)
    local tail = call("com.superlogical.terminal.blob_read", {session_id=sid, block_id=bid,
      args={id=data.id, offset=math.max(0, data.total-65536), max_bytes=983040}})
    assert(tail.id == data.id and tail.eof)
    result.text = tail.data
  else
    result.text = data.content
  end
  check()
elseif op == "close" then
  local closed = call("block.close", {session_id=sid, block_id=bid})
  assert(closed.block_id == bid)
elseif op ~= "observe" then
  local event
  if op == "paste" then
    event = {type="paste", payload={text=a.text}}
  elseif op == "enter" then
    event = {type="key", payload={action="press", key="enter"}}
  elseif op == "interrupt" then
    event = {type="key", payload={action="press", key="key_c", mods="ctrl", unshifted_codepoint=99}}
  end
  call("block.event", {session_id=sid, block_id=bid, event=assert(event)})
end
return result`

func (r rexMux) guard(ctx context.Context, p Pane, op, text string, capture *string) error {
	if p.Location.Instance != r.generation || !rexNativeID(p.Location.SessionID, "session") || !rexNativeID(p.Location.WindowID, "window") || !rexNativeID(p.ID, "block") || p.PID <= 1 || p.Cmd == "" || p.Dead {
		return errors.New("no live Rex terminal at the selected Location")
	}
	args := map[string]any{
		"instance": r.generation, "session": p.Location.SessionID, "window": p.Location.WindowID,
		"block": p.ID, "cmd": p.Cmd, "pid": p.PID, "uid": os.Getuid(), "op": op, "text": text,
	}
	var result struct{ Block, Text string }
	if err := r.request(ctx, args, &result, "do", "-e", rexGuardScript, "--args", "-"); err != nil {
		return fmt.Errorf("Rex %s not confirmed; refresh the Location: %w", op, err)
	}
	if result.Block != p.ID {
		return errors.New("Rex did not confirm the selected block")
	}
	if capture != nil {
		*capture = result.Text
	}
	return nil
}

func (r rexMux) checkedBlock(target, expected string, verify PaneVerifier) (Pane, error) {
	inv, err := r.Inventory()
	if err != nil {
		return Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, target)
	if !ok || p.PID <= 1 || p.Cmd == "" || p.Dead || !p.Location.IsTarget() || p.Location.Instance != r.generation || p.paneUnverifiedPi {
		return Pane{}, errors.New("no live Rex harness at the selected Location")
	}
	if err := verifyBlockOwner("Rex", p, target, expected, true, verify); err != nil {
		return Pane{}, err
	}
	return p, nil
}

func (r rexMux) Send(target, text string, enter bool) error {
	return r.SendChecked(target, "", text, enter, nil)
}

func (r rexMux) SendChecked(target, expected, text string, enter bool, verify PaneVerifier) error {
	p, err := r.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	ctx := context.Background()
	if text == "" {
		if enter {
			return r.guard(ctx, p, "enter", "", nil)
		}
		return nil
	}
	started := live.ProcessStartedAt(p.PID)
	if started.IsZero() {
		return errors.New("cannot verify Rex foreground process birth")
	}
	if err := r.guard(ctx, p, "paste", text, nil); err != nil {
		return fmt.Errorf("inspect the draft before retrying: %w", err)
	}
	if !enter {
		return nil
	}
	time.Sleep(submitDelay)
	now, err := r.checkedBlock(p.ID, cmp.Or(expected, p.SessionID), verify)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTextStaged, err)
	}
	if now.ID != p.ID || now.Location.Key() != p.Location.Key() || now.PID != p.PID || now.Cmd != p.Cmd || now.SessionID != p.SessionID || !started.Equal(live.ProcessStartedAt(now.PID)) {
		return fmt.Errorf("%w: Rex Session changed before Enter", ErrTextStaged)
	}
	if err := r.guard(ctx, now, "enter", "", nil); err != nil {
		return fmt.Errorf("%w: %w", ErrTextStaged, err)
	}
	return nil
}

func (r rexMux) Interrupt(target string) error { return r.InterruptChecked(target, "", nil) }

func (r rexMux) InterruptChecked(target, expected string, verify PaneVerifier) error {
	p, err := r.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	return r.guard(context.Background(), p, "interrupt", "", nil)
}

func (r rexMux) CloseWindow(target string) error { return r.closeChecked(target, "", nil) }

func (r rexMux) closeChecked(target, expected string, verify PaneVerifier) error {
	p, err := r.checkedBlock(target, expected, verify)
	if err != nil {
		return err
	}
	return r.guard(context.Background(), p, "close", "", nil)
}

func (r rexMux) ReadScreen(target string) (string, error) {
	inv, err := r.Inventory()
	if err != nil {
		return "", err
	}
	p, ok := SessionPane(inv.Panes, target)
	if !ok || target != p.ID && target != p.SessionID {
		return "", errors.New("Rex terminal is no longer available")
	}
	var text string
	if err := r.guard(context.Background(), p, "capture", "", &text); err != nil {
		return "", err
	}
	return text, nil
}

func (r rexMux) PaneTail(target string, lines int) string {
	text, err := r.ReadScreen(target)
	if err != nil {
		return ""
	}
	if lines <= 0 {
		return text
	}
	end := len(strings.TrimRight(text, "\n"))
	start := end
	for range lines {
		pos := strings.LastIndexByte(text[:start], '\n')
		if pos < 0 {
			return text[:end]
		}
		start = pos
	}
	return text[start+1 : end]
}
