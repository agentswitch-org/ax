package mux

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/shell"
)

// Use the complete native layout for mutations. Inventory deliberately omits
// the picker, non-terminal blocks and other panes that must not be transferred
// along with an agent.
type rexPlaceView struct {
	ID      string `json:"session_id"`
	Label   string
	Active  string `json:"active_window_id"`
	Windows []rexPlaceWindow
}

type rexPlaceWindow struct {
	ID      string `json:"window_id"`
	Label   string
	Focused string `json:"focused_block_id"`
	Layers  []struct {
		Kind   string
		Blocks []struct {
			ID    string `json:"block_id"`
			Owner string
		}
	}
}

func rexPlaceName(name string) error {
	if name == "" || strings.TrimSpace(name) != name || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid Rex name %q", name)
	}
	return nil
}

var errRexDestination = errors.New("Rex Location changed; select the live Location again")

func (r rexMux) placeView(loc Location) (rexPlaceView, rexPlaceWindow, error) {
	var v rexPlaceView
	if loc.Instance != r.generation || !rexNativeID(loc.SessionID, "session") {
		return v, rexPlaceWindow{}, errRexDestination
	}
	if err := r.call("session.view", map[string]string{"session_id": loc.SessionID}, &v); err != nil {
		return v, rexPlaceWindow{}, err
	}
	if v.ID == loc.SessionID {
		if loc.WindowID == "" {
			return v, rexPlaceWindow{}, nil
		}
		for _, w := range v.Windows {
			if w.ID == loc.WindowID && rexNativeID(w.ID, "window") {
				return v, w, nil
			}
		}
	}
	return v, rexPlaceWindow{}, errRexDestination
}

func (w rexPlaceWindow) contains(id string) bool {
	for _, layer := range w.Layers {
		for _, b := range layer.Blocks {
			if b.ID == id {
				return true
			}
		}
	}
	return false
}

// Never split the picker's temporary floating layer. Prefer the actual
// source block behind it, not the first pane of the active window.
func (w rexPlaceWindow) anchor() (string, error) {
	origin := os.Getenv("AX_REX_ORIGIN")
	var first string
	for _, layer := range w.Layers {
		if layer.Kind != "tiled" {
			continue
		}
		for _, b := range layer.Blocks {
			if !rexNativeID(b.ID, "block") {
				return "", errRexDestination
			}
			if b.ID == w.Focused {
				return b.ID, nil
			}
			if first == "" || b.ID == origin {
				first = b.ID
			}
		}
	}
	if first == "" {
		return "", errors.New("no tiled block in the selected Rex window")
	}
	return first, nil
}

// Resolve user-entered names once. An address with IDs must still exist on
// this server under this parent, even if a new window has the original label.
func (r rexMux) placeDestination(inv Inventory, dst Location, title string, createOnly bool) (Location, error) {
	if dst.SessionID != "" {
		rec, ok := inv.Windows[dst.Key()]
		if !ok || dst.Instance != r.generation {
			return Location{}, errRexDestination
		}
		dst = rec.Location
	} else {
		if dst.WindowID != "" || (dst.Instance != "" && dst.Instance != r.generation) {
			return Location{}, errRexDestination
		}
		dst.Instance = r.generation
		if err := rexPlaceName(dst.Session); err != nil {
			return Location{}, err
		}
		for _, rec := range inv.Windows {
			if !rec.IsTarget() && rec.Session == dst.Session {
				if createOnly || dst.SessionID != "" {
					return Location{}, fmt.Errorf("Rex session %q already exists; select it by ID", dst.Session)
				}
				dst = rec.Location
			}
		}
	}
	if dst.IsTarget() || title == "" {
		return dst, nil
	}
	if err := rexPlaceName(title); err != nil {
		return Location{}, err
	}
	for _, rec := range inv.Windows {
		if rec.IsTarget() && rec.ParentKey() == dst.ParentKey() && rec.Window == title {
			if createOnly || dst.IsTarget() {
				return Location{}, fmt.Errorf("Rex window %q already exists; select it by ID", title)
			}
			dst = rec.Location
		}
	}
	return dst, nil
}

