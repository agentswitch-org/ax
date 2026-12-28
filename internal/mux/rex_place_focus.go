package mux

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
)

// FocusRexLaunch is the commit point of New session in the floating picker.
// Never resolve the block to a different window or launch another viewer.
func FocusRexLaunch(m Multiplexer, dst Location, block string, req AgentPlacement) error {
	if c, ok := m.(*compositeMux); ok {
		member, raw, err := c.locationOwner(dst)
		if err != nil {
			return err
		}
		owner, id, _ := unwrapComposite(block)
		if owner != "rex" || member.name != owner {
			return errRexDestination
		}
		m, dst, block = member.backend, raw, id
	}
	r, ok := m.(rexMux)
	if !ok || r.caller == r.origin || dst.Instance != r.generation || !rexNativeID(block, "block") {
		return errRexDestination
	}
	var run broker.Info
	if req.LaunchKey != "" {
		// Placement can finish before __ax_run registers its first client.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if info, found := broker.Lookup(req.Agent); found {
				if info.LaunchKey != req.LaunchKey || info.Harness != req.Harness || info.ID != req.Agent {
					return errViewerChanged
				}
				if len(info.Clients) > 0 {
					run = info
					break
				}
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("Session launch not confirmed; inspect %s before retrying\n%s", dst.DisplayPath(), block)
			}
			time.Sleep(30 * time.Millisecond)
		}
	}
	check := func() (Pane, Location, error) {
		inv, err := r.nativeInventory()
		if err != nil {
			return Pane{}, Location{}, err
		}
		if req.LaunchKey != "" {
			now, ok := broker.Lookup(req.Agent)
			if !ok || !sameViewerRun(run, now) || now.LaunchKey != req.LaunchKey {
				return Pane{}, Location{}, errViewerChanged
			}
			inv.bindViewers([]broker.Info{now})
		}
		for _, p := range inv.Panes {
			if p.ID == block && p.Location.Key() == dst.Key() && p.PID > 1 && !p.Dead {
				if req.LaunchKey != "" && (!p.Managed || p.SessionID != run.ID || !slices.Contains(run.Clients, p.PID)) {
					return Pane{}, Location{}, errViewerChanged
				}
				return p, inv.Origin, nil
			}
		}
		return Pane{}, Location{}, errRexDestination
	}
	before, _, err := check()
	if err != nil {
		return err
	}
	_, focusErr := r.focusAt(dst, block)
	var refused rexSwitchError
	if focusErr != nil && !errors.As(focusErr, &refused) {
		return fmt.Errorf("Rex focus not confirmed; inspect %s before retrying: %w", block, focusErr)
	}
	// The app request may have taken seconds. Recheck before acknowledging
	// focus or offering a destination for manual recovery.
	after, origin, err := check()
	if err != nil {
		return err
	}
	if after.PID != before.PID {
		return errViewerChanged
	}
	if focusErr != nil {
		if err := r.checkPickerFocus(origin); err != nil {
			return err
		}
		status := "Block created"
		if req.LaunchKey != "" {
			status = "Viewer created"
		}
		refused.action = "switch manually to " + after.Location.DisplayPath()
		message := fmt.Sprintf("%s; %s\nDo not relaunch.\n%s", status, refused.Error(), block)
		if req.LaunchKey != "" {
			message += "\nSession " + run.ID
		}
		return errors.New(message)
	}
	return nil
}

func (r rexMux) Focus(id string) error {
	inv, err := r.Inventory()
	if err != nil {
		return err
	}
	for _, p := range inv.Panes {
		if p.ID == id && !p.Dead {
			_, err = r.focusAt(p.Location, id)
			return err
		}
	}
	return errors.New("Rex block no longer available")
}

func (r rexMux) FocusLocation(dst Location) (string, error) {
	return r.focusAt(dst, "")
}

// Only app-switch refusals allow a managed picker to offer the verified
// viewer for manual selection. A stale source or destination does not.
type rexSwitchError struct {
	reason, action string
	cause          error
}

func (e rexSwitchError) Error() string {
	msg := e.reason + "; " + e.action
	if e.cause != nil {
		msg += ": " + e.cause.Error()
	}
	return msg
}

func (e rexSwitchError) Unwrap() error { return e.cause }

