package mux

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

func rexPopupArgs(m Multiplexer) (rexMux, map[string]any, bool, error) {
	sid, wid := os.Getenv("AX_REX_ORIGIN_SESSION"), os.Getenv("AX_REX_ORIGIN_WINDOW")
	origin, client := os.Getenv("AX_REX_ORIGIN"), os.Getenv("AX_REX_CLIENT")
	marked := origin != "" || sid != "" || wid != "" || client != ""
	if !marked && (!rexCaller() || DetectedName() != "rex") {
		return rexMux{}, nil, false, nil
	}
	m, _ = unwrapCompositeMember(m, "rex")
	r, ok := m.(rexMux)
	if !marked && !ok {
		return rexMux{}, nil, false, nil
	}
	if !ok || !r.isViewerCaller() {
		return rexMux{}, nil, true, errRexPickerSource
	}
	if !marked {
		// A launcher can exec ax pick without AX_REX_ORIGIN. Distinguish a
		// tiled shell from a popup by the calling block, never by its title.
		var src struct{ Session, Window, Kind string }
		if err := r.request(context.Background(), nil, &src, "do", "-s", r.caller, "-b", r.caller, "-e", rexPickerLayer); err != nil {
			return rexMux{}, nil, true, errRexPickerSource
		}
		if src.Kind == "tiled" {
			return rexMux{}, nil, false, nil
		}
		if src.Kind != "floating" {
			return rexMux{}, nil, true, errRexPickerSource
		}
		sid, wid = src.Session, src.Window
	} else if !RexPicker() || r.origin == r.caller {
		return rexMux{}, nil, true, errRexPickerSource
	}
	if !rexNativeID(sid, "session") || !rexNativeID(wid, "window") || client != "" && !rexNativeID(client, "client") {
		return rexMux{}, nil, true, errRexPickerSource
	}
	args := map[string]any{"instance": r.generation, "session": sid, "window": wid, "origin": origin,
		"picker": r.caller, "pid": os.Getpid(), "uid": os.Getuid(), "client": client}
	return r, args, true, nil
}

func rexDirectArgs(m Multiplexer) (rexMux, map[string]any, bool) {
	if os.Getenv("AX_REX_ORIGIN") != "" || os.Getenv("AX_REX_ORIGIN_SESSION") != "" ||
		os.Getenv("AX_REX_ORIGIN_WINDOW") != "" || os.Getenv("AX_REX_CLIENT") != "" ||
		!rexCaller() || DetectedName() != "rex" {
		return rexMux{}, nil, false
	}
	m, _ = unwrapCompositeMember(m, "rex")
	r, ok := m.(rexMux)
	if !ok || !r.isViewerCaller() || r.caller != r.origin {
		return rexMux{}, nil, false
	}
	var src struct {
		Session, Window, Kind string
		Root, Foreground      int
	}
	if err := r.request(context.Background(), nil, &src, "do", "-s", r.caller, "-b", r.caller, "-e", rexDirectLayer); err != nil {
		return rexMux{}, nil, false
	}
	if src.Kind != "tiled" || !rexNativeID(src.Session, "session") || !rexNativeID(src.Window, "window") ||
		src.Root <= 1 || src.Foreground <= 1 || !verifySelfInRootProcess(src.Root) || !verifySelfInRootProcess(src.Foreground) {
		return rexMux{}, nil, false
	}
	args := map[string]any{"instance": r.generation, "session": src.Session, "window": src.Window, "origin": "",
		"picker": r.caller, "pid": os.Getpid(), "direct_root": src.Root, "direct_fg": src.Foreground,
		"uid": os.Getuid(), "client": os.Getenv("REX_CLIENT"), "direct": true}
	return r, args, true
}

// VisitRexManaged handles only a launcher visit in the invoking Rex session.
// Once the launcher claims the visit, even a partial failure is terminal.
func VisitRexManaged(m Multiplexer, id, run string, host config.Host, verifyPeer PopupPeer) (bool, error) {
	r, args, handled, err := rexPopupArgs(m)
	if !handled || err != nil {
		return handled, err
	}
	return true, r.openManagedTab(args, id, run, host, verifyPeer)
}

