package service

import (
	"context"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/webtheme"
)

// Event types emitted by Service.Subscribe for SSE and live clients.
const (
	EventSnapshot          = "snapshot"
	EventSessionUpdated    = "session.updated"
	EventSessionNeedsInput = "session.needs_input"
	EventSessionCompleted  = "session.completed"
	EventSessionRemoved    = "session.removed"
	EventLocationUpdated   = "location.updated"
	EventTurnsChanged      = "turns.changed"
)

// Event is a structured live update broadcast to subscribed clients.
type Event struct {
	Type      string       `json:"type"`
	Time      time.Time    `json:"time"`
	SessionID string       `json:"session_id,omitempty"`
	Session   *SessionView `json:"session,omitempty"`
	Snapshot  *Snapshot    `json:"snapshot,omitempty"`
}

// Subscribe registers a live event listener. The subscriber receives an initial
// EventSnapshot immediately, followed by incremental session/location diff
// events whenever state changes. Background polling runs only while at least
// one subscriber is active.
func (s *Service) Subscribe(ctx context.Context) (<-chan Event, func()) {
	ch := make(chan Event, 32)
	s.hubMu.Lock()
	cached := s.last
	if cached != nil {
		// Enqueue initial snapshot BEFORE adding ch to s.subs so no newer poll
		// delta can overtake the initial snapshot.
		snapCopy := *cached
		ch <- Event{Type: EventSnapshot, Time: snapCopy.GeneratedAt, Snapshot: &snapCopy}
	}
	s.subs[ch] = struct{}{}
	needPoller := s.stopPol == nil
	if needPoller {
		pollCtx, cancel := context.WithCancel(context.Background())
		s.stopPol = cancel
		go s.pollLoop(pollCtx)
	}
	s.hubMu.Unlock()

	if cached == nil {
		// Trigger a single coalesced poll so the poller itself emits the initial
		// snapshot strictly in order before any subsequent deltas.
		s.NotifyRefresh()
	}

	var stopOnce bool
	unsubscribe := func() {
		s.hubMu.Lock()
		if stopOnce {
			s.hubMu.Unlock()
			return
		}
		stopOnce = true
		delete(s.subs, ch)
		if len(s.subs) == 0 && s.stopPol != nil {
			s.stopPol()
			s.stopPol = nil
			s.last = nil
			s.turnWatches = nil
			s.pollGen++
		}
		s.hubMu.Unlock()
	}

	go func() {
		<-ctx.Done()
		unsubscribe()
	}()

	return ch, unsubscribe
}

type turnWatch struct {
	path    string
	expires time.Time
}

// Watch the indexed journal before reading it. A write during the read must
// wake the viewer too. Share one watch across viewers and keep its original
// baseline even if another viewer reads the new data first.
func (s *Service) watchTurns(id, path string) {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return
	}
	s.hubMu.Lock()
	defer s.hubMu.Unlock()
	if len(s.subs) == 0 {
		return
	}
	expires := time.Now().Add(22 * time.Second) // renewed by the idle 15s fallback
	if w := s.turnWatches[id]; w != nil && w.path == path {
		w.expires = expires
		return
	}
	if len(s.turnWatches) >= 8 {
		return
	}
	if s.turnWatches == nil {
		s.turnWatches = make(map[string]*turnWatch)
	}
	w := &turnWatch{path: path, expires: expires}
	s.turnWatches[id] = w
	go func() {
		ticker := time.NewTicker(450 * time.Millisecond)
		defer ticker.Stop()
		for now := range ticker.C {
			next, err := os.Stat(path)
			s.hubMu.Lock()
			if s.turnWatches[id] != w {
				s.hubMu.Unlock()
				return
			}
			if now.Before(w.expires) && err == nil && next.Size() == info.Size() && next.ModTime().Equal(info.ModTime()) {
				s.hubMu.Unlock()
				continue
			}
			delete(s.turnWatches, id)
			if err == nil && now.Before(w.expires) {
				s.notifyTurnsLocked(id)
			}
			s.hubMu.Unlock()
			return
		}
	}()
}

