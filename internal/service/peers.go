package service

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
)

const (
	peerRefreshInterval = 10 * time.Second
	peerMaxBackoff      = 60 * time.Second
	peerFetchTimeout    = 4 * time.Second
)

type peerSnapshot struct {
	sessions    []session.Session
	runtimes    map[string]state.Runtime
	locations   []LocationView
	status      string
	refreshing  bool
	failCount   int
	nextRefresh time.Time
}

type peerCache struct {
	mu      sync.Mutex
	entries map[string]*peerSnapshot
}

// PeerReportFetcher fetches a single direct peer node's 1-hop wire.Report.
// Overridable in tests via Options.FetchPeer.
type PeerReportFetcher func(ctx context.Context, h config.Host) (wire.Report, error)

func defaultFetchPeer(ctx context.Context, h config.Host) (wire.Report, error) {
	pctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	// Deliberately omit --federated so each peer reports ONLY its own local
	// Sessions and local mux Locations (strict 1-hop peer graph, no forwarding).
	argv, err := remoteAXArgv(h, false, "list", "--json", "--all")
	if err != nil {
		return wire.Report{}, err
	}
	out, err := remoteHostExec(pctx, argv)
	if err != nil {
		return wire.Report{}, err
	}
	var rep wire.Report
	if err := json.Unmarshal(out, &rep); err != nil {
		return wire.Report{}, err
	}
	return rep, nil
}

func validPeerSessionID(id string) bool {
	return id != "" && !strings.HasPrefix(id, "-") && !strings.ContainsAny(id, "/\\\x00")
}

func peerTurns(ctx context.Context, cfg config.Config, host, id string, limit int, includeTools bool) ([]session.Turn, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return nil, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	argv, err := remoteAXArgv(h, false, "read", id, "--limit", strconv.Itoa(limit), "--format", "json")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	out, err := remoteHostExec(ctx, argv)
	if err != nil {
		return nil, fmt.Errorf("read peer Session: %w", err)
	}
	var row struct {
		ID    string             `json:"id"`
		Turns []session.NormTurn `json:"turns"`
	}
	if err := json.Unmarshal(out, &row); err != nil {
		return nil, err
	}
	if row.ID != id {
		return nil, fmt.Errorf("%w: peer returned a different Session", ErrNotFound)
	}
	turns := make([]session.Turn, 0, len(row.Turns))
	for _, turn := range row.Turns {
		if !includeTools && turn.Role == "tool" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, turn.Ts)
		turns = append(turns, session.Turn{Role: turn.Role, Text: turn.Text, Time: at})
	}
	return turns, nil
}

func peerSend(ctx context.Context, cfg config.Config, host, id string, opts SendOptions) error {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	args := []string{"send"}
	if opts.Interrupt {
		args = append(args, "--interrupt")
	}
	if !opts.Enter {
		args = append(args, "--no-enter")
	}
	args = append(args, id)
	if opts.Text != "" {
		args = append(args, "--", opts.Text)
	}
	argv, err := remoteAXArgv(h, false, args...)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := remoteHostExec(pctx, argv); err != nil {
		return fmt.Errorf("send to peer Session: %w", err)
	}
	return nil
}

