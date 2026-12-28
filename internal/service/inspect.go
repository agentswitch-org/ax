package service

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

// InspectOptions describes the requesting transport, never a claim supplied by a client.
type InspectOptions struct {
	ReadOnly, Terminal, RelayTerminal, Events, Draft, Stage bool
	HistoryPages, RunInput                                  bool
}

// SessionCapabilities reports currently usable operations, not permission to
// skip the owner checks on the operation itself. Send never implies resume.
type SessionCapabilities struct {
	Send         bool `json:"send"`
	Stage        bool `json:"stage"`
	Interrupt    bool `json:"interrupt"`
	Respond      bool `json:"respond"`
	Terminal     bool `json:"terminal"`
	Turns        bool `json:"turns"`
	Events       bool `json:"events"`
	Draft        bool `json:"draft"`
	HistoryPages bool `json:"history_pages,omitempty"`
	RunInput     bool `json:"run_input,omitempty"`
}

type SessionInspection struct {
	Key            string                 `json:"key"`
	Host           string                 `json:"host"`
	ID             string                 `json:"id"`
	Harness        string                 `json:"harness"`
	State          string                 `json:"state"`
	Lifecycle      string                 `json:"lifecycle"`
	Activity       string                 `json:"activity"`
	Waiting        string                 `json:"waiting,omitempty"`
	Managed        bool                   `json:"managed"`
	ObservedOnly   bool                   `json:"observed_only,omitempty"`
	RunID          string                 `json:"run_id,omitempty"`
	Viewers        *int                   `json:"viewers,omitempty"` // verified native terminal clients, not browser sockets
	Supervisor     *broker.SupervisorMeta `json:"supervisor,omitempty"`
	ClientRegistry *broker.ClientRegistry `json:"client_registry,omitempty"`
	LocationKeys   []string               `json:"location_keys"`
	Capabilities   SessionCapabilities    `json:"capabilities"`
	Prompt         *SessionPrompt         `json:"prompt,omitempty"`

	PreferredLocationKey string `json:"preferred_location_key,omitempty"`
}

func validSessionHost(host string) bool {
	return len(host) <= 256 && utf8.ValidString(host) && host == strings.TrimSpace(host) &&
		!strings.ContainsAny(host, "/\\") && strings.IndexFunc(host, unicode.IsControl) < 0
}

func inspectKey(key string) (string, string, error) {
	host, id, _, err := splitPeerKey(key)
	if err != nil || !validSessionHost(host) || !validFeedID(id) || !utf8.ValidString(id) || strings.TrimSpace(key) != key || adopt.IsNativeID(id) || adopt.IsNonAgentID(id) {
		return "", "", fmt.Errorf("%w: expected a full Session key", ErrInvalidInput)
	}
	return host, id, nil
}

// Owner evidence is independent of the client transport. In particular a
// displayed Location is not evidence of either input or terminal access.
type inspectionRoutes struct {
	input, stage, terminal bool
	ambiguousHistory       bool
}

// Inspect does not follow prefixes, provisional launch aliases, remembered
// Targets or pane handles. A stale key must not describe a different Session.
func (s *Service) Inspect(ctx context.Context, key string, opts InspectOptions) (SessionInspection, error) {
	var out SessionInspection
	host, id, err := inspectKey(key)
	if err != nil {
		return out, err
	}
	if err := ctx.Err(); err != nil {
		return out, err
	}
	out.Key, out.Host, out.ID = key, host, id
	out.LocationKeys = []string{}
	var rt state.Runtime
	var routes inspectionRoutes
	if host != "" {
		cfg, _, cfgErr := s.configAndMux()
		if cfgErr != nil {
			return out, cfgErr
		}
		rt, routes, err = s.inspectPeer(ctx, cfg, &out)
	} else {
		rt, routes, err = s.inspectLocal(ctx, &out, opts.ReadOnly)
	}
	if err != nil {
		return SessionInspection{}, err
	}
	out.State, out.Activity, out.Waiting = rt.State, rt.Activity, rt.Waiting
	out.Lifecycle = state.Lifecycle(rt)
	slices.Sort(out.LocationKeys)
	if out.Managed && out.ObservedOnly {
		return out, ctx.Err() // a generation reference has no conversation
	}
	caps := &out.Capabilities
	caps.Turns = !routes.ambiguousHistory
	caps.Events, caps.Draft = opts.Events && caps.Turns, opts.Draft && !opts.ReadOnly
	// The peer report has no forward-history support bit. Don't infer it
	// from a version, a preview, or even a successful recent-turn read.
	if opts.HistoryPages && host == "" && caps.Turns {
		row, err := s.localEventSession(ctx, id)
		if err == nil && row.Harness == out.Harness && row.Managed == out.Managed && row.ManagedRunID == out.RunID {
			_, err = historySource(row)
			caps.HistoryPages = err == nil
			caps.Events = opts.Events && (caps.HistoryPages || strings.HasPrefix(row.Format, "adapter:"))
		} else {
			caps.Events = false
			if errors.Is(err, ErrAmbiguousID) {
				caps.Turns = false
			}
		}
	}
	if !opts.ReadOnly && rt.State == state.Live && !out.ObservedOnly && routes.input {
		caps.Send, caps.Interrupt = true, true
		caps.Stage = opts.Stage && routes.stage
		caps.Respond = out.Prompt != nil
		if host == "" {
			caps.RunInput = opts.RunInput && out.Managed && out.RunID != ""
			caps.Terminal = opts.Terminal && routes.terminal
		} else if opts.Terminal || opts.RelayTerminal {
			plan, err := s.PlanSessionTerminal(ctx, key, TerminalOptions{AttachOnly: true, RunID: out.RunID})
			if err == nil && plan.SessionID == key && plan.RunID == out.RunID {
				caps.Terminal = opts.Terminal && plan.Mode != "relay-pty" || opts.RelayTerminal && plan.Mode == "relay-pty"
			}
		}
	}
	return out, ctx.Err()
}

