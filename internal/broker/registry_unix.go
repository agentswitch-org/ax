//go:build darwin || linux

package broker

import (
	"context"
	"os"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// The existing exclusive Session claim serializes writers. Never carry an
// in-memory history across a released claim, even on a return to the same ID.
type sessionRegistry struct {
	ClientRegistry
	path    string
	dirty   bool
	timer   *time.Timer
	pending *ClientEvent // physical viewer: verify identity off the keystroke path
}

// LookupClients uses the live owner for a pinned run, never a saved connection
// count. An old or unreachable owner cannot certify even a count of zero.
func LookupClients(ctx context.Context, harness, id, run string) *ClientRegistry {
	if harness == "" || axdir.ValidateSessionID(id) != nil {
		return nil
	}
	if run == "" {
		var history ClientRegistry
		if axdir.ReadJSON(registryPath(harness, id), &history) != nil {
			return nil
		}
		return &history
	}
	rep, err := callSupervisor(ctx, request{Op: "clients", ID: id, RunID: run})
	if err != nil || rep.Info.Harness != harness {
		return nil
	}
	return rep.Registry
}

func (r *sessionRegistry) remember(c ClientRecord) {
	for i := range r.Clients {
		if r.Clients[i].ID == c.ID {
			r.Clients[i] = c
			return
		}
	}
	r.Clients = append(r.Clients, c)
	r.ClientCount = len(r.Clients)
}

func (r *sessionRegistry) record(e *ClientEvent) {
	switch e.Type {
	case "start":
		if r.Creator == nil && r.LastVisit == nil && r.LastInteraction == nil && r.ClientCount == 0 {
			r.Creator = e
		}
	case "visit":
		r.LastVisit = e
	default:
		r.LastInteraction = e
	}
	if e.ID != "" {
		r.remember(ClientRecord{ClientOrigin: e.ClientOrigin, PID: e.PID})
	}
	r.dirty = true
}

func (r *sessionRegistry) flush() {
	if r.dirty && r.path != "" && axdir.WriteJSON(r.path, &r.ClientRegistry) == nil {
		r.dirty = false
	}
}

// All registry operations run under control. A provisional launch has no
// durable key until the harness reports its first native identity.
func (s *supervisor) bindRegistry(id string, verified, initial bool) {
	if id == "" {
		s.closeRegistry()
		return
	}
	r := s.registry
	if r != nil && (r.path != "" || !verified) {
		if r.pending != nil {
			r.record(r.pending)
			r.pending = nil
		}
		return
	}
	next := &sessionRegistry{ClientRegistry: ClientRegistry{Clients: []ClientRecord{}}}
	if verified {
		next.path = registryPath(s.info.Harness, id)
		if err := axdir.ReadJSON(next.path, &next.ClientRegistry); err != nil && !os.IsNotExist(err) {
			// Don't overwrite unreadable history or fail a working PTY.
			s.closeRegistry()
			return
		}
	}
	s.registry = next
	if initial {
		s.note(actor(s.spec.Origin, os.Getppid()), "start", false)
	} else if r != nil {
		// The launch alias and the first proved conversation are one Session.
		if r.timer != nil {
			r.timer.Stop()
		}
		if r.Creator != nil {
			next.record(r.Creator)
		}
		for _, c := range r.Clients {
			next.remember(c)
		}
		for _, ev := range []*ClientEvent{r.LastVisit, r.LastInteraction, r.pending} {
			if ev != nil {
				next.record(ev)
			}
		}
	}
	// Native viewers follow /new. A switch isn't a new visit or input.
	if !initial {
		s.display.Lock()
		for _, v := range s.display.viewers {
			if v.pid != 0 && v.actor.ID != "" {
				next.remember(v.actor)
				next.dirty = true
			}
		}
		s.display.Unlock()
		for _, nc := range s.nativeClients {
			if nc.pid != 0 && nc.actor.ID != "" {
				next.remember(nc.actor)
				next.dirty = true
			}
		}
		next.flush()
	}
}

func (s *supervisor) closeRegistry() {
	if r := s.registry; r != nil {
		if r.timer != nil {
			r.timer.Stop()
		}
		r.flush()
		s.registry = nil
	}
}

func (s *supervisor) note(c ClientRecord, action string, physical bool) {
	r := s.registry
	if r == nil || c.ID == "" && action == "start" {
		return
	}
	e := &ClientEvent{ClientOrigin: c.ClientOrigin, PID: c.PID, Type: action, At: time.Now().UTC(), RunID: s.info.RunID}
	if physical && s.spec.nativeIdentityFormat() != "" {
		r.pending = e
	} else {
		r.record(e)
	}
	if action != "input" {
		r.flush()
		return
	}
	// At most one write per burst, with a bounded delay under steady typing.
	if r.timer == nil {
		r.timer = time.AfterFunc(500*time.Millisecond, func() {
			s.control.Lock()
			defer s.control.Unlock()
			if s.registry == r {
				r.timer = nil
				s.flushViewerInput()
			}
		})
	}
}

func (s *supervisor) flushViewerInput() {
	if r := s.registry; r != nil {
		if r.pending != nil {
			if _, err := s.observe(); err != nil || r != s.registry {
				return
			}
		}
		r.flush()
	}
}

func (s *supervisor) clientSnapshot() *ClientRegistry {
	if s.registry == nil {
		return nil
	}
	out := s.registry.ClientRegistry
	out.Clients = slices.Clone(out.Clients)
	s.display.Lock()
	seenPIDs := make(map[int]bool, len(s.display.viewers))
	for _, v := range s.display.viewers {
		if v.id == "" {
			continue
		}
		if v.pid > 0 {
			seenPIDs[v.pid] = true
		}
		if v.actor.ID == "" {
			out.UnknownConnections++
			continue
		}
		for i, c := range out.Clients {
			if c.ID == v.actor.ID && !c.Connected {
				out.Clients[i].Connected = true
				out.ConnectedCount++
				break
			}
		}
	}
	s.display.Unlock()
	for _, nc := range s.nativeClients {
		if nc.actor.ID == "" {
			if !seenPIDs[nc.pid] {
				out.UnknownConnections++
			}
			continue
		}
		for i, c := range out.Clients {
			if c.ID == nc.actor.ID && !c.Connected {
				out.Clients[i].Connected = true
				out.ConnectedCount++
				break
			}
		}
	}
	return &out
}
