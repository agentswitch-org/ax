package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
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

// DiscoverForView classifies native harnesses before adoption. It never assigns
// an identity from a journal to a pane, locator or restore record.
func DiscoverForView(ctx context.Context, m mux.Multiplexer, backend string, indexed []session.Session, names map[string]bool, inv *mux.Inventory, err error) ([]session.Session, map[string]string, *mux.Inventory, error) {
	if inv == nil && err == nil {
		if inspector, ok := m.(mux.Inspector); ok && m.Active() {
			snapshot, e := inspector.Inventory()
			inv, err = &snapshot, e
		}
	}
	if err != nil {
		return indexed, nil, inv, err
	}
	if inv != nil {
		// A retained tag or status on a dead pane or a replacement shell is
		// not a foreground harness. Keep the Target and live shell visible.
		inv.Panes = slices.DeleteFunc(inv.Panes, func(p mux.Pane) bool {
			_, present := inv.Windows[p.Location.Key()]
			return p.Dead || inv.Complete && (!p.Location.IsTarget() || !present)
		})
		for i := range inv.Panes {
			p := &inv.Panes[i]
			if p.Shell() {
				p.Agent, p.SessionID, p.SessionVerified = "", "", false
			}
		}
		rejectConflictingWriters(inv, indexed)
		if names["omp"] {
			classifyNativeOMP(ctx, backend, inv.Panes)
		}
	}
	return adopt.DiscoverWithInventory(m, indexed, names, inv, err)
}

// Each backend identifies its panes independently. A second physical writer
// in a different backend must not turn the first claimant into an input route.
// Linked windows share one pane; managed viewers share their supervisor.
func rejectConflictingWriters(inv *mux.Inventory, indexed []session.Session) {
	var owners map[string]string
	for _, p := range inv.Panes {
		if p.Managed || p.SessionID == "" || p.ID == "" || strings.Contains(p.SessionID, "/") {
			continue
		}
		if owners == nil {
			owners = make(map[string]string)
		}
		if id, ok := owners[p.SessionID]; ok && id != p.ID {
			owners[p.SessionID] = ""
		} else {
			owners[p.SessionID] = p.ID
		}
	}
	if len(owners) == 0 {
		return
	}
	for i := range indexed {
		s := &indexed[i]
		if s.Host == "" && s.Managed {
			owners[s.ID] = ""
		}
	}
	for i := range inv.Panes {
		p := &inv.Panes[i]
		if id, ok := owners[p.SessionID]; !p.Managed && ok && id == "" {
			inv.Disassociate(*p, p.SessionID)
			p.SessionID, p.SessionVerified = "", false
		}
	}
}

// OMPViews is keyed by saved UUID. Valid only for the inventory just observed;
// neither a route for input nor evidence for a mutation.
type OMPViews map[string]OMPDisplay

var ErrObservedOnly = fmt.Errorf("%w: cannot control a journal or process observation", ErrInvalidInput)

// ViewOnly treats a peer report as a veto, never as a local pane handle.
// A local UUID and the same UUID on a peer are independent Sessions.
func (views OMPViews) ViewOnly(row session.Session) bool {
	return row.ObservedOnly || row.Host == "" && views[row.ID].NativeID != ""
}

// A stale display map cannot displace a selected managed run. A display-only
// row, including a managed process without a verified ID, never gets this path.
func (views OMPViews) observedVisit(row session.Session) bool {
	return row.ObservedOnly || row.Host == "" && !row.Managed && views[row.ID].NativeID != ""
}

// CheckSelection keeps the handoff visible in a popup. Passing this check
// does not authorize focus: Visit rechecks the native writer and Target.
func (views OMPViews) CheckSelection(row session.Session, focus bool) error {
	if !views.observedVisit(row) {
		return nil
	}
	v := views[row.ID]
	if !focus || row.Host != "" || !localOMP(row) || row.Managed || row.ManagedRun != nil || row.ManagedRunID != "" || v.NativeID == "" {
		return ErrObservedOnly
	}
	if caller := mux.DetectedName(); v.owner != "" && v.owner != caller {
		owner, watch := v.owner, ""
		if owner == "tern" {
			owner = "Tern"
			if caller == "rex" {
				watch = "; watch only: ax read --watch-tern ID"
			}
		}
		return observedHandoff(owner + ": save and exit OMP; refresh, Enter on same ID" + watch)
	}
	return nil
}