func rexOpenParent(inv Inventory, target string) (Location, error) {
	if target == "" && inv.Origin.IsTarget() {
		p := inv.Origin
		p.Window, p.WindowID = "", ""
		return p, nil
	}
	var found Location
	byID := strings.HasPrefix(target, "session:") || strings.HasPrefix(target, "window:")
	for _, rec := range inv.Windows {
		if byID {
			if rec.WindowID == target || (!rec.IsTarget() && rec.SessionID == target) {
				return rec.Location, nil
			}
		} else if !rec.IsTarget() && (target == "" || rec.Session == target) {
			if found.SessionID != "" {
				return Location{}, errors.New("multiple matching Rex sessions; select a Location by ID")
			}
			found = rec.Location
		}
	}
	if found.SessionID != "" {
		return found, nil
	}
	if target == "" && len(inv.Windows) == 0 {
		// A freshly started server has no implicit session. Bootstrap only
		// for an untargeted Open, never for a stale or incomplete address.
		return Location{Session: "ax"}, nil
	}
	if byID || target == "" {
		return Location{}, errRexDestination
	}
	return Location{Session: target}, nil
}

func (r rexMux) Open(dir, title, command, agent, target string, focus bool) error {
	return r.OpenWithEndpoint(dir, title, command, agent, target, "", focus)
}

func (r rexMux) OpenWithEndpoint(dir, title, command, agent, target, endpoint string, focus bool) error {
	if strings.TrimSpace(command) == "" {
		return errors.New("missing Rex launch command")
	}
	inv, err := r.Inventory()
	if err != nil {
		return err
	}
	dst, err := rexOpenParent(inv, target)
	if err != nil {
		return err
	}
	if dst.SessionID == "" && target != "" {
		dst.Session = prefixName(target)
	}
	return r.launchAndFocus(dst, AgentPlacement{Dir: dir, Title: title, Command: command, Agent: agent, Endpoint: endpoint}, focus)
}

func (r rexMux) launchAndFocus(dst Location, a AgentPlacement, focus bool) error {
	loc, id, err := r.PlaceAgentPane(dst, a)
	if err != nil || !focus {
		return err
	}
	if _, err = r.focusAt(loc, id); err != nil {
		return fmt.Errorf("Rex created %s in %s but could not focus it; do not relaunch: %w", id, loc.DisplayPath(), err)
	}
	return nil
}

func (r rexMux) RestoreWindow(loc Location, a AgentPlacement, focus bool) error {
	if !loc.IsTarget() || strings.TrimSpace(a.Command) == "" || a.Pane != "" {
		return errors.New("select a live Rex Location to resume this Session")
	}
	a.NoRelocate = true
	return r.launchAndFocus(loc, a, focus)
}

func (r rexMux) RestoreSplit(loc Location, a AgentPlacement) error {
	return r.RestoreWindow(loc, a, false)
}

func (r rexMux) NewPane(loc Location, cmd string) error {
	if !loc.IsTarget() {
		return errors.New("select a Rex window to split")
	}
	return r.launchAndFocus(loc, AgentPlacement{Command: cmd}, true)
}

func (r rexMux) StagePane(loc Location, cmd string) error {
	if !loc.IsTarget() {
		return errors.New("select a Rex window to split")
	}
	_, err := r.PlaceAgent(loc, AgentPlacement{Command: cmd})
	return err
}

func (r rexMux) LaunchInParent(parent Location, a AgentPlacement) error {
	if parent.IsTarget() || a.Pane != "" {
		return errors.New("select a Rex session for a new window")
	}
	_, err := r.PlaceAgent(parent, a)
	return err
}

func (r rexMux) createLocation(parent Location, name string) (Location, error) {
	if parent.WindowID != "" {
		return Location{}, errors.New("select a Rex session for a new window")
	}
	newParent := parent.SessionID == "" && parent.Session == ""
	if newParent {
		parent.Session, name = name, ""
	}
	loc, _, err := r.placeRex(parent, AgentPlacement{Title: name, ExactTitle: true}, true)
	if newParent {
		loc.WindowID, loc.Window = "", ""
	}
	return loc, err
}

