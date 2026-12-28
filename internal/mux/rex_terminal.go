package mux

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
)

// Rex supplies a rendered VT screen, not a PTY byte stream. Keep the checks
// and operation on one Rex connection. Never claim the block from a native
// client, focus it, or submit the input a second time on an ambiguous failure.
const rexTerminalScript = rexAttach + `
local sid, bid = a.session, a.block
local function check(mutating)
  local found = false
  for _, b in ipairs(call("session.list_blocks", {session_id=sid}).blocks or {}) do
    if b.block_id == bid then
      assert(terminal(b) and b.placement == "placed" and b.window_id == a.window)
      found = true
    end
  end
  assert(found)
  local p = process(sid, bid)
  local fg = p.foreground
  assert(not p.last_exit and p.child and p.child.pid == a.root and fg and fg.user_id == a.uid)
  if mutating or not a.location then
    assert(fg.pid == a.pid and fg.name == a.name)
  end
end
local function term(method, args)
  return call("com.superlogical.terminal." .. method, {session_id=sid, block_id=bid, args=args})
end
check(a.data ~= nil)
if a.data then
  local result = term("write", {data=a.data})
  assert(result.bytes_written == #a.data)
end
local size = term("size")
if a.cols and not size.owner and (size.columns ~= a.cols or size.rows ~= a.rows) then
  check(true)
  term("resize", {columns=a.cols, rows=a.rows})
  size = term("size")
end
local vt = term("format", {format="vt", trim=true, extra_cursor=true, extra_style=true,
  extra_modes=true, extra_keyboard=true, extra_charsets=true, extra_scrolling_region=true,
  max_bytes=983040})
local screen = vt.content
if vt.id then
  -- Keep a bounded suffix of long scrollback. Read only the blob returned
  -- above, never the block's implicit latest result (which could be unrelated).
  assert(vt.id > 0)
  local offset = math.max(0, vt.total - 131072)
  local tail = term("blob_read", {id=vt.id, offset=offset, max_bytes=983040})
  assert(tail.id == vt.id and tail.eof)
  screen = tail.data
  if offset > 0 then
    local newline = assert(screen:find("\n", 1, true))
    screen = screen:sub(newline+1)
  end
end
check()
return {cols=size.columns, rows=size.rows, resizable=not size.owner, vt=screen}`

// RexScreen is the current native grid and the VT needed to render it.
type RexScreen struct {
	Cols, Rows int
	Resizable  bool
	VT         string
}

// Bytes resets only the browser's emulator before rendering the complete
// native screen. In particular, modes omitted by Rex are back at defaults.
func (s RexScreen) Bytes() []byte {
	return []byte("\x1bc" + s.VT)
}

// RexTerminal binds a viewer to one local server run, Target and foreground.
type RexTerminal struct {
	backend  rexMux
	pane     Pane
	wrapped  bool
	location bool
	agent    bool
	started  time.Time
}

func NewRexTerminal(m Multiplexer, p Pane, location, agent bool) (*RexTerminal, error) {
	c, wrapped := m.(*compositeMux)
	if wrapped {
		owner, raw, _ := unwrapComposite(p.ID)
		locOwner, loc, _ := unwrapCompositeLocation(p.Location)
		member, found := c.memberByName("rex")
		if !found || owner != "rex" || locOwner != owner {
			return nil, errors.New("Rex block and Location do not match")
		}
		m, p.ID, p.Location = member.backend, raw, loc
	}
	r, ok := m.(rexMux)
	if !ok || !r.Active() || r.generation != p.Location.Instance || p.Dead || p.PID <= 1 || p.Cmd == "" ||
		!rexNativeID(p.ID, "block") || !rexNativeID(p.Location.SessionID, "session") || !rexNativeID(p.Location.WindowID, "window") {
		return nil, errors.New("Rex requires a live local terminal and its original Location")
	}
	if p.rootPID <= 1 {
		return nil, errors.New("cannot identify the Rex terminal process")
	}
	started := live.ProcessStartedAt(p.rootPID)
	if started.IsZero() {
		return nil, errors.New("cannot verify the Rex terminal process birth")
	}
	return &RexTerminal{backend: r, pane: p, wrapped: wrapped, location: location, agent: agent, started: started}, nil
}

func (t *RexTerminal) Verify(verify PaneVerifier) error {
	check := func(p Pane) error {
		if p.ID != t.pane.ID || p.Location.Key() != t.pane.Location.Key() || p.Dead || p.PID <= 1 || p.Cmd == "" ||
			p.rootPID != t.pane.rootPID || !t.started.Equal(live.ProcessStartedAt(p.rootPID)) ||
			!t.location && (p.PID != t.pane.PID || p.Cmd != t.pane.Cmd) {
			return errors.New("Rex terminal moved or changed process")
		}
		cur := p
		if t.wrapped {
			cur = wrapCompositePane("rex", p)
		}
		if err := verify(cur); err != nil {
			return err
		}
		// A shell can start and finish a foreground job. Keep the block
		// process pinned, and bind each write to the newly verified job.
		t.pane = p
		return nil
	}
	if t.agent {
		_, err := t.backend.checkedBlock(t.pane.ID, "", check)
		return err
	}
	inv, err := t.backend.Inventory()
	if err != nil {
		return err
	}
	for _, p := range inv.Panes {
		if p.ID == t.pane.ID {
			return check(p)
		}
	}
	return errors.New("Rex terminal no longer exists")
}

// Exchange applies at most one input or resize and reads the resulting screen.
func (t *RexTerminal) Exchange(ctx context.Context, data string, cols, rows uint16, verify PaneVerifier) (RexScreen, error) {
	if data != "" || cols != 0 {
		if err := t.Verify(verify); err != nil {
			return RexScreen{}, err
		}
	}
	p := t.pane
	args := map[string]any{
		"root": p.rootPID, "location": t.location,
		"instance": p.Location.Instance, "session": p.Location.SessionID, "window": p.Location.WindowID,
		"block": p.ID, "pid": p.PID, "name": p.Cmd, "uid": os.Getuid(),
	}
	if data != "" {
		args["data"] = data
	} else if cols != 0 {
		args["cols"], args["rows"] = min(max(cols, 20), 400), min(max(rows, 5), 200)
	}
	var out RexScreen
	if err := t.backend.request(ctx, args, &out, "do", "-e", rexTerminalScript, "--args", "-"); err != nil {
		return RexScreen{}, errors.New("Rex terminal changed or VT operation failed; inspect the block before retrying input")
	}
	if out.Cols <= 0 || out.Rows <= 0 || !strings.Contains(out.VT, "\x1b") {
		return RexScreen{}, errors.New("Rex did not return a sized VT screen")
	}
	return out, nil
}