func (r rexMux) focusAt(dst Location, id string) (string, error) {
	if !dst.IsTarget() {
		return "", errors.New("select a Rex window to focus")
	}
	client, err := r.placeClient(dst)
	if err != nil {
		return "", err
	}
	_, w, err := r.placeView(dst)
	if err != nil {
		return "", err
	}
	// Window visits preserve its selected pane. The temporary picker is
	// the one exception: return to the exact block it covered.
	if id == "" && w.Focused == r.caller && r.caller != r.origin {
		id = r.origin
	}
	if id != "" && (!rexNativeID(id, "block") || !w.contains(id) || id == r.caller && r.caller != r.origin) {
		return "", errRexDestination
	}
	// A refused client action must leave the popup visible and focused
	// so it can show the error and Escape can restore the source block.
	if client != "" {
		var result struct {
			By string `json:"performed_by"`
		}
		args := map[string]any{
			"client_id": client, "action": "session.select", "origin": "cli", "timeout_ms": 3000,
			"args": map[string]string{"session_id": dst.SessionID, "window_id": dst.WindowID},
		}
		if err := r.call("client.perform", args, &result); err != nil {
			return "", rexSwitchError{"check Remote Control", "switch tabs manually", err}
		}
		if result.By != client {
			return "", errors.New("Rex did not confirm the selected client")
		}
	}
	if id == "" {
		err = r.call("session.focus_window", map[string]string{"session_id": dst.SessionID, "window_id": dst.WindowID}, nil)
	} else {
		err = r.call("session.focus_block", map[string]string{"session_id": dst.SessionID, "block_id": id}, nil)
	}
	if err != nil {
		return "", err
	}
	v, w, err := r.placeView(dst)
	if err != nil {
		return "", err
	}
	if v.Active != dst.WindowID || !rexNativeID(w.Focused, "block") || !w.contains(w.Focused) || id != "" && w.Focused != id {
		return "", errors.New("Rex did not confirm focus in the selected window")
	}
	return w.Focused, nil
}

type rexPlaceClient struct {
	ID       string `json:"client_id"`
	Info     struct{ Kind, Label string }
	State    string   `json:"connection_state"`
	Sessions []string `json:"session_ids"`
}

// A queued Enter can reach a popup after the user switched away. Check
// before creating a viewer as well as before switching to it.
func (r rexMux) checkPickerFocus(src Location) error {
	if r.caller == r.origin {
		return nil
	}
	v, w, err := r.placeView(src)
	if err != nil {
		return err
	}
	if v.Active != w.ID || w.Focused != r.caller || !w.contains(r.origin) ||
		os.Getenv("AX_REX_ORIGIN_SESSION") != src.SessionID || os.Getenv("AX_REX_ORIGIN_WINDOW") != w.ID {
		return errors.New("Rex picker lost focus; reopen AgentSwitch in the source window")
	}
	return nil
}

// An attachment doesn't say which session is visible. Prefer the app that
// owns the source terminal, never one selected by the destination's owner.
func (r rexMux) placeClient(dst Location) (string, error) {
	var session, owner string
	explicit := cmp.Or(os.Getenv("AX_REX_CLIENT"), os.Getenv("REX_CLIENT"))
	if r.caller == "" && explicit == "" {
		return "", nil
	}
	if r.caller != "" {
		inv, err := r.Inventory()
		if err != nil {
			return "", err
		}
		if !inv.Origin.IsTarget() || inv.OriginPane != r.origin {
			return "", errors.New("Rex source changed; reopen AgentSwitch from the current terminal")
		}
		session = inv.Origin.SessionID
		if r.caller != r.origin {
			if err := r.checkPickerFocus(inv.Origin); err != nil {
				return "", err
			}
			// A block's size owner need not be the app that pressed the key.
			// With an older binding require a unique attached app instead.
			explicit = os.Getenv("AX_REX_CLIENT")
			if explicit != "" && !rexNativeID(explicit, "client") {
				return "", errors.New("invalid Rex picker client; reopen AgentSwitch")
			}
		} else {
			_, w, err := r.placeView(inv.Origin)
			if err != nil {
				return "", err
			}
			for _, layer := range w.Layers {
				for _, b := range layer.Blocks {
					if b.ID == r.origin {
						owner = b.Owner
					}
				}
			}
		}
		// Server focus alone doesn't switch the app's selected tab.
		if session == dst.SessionID && inv.Origin.WindowID == dst.WindowID {
			return "", nil
		}
	}
	var reply struct{ Clients []rexPlaceClient }
	if err := r.call("client.list", nil, &reply); err != nil {
		return "", err
	}
	if session == dst.SessionID && r.caller == r.origin && explicit == "" && owner == "" &&
		!slices.ContainsFunc(reply.Clients, func(c rexPlaceClient) bool { return c.Info.Kind == "app" }) {
		return "", nil // headless terminal, no app to switch
	}
	return rexSelectClient(reply.Clients, session, owner, explicit)
}

func rexSelectClient(clients []rexPlaceClient, source, owner, explicit string) (string, error) {
	var selected string
	for _, c := range clients {
		if c.Info.Kind != "app" || c.State != "connected" || !rexNativeID(c.ID, "client") {
			continue
		}
		if explicit != "" {
			if c.ID != explicit && (strings.HasPrefix(explicit, "client:") || c.Info.Label != explicit) {
				continue
			}
		} else if owner != "" && c.ID != owner {
			continue
		}
		if source != "" && !slices.Contains(c.Sessions, source) {
			continue
		}
		if selected != "" {
			return "", errors.New("multiple matching Rex apps; refresh the picker shortcut with `ax bindings launcher rex` or set REX_CLIENT for the CLI")
		}
		selected = c.ID
	}
	if selected == "" && (source != "" || explicit != "" || owner != "") {
		return "", rexSwitchError{"no connected Rex app", "switch tabs manually", nil}
	}
	// A headless server with no source app can still focus its native window.
	return selected, nil
}