func peerTerminalPlan(cfg config.Config, host, id string, opts TerminalOptions) (TerminalPlan, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return TerminalPlan{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	args := []string{"attach", id}
	if opts.Yolo {
		args = append(args, "--yolo")
	}
	if extra := strings.TrimSpace(opts.Args); extra != "" {
		args = append(args, "--args", extra)
	}
	argv, err := remoteAXArgv(h, true, args...)
	if err != nil {
		return TerminalPlan{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	key := host + "/" + id
	return TerminalPlan{
		Argv:      argv,
		Env:       defaultTermEnv(),
		UnsetEnv:  []string{"TMUX", "TMUX_PANE"},
		Label:     key,
		Target:    host,
		Mode:      "remote-ssh",
		SessionID: key,
		Options:   opts,
	}, nil
}

func peerBackoff(fails int) time.Duration {
	if fails <= 0 {
		return peerRefreshInterval
	}
	return min(peerRefreshInterval<<min(fails, 3), peerMaxBackoff)
}

func (s *Service) peerSnapshot(hosts []config.Host) ([]session.Session, map[string]state.Runtime, []LocationView, map[string]string) {
	if len(hosts) == 0 {
		return nil, nil, nil, nil
	}
	if s.peers == nil {
		return nil, nil, nil, nil
	}
	now := time.Now()
	keep := make(map[string]struct{}, len(hosts))
	for _, h := range hosts {
		keep[h.Name] = struct{}{}
	}

	var toRefresh []config.Host
	var allSessions []session.Session
	allRT := map[string]state.Runtime{}
	var allLocs []LocationView
	statuses := make(map[string]string, len(hosts))

	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	for name := range s.peers.entries {
		if _, ok := keep[name]; !ok {
			delete(s.peers.entries, name)
		}
	}
	for _, h := range hosts {
		e, ok := s.peers.entries[h.Name]
		if !ok {
			e = &peerSnapshot{status: "checking"}
			s.peers.entries[h.Name] = e
		}
		if !e.refreshing && (e.nextRefresh.IsZero() || !now.Before(e.nextRefresh)) {
			e.refreshing = true
			toRefresh = append(toRefresh, h)
		}
		statuses[h.Name] = e.status
		allSessions = append(allSessions, e.sessions...)
		maps.Copy(allRT, e.runtimes)
		allLocs = append(allLocs, e.locations...)
	}
	s.peers.mu.Unlock()

	if len(toRefresh) > 0 {
		for _, h := range toRefresh {
			go s.refreshPeerAsync(h)
		}
	}
	return allSessions, allRT, allLocs, statuses
}

func (s *Service) refreshPeerAsync(h config.Host) {
	fetch := s.fetchPeerFn
	if fetch == nil {
		fetch = defaultFetchPeer
	}
	rep, err := fetch(context.Background(), h)
	now := time.Now()

	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[h.Name]
	if !ok {
		e = &peerSnapshot{}
		s.peers.entries[h.Name] = e
	}
	e.refreshing = false
	if err != nil || rep.SchemaVersion < wire.MinSchemaVersion || rep.SchemaVersion > wire.SchemaVersion {
		e.sessions, e.runtimes, e.locations = nil, nil, nil
		e.failCount++
		e.status = "offline"
		if err == nil {
			e.status = "stale"
		}
		e.nextRefresh = now.Add(peerBackoff(e.failCount))
		s.peers.mu.Unlock()
		s.NotifyRefresh()
		return
	}
	sessions, rt, locs := unpackPeerReport(h.Name, rep)
	e.sessions = sessions
	e.runtimes = rt
	e.locations = locs
	e.status = "online"
	e.failCount = 0
	e.nextRefresh = now.Add(peerRefreshInterval)
	s.peers.mu.Unlock()

	s.NotifyRefresh()
}

func PeerSession(ws wire.Session, host string) session.Session {
	opened := meta.OpenedAt(host + "/" + ws.ID)
	if ws.LastOpened.After(opened) {
		opened = ws.LastOpened
	}
	if ws.Last.IsZero() {
		ws.Last = ws.IdleSince
	}
	format := ""
	if ws.Harness == "antigravity" {
		ws.Harness = "agy"
		format = "antigravity"
	} else if ws.Harness == "agy" {
		format = "antigravity"
	}
	return session.Session{Details: ws.Details, Host: host, Format: format, LastOpened: opened}
}

// unpackPeerReport converts a peer node's 1-hop wire.Report into local
// Session/Runtime/LocationView records. Strictly rejects any session or
// location that appears forwarded from a third node (contains "/").
func unpackPeerReport(host string, rep wire.Report) ([]session.Session, map[string]state.Runtime, []LocationView) {
	sessions := make([]session.Session, 0, len(rep.Sessions))
	rt := make(map[string]state.Runtime, len(rep.Sessions))
	for _, ws := range rep.Sessions {
		if ws.ID == "" || strings.Contains(ws.ID, "/") {
			continue
		}
		sess := PeerSession(ws, host)
		sessions = append(sessions, sess)
		rt[session.Key(sess)] = ws.Runtime
	}

	locs := make([]LocationView, 0, len(rep.Locations))
	for _, wl := range rep.Locations {
		if wl.SessionID == "" && wl.Session == "" {
			continue
		}
		ml := mux.Location{
			Instance:  host + "::" + cmp.Or(wl.Instance, "mux"),
			SessionID: wl.SessionID,
			Session:   wl.Session,
			WindowID:  wl.WindowID,
			Window:    wl.Window,
		}
		var agents []string
		for _, id := range wl.Agents {
			if id == "" || strings.Contains(id, "/") {
				continue
			}
			agents = append(agents, host+"/"+id)
		}
		displayName := cmp.Or(wl.DisplayName, ml.DisplayName())
		displayPath := cmp.Or(wl.DisplayPath, ml.DisplayPath())
		locs = append(locs, LocationView{
			Key:         ml.Key(),
			ParentKey:   ml.ParentKey(),
			Instance:    ml.Instance,
			SessionID:   ml.SessionID,
			Session:     ml.Session,
			WindowID:    ml.WindowID,
			Window:      ml.Window,
			DisplayName: displayName,
			DisplayPath: displayPath,
			Host:        host,
			Remote:      true,
			Live:        true,
			ShellOnly:   wl.ShellOnly,
			Agents:      agents,
			Latest:      slices.Clone(agents),
			Dirs:        slices.Clone(wl.Dirs),
		})
	}
	return sessions, rt, locs
}

func isRemoteLocation(loc mux.Location, hosts []config.Host) bool {
	if loc.Instance == "" || len(hosts) == 0 {
		return false
	}
	prefix, _, ok := strings.Cut(loc.Instance, "::")
	if !ok || prefix == "" {
		return false
	}
	for _, h := range hosts {
		if h.Name == prefix {
			return true
		}
	}
	return false
}