func (r rexMux) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	loc, _, err := r.PlaceAgentPane(dst, a)
	return loc, err
}

func (r rexMux) PlaceAgentPane(dst Location, a AgentPlacement) (Location, string, error) {
	return r.placeRex(dst, a, a.CreateOnly)
}

func rexPlaceLock(fn func() error) error {
	return axdir.WithLock(filepath.Join(axdir.State("locations"), "rex.lock"), fn)
}

func (r rexMux) placeRex(dst Location, a AgentPlacement, createOnly bool) (Location, string, error) {
	if a.Pane != "" && (a.NoRelocate || a.NativePID <= 0 || !rexNativeID(a.Pane, "block")) {
		return Location{}, "", errors.New("cannot verify Rex move source")
	}
	if a.Pane == "" && (a.NativePID != 0 || (a.Agent != "" && strings.TrimSpace(a.Command) == "")) {
		return Location{}, "", errors.New("missing Rex source block or launch command")
	}
	var loc Location
	var id string
	err := rexPlaceLock(func() error {
		inv, err := r.Inventory()
		if err != nil {
			return err
		}
		if a.CreateOnly {
			if !inv.Complete {
				return errClosedChanged
			}
			if err := checkNewChild(inv.Windows, dst, a.Title); err != nil {
				return err
			}
		}
		if !dst.IsTarget() && dst.Window != "" && !createOnly {
			a.Title, a.ExactTitle = dst.Window, true
		}
		var name string
		if a.ExactTitle {
			name = a.Title
		}
		dst, err = r.placeDestination(inv, dst, name, createOnly)
		if err != nil {
			return err
		}
		if !dst.IsTarget() && a.Title != "" {
			if err := rexPlaceName(a.Title); err != nil {
				return err
			}
		}
		if a.Pane != "" {
			loc, err = r.moveRex(dst, a)
			if err == nil {
				id = a.Pane
			}
			return err
		}
		if a.Agent != "" {
			if inventoryHasLiveSession(inv, a.Agent) {
				return ErrAlreadyLive
			}
			if err := inv.UnverifiedSessionError(a.Agent, a.Harness, nil); err != nil {
				return err
			}
		}
		layout, err := rexTerminalLayout(a)
		if err != nil {
			return err
		}
		if err := r.checkPickerFocus(inv.Origin); err != nil {
			return err
		}
		loc, id, err = r.launchRex(dst, a.Title, layout)
		return err
	})
	return loc, id, err
}

func rexShellLayout(opts map[string]any) map[string]any {
	return map[string]any{"block": map[string]any{"flavor": "com.superlogical.terminal.shell", "options": opts}}
}

func rexTerminalLayout(a AgentPlacement) (map[string]any, error) {
	opts := map[string]any{}
	if a.Dir != "" {
		dir, err := filepath.Abs(a.Dir)
		if err != nil || !config.DirExists(dir) {
			return nil, fmt.Errorf("Rex launch directory unavailable: %s", a.Dir)
		}
		opts["cwd"] = dir
	}
	if host, id, remote := strings.Cut(a.Agent, "/"); remote {
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		h, found := findHost(hostreg.Merge(cfg.Hosts), host)
		if !found {
			return nil, fmt.Errorf("unknown Rex launch host %q", host)
		}
		argv, literal := shell.DirectLiteralCommand(a.Command)
		fields, endpoint, ok := ResolveHostTransport(h, a.Dir)
		if !ok || !literal || id == "" || (a.RequireEndpoint && a.Endpoint == "") || (a.Endpoint != "" && endpoint != a.Endpoint) || len(argv) <= len(fields) || !slices.Equal(argv[:len(fields)], fields) || !remoteAttachTailMatchesSlice(argv[len(fields):], h, id) {
			return nil, fmt.Errorf("cannot verify Rex launch endpoint for %q", a.Agent)
		}
		if a.Dir == "" && HostTransportUsesRelativePaths(h) {
			wd, err := os.Getwd()
			if err != nil {
				return nil, err
			}
			opts["cwd"] = wd
		}
		opts["command"] = argv
	} else if a.Endpoint != "" || a.RequireEndpoint {
		return nil, errors.New("Rex endpoint requires a host-qualified Session")
	} else if a.Command != "" {
		opts["command"] = []string{"/bin/sh", "-c", a.Command}
	}
	if opts["command"] != nil {
		opts["shell"], opts["login"] = "none", false
	}
	return rexShellLayout(opts), nil
}