func visitRexManagedResume(m Multiplexer, start func() (broker.Info, error)) (bool, broker.Info, error) {
	r, args, handled, err := rexPopupArgs(m)
	if !handled || err != nil {
		return handled, broker.Info{}, err
	}
	var snap struct {
		Revision uint64
		Tiled    int
		Origin   *rexManagedTarget
	}
	if err := r.request(context.Background(), args, &snap, "do", "-s", r.caller, "-b", r.caller, "-e", rexManagedSplitOrigin, "--args", "-"); err != nil {
		return true, broker.Info{}, fmt.Errorf("Rex picker source not confirmed: %w", err)
	}
	if snap.Revision == 0 {
		return true, broker.Info{}, errViewerChanged
	}
	info, err := start()
	if errors.Is(err, ErrResumeNotManaged) {
		return false, broker.Info{}, nil
	}
	if err != nil {
		return true, broker.Info{}, err
	}
	visit, err := managedPopupCommand(info.ID, info.RunID, config.Host{}, nil)
	if err != nil {
		return true, info, fmt.Errorf("Session %s resumed but viewer was not confirmed; inspect before retrying: %w", info.ID, err)
	}
	return true, info, r.openManagedTabWithVisit(args, visit, true)
}

// Resolve a direct selector once, before discovery or a split-only check.
// Keep the native ID for every fresh connection, even if the label moves.
func (r rexMux) pinDirectClient(args map[string]any) error {
	if args["direct"] != true || args["client"] == "" {
		return nil
	}
	selector := args["client"].(string)
	if rexNativeID(selector, "client") {
		return nil
	}
	var reply struct{ Clients []rexPlaceClient }
	if err := r.call("client.list", nil, &reply); err != nil {
		return err
	}
	id, err := rexSelectClient(reply.Clients, args["session"].(string), "", selector)
	if err != nil {
		return fmt.Errorf("Rex picker source not confirmed: %w", err)
	}
	args["client"] = id
	return nil
}

func (r rexMux) directSplitCount(args map[string]any) (int, error) {
	if err := r.pinDirectClient(args); err != nil {
		return 0, err
	}
	var snap struct {
		Revision uint64
		Tiled    int
	}
	if err := r.request(context.Background(), args, &snap, "do", "-s", r.caller, "-b", r.caller, "-e", rexManagedSplitOrigin, "--args", "-"); err != nil {
		return 0, fmt.Errorf("Rex caller not confirmed: %w", err)
	}
	if snap.Revision == 0 || snap.Tiled < 1 {
		return 0, errViewerChanged
	}
	return snap.Tiled, nil
}

func (r rexMux) tryPopupPeerAttach(args map[string]any, req splitPeerAttach) (bool, string, int, error) {
	if args["origin"] == "" {
		return false, "", 0, nil
	}
	call := func(script string, out any) error {
		return r.request(context.Background(), args, out, "do", "-s", r.caller, "-b", r.caller, "-e", script, "--args", "-")
	}
	var snap struct {
		Revision uint64
		Tiled    int
		Origin   *rexManagedTarget
	}
	if err := call(rexManagedSplitOrigin, &snap); err != nil {
		return true, "", 0, fmt.Errorf("Rex picker source not confirmed: %w", err)
	}
	if snap.Revision == 0 {
		return true, "", 0, errViewerChanged
	}
	if snap.Tiled < 2 || snap.Origin == nil ||
		!rexNativeID(snap.Origin.Window, "window") || snap.Origin.Window != args["window"] ||
		!rexNativeID(snap.Origin.Block, "block") || snap.Origin.Block != args["origin"] ||
		snap.Origin.Root <= 1 || snap.Origin.Foreground <= 1 {
		return false, "", 0, nil
	}
	origin := splitOrigin{
		Mux:     "rex",
		Server:  r.endpoint,
		Origin:  snap.Origin.Block,
		RootPID: snap.Origin.Root,
		FgPID:   snap.Origin.Foreground,
	}
	handled, fgPID, err := trySplitPeerAttach(origin, req, splitHandoffHooks{
		Revalidate: func() error {
			args["revision"] = snap.Revision
			var now struct {
				Revision uint64
				Tiled    int
				Origin   *rexManagedTarget
			}
			if err := call(rexManagedSplitOrigin, &now); err != nil {
				return fmt.Errorf("Rex picker source not confirmed: %w", err)
			}
			if now.Revision != snap.Revision || now.Tiled < 2 || now.Origin == nil ||
				now.Origin.Window != snap.Origin.Window || now.Origin.Block != snap.Origin.Block ||
				now.Origin.Root != snap.Origin.Root || now.Origin.Foreground != snap.Origin.Foreground {
				return errViewerChanged
			}
			return nil
		},
		Confirm: func(viewerPID int) error {
			delete(args, "revision")
			args["reuse"] = true
			args["split"] = true
			args["target"], args["block"] = snap.Origin.Window, snap.Origin.Block
			args["root"], args["foreground"] = snap.Origin.Root, viewerPID
			var result struct{ Focused string }
			if err := call(rexManagedFocus, &result); err != nil {
				return fmt.Errorf("Rex focus not confirmed; inspect tab %s before retrying: %w", snap.Origin.Window, err)
			}
			if result.Focused != snap.Origin.Block {
				return fmt.Errorf("Rex focus not confirmed; inspect tab %s before retrying", snap.Origin.Window)
			}
			return nil
		},
	})
	delete(args, "revision")
	delete(args, "reuse")
	delete(args, "split")
	return handled, snap.Origin.Block, fgPID, err
}

