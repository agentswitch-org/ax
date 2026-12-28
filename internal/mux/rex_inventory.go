package mux

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

// One control connection for all sessions and all foreground observations.
// attach_all grants access without joining sessions or claiming any blocks.
// Scripts are constants; selectors and input are JSON on stdin, never Lua.
const rexAttach = `
local function call(method, args)
  return assert(rex.call(method, args))
end
local a = rex.args
local server = call("server.status")
assert("rex:" .. server.instance_id == a.instance)
local list = call("session.attach_all", {event_scope="session"})
local function terminal(b)
  return b.creator_name == "com.superlogical.terminal" and server.host_id and b.host_id == server.host_id
end
local function process(sid, bid)
  return call("com.superlogical.terminal.process", {session_id=sid, block_id=bid})
end
`

// Empty Lua tables encode as objects, not arrays. Omit empty lists and
// return a count as a check against an absent or malformed response.
const rexInventoryScript = rexAttach + `
local out = {count=0, complete=true}
for _, s in ipairs(list.sessions or {}) do
  local args = {session_id=s.session_id}
  local v = call("session.view", args)
  assert(v.session_id == s.session_id)
  local parent = {id=s.session_id, label=v.label or s.label}
  out.sessions = out.sessions or {}
  table.insert(out.sessions, parent)
  out.count = out.count + 1
  local placed = {}
  for _, w in ipairs(v.windows or {}) do
    local win = {id=w.window_id, label=w.label}
    parent.windows = parent.windows or {}
    table.insert(parent.windows, win)
    for _, layer in ipairs(w.layers) do
      for _, b in ipairs(layer.blocks) do
        local block = {id=b.block_id, label=b.label, floating=layer.kind=="floating"}
        placed[b.block_id] = w.window_id
        if terminal(b) then
          local p = process(s.session_id, b.block_id)
          block.exited = p.last_exit ~= nil
          block.foreground = p.foreground
          if p.child then block.root = p.child.pid end
          if not block.exited and not p.foreground then out.complete = false end
        end
        win.blocks = win.blocks or {}
        table.insert(win.blocks, block)
      end
    end
  end
  for _, b in ipairs(call("session.list_blocks", args).blocks or {}) do
    if b.placement ~= "placed" or placed[b.block_id] ~= b.window_id then out.complete = false end
  end
end
return out`

type rexInventory struct {
	Count    *int
	Complete bool
	Sessions []struct {
		ID, Label string
		Windows   []struct {
			ID, Label string
			Blocks    []struct {
				ID, Label        string
				Floating, Exited bool
				Root             int
				Foreground       rexProcess
			}
		}
	}
}

type rexProcess struct {
	PID         int
	Name, Cwd   string
	InvokedPath string `json:"invoked_path"`
	UID         int    `json:"user_id"`
}

func (r rexMux) Inventory() (Inventory, error) { return managedInventory(r) }

func (r rexMux) nativeInventory() (Inventory, error) {
	var snapshot rexInventory
	inv := Inventory{Scope: r.scope(), Windows: map[string]LocationRecord{}}
	if err := r.request(context.Background(), map[string]string{"instance": r.generation}, &snapshot, "do", "-e", rexInventoryScript, "--args", "-"); err != nil {
		return inv, err
	}
	if snapshot.Count == nil || *snapshot.Count != len(snapshot.Sessions) {
		return inv, errors.New("invalid Rex session inventory")
	}
	cfg, err := config.Load()
	if err != nil {
		return inv, err
	}
	names := cfg.HarnessNames()
	registered := make(map[int]string)
	owners := live.Snapshot()
	for id, entry := range owners {
		if _, duplicate := registered[entry.PID]; duplicate {
			id = ""
		}
		registered[entry.PID] = id
	}
	seen := make(map[string]bool)
	valid := func(id, kind string) bool {
		if !rexNativeID(id, kind) || seen[id] {
			return false
		}
		seen[id] = true
		return true
	}
	var panes []Pane
	var caller Location
	for _, s := range snapshot.Sessions {
		if !valid(s.ID, "session") {
			return Inventory{}, errors.New("invalid Rex session ID")
		}
		parent := Location{Instance: r.generation, SessionID: s.ID, Session: s.Label}
		inv.add(parent, "")
		for wi, w := range s.Windows {
			if !valid(w.ID, "window") {
				return Inventory{}, errors.New("invalid Rex window ID")
			}
			loc := parent
			loc.WindowID, loc.Window = w.ID, w.Label
			inv.Windows[loc.Key()] = LocationRecord{Location: loc, WindowIndex: wi + 1}
			for bi, b := range w.Blocks {
				if !valid(b.ID, "block") {
					return Inventory{}, errors.New("invalid Rex block ID")
				}
				if b.Exited {
					continue
				}
				if b.ID == r.caller {
					caller = loc
					if r.origin != r.caller {
						continue // AX's temporary picker layer
					}
				}
				if b.ID == r.origin {
					inv.Origin, inv.OriginPane = loc, b.ID
				}
				p := Pane{Location: loc, WindowIndex: wi + 1, PaneIndex: bi, ID: b.ID, Window: w.ID, Locator: b.ID, Title: b.Label}
				fg := b.Foreground
				if fg.PID > 1 && fg.UID == os.Getuid() {
					p.PID, p.Cmd, p.Cwd, p.rootPID = fg.PID, fg.Name, fg.Cwd, b.Root
					// A viewer belongs to its source mux or SSH host. Keep
					// process identity for reuse, never infer an AX binding.
					if !p.Shell() && p.Cmd != "tmux" && p.Cmd != "ssh" {
						argv := processArgvFn(fg.PID)
						if b.Floating && b.Label == "AgentSwitch" && len(argv) == 2 && (argv[1] == "pick" || argv[1] == "new") && filepath.IsAbs(argv[0]) {
							continue // picker observed by a different AX process
						}
						id := registered[fg.PID]
						rexIdentify(&p, fg, argv, cfg, names, id, owners[id])
					}
				}
				panes = append(panes, p)
			}
		}
	}
	if r.caller != "" && (!caller.IsTarget() || caller.Key() != inv.Origin.Key()) {
		return Inventory{}, errors.New("Rex caller or picker origin changed; reopen AgentSwitch in the source window")
	}
	inv.FinalizeForConfig(panes, cfg)
	inv.Complete = snapshot.Complete
	return inv, nil
}

