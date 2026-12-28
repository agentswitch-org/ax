package mux

import (
	"errors"
	"fmt"
	"slices"
)

func (r rexMux) changeLocation(loc Location, verb, value string, dest Location) error {
	if loc.WindowID == "" && loc.Window != "" {
		return errRexDestination
	}
	return rexPlaceLock(func() error {
		v, _, err := r.placeView(loc)
		if err != nil {
			return err
		}
		switch verb {
		case "rename":
			return r.renameRex(loc, value)
		case "close":
			if loc.IsTarget() {
				return r.call("session.close_window", map[string]string{"session_id": loc.SessionID, "window_id": loc.WindowID}, nil)
			}
			return r.call("session.destroy", map[string]string{"session_id": loc.SessionID}, nil)
		case "left", "right":
			return r.reorderRex(loc, v, verb)
		case "move":
			// This is an explicit whole-window move, unlike PlaceAgent.
			if !loc.IsTarget() || dest.IsTarget() || dest.SessionID == loc.SessionID {
				return errors.New("select another Rex session to move this window")
			}
			if _, _, err := r.placeView(dest); err != nil {
				return err
			}
			_, err := r.transferRex(loc, dest, AgentPlacement{})
			return err
		default:
			return fmt.Errorf("Rex does not support Location action %q from AgentSwitch", verb)
		}
	})
}

func (r rexMux) renameRex(loc Location, name string) error {
	if err := rexPlaceName(name); err != nil {
		return err
	}
	method := "session.set_label"
	args := map[string]string{"session_id": loc.SessionID, "label": name}
	if loc.IsTarget() {
		method = "session.set_window_label"
		args["window_id"] = loc.WindowID
	}
	if err := r.call(method, args, nil); err != nil {
		return err
	}
	v, w, err := r.placeView(loc)
	if err != nil {
		return err
	}
	if loc.IsTarget() && w.Label != name || !loc.IsTarget() && v.Label != name {
		return errors.New("Rex did not confirm the requested name")
	}
	return nil
}

func (r rexMux) reorderRex(loc Location, v rexPlaceView, verb string) error {
	var ids []string
	args := map[string]string{"session_id": loc.SessionID}
	method, before, current := "session.move", "before_session_id", loc.SessionID
	if loc.IsTarget() {
		method, before, current = "session.move_window", "before_window_id", loc.WindowID
		args["window_id"] = current
		for _, w := range v.Windows {
			ids = append(ids, w.ID)
		}
	} else {
		var list struct{ Sessions []rexPlaceView }
		if err := r.call("session.list", nil, &list); err != nil {
			return err
		}
		for _, s := range list.Sessions {
			ids = append(ids, s.ID)
		}
	}
	i := slices.Index(ids, current)
	if i < 0 {
		return errRexDestination
	}
	// Both methods insert before a stable ID, or append if omitted.
	if verb == "left" {
		if i == 0 {
			return errors.New("already first in Rex")
		}
		args[before] = ids[i-1]
	} else if i+1 == len(ids) {
		return errors.New("already last in Rex")
	} else if i+2 < len(ids) {
		args[before] = ids[i+2]
	}
	return r.call(method, args, nil)
}