// LookupClients decodes a private snapshot, including on older supervisors.
// Publish attribution, never the native addresses or PIDs of other clients.
func inspectClients(ctx context.Context, harness, id, run string) *broker.ClientRegistry {
	r := broker.LookupClients(ctx, harness, id, run)
	if r == nil {
		return nil
	}
	for i := range r.Clients {
		r.Clients[i].PID, r.Clients[i].Location = 0, ""
	}
	for _, event := range []*broker.ClientEvent{r.Creator, r.LastVisit, r.LastInteraction} {
		if event != nil {
			event.PID, event.Location = 0, ""
		}
	}
	return r
}

func (s *Service) inspectLocal(ctx context.Context, out *SessionInspection, readOnly bool) (state.Runtime, inspectionRoutes, error) {
	if s.CanonicalSessionKey(out.ID) != out.ID {
		return state.Runtime{}, inspectionRoutes{}, ErrNotFound
	}
	// Share the inventory projection with Targets and SSE. Only the live
	// broker, not the projection, can certify a generation or its viewers.
	snap, err := s.cachedSnapshot(ctx)
	if err != nil {
		return state.Runtime{}, inspectionRoutes{}, err
	}
	var row *SessionView
	for i := range snap.Sessions {
		v := &snap.Sessions[i]
		if v.Host == "" && v.ID == out.ID && !v.NonAgent {
			if row != nil {
				return state.Runtime{}, inspectionRoutes{}, ErrAmbiguousID
			}
			row = v
		}
	}
	if row != nil && row.Managed && row.ObservedOnly {
		out.Harness, out.Managed, out.RunID, out.ObservedOnly = row.Harness, true, row.ManagedRunID, true
		return state.Runtime{State: row.State}, inspectionRoutes{}, nil
	}
	info, managed := broker.Lookup(out.ID)
	if !managed {
		if row == nil || row.Managed || row.ManagedRunID != "" {
			return state.Runtime{}, inspectionRoutes{}, ErrNotFound
		}
		out.Harness, out.ObservedOnly = row.Harness, row.ObservedOnly
		if row.State != state.Live && !row.ObservedOnly {
			out.ClientRegistry = inspectClients(ctx, row.Harness, out.ID, "")
		}
		routes := inspectionRoutes{ambiguousHistory: row.ambiguousHistory}
		if row.State == state.Live && row.PaneID != "" && row.LocationKey != "" {
			// LocationKeys comes from LiveTargetKeys, not the occupancy journal.
			// A projected OMP writer has a verified display Target but no route.
			switch {
			case row.ObservedOnly:
				for _, loc := range snap.Locations {
					if loc.Live && !loc.Remote && loc.Key == row.LocationKey && locationFromView(loc).IsTarget() && slices.Contains(loc.Agents, row.Key) {
						out.LocationKeys = append(out.LocationKeys, loc.Key)
						break
					}
				}
			case slices.Contains(row.LocationKeys, row.LocationKey):
				routes.input = true
				out.LocationKeys = append(out.LocationKeys, row.LocationKeys...)
			}
		}
		routes.terminal = row.Mux == "tmux" || row.Mux == "rex"
		return state.Runtime{State: row.State, Activity: row.Activity, Waiting: row.Waiting, Done: row.Done, Failed: row.Failed}, routes, nil
	}
	if info.ID != out.ID || info.RunID == "" || row != nil && (row.ObservedOnly || row.Harness != info.Harness) {
		return state.Runtime{}, inspectionRoutes{}, ErrNotFound
	}
	count := len(info.Clients)
	out.Harness, out.Managed, out.RunID, out.Viewers = info.Harness, true, info.RunID, &count
	out.Supervisor = info.Supervisor.Clone()
	out.ClientRegistry = inspectClients(ctx, info.Harness, info.ID, info.RunID)
	rt := state.Runtime{State: state.Live, Activity: state.Idle}
	if row != nil && row.Managed && row.ManagedRunID == info.RunID && row.State == state.Live {
		rt.Activity, rt.Waiting = row.Activity, row.Waiting
		rt.Done, rt.Failed = row.Done, row.Failed
		for _, p := range snap.managedPanes {
			if p.SessionID == out.ID && p.Agent == info.Harness && slices.Contains(info.Clients, p.PID) && !slices.Contains(out.LocationKeys, p.Location.Key()) {
				out.LocationKeys = append(out.LocationKeys, p.Location.Key())
			}
		}
		if slices.Contains(out.LocationKeys, row.PreferredLocationKey) {
			out.PreferredLocationKey = row.PreferredLocationKey
		}
	}
	// Before the first native report the broker can still expose the
	// launch identity. It isn't proof of the active conversation.
	routes := inspectionRoutes{ambiguousHistory: row != nil && row.ambiguousHistory}
	if (info.Format == "pi" || info.Format == "omp") && !managedRouteReady(info) {
		return rt, routes, nil
	}
	if !readOnly {
		out.Prompt, _ = openCodePrompt(ctx, info)
		if out.Prompt != nil {
			rt.Waiting = "input"
		}
	}
	routes.input, routes.stage, routes.terminal = true, true, true
	return rt, routes, nil
}