// A hint never advances the inventory watermark or displaces a queued delta.
// The next successful read rearms the watch; ordinary polling covers losses.
func (s *Service) notifyTurnsLocked(id string) {
	ev := Event{Type: EventTurnsChanged, SessionID: id, Time: time.Now().UTC()}
	for ch := range s.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

// NotifyRefresh triggers a coalesced poll diff for active subscribers after a
// mutating action (e.g. send, permissions toggle, archive, kill).
func (s *Service) NotifyRefresh() {
	s.hubMu.Lock()
	active := len(s.subs) > 0
	if !active {
		s.hubMu.Unlock()
		return
	}
	if s.pollRunning {
		s.pollDirty = true
		s.hubMu.Unlock()
		return
	}
	s.pollRunning = true
	s.hubMu.Unlock()
	go s.runCoalescedPoll(context.Background())
}

func (s *Service) pollLoop(ctx context.Context) {
	ticker := time.NewTicker(s.pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.triggerPoll(ctx)
		}
	}
}

func (s *Service) triggerPoll(ctx context.Context) {
	s.hubMu.Lock()
	if len(s.subs) == 0 {
		s.hubMu.Unlock()
		return
	}
	if s.pollRunning {
		s.pollDirty = true
		s.hubMu.Unlock()
		return
	}
	s.pollRunning = true
	s.hubMu.Unlock()
	s.runCoalescedPoll(ctx)
}

func (s *Service) runCoalescedPoll(ctx context.Context) {
	for {
		s.pollOnce(ctx)
		s.hubMu.Lock()
		if !s.pollDirty || len(s.subs) == 0 || ctx.Err() != nil {
			s.pollDirty = false
			s.pollRunning = false
			s.hubMu.Unlock()
			return
		}
		s.pollDirty = false
		s.hubMu.Unlock()
	}
}

func (s *Service) pollOnce(ctx context.Context) {
	s.hubMu.Lock()
	gen := s.pollGen
	active := len(s.subs) > 0
	s.hubMu.Unlock()
	if !active {
		return
	}
	snap, err := s.Snapshot(ctx, ListOptions{IncludeArchived: true})
	if err != nil {
		return
	}
	s.hubMu.Lock()
	if len(s.subs) == 0 || s.pollGen != gen {
		s.hubMu.Unlock()
		return
	}
	prev := s.last
	copySnap := snap
	s.last = &copySnap
	subs := make([]chan Event, 0, len(s.subs))
	for ch := range s.subs {
		subs = append(subs, ch)
	}
	s.hubMu.Unlock()

	if len(subs) == 0 {
		return
	}
	if hasPendingYolo(snap) && s.pollEvery > 450*time.Millisecond {
		time.AfterFunc(450*time.Millisecond, s.NotifyRefresh)
	}
	events := diffSnapshots(prev, &snap)
	if len(events) == 0 {
		return
	}
	for _, ch := range subs {
		lagged := false
		for _, ev := range events {
			select {
			case ch <- ev:
			default:
				lagged = true
			}
		}
		if lagged {
			// Drain stale buffered deltas and enqueue a full resync snapshot so
			// lagging subscribers never miss state transitions silently.
			for {
				select {
				case <-ch:
				default:
					goto sendResync
				}
			}
		sendResync:
			resync := snap
			select {
			case ch <- Event{Type: EventSnapshot, Time: snap.GeneratedAt, Snapshot: &resync}:
			default:
			}
		}
	}
}