var errRexPickerSource = errors.New("cannot verify Rex picker source; reopen AgentSwitch in the source window")

const rexPickerLayer = `
for _, w in ipairs(assert(rex.session.view{}).windows) do
  for _, layer in ipairs(w.layers) do
    for _, b in ipairs(layer.blocks) do
      if b.block_id == rex.block_id then
        return {session=rex.session_id, window=w.window_id, kind=layer.kind}
      end
    end
  end
end
error("Rex picker block disappeared")`

const rexDirectLayer = `
for _, w in ipairs(assert(rex.session.view{}).windows) do
  for _, layer in ipairs(w.layers) do
    for _, b in ipairs(layer.blocks) do
      if b.block_id == rex.block_id then
        local p = assert(rex.call("com.superlogical.terminal.process", {session_id=rex.session_id, block_id=rex.block_id}))
        if p.last_exit then error("Rex picker exited") end
        return {session=rex.session_id, window=w.window_id, kind=layer.kind,
          root=p.child and p.child.pid or 0, foreground=p.foreground and p.foreground.pid or 0}
      end
    end
  end
end
error("Rex picker block disappeared")`

type rexManagedTarget struct {
	Session, Window, Block string
	Revision               uint64
	Root, Foreground       int
	Shared                 bool
}

func rexManagedPreCreateError(code string) bool {
	switch code {
	case "server_status", "server_instance", "picker_session", "picker_block",
		"list_clients", "client_missing", "client_ambiguous",
		"session_view", "window_missing", "picker_layer", "picker_label", "picker_process",
		"origin_missing", "origin_process", "focus_lost", "stale_revision":
		return true
	}
	return false
}

func (r rexMux) openManagedTab(args map[string]any, id, run string, host config.Host, verifyPeer PopupPeer) error {
	visit, err := managedPopupCommand(id, run, host, verifyPeer)
	if err != nil {
		return err
	}
	return r.openManagedTabWithVisit(args, visit, args["direct"] != true)
}

func (r rexMux) focusManagedTarget(args map[string]any, dst rexManagedTarget) error {
	args["target"], args["block"] = dst.Window, dst.Block
	args["root"], args["foreground"] = dst.Root, dst.Foreground
	if dst.Session != "" && dst.Session != args["session"] {
		args["target_session"] = dst.Session
		args["target_revision"] = dst.Revision
	} else {
		delete(args, "target_session")
		delete(args, "target_revision")
	}
	var result struct{ Focused string }
	err := r.request(context.Background(), args, &result, "do", "-s", r.caller, "-b", r.caller, "-e", rexManagedFocus, "--args", "-")
	delete(args, "target_session")
	delete(args, "target_revision")
	if err != nil {
		return fmt.Errorf("Rex focus not confirmed; inspect tab %s before retrying: %w", dst.Window, err)
	}
	if result.Focused != dst.Block {
		return fmt.Errorf("Rex focus not confirmed; inspect tab %s before retrying", dst.Window)
	}
	return nil
}