type observedHandoff string

func (e observedHandoff) Error() string { return string(e) }
func (observedHandoff) Unwrap() error   { return ErrObservedOnly }

type OMPDisplay struct {
	NativeID string
	Working  bool
	owner    string
	target   string
}

func (v OMPDisplay) Activity() string {
	if v.Working {
		return state.Working
	}
	return state.Idle
}

func (v OMPDisplay) Runtime(dirExists bool) state.Runtime {
	return state.Runtime{State: state.Live, Activity: v.Activity(), DirExists: dirExists}
}

func ObserveOMPViews(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, indexed []session.Session) OMPViews {
	return ompViews(ctx, m, inv, indexed, "", muxOMPSavedSession)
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
func ompViews(ctx context.Context, m mux.Multiplexer, inv *mux.Inventory, indexed []session.Session, dir string, probe ompViewProbe) OMPViews {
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
	probe, finish := batchTernOMP(ctx, m, inv, candidates, probe)
	var wg sync.WaitGroup
	workers := min(len(candidates), 4)
	for n := range workers {
		wg.Go(func() {
			for i := n; i < len(candidates) && ctx.Err() == nil; i += workers {
				v := &candidates[i]
				p := inv.LiveSessions[v.nativeID]
				saved, working, ok := probe(ctx, m, p, indexed)
				if !ok || saved.Managed || saved.Host != "" || uuid.Validate(saved.ID) != nil || !sameCleanPath(saved.Dir, p.Cwd) {
					continue
				}
				if _, routed := inv.LiveSessions[saved.ID]; !routed {
					v.savedID, v.working = saved.ID, working
					if p.AgentStatus == state.Working && locationViewMux("", p.Location.Instance, nil) != "tern" {
						v.working = true
					}
				}
			}
		})
	}
	wg.Wait()
	if finish != nil {
		finish()
	}
	// Missing a competing writer is not evidence of a unique match.
	if ctx.Err() != nil {
		return nil
	}
	claims := make(OMPViews, len(candidates))
	backend := mux.BackendName(m, config.Config{Mux: "none"})
	for _, v := range candidates {
		if v.savedID == "" {
			continue
		}
		if _, duplicate := claims[v.savedID]; duplicate {
			claims[v.savedID] = OMPDisplay{}
		} else {
			p := inv.LiveSessions[v.nativeID]
			owner := backend
			if backend == "composite" {
				owner, _, _ = mux.UnwrapValue(p.ID)
			}
			claims[v.savedID] = OMPDisplay{NativeID: v.nativeID, Working: v.working, owner: owner, target: p.Location.Key()}
		}
	}
	for id, v := range claims {
		if v.NativeID == "" {
			delete(claims, id)
		}
	}
	return claims
}

// Only the displayed Locations carry these aliases, never occupancy history.
func projectOMPLocations(observations OMPViews, panes map[string]mux.Pane, locations []LocationView) {
	for id := range observations {
		p := panes[id]
		for i := range locations {
			lv := &locations[i]
			if !lv.Live || lv.Key != p.Location.Key() {
				continue
			}
			if !slices.Contains(lv.Agents, id) {
				lv.Agents = append(lv.Agents, id)
			}
			if !slices.Contains(lv.Latest, id) {
				lv.Latest = append(lv.Latest, id)
			}
			break
		}
	}
}

// Keep only the observation bit in the peer cache. Resolving a native handle
// still requires the fresh report and Target checks in reportedOMPView.
func peerOMPObservation(ws *wire.Session) bool {
	return ws.ViewPaneID != "" && ws.State == state.Live && !ws.Managed && ws.ManagedRunID == "" &&
		(ws.Harness == "omp" || ws.Format == "omp") && adopt.IsNativeID(ws.ViewPaneID) && uuid.Validate(ws.ID) == nil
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