// A label, shell command line or restored launch is not a Session. Resolve
// the actual foreground executable and inspect only its local OS argv. Do
// not expose those arguments (which can contain secrets) as pane metadata.
func rexIdentify(p *Pane, fg rexProcess, argv []string, cfg config.Config, names map[string]bool, id string, owner live.Entry) {
	if len(argv) == 0 || p.Cmd == "" || len(argv) == 6 && argv[1] == "read" && argv[2] == "--observe-tern" {
		return
	}
	cmd := normalizeExecBase(cmp.Or(fg.InvokedPath, fg.Name))
	switch {
	case interpreter(cmd):
		if script, ok := interpreterScriptArg(cmd, argv[1:]); ok {
			p.Agent = matchInterpreterScriptHarness(script, names, cfg.Harnesses)
		}
	case names[cmd]:
		p.Agent = cmd
	case semverBinaryName(fg.Name) && names["omp"] && filepath.Base(argv[0]) == "omp":
		p.Agent = "omp"
	case names["claude"] && isClaudeVersionedForeground(argv[0], fg.PID, cfg.Harnesses):
		p.Agent = "claude"
	case names["grok"] && live.IsGrokBinary(cmd):
		p.Agent = "grok"
	default:
		p.Agent = harnessNameForExec(cmd, cfg.Harnesses)
	}
	if p.Agent != "" && isNonInteractiveHarnessArgv(p.Agent, argv, cfg.Harnesses, true) {
		p.Agent = ""
		p.fgRejected = true
		return
	}
	if p.Agent == "" || IsOMPPane(*p) {
		return // Only a fresh OMP report can bind the active conversation.
	}
	if id != "" && PaneMatchesRegisteredEntryWithArgv(*p, argv, owner, p.Agent, names, cfg.Harnesses) {
		p.Tag = id
	}
	// Let Finalize apply Pi/OpenCode route precedence, including expired
	// reports, ahead of static resume flags and the launch record.
	if p.Tag != "" || isOpenCodePaneForConfig(*p, names, cfg.Harnesses) {
		return
	}
	if IsPiPaneForConfig(*p, names, cfg.Harnesses) {
		if launch, _, _ := live.PiRouteStatus(p.PID); launch != "" {
			return
		}
	}
	p.SessionID = sessionIDFromArgvForConfig(argv, names, cfg.Harnesses)
}

func (r rexMux) Panes() []Pane {
	inv, _ := r.Inventory()
	return inv.Panes
}

func (r rexMux) rememberCurrent(agent string, pid int) error {
	if axdir.ValidateSessionID(agent) != nil || strings.Contains(agent, "/") || r.caller == "" || r.caller != r.origin {
		return errors.New("cannot record a Session outside a Rex terminal")
	}
	inv, err := r.Inventory()
	if err != nil {
		return err
	}
	p, ok := SessionPane(inv.Panes, r.caller)
	if !ok || p.PID <= 1 || pid > 0 && p.PID != pid || p.SessionID != "" && p.SessionID != agent {
		return errors.New("Rex foreground changed before Session registration")
	}
	partial := Inventory{Scope: inv.Scope, Windows: map[string]LocationRecord{}}
	partial.Associate(p, agent)
	_, err = RememberLocations(partial)
	return err
}