func (r rexMux) reuseManaged(args map[string]any, visit *popupVisit) (bool, error) {
	if visit.host.Name == "" && len(visit.owner.Clients) == 0 {
		return false, nil
	}
	if err := r.pinDirectClient(args); err != nil {
		return false, err
	}
	var view struct {
		Revision uint64
		App      string
		Targets  []rexManagedTarget
	}
	if err := r.request(context.Background(), args, &view, "do", "-s", r.caller, "-b", r.caller, "-e", rexManagedTargets, "--args", "-"); err != nil {
		return false, fmt.Errorf("Rex picker source or viewers not confirmed: %w", err)
	}
	if view.Revision == 0 {
		return false, errViewerChanged
	}
	// Direct pickers can infer a sole attached app. Never resolve a different
	// sole app on the fresh connection used for focus or creation.
	args["revision"], args["expected_app"] = view.Revision, view.App
	shared := false
	for _, dst := range view.Targets {
		if dst.Session != "" && !rexNativeID(dst.Session, "session") {
			return false, errViewerChanged
		}
		if !rexNativeID(dst.Window, "window") || !rexNativeID(dst.Block, "block") || dst.Root <= 1 {
			return false, errViewerChanged
		}
		pid := visit.match(dst.Root)
		if pid == 0 {
			continue
		}
		if pid < 0 || dst.Foreground <= 1 {
			return false, errViewerChanged
		}
		if dst.Shared {
			shared = true
			continue
		}
		if err := visit.confirm(dst.Root, pid); err != nil {
			return false, err
		}
		args["reuse"] = true
		err := r.focusManagedTarget(args, dst)
		delete(args, "reuse")
		if err != nil {
			return true, err
		}
		return true, visit.confirm(dst.Root, pid)
	}
	if shared {
		return true, errors.New("Rex viewer is open in a session shared with another app; switch tabs manually")
	}
	return false, nil
}

func (r rexMux) trySplitPopupHandoff(args map[string]any, visit *popupVisit) (bool, error) {
	if args["origin"] == "" {
		return false, nil
	}
	call := func(script string, out any) error {
		return r.request(context.Background(), args, out, "do", "-s", r.caller, "-b", r.caller, "-e", script, "--args", "-")
	}
	var snap struct {
		Revision uint64
		Tiled    int
		Origin   *rexManagedTarget
	}
	if err := call(rexManagedSplitOrigin, &snap); err != nil {
		return true, fmt.Errorf("Rex picker source not confirmed: %w", err)
	}
	if snap.Revision == 0 {
		return true, errViewerChanged
	}
	args["revision"] = snap.Revision
	if snap.Tiled < 2 || snap.Origin == nil ||
		!rexNativeID(snap.Origin.Window, "window") || snap.Origin.Window != args["window"] ||
		!rexNativeID(snap.Origin.Block, "block") || snap.Origin.Block != args["origin"] ||
		snap.Origin.Root <= 1 || snap.Origin.Foreground <= 1 {
		return false, nil
	}
	origin := splitOrigin{
		Mux:     "rex",
		Server:  r.endpoint,
		Origin:  snap.Origin.Block,
		RootPID: snap.Origin.Root,
		FgPID:   snap.Origin.Foreground,
	}
	handled, err := trySplitHandoff(origin, visit, splitHandoffHooks{
		Revalidate: func() error {
			args["revision"] = snap.Revision
			var now struct {
				Revision uint64
				Tiled    int
				Origin   *rexManagedTarget
			}
			if err := call(rexManagedSplitOrigin, &now); err != nil {
				return fmt.Errorf("Rex picker source not confirmed: %w", err)
			}
			if now.Revision != snap.Revision || now.Tiled < 2 || now.Origin == nil ||
				now.Origin.Window != snap.Origin.Window || now.Origin.Block != snap.Origin.Block ||
				now.Origin.Root != snap.Origin.Root || now.Origin.Foreground != snap.Origin.Foreground {
				return errViewerChanged
			}
			return nil
		},
		Confirm: func(viewerPID int) error {
			delete(args, "revision")
			args["reuse"] = true
			args["split"] = true
			err := r.focusManagedTarget(args, rexManagedTarget{
				Window:     snap.Origin.Window,
				Block:      snap.Origin.Block,
				Root:       snap.Origin.Root,
				Foreground: viewerPID,
			})
			delete(args, "reuse")
			delete(args, "split")
			return err
		},
	})
	if handled {
		delete(args, "revision")
	}
	delete(args, "reuse")
	delete(args, "split")
	return handled, err
}