// Wire Locations list both input-backed Sessions and read-only observations.
// Keep the separate route evidence from the same report, never a pane address.
func reportedInputTargets(rep wire.Report) map[string][]string {
	var targets map[string][]string
	for _, row := range rep.Sessions {
		if row.State != state.Live || row.Managed || row.ObservedOnly || row.ViewPaneID != "" || len(row.LocationKeys) == 0 {
			continue
		}
		if targets == nil {
			targets = make(map[string][]string)
		}
		targets[row.ID] = slices.Clone(row.LocationKeys)
	}
	return targets
}

func (s *Service) inspectPeer(ctx context.Context, cfg config.Config, out *SessionInspection) (state.Runtime, inspectionRoutes, error) {
	// The shared refresh path coalesces recent reports and invalidates
	// lastFetched on failure. Never fall back to a stale local ID.
	r, err := s.refreshExactPeerRoute(ctx, cfg, out.Key, out.Host, out.ID)
	if err != nil {
		return state.Runtime{}, inspectionRoutes{}, err
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	peer := s.peers.entries[r.host]
	row, rt, err := exactPeerSession(peer, cfg, r.host, r.id, r.relay, r.conn)
	if err != nil {
		return state.Runtime{}, inspectionRoutes{}, err
	}
	out.Harness, out.Managed, out.ObservedOnly = row.Harness, row.Managed, row.ObservedOnly
	var routes inspectionRoutes
	if rt.State == state.Live {
		if row.Managed {
			out.RunID = rt.ManagedRunID
			routes.input = out.RunID != ""
			routes.stage = peer.capability != nil && peer.capability.StageDraft
		}
		for _, loc := range peer.locations {
			if !loc.Live || !locationFromView(loc).IsTarget() || !slices.Contains(loc.Agents, out.Key) {
				continue
			}
			if !slices.Contains(out.LocationKeys, loc.Key) {
				out.LocationKeys = append(out.LocationKeys, loc.Key)
			}
			if row.PeerTarget != nil && loc.Key == row.PeerTarget.Key {
				out.PreferredLocationKey = loc.Key
			}
			if native, ok := strings.CutPrefix(loc.Key, r.host+"::"); ok && !row.Managed && slices.Contains(peer.inputTargets[r.id], native) {
				routes.input = true
			}
		}
	}
	return rt, routes, nil
}

// Caller holds peers.mu. Runtime and input evidence are keyed by Session,
// not by report row. Never splice a duplicate's run into another identity.
func exactPeerSession(peer *peerSnapshot, cfg config.Config, host, id string, relay bool, conn any) (*session.Session, state.Runtime, error) {
	if peer == nil || peer.lastFetched.IsZero() || peer.status != "online" || peer.suppressed != "" ||
		relay && (peer.ownerKind != "relay" || peer.ownerConn != conn) ||
		!relay && (peer.ownerKind != "ssh" || !sshOwnerTargetMatches(cfg, host, peer)) {
		return nil, state.Runtime{}, ErrNotFound
	}
	var row *session.Session
	for i := range peer.sessions {
		v := &peer.sessions[i]
		if v.Host == host && v.ID == id {
			if row != nil {
				return nil, state.Runtime{}, ErrAmbiguousID
			}
			row = v
		}
	}
	rt, ok := peer.runtimes[host+"/"+id]
	if row == nil || !ok || row.ManagedRunID != rt.ManagedRunID ||
		rt.ManagedRunID != "" && (!row.Managed || rt.State != state.Live || len(rt.ManagedRunID) > 128 || strings.IndexFunc(rt.ManagedRunID, unicode.IsControl) >= 0) {
		return nil, state.Runtime{}, ErrNotFound
	}
	return row, rt, nil
}
