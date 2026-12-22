package service

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

// muxOMPSavedSession supplies display evidence, never a route for input or a
// binding to persist. Each provider must recheck the live Target and writer.
func muxOMPSavedSession(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (saved session.Session, working bool, ok bool) {
	if locationViewMux("", p.Location.Instance, nil) == "tern" {
		return ternOMPSavedSession(ctx, m, p, indexed)
	}
	if mux.ZellijOMPViewCandidate(p) {
		return zellijOMPSavedSession(ctx, m, p, indexed)
	}
	return nativeOMPSavedSession(ctx, m, p, indexed)
}

type ompView struct {
	nativeID string
	savedID  string
	working  bool
}

func eligibleOMPView(id string, p mux.Pane) bool {
	if mux.ZellijOMPViewCandidate(p) {
		return adopt.IsNativeID(id)
	}
	return mux.IsOMPPane(p) && p.SessionID == "" && !p.SessionVerified && p.Tag == "" &&
		!p.Dead && p.PID > 1 && !p.Shell() && p.Location.IsTarget() && adopt.IsNativeID(id)
}

// Probe only native handles from this inventory. A shared deadline and limited
// parallelism keep a host with many panes from serializing slow mux lookups.
func (s *Service) ompViews(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, indexed []session.Session, dir string) []ompView {
	if inv == nil || len(indexed) == 0 {
		return nil
	}
	var candidates []ompView
	for id, p := range inv.LiveSessions {
		if !eligibleOMPView(id, p) || dir != "" && !sameCleanPath(dir, p.Cwd) {
			continue
		}
		if _, live := inv.Windows[p.Location.Key()]; live {
			candidates = append(candidates, ompView{nativeID: id})
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	workers := min(len(candidates), 4)
	for n := range workers {
		wg.Go(func() {
			for i := n; i < len(candidates) && ctx.Err() == nil; i += workers {
				v := &candidates[i]
				p := inv.LiveSessions[v.nativeID]
				saved, working, ok := s.ompViewFn(ctx, m, p, indexed)
				if !ok || saved.Host != "" || uuid.Validate(saved.ID) != nil || !sameCleanPath(saved.Dir, p.Cwd) {
					continue
				}
				if _, routed := inv.LiveSessions[saved.ID]; !routed {
					v.savedID, v.working = saved.ID, working
				}
			}
		})
	}
	wg.Wait()
	claims := make(map[string]int, len(candidates))
	for _, v := range candidates {
		claims[v.savedID]++
	}
	return slices.DeleteFunc(candidates, func(v ompView) bool { return v.savedID == "" || claims[v.savedID] != 1 })
}

// Apply only to the view, after recording native occupancy. In particular,
// never rewrite Inventory.LiveSessions or carry a binding to the next poll.
func projectOMPViews(observations []ompView, panes map[string]mux.Pane, locations []LocationView, runtimes map[string]state.Runtime) (nativeBySaved map[string]string, hidden map[string]bool) {
	if len(observations) == 0 {
		return nil, nil
	}
	nativeBySaved = make(map[string]string, len(observations))
	hidden = make(map[string]bool, len(observations))
	for _, v := range observations {
		p := panes[v.nativeID]
		nativeBySaved[v.savedID] = v.nativeID
		hidden[v.nativeID] = true
		panes[v.savedID] = p
		activity := state.Idle
		if v.working {
			activity = state.Working
		}
		runtimes[v.savedID] = state.Runtime{State: state.Live, Activity: activity, DirExists: runtimes[v.savedID].DirExists}
		for i := range locations {
			lv := &locations[i]
			if !lv.Live || lv.Key != p.Location.Key() {
				continue
			}
			if !slices.Contains(lv.Agents, v.savedID) {
				lv.Agents = append(lv.Agents, v.savedID)
			}
			if !slices.Contains(lv.Latest, v.savedID) {
				lv.Latest = append(lv.Latest, v.savedID)
			}
			break
		}
	}
	return nativeBySaved, hidden
}

// reportedOMPView accepts an exact handle in a fresh connector response only.
// The UUID and Target must still be present together in the gateway snapshot.
func reportedOMPView(snap Snapshot, rep wire.Report, host, nativeID string) *SessionView {
	var saved *wire.Session
	for i := range rep.Sessions {
		ws := &rep.Sessions[i]
		if ws.ViewPaneID != nativeID {
			continue
		}
		if saved != nil || ws.Harness != "omp" || ws.State != state.Live || uuid.Validate(ws.ID) != nil {
			return nil
		}
		saved = ws
	}
	if saved == nil {
		return nil
	}
	var target string
	for _, wl := range rep.Locations {
		if !slices.Contains(wl.Agents, saved.ID) {
			continue
		}
		if target != "" || wl.Instance == "" || wl.SessionID == "" || wl.WindowID == "" {
			return nil
		}
		target = mux.Location{Instance: host + "::" + wl.Instance, SessionID: wl.SessionID, WindowID: wl.WindowID}.Key()
	}
	var match *SessionView
	for i := range snap.Sessions {
		sv := &snap.Sessions[i]
		if sv.Host != host || sv.ID != saved.ID {
			continue
		}
		if match != nil || target == "" || sv.LocationKey != target || sv.State != state.Live || sv.Harness != "omp" || sv.Dir != saved.Dir {
			return nil
		}
		match = sv
	}
	return match
}