func (r rexMux) openManagedTabWithVisit(args map[string]any, visit *popupVisit, allowSplit bool) error {
	if reused, err := r.reuseManaged(args, visit); reused || err != nil {
		return err
	}
	if allowSplit {
		if handled, err := r.trySplitPopupHandoff(args, visit); handled {
			return err
		}
	}
	return r.createManagedTab(args, visit)
}

func (r rexMux) createManagedTab(args map[string]any, visit *popupVisit) error {
	argv, owner := visit.argv, visit.owner
	host := visit.host
	run := visit.run
	call := func(script string, out any) error {
		return r.request(context.Background(), args, out, "do", "-s", r.caller, "-b", r.caller, "-e", script, "--args", "-")
	}
	if err := visit.checkCreation(); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	env := map[string]string{"AX_REX_ORIGIN": "", "AX_REX_ORIGIN_SESSION": "", "AX_REX_ORIGIN_WINDOW": "", "AX_REX_CLIENT": "",
		"TMUX": "", "TMUX_PANE": "", "AX_SESSION_ID": "", "AX_MANAGED_RUN_ID": ""}
	for _, key := range []string{"HOME", "AX_CONFIG", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		env[key] = os.Getenv(key)
	}
	if host.Name == "" {
		env["AX_PENDING_VISIT"] = run
	}
	args["options"] = map[string]any{"command": argv, "shell": "none", "login": false, "cwd": dir, "env": env,
		"exit": map[string]any{"on_completion": true, "quick_exit_threshold_ms": 0}}
	var created rexCreatedWindow
	if err := call(rexManagedCreate, &created); err != nil {
		var re *rexExecError
		if errors.As(err, &re) && rexManagedPreCreateError(re.script) {
			return fmt.Errorf("Rex picker source not confirmed: %w", err)
		}
		return rexLaunchError("picker source or launch", err)
	}
	if !rexNativeID(created.ID, "window") || created.ID == args["window"] || len(created.Blocks) != 1 || !rexNativeID(created.Blocks[0], "block") {
		return errRexLaunch
	}
	block := created.Blocks[0]
	query := map[string]any{"session_id": args["session"], "block_id": block, "method": "process"}
	pid := waitPopupExec(argv, func() (int, int) {
		var p struct {
			Child, Foreground rexProcess
			LastExit          any `json:"last_exit"`
		}
		if err := r.call("block.method", query, &p); err != nil || p.LastExit != nil || p.Child.UID != os.Getuid() ||
			p.Foreground.PID > 1 && p.Foreground.UID != os.Getuid() {
			return 0, 0
		}
		return p.Child.PID, p.Foreground.PID
	})
	if pid <= 1 || slices.Contains(owner.Clients, pid) {
		return fmt.Errorf("cannot verify viewer in new Rex tab %s; inspect before retrying", created.ID)
	}
	if err := visit.waitClient(pid); err != nil {
		return fmt.Errorf("inspect new Rex tab %s before retrying: %w", created.ID, err)
	}
	delete(args, "options")
	delete(args, "revision")
	if err := r.focusManagedTarget(args, rexManagedTarget{Window: created.ID, Block: block, Root: pid, Foreground: pid}); err != nil {
		return err
	}
	return visit.confirm(pid, pid)
}