type rexCreatedWindow struct {
	ID     string   `json:"window_id"`
	Blocks []string `json:"block_ids"`
	Anchor string   `json:"anchor_id"`
}

type rexCreatedSession struct {
	ID      string             `json:"session_id"`
	Initial []rexCreatedWindow `json:"initial_windows"`
}

var errRexLaunch = errors.New("Rex did not confirm the requested Location; inspect before retrying")

// new_split accepts either a window (which follows its current focus) or
// an anchor. Check both on the mutation connection and use only the anchor.
const rexPlaceGuard = rexAttach + `
local function window(sid, wid)
  local v = call("session.view", {session_id=sid})
  for _, w in ipairs(v.windows or {}) do
    if w.window_id == wid then return w end
  end
  error("Rex window changed")
end
local function anchor(sid, wid, bid)
  for _, layer in ipairs(window(sid, wid).layers) do
    if layer.kind == "tiled" then
      for _, b in ipairs(layer.blocks) do
        if b.block_id == bid then return end
      end
    end
  end
  error("Rex split anchor changed")
end
`

const rexSplitAt = rexPlaceGuard + `
anchor(a.split.session_id, a.window, a.split.anchor_id)
return call("session.new_split", a.split)`

func (r rexMux) launchRex(dst Location, title string, layout map[string]any) (Location, string, error) {
	var result rexCreatedWindow
	var err error
	wantSession, wantWindow := "", ""
	switch {
	case dst.SessionID == "":
		var created rexCreatedSession
		wantSession, wantWindow = dst.Session, title
		args := map[string]any{"label": dst.Session, "initial_windows": []map[string]any{{"window_label": title, "layout": layout}}}
		err = r.call("session.create", args, &created)
		if err == nil {
			if len(created.Initial) != 1 || !rexNativeID(created.ID, "session") {
				return Location{}, "", errRexLaunch
			}
			dst.SessionID, result = created.ID, created.Initial[0]
		}
	case dst.IsTarget():
		_, w, viewErr := r.placeView(dst)
		if viewErr != nil {
			return Location{}, "", viewErr
		}
		anchor, anchorErr := w.anchor()
		if anchorErr != nil {
			return Location{}, "", anchorErr
		}
		split := map[string]any{"session_id": dst.SessionID, "anchor_id": anchor, "layout": layout, "direction": "horizontal", "side": "after", "focus": false}
		args := map[string]any{"instance": r.generation, "window": w.ID, "split": split}
		err = r.request(context.Background(), args, &result, "do", "-e", rexSplitAt, "--args", "-")
		if err == nil && result.Anchor != anchor {
			return Location{}, "", errRexLaunch
		}
	default:
		wantWindow = title
		err = r.call("session.new_window", map[string]any{"session_id": dst.SessionID, "window_label": title, "layout": layout, "focus": false}, &result)
	}
	if err != nil {
		return Location{}, "", rexLaunchError("launch", err)
	}
	dst.WindowID = cmp.Or(dst.WindowID, result.ID)
	if !rexNativeID(dst.WindowID, "window") || len(result.Blocks) != 1 || !rexNativeID(result.Blocks[0], "block") {
		return Location{}, "", errRexLaunch
	}
	id := result.Blocks[0]
	v, w, err := r.placeView(dst)
	if err != nil || dst.Instance == "" || !w.contains(id) || (wantSession != "" && v.Label != wantSession) || (wantWindow != "" && w.Label != wantWindow) {
		return Location{}, "", fmt.Errorf("%s: %w", id, errors.Join(errRexLaunch, err))
	}
	dst.Session, dst.Window = v.Label, w.Label
	return dst, id, nil
}