func diffSnapshots(prev, curr *Snapshot) []Event {
	if prev == nil {
		copySnap := *curr
		return []Event{{Type: EventSnapshot, Time: curr.GeneratedAt, Snapshot: &copySnap}}
	}
	var events []Event
	prevByID := make(map[string]SessionView, len(prev.Sessions))
	for _, sv := range prev.Sessions {
		if sv.NonAgent {
			continue
		}
		prevByID[sv.Key] = sv
	}
	currByID := make(map[string]SessionView, len(curr.Sessions))
	for _, sv := range curr.Sessions {
		if sv.NonAgent {
			continue
		}
		currByID[sv.Key] = sv
		old, existed := prevByID[sv.Key]
		if !existed {
			svCopy := sv
			events = append(events, Event{
				Type:      EventSessionUpdated,
				Time:      curr.GeneratedAt,
				SessionID: sv.Key,
				Session:   &svCopy,
			})
			continue
		}
		if !sessionViewEqual(old, sv) {
			evType := EventSessionUpdated
			switch {
			case old.Waiting == "" && sv.Waiting != "":
				evType = EventSessionNeedsInput
			case (!old.Done && sv.Done) || (old.Activity == state.Working && sv.Activity == state.Idle && sv.Waiting == ""):
				evType = EventSessionCompleted
			}
			svCopy := sv
			events = append(events, Event{
				Type:      evType,
				Time:      curr.GeneratedAt,
				SessionID: sv.Key,
				Session:   &svCopy,
			})
		}
	}
	for id := range prevByID {
		if _, exists := currByID[id]; !exists {
			events = append(events, Event{
				Type:      EventSessionRemoved,
				Time:      curr.GeneratedAt,
				SessionID: id,
			})
		}
	}
	if !maps.Equal(prev.PeerStatus, curr.PeerStatus) || !maps.Equal(prev.MuxControls, curr.MuxControls) || !locationsEqual(prev.Locations, curr.Locations) || !nonAgentPanesEqual(prev.Sessions, curr.Sessions) || !uistate.Equal(prev.UIPrefs, curr.UIPrefs) || prev.WebTheme.Active != curr.WebTheme.Active || !webtheme.ProfilesEqual(prev.WebTheme.Profiles, curr.WebTheme.Profiles) || !slices.Equal(prev.Columns, curr.Columns) || !maps.Equal(prev.ColWidths, curr.ColWidths) {
		copySnap := *curr
		events = append(events, Event{
			Type:     EventLocationUpdated,
			Time:     curr.GeneratedAt,
			Snapshot: &copySnap,
		})
	}
	return events
}

func nonAgentPanesEqual(a, b []SessionView) bool {
	var pa, pb []SessionView
	for _, sv := range a {
		if sv.NonAgent {
			pa = append(pa, sv)
		}
	}
	for _, sv := range b {
		if sv.NonAgent {
			pb = append(pb, sv)
		}
	}
	if len(pa) != len(pb) {
		return false
	}
	for i := range pa {
		if pa[i].Key != pb[i].Key || !sessionViewEqual(pa[i], pb[i]) {
			return false
		}
	}
	return true
}

func hasPendingYolo(snap Snapshot) bool {
	for _, sess := range snap.Sessions {
		if sess.YoloPending != "" {
			return true
		}
	}
	return false
}

func sessionViewEqual(a, b SessionView) bool {
	return a.Unread == b.Unread &&
		a.Model == b.Model &&
		a.Effort == b.Effort &&
		a.Cost == b.Cost &&
		a.HasCost == b.HasCost &&
		a.LastOpened.Equal(b.LastOpened) &&
		a.State == b.State &&
		a.Activity == b.Activity &&
		a.Waiting == b.Waiting &&
		a.Yolo == b.Yolo &&
		a.YoloPending == b.YoloPending &&
		a.YoloError == b.YoloError &&
		a.Done == b.Done &&
		a.Failed == b.Failed &&
		a.Title == b.Title &&
		a.Name == b.Name &&
		a.Group == b.Group &&
		a.Archived == b.Archived &&
		a.NonAgent == b.NonAgent &&
		a.Kind == b.Kind &&
		a.Cmd == b.Cmd &&
		a.Mux == b.Mux &&
		a.Dir == b.Dir &&
		a.LocationKey == b.LocationKey &&
		a.PaneID == b.PaneID &&
		a.Last.Equal(b.Last) &&
		a.CtxPct == b.CtxPct &&
		a.HasCtx == b.HasCtx &&
		a.CtxTok == b.CtxTok &&
		a.CtxWindow == b.CtxWindow &&
		slices.Equal(a.Labels, b.Labels)
}

func locationsEqual(a, b []LocationView) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Key != b[i].Key ||
			a[i].Mux != b[i].Mux ||
			a[i].RelayActions != b[i].RelayActions ||
			a[i].DisplayName != b[i].DisplayName ||
			a[i].Live != b[i].Live ||
			a[i].DisplayPath != b[i].DisplayPath ||
			a[i].ShellOnly != b[i].ShellOnly ||
			a[i].PaneCount != b[i].PaneCount ||
			a[i].WindowLayout != b[i].WindowLayout ||
			!slices.Equal(a[i].Latest, b[i].Latest) ||
			a[i].Origin != b[i].Origin ||
			!slices.Equal(a[i].Agents, b[i].Agents) {
			return false
		}
	}
	return true
}