// Validate the launcher on the same connection as each mutation. Never
// re-resolve a pinned app by label, size owner or recency.
const rexManagedSource = `
local a = rex.args
local function fail(code, err)
  if err then error("ax_rex:" .. code .. ": " .. tostring(err), 0) end
  error("ax_rex:" .. code, 0)
end
local function call(code, method, params)
  local res, err = rex.call(method, params)
  if not res then fail(code, err) end
  return res
end
local server = call("server_status", "server.status")
if "rex:" .. tostring(server.instance_id) ~= a.instance then fail("server_instance") end
if rex.session_id ~= a.session then fail("picker_session") end
if rex.block_id ~= a.picker then fail("picker_block") end
-- On macOS a default Rex login shell starts under stock /usr/bin/login (uid 0).
-- Recognize it only when the foreground process and every intermediate ancestor
-- belong to the calling user and end at that exact login child.
local function owned_child(p)
  if not p.child then return false end
  if p.child.user_id == a.uid then return true end
  if p.child.user_id ~= 0 or p.child.name ~= "login" or p.child.path ~= "/usr/bin/login" then
    return false
  end
  if not p.foreground or not p.foreground.pid or p.foreground.pid <= 1 or p.foreground.user_id ~= a.uid then
    return false
  end
  local ancs = p.ancestors
  if not ancs or #ancs < 1 then return false end
  local root = ancs[#ancs]
  if root.pid ~= p.child.pid or root.user_id ~= 0 or root.name ~= "login" or root.path ~= "/usr/bin/login" then
    return false
  end
  for i = 1, #ancs - 1 do
    if ancs[i].user_id ~= a.uid then return false end
  end
  return true
end
local function process_in(sid, id, allow_exit, code)
  local p = call(code or "process", "com.superlogical.terminal.process", {session_id=sid, block_id=id})
  if allow_exit and p.last_exit then return nil end
  if p.last_exit or not owned_child(p) then fail(code or "process") end
  return p
end
local function process(id, allow_exit, code)
  return process_in(a.session, id, allow_exit, code)
end
local function terminal(layer, b)
  return layer.state ~= "minimized" and b.creator_name == "com.superlogical.terminal" and server.host_id and b.host_id == server.host_id
end
local function window_in(v, sid, id, code)
  if v.session_id ~= sid then fail("picker_session") end
  for _, w in ipairs(v.windows or {}) do
    if w.window_id == id then return w end
  end
  fail(code or "window_missing")
end
local function window(v, id, code)
  return window_in(v, a.session, id, code)
end
local function client()
  local app, matched = nil, false
  for _, c in ipairs(call("list_clients", "session.list_clients", {session_id=a.session}).clients or {}) do
    if c.connection_state == "connected" then
      if c.client_id == a.client then matched = true end
      if c.info and c.info.kind == "app" then
        if a.client == "" and app then fail("client_ambiguous") end
        if a.client == "" or c.client_id == a.client then app = c.client_id end
      end
    end
  end
  if a.client ~= "" and (not matched or (a.direct and not app)) then fail("client_missing") end
  return app
end
local function destination_apps(sid, self_app)
  local attached = false
  for _, c in ipairs(call("list_clients", "session.list_clients", {session_id=sid}).clients or {}) do
    if c.connection_state ~= "lost" and c.info and c.info.kind == "app" then
      if c.client_id ~= self_app then return true, false end
      attached = c.connection_state == "connected"
    end
  end
  return false, attached
end
local function launcher(view)
  local source = window(view, a.window, "window_missing")
  local picker, origin = false, false
  for _, layer in ipairs(source.layers) do
    for _, b in ipairs(layer.blocks) do
      if b.block_id == a.picker or b.block_id == a.origin then
        local is_picker = b.block_id == a.picker
        if not terminal(layer, b) then fail(is_picker and "picker_layer" or "origin_missing") end
        local p = process(b.block_id, false, is_picker and "picker_process" or "origin_process")
        if is_picker then
          if a.direct then
            if picker or layer.kind ~= "tiled" then fail("picker_layer") end
            if not p.foreground or p.foreground.user_id ~= a.uid or p.child.pid ~= a.direct_root or p.foreground.pid ~= a.direct_fg then
              fail("picker_process")
            end
          else
            if picker or layer.kind ~= "floating" or #layer.blocks ~= 1 then fail("picker_layer") end
            if a.origin ~= "" and b.label ~= "AgentSwitch" then fail("picker_label") end
            if p.child.user_id ~= a.uid or p.child.pid ~= a.pid or not p.foreground or p.foreground.user_id ~= a.uid or p.foreground.pid ~= a.pid then
              fail("picker_process")
            end
          end
          picker = true
        else
          if origin then fail("origin_missing") end
          origin = true
        end
      end
    end
  end
  if not picker then fail("picker_block") end
  if a.origin ~= "" and not origin then fail("origin_missing") end
  return source
end
local app = client()
local invoking_app = (app and (app == a.client or (a.direct and a.client == ""))) and app or nil
if a.expected_app and a.expected_app ~= (invoking_app or "") then fail("client_missing") end
local v, err = rex.session.view{}
if not v then fail("session_view", err) end
if a.revision and v.revision ~= a.revision then fail("stale_revision") end
local source = launcher(v)
if v.active_window_id ~= a.window or source.focused_block_id ~= a.picker then fail("focus_lost") end
`

// Inspect only the calling window's non-minimized tiled blocks and the
// targeted origin block before attempting an in-place split handoff.
const rexManagedSplitOrigin = rexManagedSource + `
local tiled = 0
local origin_target = nil
for _, layer in ipairs(source.layers) do
  if layer.kind == "tiled" and layer.state ~= "minimized" then
    for _, b in ipairs(layer.blocks) do
      if b.block_id == a.origin then
        if terminal(layer, b) then
          local p = process(b.block_id, false, "origin_process")
          tiled = tiled + 1
          origin_target = {window=a.window, block=b.block_id, root=p.child.pid,
            foreground=p.foreground and p.foreground.pid}
        end
      elseif terminal(layer, b) then
        local p = call("target_process", "com.superlogical.terminal.process", {session_id=a.session, block_id=b.block_id})
        if not p.last_exit then tiled = tiled + 1 end
      else
        tiled = tiled + 1
      end
    end
  end
end
return {revision=v.revision, tiled=tiled, origin=origin_target}`

// Order the calling session first (origin, current window, remaining windows),
// then any other Rex session on this server reachable by the invoking app
// without touching another connected app client.
const rexManagedTargets = rexManagedSource + `
local targets = {}
local function collect_local(w)
  for _, layer in ipairs(w.layers) do
    if layer.kind == "tiled" then
      for _, b in ipairs(layer.blocks) do
        if terminal(layer, b) and not (a.direct and b.block_id == a.picker) then
          local p = process(b.block_id, true, "target_process")
          if p then
            local t = {session=a.session, revision=v.revision, window=w.window_id, block=b.block_id,
              root=p.child.pid, foreground=p.foreground and p.foreground.pid}
            if b.block_id == a.origin then table.insert(targets, 1, t)
            else table.insert(targets, t) end
          end
        end
      end
    end
  end
end
collect_local(source)
for _, w in ipairs(v.windows or {}) do if w.window_id ~= a.window then collect_local(w) end end
if invoking_app then
  local list = call("session_view", "session.attach_all", {event_scope="session"})
  local function collect_other(sid, rev, w, shared)
    local deferred = {}
    for _, layer in ipairs(w.layers) do
      if layer.kind == "tiled" then
        for _, b in ipairs(layer.blocks) do
          if terminal(layer, b) then
            local p = call("target_process", "com.superlogical.terminal.process", {session_id=sid, block_id=b.block_id})
            if p and not p.last_exit and owned_child(p) then
              local t = {session=sid, revision=rev, window=w.window_id, block=b.block_id, shared=shared,
                root=p.child.pid, foreground=p.foreground and p.foreground.pid}
              if b.block_id == w.focused_block_id then table.insert(targets, t)
              else table.insert(deferred, t) end
            end
          end
        end
      end
    end
    for _, t in ipairs(deferred) do table.insert(targets, t) end
  end
  for _, s in ipairs(list.sessions or {}) do
    if s.session_id ~= a.session then
      -- A shared viewer is not a focus candidate, but it isn't unopened either.
      local shared = destination_apps(s.session_id, invoking_app)
      local sv = call("session_view", "session.view", {session_id=s.session_id})
      for _, w in ipairs(sv.windows or {}) do
        if w.window_id == sv.active_window_id then collect_other(s.session_id, sv.revision, w, shared) end
      end
      for _, w in ipairs(sv.windows or {}) do
        if w.window_id ~= sv.active_window_id then collect_other(s.session_id, sv.revision, w, shared) end
      end
    end
  end
end
return {revision=v.revision, app=invoking_app, targets=(#targets > 0) and targets or nil}`

const rexManagedCreate = rexManagedSource + `
local result, err = rex.session.new_window{focus=false, layout={block={
  flavor="com.superlogical.terminal.shell", options=a.options}}}
if not result then fail("new_window", err) end
for _, w in ipairs(v.windows or {}) do
  if w.window_id == result.window_id then fail("duplicate_window") end
end
return result`

const rexManagedFocus = rexManagedSource + `
local dst_session = (a.target_session and a.target_session ~= "") and a.target_session or a.session
local cross_session = dst_session ~= a.session
local function check(view)
  local w = window_in(view, dst_session, a.target, "target_missing")
  if not a.reuse then
    if #w.layers ~= 1 or #w.layers[1].blocks ~= 1 or w.focused_block_id ~= a.block then
      fail("target_changed")
    end
  end
  for _, layer in ipairs(w.layers) do
    for _, b in ipairs(layer.blocks) do
      if b.block_id == a.block then
        if layer.kind ~= "tiled" or not terminal(layer, b) then fail("target_changed") end
        local p = process_in(dst_session, a.block, false, "target_process")
        if not a.reuse and p.child.user_id ~= a.uid then fail("target_process") end
        if p.child.pid ~= a.root or not p.foreground or p.foreground.pid ~= a.foreground or p.foreground.user_id ~= a.uid then
          fail("target_process")
        end
        return w
      end
    end
  end
  fail("target_missing")
end
if cross_session then
  if not a.reuse or not invoking_app then fail("client_missing") end
  -- Discovery's attach_all was on a different rex do connection. Attach
  -- this one to the exact destination before even listing its clients.
  local dst = {session_id=dst_session}
  local dv = call("session_view", "session.attach", dst).view
  if dv.revision ~= a.target_revision then fail("stale_revision") end
  check(dv)
  if destination_apps(dst_session, invoking_app) then fail("client_ambiguous") end
  local result, cerr = rex.call("client.perform", {client_id=invoking_app, action="session.select", origin="cli",
    timeout_ms=3000, session_id=dst_session, args={session_id=dst_session, window_id=a.target}})
  if not result or result.performed_by ~= invoking_app then fail("client_perform", cerr) end
  -- session.select can detach the app from the source. Recheck the exact
  -- client and viewer after its reply, before changing shared server focus.
  local function confirm_destination()
    local shared, attached = destination_apps(dst_session, invoking_app)
    if shared then fail("client_ambiguous") end
    if not attached and client() ~= invoking_app then fail("client_missing") end
    local view = call("session_view", "session.view", dst)
    return check(view).focused_block_id == a.block and view.active_window_id == a.target
  end
  v, err = rex.session.view{}
  if not v then fail("session_view", err) end
  launcher(v)
  if not confirm_destination() then
    call("focus_block", "session.focus_block", {session_id=dst_session, block_id=a.block})
    if not confirm_destination() then fail("focus_confirm") end
  end
  return {focused=a.block}
end
check(v)
-- The launcher's normal close restores its exact source, except when an
-- in-place split handoff must pin focus to the exact split block.
if a.block == a.origin and not a.split then return {focused=a.block} end
-- A connected app can keep a tab selection separate from server focus.
-- Only address the invoking app. Remote Control is optional in-session.
if invoking_app and a.target ~= a.window then
  local result, err = rex.call("client.perform", {client_id=invoking_app, action="session.select", origin="cli",
    timeout_ms=3000, session_id=a.session, args={session_id=a.session, window_id=a.target}})
  if result then
    if result.performed_by ~= invoking_app then fail("client_perform") end
  elseif not err or (not err:find("code=refused", 1, true) and not err:find("code=not_supported", 1, true)) then
    fail("client_perform", err)
  end
  v, err = rex.session.view{}
  if not v then fail("session_view", err) end
  check(v)
  local current = launcher(v)
  if client() ~= invoking_app or (v.active_window_id ~= a.target and (v.active_window_id ~= a.window or current.focused_block_id ~= a.picker)) then
    fail("focus_confirm")
  end
end
local focused, ferr = rex.session.focus_block{block_id=a.block}
if not focused then fail("focus_block", ferr) end
v, err = rex.session.view{}
if not v then fail("session_view", err) end
launcher(v)
if client() ~= app then fail("client_missing") end
if check(v).focused_block_id ~= a.block or v.active_window_id ~= a.target then fail("focus_confirm") end
return {focused=a.block}`
