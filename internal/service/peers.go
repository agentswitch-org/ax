package service

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/google/uuid"
)

const (
	peerRefreshInterval = 10 * time.Second
	peerMaxBackoff      = 60 * time.Second
	peerFetchTimeout    = 4 * time.Second
	peerActionTimeout   = 15 * time.Second
	peerLaunchTimeout   = 20 * time.Second
	peerUploadTimeout   = 60 * time.Second
	pendingLaunchTTL    = 2 * time.Minute
	launchAliasTTL      = 30 * time.Minute
)

type pendingPeerLaunch struct {
	sess        session.Session
	rt          state.Runtime
	locationKey string
	priorAgents map[string]bool
	expiresAt   time.Time
}

type launchAlias struct {
	realID    string
	expiresAt time.Time
}

type peerSnapshot struct {
	nodeID            string
	capability        *wire.Capability
	ownerKind         string
	ownerConn         any
	ownerTarget       string
	ownerGen          uint64
	fetchSeq          uint64
	appliedSeq        uint64
	sessions          []session.Session
	runtimes          map[string]state.Runtime
	locations         []LocationView
	inputTargets      map[string][]string // verified native routes, distinct from display-only occupancy
	verifiedLocations map[string][]string // verified host-qualified concrete Location keys by "host/id"
	pendingLaunches   map[string]pendingPeerLaunch
	launchAliases     map[string]launchAlias
	status            string
	suppressed        string
	refreshing        bool
	refreshDone       chan struct{}
	dirty             bool
	failCount         int
	lastFetched       time.Time
	firstReport       time.Time
	recordedAt        time.Time
	lastForcedRefresh time.Time
	nextRefresh       time.Time
}

type peerCache struct {
	mu      sync.Mutex
	entries map[string]*peerSnapshot
	feeds   feedCache
	// Tracks async peer refreshes through post-cache host-history persistence;
	// refreshDone can precede persistence. Join only after producers stop.
	refreshes sync.WaitGroup
}

func (s *Service) startPeerRefresh(h config.Host) {
	s.peers.refreshes.Go(func() { s.refreshPeerAsync(h) })
}

func (c *peerCache) ensureEntryLocked(host string) *peerSnapshot {
	if c.entries == nil {
		c.entries = map[string]*peerSnapshot{}
	}
	e, ok := c.entries[host]
	if !ok {
		e = &peerSnapshot{}
		c.entries[host] = e
	}
	return e
}

func (e *peerSnapshot) startRefreshLocked() chan struct{} {
	e.refreshing = true
	if e.refreshDone == nil {
		e.refreshDone = make(chan struct{})
	}
	return e.refreshDone
}

func (e *peerSnapshot) finishRefreshLocked() {
	e.refreshing = false
	if e.refreshDone != nil {
		close(e.refreshDone)
		e.refreshDone = nil
	}
}

func (e *peerSnapshot) resetOwnerLocked(kind string, conn any, target string) {
	e.ownerKind, e.ownerConn, e.ownerTarget = kind, conn, target
	e.ownerGen++
	e.firstReport, e.recordedAt = time.Time{}, time.Time{}
	e.fetchSeq, e.appliedSeq = 0, 0
	e.pendingLaunches, e.launchAliases = nil, nil
	e.finishRefreshLocked()
}

func (e *peerSnapshot) sessionsWithPendingLocked(host string, now time.Time) []session.Session {
	sessions := slices.Clone(e.sessions)
	for _, pending := range e.pendingLaunches {
		if !now.After(pending.expiresAt) && !slices.ContainsFunc(sessions, func(sv session.Session) bool { return sv.Host == host && sv.ID == pending.sess.ID }) {
			sessions = append(sessions, pending.sess)
		}
	}
	return sessions
}

func (e *peerSnapshot) resolveAliasLocked(id string, now time.Time) string {
	alias, ok := e.launchAliases[id]
	if !ok {
		return id
	}
	if now.After(alias.expiresAt) {
		delete(e.launchAliases, id)
		return id
	}
	if validPeerSessionID(alias.realID) {
		return alias.realID
	}
	return id
}

func (s *Service) defaultPeerOwner(cfg config.Config, host string) string {
	if s.isRelayHost(cfg, host) {
		return "relay"
	}
	return "ssh"
}

type peerRoute struct {
	host  string
	id    string
	relay bool
	conn  *peerlink.Conn
}

func (r peerRoute) ownerKind() string {
	if r.relay {
		return "relay"
	}
	return "ssh"
}

func (s *Service) dispatchPeerAction(cfg config.Config, r peerRoute, relayFn func(*peerlink.Conn) error, sshFn func() error) error {
	var err error
	if r.relay {
		err = relayFn(r.conn)
	} else {
		err = sshFn()
	}
	if err != nil {
		return err
	}
	s.invalidatePeer(cfg, r.host)
	return nil
}

func (s *Service) refreshPeerRoute(ctx context.Context, cfg config.Config, r peerRoute) bool {
	if r.relay {
		return s.relayRefreshNow(ctx, r.host, r.conn)
	}
	if h, ok := findConfiguredHost(cfg, r.host); ok {
		return s.refreshPeerNow(ctx, h)
	}
	return false
}

func decodeStrictJSON(in io.Reader, limit int64, dst any) error {
	if limit < 0 {
		return ErrInvalidInput
	}
	b, err := io.ReadAll(io.LimitReader(in, limit+1))
	if err != nil || int64(len(b)) > limit {
		return ErrInvalidInput
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		return ErrInvalidInput
	}
	return nil
}

func pollUntil(ctx context.Context, timeout, interval time.Duration, check func(context.Context) (bool, error)) (bool, error) {
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		if done, err := check(wait); done || err != nil {
			return false, err
		}
		select {
		case <-wait.Done():
			return true, wait.Err()
		case <-time.After(interval):
		}
	}
}

func (s *Service) refreshExactPeerRoute(ctx context.Context, cfg config.Config, key, wantHost, wantID string) (peerRoute, error) {
	r, _, err := s.resolvePeerRouteInfo(cfg, key, nil)
	if err != nil {
		return peerRoute{}, err
	}
	if r.host != wantHost || r.id != wantID {
		return peerRoute{}, ErrNotFound
	}
	if !s.refreshPeerRoute(ctx, cfg, r) && r.relay {
		return peerRoute{}, ErrNotFound
	}
	return r, nil
}

func execSSHCommand(ctx context.Context, h config.Host, cmd remoteCmd, timeout time.Duration, action string) ([]byte, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := execRemoteHost(pctx, cmd)
	if err != nil {
		return nil, peerExecErr(action, h.Name, err)
	}
	return out, nil
}

func execSSHCommandStdin(ctx context.Context, h config.Host, cmd remoteCmd, timeout time.Duration, action string, stdin []byte, maxOut int64) ([]byte, error) {
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := execRemoteHostWithStdinLimited(pctx, cmd, stdin, maxOut)
	if err != nil {
		return nil, peerExecErr(action, h.Name, err)
	}
	return out, nil
}

func (s *Service) checkSSHPeerScope(ctx context.Context, h config.Host, scope string) error {
	if s.peers == nil || h.Name == "" {
		return nil
	}
	wantTarget := sshTargetKey(h)
	readCap := func() (*wire.Capability, bool) {
		s.peers.mu.Lock()
		defer s.peers.mu.Unlock()
		e := s.peers.entries[h.Name]
		if e == nil || (e.ownerKind != "" && e.ownerKind != "ssh") || (e.ownerTarget != "" && e.ownerTarget != wantTarget) {
			return nil, false
		}
		fresh := e.status == "online" && !e.lastFetched.IsZero() && !e.nextRefresh.IsZero() && time.Now().Before(e.nextRefresh)
		if e.capability == nil {
			return nil, fresh
		}
		cp := *e.capability
		return &cp, fresh
	}
	capPtr, fresh := readCap()
	if !fresh {
		if s.refreshPeerNow(ctx, h) {
			capPtr, _ = readCap()
		}
	}
	if capPtr != nil && len(capPtr.PeerScopes) > 0 && !slices.Contains(capPtr.PeerScopes, scope) {
		return fmt.Errorf("%w: peer %s policy denies %s", ErrForbidden, h.Name, scope)
	}
	return nil
}

func runSSHPeerAction(ctx context.Context, h config.Host, timeout time.Duration, action string, args ...string) ([]byte, error) {
	cmd, err := remoteAXAction(ctx, h, false, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return execSSHCommand(ctx, h, cmd, timeout, action)
}

func runSSHPeerCommand(ctx context.Context, h config.Host, timeout time.Duration, action string, args ...string) ([]byte, error) {
	cmd, err := remoteAXCommand(h, false, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	return execSSHCommand(ctx, h, cmd, timeout, action)
}

func runSSHPeerJSON(ctx context.Context, h config.Host, timeout time.Duration, action string, req any, maxOut int64, args ...string) ([]byte, error) {
	cmd, err := remoteAXAction(ctx, h, false, args...)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	return execSSHCommandStdin(ctx, h, cmd, timeout, action, data, maxOut)
}

// PeerReportFetcher fetches a single direct peer node's 1-hop wire.Report.
// Overridable in tests via Options.FetchPeer.
type PeerReportFetcher func(ctx context.Context, h config.Host) (wire.Report, error)

func defaultFetchPeer(ctx context.Context, h config.Host) (wire.Report, error) {
	pctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	defer cancel()
	// Deliberately omit --federated so each peer reports ONLY its own local
	// Sessions and local mux Locations (strict 1-hop peer graph, no forwarding).
	cmd, err := remoteAXCommand(h, false, "list", "--json", "--all")
	if err != nil {
		return wire.Report{}, err
	}
	out, err := execRemoteHost(pctx, cmd)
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
	return id != "" && !strings.HasPrefix(id, "-") && !strings.ContainsAny(id, "/\\\x00\r\n") && !mux.IsRawPaneTarget(id)
}

func noControlChars(s string) bool {
	return !strings.ContainsAny(s, "\x00\r\n")
}

func lookupPeerSession(cfg config.Config, host, id string) (config.Host, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return config.Host{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	return h, nil
}

func validatePeerLocation(hostName string, loc *TargetLocation, requireParent bool) (*TargetLocation, error) {
	if loc == nil {
		return nil, nil
	}
	for _, raw := range []string{loc.Instance, loc.SessionID, loc.Session, loc.WindowID, loc.Window} {
		if !noControlChars(raw) {
			return nil, fmt.Errorf("%w: invalid Location", ErrInvalidInput)
		}
	}
	inst := strings.TrimSpace(loc.Instance)
	if inst != "" {
		prefix, rawInst, tagged := strings.Cut(inst, "::")
		if !tagged || prefix != hostName {
			return nil, fmt.Errorf("%w: Location does not belong to host %q", ErrInvalidInput, hostName)
		}
		inst = rawInst
	}
	locCopy := TargetLocation{
		Instance:  inst,
		SessionID: strings.TrimSpace(loc.SessionID),
		Session:   strings.TrimSpace(loc.Session),
		WindowID:  strings.TrimSpace(loc.WindowID),
		Window:    strings.TrimSpace(loc.Window),
	}
	if locCopy.SessionID == "" && locCopy.Session == "" {
		if requireParent {
			return nil, fmt.Errorf("%w: Location requires a parent session or space", ErrInvalidInput)
		}
		return nil, nil
	}
	return &locCopy, nil
}

func appendPeerLocationArgs(args []string, loc *TargetLocation, target string) ([]string, error) {
	if loc != nil {
		raw, err := json.Marshal(loc)
		if err != nil {
			return nil, err
		}
		return append(args, "--location-json="+string(raw)), nil
	}
	if t := strings.TrimSpace(target); t != "" {
		return append(args, "--target="+t), nil
	}
	return args, nil
}

// ValidPeerReportVersion reports whether a peer wire.Report falls within the
// supported 1-hop federation schema bounds.
func ValidPeerReportVersion(rep wire.Report) bool {
	return rep.SchemaVersion >= wire.MinSchemaVersion && rep.SchemaVersion <= wire.SchemaVersion
}

// ClassifyPeerNodeIDs classifies configured peer hosts as "self" (matching
// localNodeID) or "duplicate" (sharing a node_id with an earlier host). Online
// hosts claim canonical node_id ownership in config order before offline ones.
func ClassifyPeerNodeIDs(hosts []config.Host, localNodeID string, info func(host string) (nodeID string, online bool)) map[string]string {
	seenNodeIDs := map[string]string{}
	for _, h := range hosts {
		nid, online := info(h.Name)
		if online && nid != "" && (localNodeID == "" || nid != localNodeID) {
			if _, exists := seenNodeIDs[nid]; !exists {
				seenNodeIDs[nid] = h.Name
			}
		}
	}
	suppressed := map[string]string{}
	for _, h := range hosts {
		nid, _ := info(h.Name)
		if nid == "" {
			continue
		}
		if localNodeID != "" && nid == localNodeID {
			suppressed[h.Name] = "self"
			continue
		}
		if prev, dup := seenNodeIDs[nid]; dup && prev != h.Name {
			suppressed[h.Name] = "duplicate"
			continue
		}
		if _, exists := seenNodeIDs[nid]; !exists {
			seenNodeIDs[nid] = h.Name
		}
	}
	return suppressed
}

// splitPeerKey parses a strict 1-hop "host/id" Session key. Multi-hop keys
// ("a/b/c"), empty host/ID segments, leading dashes, or control characters
// are rejected with ErrInvalidInput.
func splitPeerKey(id string) (host, remoteID string, isPeer bool, err error) {
	id = strings.TrimSpace(id)
	host, remoteID, isPeer = strings.Cut(id, "/")
	if !isPeer {
		return "", id, false, nil
	}
	if host == "" || strings.HasPrefix(host, "-") || !noControlChars(host) || !validPeerSessionID(remoteID) {
		return "", "", true, fmt.Errorf("%w: invalid peer Session key %q", ErrInvalidInput, id)
	}
	return host, remoteID, true, nil
}

func (s *Service) resolvePeerKey(cfg config.Config, id string) (host, remoteID string, isPeer, useRelay bool, relayConn *peerlink.Conn, err error) {
	r, peer, err := s.resolvePeerRouteInfo(cfg, id, nil)
	return r.host, r.id, peer, r.relay, r.conn, err
}

// Resolve the alias/prefix and the observation veto from the same owner
// snapshot. A missing row is not evidence against a legacy peer; the owner
// still verifies the operation. History, metadata and Fork only need lookup.
func checkPeerControl(row *session.Session) error {
	if row.ObservedOnly {
		return ErrObservedOnly
	}
	return nil
}

func checkPeerFocus(row *session.Session) error {
	if row.Managed || row.ManagedRunID != "" {
		return managedFocusError(session.Key(*row))
	}
	return checkPeerControl(row)
}

func (s *Service) resolvePeerRouteInfo(cfg config.Config, id string, check func(*session.Session) error) (peerRoute, bool, error) {
	host, remoteID, isPeer, err := splitPeerKey(id)
	if !isPeer || err != nil {
		return peerRoute{host: host, id: remoteID}, isPeer, err
	}
	if !s.hasPeerHost(cfg, host) {
		return peerRoute{}, true, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
	}
	_, isSSH := findConfiguredHost(cfg, host)
	if s.relay != nil {
		s.relay.mu.RLock()
		var useRelay bool
		var relayConn *peerlink.Conn
		if rp := s.relay.peers[host]; rp != nil && (!isSSH || rp.pinned) {
			useRelay, relayConn = true, rp.conn
		} else if !isSSH && s.isConfiguredRelayPeer(cfg, host) {
			useRelay = true
		}
		if useRelay {
			if relayConn == nil {
				s.relay.mu.RUnlock()
				return peerRoute{relay: true}, true, fmt.Errorf("%w: host %s is offline", ErrNotFound, host)
			}
			var sessions []session.Session
			if s.peers != nil {
				s.peers.mu.Lock()
				if e := s.peers.entries[host]; e != nil && e.ownerKind == "relay" && e.ownerConn == relayConn {
					now := time.Now()
					remoteID = e.resolveAliasLocked(remoteID, now)
					sessions = e.sessionsWithPendingLocked(host, now)
				}
				s.peers.mu.Unlock()
			}
			s.relay.mu.RUnlock()
			if len(sessions) > 0 {
				sess, rErr := matchSession(sessions, host+"/"+remoteID, session.Key)
				if rErr == nil && sess.Host == host && validPeerSessionID(sess.ID) {
					if check != nil {
						err = check(sess)
					}
					return peerRoute{host: host, id: sess.ID, relay: true, conn: relayConn}, true, err
				}
				if rErr != nil && !errors.Is(rErr, ErrNotFound) {
					return peerRoute{relay: true, conn: relayConn}, true, rErr
				}
			}
			return peerRoute{host: host, id: remoteID, relay: true, conn: relayConn}, true, nil
		}
		s.relay.mu.RUnlock()
	}
	remoteID = s.canonicalPeerIDForOwner(cfg, host, remoteID, "ssh")
	sess, _, rErr := s.resolveSessionForOwner(cfg, host+"/"+remoteID, "ssh", nil)
	if rErr == nil && sess.Host == host && validPeerSessionID(sess.ID) {
		if check != nil {
			err = check(&sess)
		}
		return peerRoute{host: host, id: sess.ID}, true, err
	}
	if rErr != nil && !errors.Is(rErr, ErrNotFound) {
		return peerRoute{}, true, rErr
	}
	return peerRoute{host: host, id: remoteID}, true, nil
}

func peerNoMux(detail string) bool {
	for _, prefix := range []string{"ax: ", "ax new: ", "ax attach: "} {
		if msg, ok := strings.CutPrefix(detail, prefix); ok {
			detail = msg
			break
		}
	}
	return strings.HasPrefix(detail, ErrNoMux.Error()) || strings.HasPrefix(detail, "no active multiplexer") // Older peers.
}

func peerExecErr(action, host string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s on %s: connection timed out", action, host)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		detail := strings.TrimSpace(string(ee.Stderr))
		detail = strings.ReplaceAll(detail, "\r\n", "\n")
		detail = strings.Join(strings.FieldsFunc(detail, func(r rune) bool { return r == '\n' }), "; ")
		if len(detail) > 240 {
			detail = detail[:240] + "..."
		}
		upgradeHint := ""
		if strings.Contains(detail, `unknown flag "--detach"`) || strings.Contains(detail, `unknown command "permissions"`) ||
			strings.Contains(detail, `unknown flag "--export-ir"`) || strings.Contains(detail, `unknown flag "--import-ir"`) ||
			strings.Contains(detail, `unknown flag "--model"`) || strings.Contains(detail, `unknown flag "--parent`) {
			upgradeHint = fmt.Sprintf(" (upgrade ax on %s to latest)", host)
		}
		if detail != "" {
			switch {
			case strings.HasPrefix(detail, "ax: forbidden") || strings.HasPrefix(detail, "forbidden"):
				return fmt.Errorf("%w: %s on %s: %s", ErrForbidden, action, host, detail)
			case peerNoMux(detail):
				return fmt.Errorf("%w: %s on %s: %s", ErrNoMux, action, host, detail)
			case strings.HasPrefix(detail, "ax: session not found"):
				return fmt.Errorf("%w: %s on %s: %s", ErrNotFound, action, host, detail)
			case strings.HasPrefix(detail, "ax: session id prefix is ambiguous"):
				return fmt.Errorf("%w: %s on %s: %s", ErrAmbiguousID, action, host, detail)
			case ee.ExitCode() == 2 || strings.HasPrefix(detail, "ax: invalid request"):
				return fmt.Errorf("%w: %s on %s: %s%s", ErrInvalidInput, action, host, detail, upgradeHint)
			}
			return fmt.Errorf("%s on %s: %s%s", action, host, detail, upgradeHint)
		}
		if ee.ExitCode() == 2 {
			return fmt.Errorf("%w: %s on %s: %v", ErrInvalidInput, action, host, err)
		}
	}
	return fmt.Errorf("%s on %s: %w", action, host, err)
}

func isUnsupportedTraceFlagErr(err error) bool {
	if err == nil {
		return false
	}
	check := func(s string) bool {
		return strings.Contains(s, `unknown flag "--trace"`) || strings.Contains(s, "flag provided but not defined: -trace")
	}
	if check(err.Error()) {
		return true
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && check(string(ee.Stderr)) {
		return true
	}
	return false
}

func peerTurns(ctx context.Context, cfg config.Config, host, id string, limit int, includeTools bool) ([]session.Turn, session.LiveStatus, error) {
	turns, ls, _, err := peerTurnsResolved(ctx, cfg, host, id, limit, includeTools)
	return turns, ls, err
}

func peerTurnsResolved(ctx context.Context, cfg config.Config, host, id string, limit int, includeTools bool) ([]session.Turn, session.LiveStatus, string, error) {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	runRead := func(args ...string) ([]byte, error, error) {
		cmd, err := remoteAXCommand(h, false, args...)
		if err != nil {
			return nil, err, nil
		}
		pctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
		defer cancel()
		out, err := execRemoteHost(pctx, cmd)
		return out, nil, err
	}
	baseArgs := []string{"read", id, "--limit", strconv.Itoa(limit), "--format", "json"}
	args := baseArgs
	if includeTools {
		args = append(slices.Clip(baseArgs), "--trace")
	}
	out, cmdErr, err := runRead(args...)
	if cmdErr != nil {
		return nil, session.LiveStatus{}, "", cmdErr
	}
	if err != nil && includeTools && isUnsupportedTraceFlagErr(err) {
		out, cmdErr, err = runRead(baseArgs...)
		if cmdErr != nil {
			return nil, session.LiveStatus{}, "", cmdErr
		}
	}
	if err != nil {
		return nil, session.LiveStatus{}, "", peerExecErr("read peer Session", host, err)
	}
	var row struct {
		ID         string              `json:"id"`
		ResolvedID string              `json:"resolved_id,omitempty"`
		Turns      []session.NormTurn  `json:"turns"`
		LiveStatus *session.LiveStatus `json:"live_status,omitempty"`
	}
	if err := json.Unmarshal(out, &row); err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	if row.ID != id || row.ResolvedID != "" && !validPeerSessionID(row.ResolvedID) {
		return nil, session.LiveStatus{}, "", fmt.Errorf("%w: peer returned a different Session", ErrNotFound)
	}
	turns := make([]session.Turn, 0, len(row.Turns))
	for _, turn := range row.Turns {
		if !includeTools && (turn.Role == "tool" || turn.Role == "trace") {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, turn.Ts)
		var tok *session.NormTokens
		if turn.Tokens.In != 0 || turn.Tokens.Out != 0 || turn.Tokens.CacheRead != 0 || turn.Tokens.CacheWrite != 0 {
			cp := turn.Tokens
			tok = &cp
		}
		turns = append(turns, session.Turn{
			Role:   turn.Role,
			Text:   turn.Text,
			Time:   at,
			Model:  turn.Model,
			Tokens: tok,
			Trace:  turn.Trace,
		})
	}
	var ls session.LiveStatus
	if row.LiveStatus != nil {
		ls = *row.LiveStatus
	}
	resolvedID := ""
	if row.ResolvedID != id {
		resolvedID = row.ResolvedID
	}
	return turns, ls, resolvedID, nil
}

// sshSendMayResume reports whether forwarding opts over SSH `ax send` can
// implicitly resume a stopped Session on the peer. The remote CLI sets
// ResumeIfStopped for non-empty, non-slash submit messages without --interrupt
// or --no-enter.
func sshSendMayResume(opts SendOptions) bool {
	return opts.Enter && !opts.Interrupt && opts.Text != "" && !strings.HasPrefix(opts.Text, "/")
}

func peerSend(ctx context.Context, cfg config.Config, host, id string, opts SendOptions) error {
	if caps, ok := CapabilitiesFromContext(ctx); ok {
		if !caps.Has(ScopeSessionInteract) {
			return fmt.Errorf("%w: sending input requires %s scope", ErrForbidden, ScopeSessionInteract)
		}
		if !caps.Has(ScopeRemoteWrite) {
			return fmt.Errorf("%w: sending input to a remote session requires %s scope", ErrForbidden, ScopeRemoteWrite)
		}
		if opts.ResumeIfStopped && !caps.Has(ScopeSessionLifecycle) {
			return fmt.Errorf("%w: resuming a stopped SSH Session requires %s scope", ErrForbidden, ScopeSessionLifecycle)
		}
	}
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return err
	}
	args := []string{"send"}
	// Place the option before the ID: older receivers reject unknown flags
	// there rather than submitting them as text or implicitly resuming.
	if !opts.ResumeIfStopped && sshSendMayResume(opts) {
		args = append(args, "--no-resume")
	}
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
	cmd, err := remoteAXAction(ctx, h, false, args...)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if _, err := execSSHCommand(ctx, h, cmd, peerActionTimeout, "send to peer Session"); err != nil {
		if errors.Is(err, ErrForbidden) {
			return err
		}
		// A legacy SSH send provides no typed negative acknowledgement.
		return fmt.Errorf("%w: %v", ErrDeliveryUnknown, err)
	}
	return nil
}

func peerLaunchCommand(ctx context.Context, h config.Host, harnessName, resolvedDir, model, target string, loc *TargetLocation, yolo bool, extra []string, parent string) (remoteCmd, error) {
	args := []string{"new", "--detach", "--dir=" + resolvedDir, "--json"}
	if parent != "" {
		args = append(args, "--parent="+parent)
	}
	if m := strings.TrimSpace(model); m != "" {
		args = append(args, "--model="+m)
	}
	if yolo {
		args = append(args, "--yolo")
	}
	args, err := appendPeerLocationArgs(args, loc, target)
	if err != nil {
		return remoteCmd{}, err
	}
	args = append(args, "--", harnessName)
	args = append(args, extra...)
	return remoteAXAction(ctx, h, false, args...)
}

func peerLaunchArgv(h config.Host, harnessName, resolvedDir, model, target string, loc *TargetLocation, yolo bool, extra []string) ([]string, error) {
	cmd, err := peerLaunchCommand(context.Background(), h, harnessName, resolvedDir, model, target, loc, yolo, extra, "")
	if err != nil {
		return nil, err
	}
	return cmd.argv(), nil
}

func peerLaunch(ctx context.Context, cfg config.Config, hostName string, opts LaunchOptions) (LaunchResult, error) {
	rh, ok := findConfiguredHost(cfg, hostName)
	if !ok {
		return LaunchResult{}, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, hostName)
	}
	dir := strings.TrimSpace(opts.Dir)
	if dir == "" || !noControlChars(dir) {
		return LaunchResult{}, fmt.Errorf("%w: valid dir is required", ErrInvalidInput)
	}
	hName := cmp.Or(strings.TrimSpace(opts.Harness), cfg.DefaultHarness)
	if hName == "" && len(cfg.Harnesses) > 0 {
		hName = cfg.Harnesses[0].Name
	}
	if hName == "" || strings.HasPrefix(hName, "-") || !noControlChars(hName) {
		return LaunchResult{}, fmt.Errorf("%w: invalid harness %q", ErrInvalidInput, hName)
	}
	if strings.EqualFold(hName, "shell") {
		return LaunchResult{}, fmt.Errorf("%w: plain shell launch is only supported on local Locations; choose an agent harness for remote hosts", ErrInvalidInput)
	}
	model := strings.TrimSpace(opts.Model)
	if !noControlChars(model) {
		return LaunchResult{}, fmt.Errorf("%w: invalid model", ErrInvalidInput)
	}
	target := strings.TrimSpace(opts.Target)
	workerLoc, err := validatePeerLocation(rh.Name, opts.Location, true)
	if err != nil {
		return LaunchResult{}, err
	}
	if workerLoc != nil {
		target = ""
	}
	if !noControlChars(target) {
		return LaunchResult{}, fmt.Errorf("%w: invalid Location", ErrInvalidInput)
	}
	for _, a := range opts.Args {
		if !noControlChars(a) {
			return LaunchResult{}, fmt.Errorf("%w: invalid launch argument", ErrInvalidInput)
		}
	}

	resolvedDir, err := verifyRemoteDir(ctx, rh, dir)
	if err != nil {
		return LaunchResult{}, err
	}
	cmd, err := peerLaunchCommand(ctx, rh, hName, resolvedDir, model, target, workerLoc, opts.Yolo, opts.Args, opts.DelegateParent)
	if err != nil {
		return LaunchResult{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, peerLaunchTimeout)
	defer cancel()
	out, err := execRemoteHost(pctx, cmd)
	// A peer can fail after opening the Target (e.g. a metadata error).
	// Preserve its JSON identity even when the command exits nonzero.
	var res LaunchResult
	decodeErr := json.Unmarshal(out, &res)
	if err != nil && (decodeErr != nil || !validPeerSessionID(res.ID)) {
		return LaunchResult{}, peerExecErr("launch peer Session", rh.Name, err)
	}
	if decodeErr != nil {
		return LaunchResult{}, fmt.Errorf("launch peer Session on %s: invalid JSON response: %w", rh.Name, decodeErr)
	}
	if !validPeerSessionID(res.ID) {
		return LaunchResult{}, fmt.Errorf("launch peer Session on %s: invalid returned Session id %q", rh.Name, res.ID)
	}
	res.Host = rh.Name
	res.Harness = cmp.Or(res.Harness, hName)
	res.Dir = cmp.Or(res.Dir, resolvedDir)
	res.PaneID = "remote:" + rh.Name + "/" + res.ID
	if res.Location != nil {
		inst := strings.TrimSpace(res.Location.Instance)
		res.Location.Instance = rh.Name + "::" + cmp.Or(inst, "tmux")
	}
	return res, peerExecErr("launch peer Session", rh.Name, err)
}

func peerResume(ctx context.Context, cfg config.Config, host, id string, opts ResumeOptions) error {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return err
	}
	extra := strings.TrimSpace(opts.Args)
	if !noControlChars(extra) {
		return fmt.Errorf("%w: invalid resume arguments", ErrInvalidInput)
	}
	model := strings.TrimSpace(opts.Model)
	if !noControlChars(model) {
		return fmt.Errorf("%w: invalid model", ErrInvalidInput)
	}
	target := strings.TrimSpace(opts.Target)
	if !noControlChars(target) {
		return fmt.Errorf("%w: invalid Location", ErrInvalidInput)
	}
	args := []string{"attach", "--detach"}
	if model != "" {
		args = append(args, "--model="+model)
	}
	if opts.Yolo {
		args = append(args, "--yolo")
	}
	if opts.RestoreTarget {
		args = append(args, "--restore-target")
	}
	workerLoc, err := validatePeerLocation(h.Name, opts.Location, false)
	if err != nil {
		return err
	}
	if opts.Location != nil {
		target = ""
	}
	args, err = appendPeerLocationArgs(args, workerLoc, target)
	if err != nil {
		return err
	}
	if extra != "" {
		args = append(args, "--args="+extra)
	}
	args = append(args, "--", id)
	_, err = runSSHPeerAction(ctx, h, peerActionTimeout, "resume peer Session", args...)
	return err
}

func peerKill(ctx context.Context, cfg config.Config, host, id string) error {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return err
	}
	return editPeer(ctx, h, "kill", []string{id}, peerActionTimeout)
}

// UpdatePeerMeta sends a metadata edit directly to a configured transport.
// The picker already has a host-qualified row; gateway callers must first
// resolve the owner (including any connected peer) via Service.UpdateMeta.
func UpdatePeerMeta(ctx context.Context, cfg config.Config, host, id string, patch MetaPatch) error {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return err
	}
	if _, _, err := h.TransportFields(false); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	if patch.Name != nil && !noControlChars(*patch.Name) {
		return fmt.Errorf("%w: invalid name", ErrInvalidInput)
	}
	if patch.Group != nil && !noControlChars(*patch.Group) {
		return fmt.Errorf("%w: invalid group", ErrInvalidInput)
	}
	for _, l := range append(slices.Clip(patch.AddLabels), patch.RemoveLabels...) {
		if !noControlChars(l) {
			return fmt.Errorf("%w: invalid label", ErrInvalidInput)
		}
	}
	if patch.Name != nil || patch.Group != nil || len(patch.AddLabels) > 0 || len(patch.RemoveLabels) > 0 {
		args := []string{"tag", id}
		if patch.Name != nil {
			args = append(args, "--name="+*patch.Name)
		}
		if patch.Group != nil {
			args = append(args, "--group="+*patch.Group)
		}
		for _, l := range patch.AddLabels {
			args = append(args, "--add-label="+l)
		}
		for _, l := range patch.RemoveLabels {
			args = append(args, "--rm-label="+l)
		}
		if _, err := runSSHPeerAction(ctx, h, peerActionTimeout, "update peer Session metadata", args...); err != nil {
			return err
		}
	}
	if patch.Archived != nil {
		verb := "unarchive"
		if *patch.Archived {
			verb = "archive"
		}
		return editPeer(ctx, h, verb, []string{id}, peerActionTimeout)
	}
	return nil
}

func peerSetPermissions(ctx context.Context, cfg config.Config, host, id, mode string) error {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return err
	}
	if mode != "on" && mode != "off" {
		return fmt.Errorf("%w: mode must be \"on\" or \"off\"", ErrInvalidInput)
	}
	_, err = runSSHPeerAction(ctx, h, peerActionTimeout, "update peer Session permissions", "permissions", id, mode)
	return err
}

func peerSearch(ctx context.Context, hosts []config.Host, query string) ([]SearchHit, int, error) {
	if len(hosts) == 0 || query == "" || !noControlChars(query) {
		return nil, 0, nil
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		hits     []SearchHit
		okCount  int
		firstErr error
	)
	recordErr := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	for _, h := range hosts {
		wg.Go(func() {
			cmd, err := remoteAXCommand(h, false, "search", "--json", "--", query)
			if err != nil {
				recordErr(fmt.Errorf("search on %s: %w", h.Name, err))
				return
			}
			out, err := execSSHCommand(ctx, h, cmd, peerFetchTimeout, "search peer Sessions")
			if err != nil {
				recordErr(err)
				return
			}
			var payload struct {
				IDs     []string `json:"ids"`
				Results []struct {
					ID      string `json:"id"`
					Harness string `json:"harness"`
					Title   string `json:"title"`
					Name    string `json:"name"`
					Dir     string `json:"dir"`
					Hits    int    `json:"hits"`
				} `json:"results"`
			}
			if err := json.Unmarshal(out, &payload); err != nil {
				recordErr(fmt.Errorf("search on %s: invalid JSON response: %w", h.Name, err))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			okCount++
			// Older peers only return IDs. Preserve hits in a partial
			// response without replacing rich matches with count-one rows.
			seen := make(map[string]bool, len(payload.Results))
			for _, r := range payload.Results {
				if !validPeerSessionID(r.ID) {
					continue
				}
				seen[r.ID] = true
				hits = append(hits, SearchHit{
					ID: r.ID, Host: h.Name, Harness: r.Harness, Title: r.Title, Name: r.Name, Dir: r.Dir,
					Matches: max(1, r.Hits),
				})
			}
			for _, id := range payload.IDs {
				if !seen[id] && validPeerSessionID(id) {
					hits = append(hits, SearchHit{ID: id, Host: h.Name, Matches: 1})
					seen[id] = true
				}
			}
		})
	}
	wg.Wait()
	return hits, okCount, firstErr
}

func (s *Service) invalidatePeer(cfg config.Config, host string) {
	if s.peers == nil {
		return
	}
	if s.isRelayHost(cfg, host) {
		s.peers.refreshes.Go(func() { _ = s.relayRefreshNow(context.Background(), host, nil) })
		s.NotifyRefresh()
		return
	}
	h, ok := findConfiguredHost(cfg, host)
	if !ok {
		return
	}
	start := false
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[h.Name]
	if !ok {
		e = &peerSnapshot{status: "checking"}
		s.peers.entries[h.Name] = e
	}
	e.nextRefresh = time.Time{}
	if e.refreshing {
		e.dirty = true
	} else {
		e.startRefreshLocked()
		start = true
	}
	s.peers.mu.Unlock()
	if start {
		s.startPeerRefresh(h)
	}
	s.NotifyRefresh()
}

func (s *Service) withPeerOwnerSnapshot(host, ownerKind string, ownerConn any, ownerTarget string, requireExactRelayConn bool, fn func(e *peerSnapshot, now time.Time)) {
	if s.peers == nil || host == "" || ownerKind == "" || (ownerKind == "relay" && ownerConn == nil) {
		return
	}
	var (
		cfg       config.Config
		cfgErr    error
		curTarget string
	)
	if ownerKind == "ssh" {
		cfg, _, cfgErr = s.configAndMux()
		if cfgErr != nil {
			return
		}
		curH, okSSH := findConfiguredHost(cfg, host)
		if !okSSH {
			return
		}
		curTarget = sshTargetKey(curH)
		if ownerTarget != "" && curTarget != ownerTarget {
			return
		}
	}
	if s.relay != nil {
		s.relay.mu.RLock()
		defer s.relay.mu.RUnlock()
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	if ownerKind == "ssh" && s.relayOwnsHostLocked(cfg, cfgErr, host) {
		return
	}
	if ownerKind == "relay" {
		if s.relay == nil {
			return
		}
		rp := s.relay.peers[host]
		if rp == nil || rp.conn != ownerConn {
			return
		}
	}
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[host]
	if !ok {
		e = &peerSnapshot{status: "online", ownerKind: ownerKind, ownerConn: ownerConn, ownerTarget: curTarget}
		s.peers.entries[host] = e
	} else if e.ownerKind != "" && e.ownerKind != ownerKind {
		return
	} else if ownerKind == "relay" && ((requireExactRelayConn && e.ownerConn != ownerConn) || (!requireExactRelayConn && e.ownerConn != nil && e.ownerConn != ownerConn)) {
		return
	} else if ownerKind == "ssh" && e.ownerTarget != "" && e.ownerTarget != curTarget {
		return
	} else {
		if e.ownerKind == "" {
			e.ownerKind, e.ownerConn = ownerKind, ownerConn
		}
		if ownerKind == "ssh" && e.ownerTarget == "" {
			e.ownerTarget = curTarget
		}
	}
	fn(e, time.Now())
}

func (s *Service) recordLaunchedPeerSession(host string, res LaunchResult, ownerKind string, ownerConn any, ownerTarget string) {
	if !validPeerSessionID(res.ID) {
		return
	}
	s.withPeerOwnerSnapshot(host, ownerKind, ownerConn, ownerTarget, false, func(e *peerSnapshot, now time.Time) {
		now = now.UTC()
		key := host + "/" + res.ID
		sess := session.Session{
			Details: session.Details{
				ID: res.ID, Harness: res.Harness, Title: filepath.Base(res.Dir), Dir: res.Dir, Last: now,
			},
			Host: host, Format: res.Format, LastOpened: now,
			Managed: res.ManagedLaunchID != "", PeerLaunchID: res.ManagedLaunchID,
		}
		s.markRecentlyOpened(key)
		if e.status == "" || e.status == "checking" {
			e.status = "online"
		}
		if e.pendingLaunches == nil {
			e.pendingLaunches = map[string]pendingPeerLaunch{}
		}
		locKey := ""
		if res.Location != nil {
			ml := res.Location.ToMux()
			if ml.SessionID != "" || ml.Session != "" {
				if !strings.HasPrefix(ml.Instance, host+"::") {
					ml.Instance = host + "::" + cmp.Or(ml.Instance, "mux")
				}
				ml.SessionID = cmp.Or(ml.SessionID, ml.Session)
				locKey = ml.Key()
			}
		}
		priorAgents := map[string]bool{}
		if locKey != "" {
			for _, lv := range e.locations {
				if lv.Key == locKey {
					for _, a := range lv.Agents {
						priorAgents[a] = true
					}
				}
			}
		}
		for _, existing := range e.sessions {
			priorAgents[host+"/"+existing.ID] = true
		}
		for otherID, other := range e.pendingLaunches {
			if other.priorAgents == nil {
				other.priorAgents = map[string]bool{}
			}
			other.priorAgents[key] = true
			e.pendingLaunches[otherID] = other
			priorAgents[host+"/"+otherID] = true
		}
		e.pendingLaunches[res.ID] = pendingPeerLaunch{
			sess:        sess,
			rt:          state.Runtime{State: state.Live, Activity: state.Working},
			locationKey: locKey,
			priorAgents: priorAgents,
			expiresAt:   now.Add(pendingLaunchTTL),
		}
	})
}

func sshOwnerTargetMatches(cfg config.Config, host string, peer *peerSnapshot) bool {
	if peer == nil {
		return false
	}
	h, ok := findConfiguredHost(cfg, host)
	if !ok {
		return false
	}
	want := sshTargetKey(h)
	return peer.ownerTarget == "" || peer.ownerTarget == want
}

func (s *Service) canonicalPeerIDForOwner(cfg config.Config, host, id, wantOwner string) string {
	if s.peers == nil || host == "" || id == "" || wantOwner == "" {
		return id
	}
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	e := s.peers.entries[host]
	if e == nil || len(e.launchAliases) == 0 || (e.ownerKind != "" && e.ownerKind != wantOwner) || (wantOwner == "ssh" && !sshOwnerTargetMatches(cfg, host, e)) {
		return id
	}
	return e.resolveAliasLocked(id, time.Now())
}

func sshTargetKey(h config.Host) string {
	raw := "0"
	if h.RawArgv {
		raw = "1"
	}
	return strings.TrimSpace(h.Transport) + "\x00" + strings.TrimSpace(h.Ax) + "\x00" + strings.TrimSpace(h.Shell) + "\x00" + raw
}

func (s *Service) relayOwnsHostLocked(cfg config.Config, cfgErr error, host string) bool {
	if s.relay == nil {
		return false
	}
	rp := s.relay.peers[host]
	if rp == nil {
		return false
	}
	if rp.pinned || cfgErr != nil {
		return true
	}
	_, isSSH := findConfiguredHost(cfg, host)
	return !isSSH
}

func (s *Service) recordPeerLaunchAlias(host, launchID, realID, ownerKind string, ownerConn any, ownerTarget string) {
	if !validPeerSessionID(launchID) || !validPeerSessionID(realID) || launchID == realID {
		return
	}
	s.withPeerOwnerSnapshot(host, ownerKind, ownerConn, ownerTarget, true, func(e *peerSnapshot, now time.Time) {
		if e.launchAliases == nil {
			e.launchAliases = map[string]launchAlias{}
		}
		e.launchAliases[launchID] = launchAlias{realID: realID, expiresAt: now.Add(launchAliasTTL)}
		delete(e.pendingLaunches, launchID)
	})
}

func applyPeerReportLocked(e *peerSnapshot, host string, rep wire.Report, err error, now time.Time) {
	for id, pending := range e.pendingLaunches {
		if now.After(pending.expiresAt) {
			delete(e.pendingLaunches, id)
		}
	}
	for id, alias := range e.launchAliases {
		if now.After(alias.expiresAt) {
			delete(e.launchAliases, id)
		}
	}
	if err != nil || !ValidPeerReportVersion(rep) {
		e.sessions, e.runtimes, e.locations, e.inputTargets, e.verifiedLocations = nil, nil, nil, nil, nil
		e.recordedAt = time.Time{}
		e.failCount++
		e.status = "offline"
		if err == nil {
			e.status = "stale"
		}
		e.nextRefresh = now.Add(peerBackoff(e.failCount))
		return
	}
	sessions, rt, locs, verifiedLocs := unpackPeerReportWithVerified(host, rep)
	if rep.Capability != nil {
		hasModernCaps := rep.Capability.RemoteLocations || rep.Capability.RemoteAXQL || len(rep.Capability.PeerScopes) > 0
		for i := range locs {
			locs[i].RelayActions = rep.Capability.RemoteLocations ||
				(!hasModernCaps && e.ownerKind == "relay" && (locs[i].Mux == "tern" && rep.Capability.TernLocations ||
					locs[i].Mux == "rex" && rep.Capability.RexLocations))
		}
	}
	locByKey := make(map[string]LocationView, len(locs))
	for _, lv := range locs {
		locByKey[lv.Key] = lv
	}
	pendingByLoc := map[string]int{}
	for _, pending := range e.pendingLaunches {
		if pending.locationKey != "" {
			pendingByLoc[pending.locationKey]++
		}
	}
	sessByID := make(map[string]session.Session, len(sessions))
	exactMatched := map[string]bool{}
	for _, cur := range sessions {
		sessByID[cur.ID] = cur
		if _, wasPending := e.pendingLaunches[cur.ID]; wasPending {
			exactMatched[cur.ID] = true
			delete(e.pendingLaunches, cur.ID)
			for otherID, other := range e.pendingLaunches {
				if other.priorAgents == nil {
					other.priorAgents = map[string]bool{}
				}
				other.priorAgents[host+"/"+cur.ID] = true
				e.pendingLaunches[otherID] = other
			}
		}
	}
	for launchID, pending := range e.pendingLaunches {
		if pending.sess.Managed {
			// Discard the placeholder, never install a dispatch alias.
			if _, ok := peerLaunchHandoff(sessions, host, launchID); ok {
				delete(e.pendingLaunches, launchID)
			}
			continue
		}
		// Pi and omp receive the final ID at launch. A transient pane row,
		// another client in a split, or a later /new cannot replace that ID.
		if format := cmp.Or(pending.sess.Format, pending.sess.Harness); format == "pi" || format == "omp" || pending.locationKey == "" || pendingByLoc[pending.locationKey] != 1 {
			continue
		}
		lv, ok := locByKey[pending.locationKey]
		if !ok {
			continue
		}
		var newMatches []string
		for _, agentKey := range lv.Agents {
			if pending.priorAgents[agentKey] {
				continue
			}
			prefix, realID, hasHost := strings.Cut(agentKey, "/")
			if !hasHost || prefix != host || !validPeerSessionID(realID) || realID == launchID || exactMatched[realID] {
				continue
			}
			// Older connectors don't include the format in launch replies. Check
			// the reported Session too, never just an ID in a Target's agent list.
			cur, found := sessByID[realID]
			if format := cmp.Or(cur.Format, cur.Harness); !found || cur.Managed || format == "pi" || format == "omp" {
				continue
			}
			if pending.sess.Harness != "" && !strings.EqualFold(cur.Harness, pending.sess.Harness) {
				continue
			}
			newMatches = append(newMatches, realID)
		}
		if len(newMatches) == 1 {
			if e.launchAliases == nil {
				e.launchAliases = map[string]launchAlias{}
			}
			e.launchAliases[launchID] = launchAlias{realID: newMatches[0], expiresAt: now.Add(launchAliasTTL)}
			delete(e.pendingLaunches, launchID)
		}
	}
	node := strings.TrimSpace(rep.NodeID)
	if e.firstReport.IsZero() || e.nodeID != node {
		e.firstReport, e.recordedAt = now, time.Time{}
	}
	e.nodeID = node
	if rep.Capability != nil {
		cp := *rep.Capability
		e.capability = &cp
	} else if e.ownerKind == "ssh" {
		// No hello on SSH: never retain optional methods after a downgrade.
		e.capability = nil
	}
	e.sessions = sessions
	e.runtimes = rt
	e.locations = locs
	e.inputTargets = reportedInputTargets(rep)
	e.verifiedLocations = verifiedLocs
	e.status = "online"
	e.failCount = 0
	e.lastFetched = now
	e.nextRefresh = now.Add(peerRefreshInterval)
}

func (s *Service) fetchSSHPeerReport(ctx context.Context, h config.Host) (wire.Report, error, config.Config, error, bool) {
	fetch := s.fetchPeerFn
	if fetch == nil {
		fetch = defaultFetchPeer
	}
	rep, err := fetch(ctx, h)
	cfg, _, cfgErr := s.configAndMux()
	targetChanged := false
	if cfgErr == nil {
		if curHost, isSSH := findConfiguredHost(cfg, h.Name); isSSH && sshTargetKey(curHost) != sshTargetKey(h) {
			targetChanged = true
		}
	}
	return rep, err, cfg, cfgErr, targetChanged
}

func (c *peerCache) ensureSSHEntryLocked(host, wantTarget string) *peerSnapshot {
	if c.entries == nil {
		c.entries = map[string]*peerSnapshot{}
	}
	e, ok := c.entries[host]
	if !ok {
		e = &peerSnapshot{ownerKind: "ssh", ownerTarget: wantTarget}
		c.entries[host] = e
	} else if e.ownerKind == "ssh" && e.ownerTarget == "" {
		e.ownerTarget = wantTarget
	}
	return e
}

func (e *peerSnapshot) ensureSSHOwnerLocked(wantTarget string, reqSeq uint64) {
	if e.ownerKind != "" && e.ownerKind != "ssh" {
		e.resetOwnerLocked("ssh", nil, wantTarget)
		e.fetchSeq = reqSeq
		return
	}
	e.ownerKind, e.ownerTarget = "ssh", wantTarget
}

func (s *Service) refreshPeerNow(ctx context.Context, h config.Host) bool {
	return s.refreshPeer(ctx, h, false)
}

func (s *Service) refreshPeer(ctx context.Context, h config.Host, afterStart bool) bool {
	if s.peers == nil || h.Name == "" {
		return false
	}
	if h.Transport == relayTransportMarker {
		return s.relayRefreshNow(ctx, h.Name, nil)
	}
	wantTarget := sshTargetKey(h)
	now := time.Now()
	s.peers.mu.Lock()
	eStart := s.peers.ensureSSHEntryLocked(h.Name, wantTarget)
	expired := eStart.lastFetched.IsZero() || eStart.nextRefresh.IsZero() || now.After(eStart.nextRefresh) || now.Sub(eStart.lastFetched) > peerRefreshInterval
	if !afterStart && !expired && !eStart.lastForcedRefresh.IsZero() && now.Sub(eStart.lastForcedRefresh) < 2*time.Second {
		s.peers.mu.Unlock()
		return false
	}
	eStart.lastForcedRefresh = now
	eStart.fetchSeq++
	reqSeq, startGen := eStart.fetchSeq, eStart.ownerGen
	s.peers.mu.Unlock()

	rep, err, cfg, cfgErr, targetChanged := s.fetchSSHPeerReport(ctx, h)
	fetchOK := err == nil && ValidPeerReportVersion(rep)
	done := time.Now()

	if s.relay != nil {
		s.relay.mu.RLock()
	}
	unlockRelay := func() {
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}
	}
	s.peers.mu.Lock()
	e, ok := s.peers.entries[h.Name]
	if !ok || e != eStart || e.ownerGen != startGen || (e.ownerTarget != "" && e.ownerTarget != wantTarget) || targetChanged || s.relayOwnsHostLocked(cfg, cfgErr, h.Name) {
		s.peers.mu.Unlock()
		unlockRelay()
		return false
	}
	e.ensureSSHOwnerLocked(wantTarget, reqSeq)
	if !fetchOK {
		if reqSeq >= e.appliedSeq {
			e.appliedSeq = reqSeq
			e.lastFetched = time.Time{}
		}
		s.peers.mu.Unlock()
		unlockRelay()
		return false
	}
	applied, record := false, false
	if reqSeq >= e.appliedSeq {
		e.appliedSeq = reqSeq
		applyPeerReportLocked(e, h.Name, rep, nil, done)
		record = cfgErr == nil && e.contactDue(done)
		applied = true
	}
	okOnline := e.status == "online" && !e.lastFetched.IsZero() && !e.nextRefresh.IsZero()
	s.peers.mu.Unlock()
	unlockRelay()
	if record {
		s.recordSSHContact(cfg, h, rep, done)
	}
	if applied {
		s.NotifyRefresh()
	}
	return okOnline
}

func (s *Service) searchablePeerHosts(hosts []config.Host) ([]config.Host, []session.Session, int) {
	if len(hosts) == 0 {
		return nil, nil, 0
	}
	if s.peers == nil {
		return hosts, nil, 0
	}
	now := time.Now()
	var (
		eligible       []config.Host
		cached         []session.Session
		skippedOffline int
	)
	if s.relay != nil {
		s.relay.mu.RLock()
	}
	s.peers.mu.Lock()
	for _, h := range hosts {
		e := s.peers.entries[h.Name]
		if e != nil && (e.suppressed == "self" || e.suppressed == "duplicate") {
			continue
		}
		if e != nil && len(e.sessions) > 0 {
			cached = append(cached, e.sessions...)
		}
		var rp *relayPeer
		if s.relay != nil {
			rp = s.relay.peers[h.Name]
		}
		if rp != nil && (rp.pinned || h.Transport == relayTransportMarker) {
			continue
		}
		if h.Transport == relayTransportMarker {
			skippedOffline++
			continue
		}
		if e != nil && (e.status == "offline" || e.status == "stale") && now.Before(e.nextRefresh) {
			skippedOffline++
			continue
		}
		eligible = append(eligible, h)
	}
	s.peers.mu.Unlock()
	if s.relay != nil {
		s.relay.mu.RUnlock()
	}
	return eligible, cached, skippedOffline
}

func peerTerminalPlan(ctx context.Context, cfg config.Config, host, id string, opts TerminalOptions) (TerminalPlan, error) {
	h, err := lookupPeerSession(cfg, host, id)
	if err != nil {
		return TerminalPlan{}, err
	}
	// Never pass --yolo or --args into interactive SSH `ax attach`: that path
	// skips tmux and runs the harness directly inside the browser-owned SSH PTY.
	// When Yolo or Args are requested, defer detached resume to FinalizeSessionTerminal
	// so the worker starts/updates the harness in persistent tmux first, then
	// attach a viewer-only SSH PTY.
	needsResume := opts.Yolo || strings.TrimSpace(opts.Args) != ""
	var (
		bin  string
		args []string
		argv []string
	)
	if !needsResume {
		cmd, err := remoteAXAction(ctx, h, true, "attach", id)
		if err != nil {
			return TerminalPlan{}, fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		bin = cmd.bin
		args = cmd.args
		argv = cmd.argv()
	}
	key := host + "/" + id
	return TerminalPlan{
		Bin:             bin,
		Args:            args,
		Argv:            argv,
		Env:             defaultTermEnv(),
		UnsetEnv:        []string{"TMUX", "TMUX_PANE"},
		Label:           key,
		Target:          host,
		Mode:            "remote-ssh",
		NeedsTmuxResume: needsResume,
		SessionID:       key,
		Options:         opts,
		peerSSHTarget:   sshTargetKey(h),
	}, nil
}

func peerBackoff(fails int) time.Duration {
	if fails <= 0 {
		return peerRefreshInterval
	}
	return min(peerRefreshInterval<<min(fails, 3), peerMaxBackoff)
}

func (s *Service) peerSnapshot(hosts []config.Host, localNodeID string) ([]session.Session, map[string]state.Runtime, []LocationView, map[string]string) {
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

	if s.relay != nil {
		s.relay.mu.RLock()
	}
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	for name := range s.peers.entries {
		if _, ok := keep[name]; !ok {
			if s.relay != nil && s.relay.peers[name] != nil {
				continue
			}
			delete(s.peers.entries, name)
		}
	}
	for _, h := range hosts {
		e, ok := s.peers.entries[h.Name]
		var rp *relayPeer
		if s.relay != nil {
			rp = s.relay.peers[h.Name]
		}
		relayActive := rp != nil && (rp.pinned || h.Transport == relayTransportMarker)
		isRelay := relayActive || h.Transport == relayTransportMarker
		nextOwnerKind := "ssh"
		var nextOwnerConn any
		nextTarget := ""
		if isRelay {
			nextOwnerKind = "relay"
			if relayActive {
				nextOwnerConn = rp.conn
			}
		} else {
			nextTarget = sshTargetKey(h)
		}
		if !ok {
			st := "checking"
			if isRelay {
				if relayActive {
					st = "online"
				} else {
					st = "offline"
				}
			}
			e = &peerSnapshot{status: st, ownerKind: nextOwnerKind, ownerConn: nextOwnerConn, ownerTarget: nextTarget}
			s.peers.entries[h.Name] = e
		} else if e.ownerKind != nextOwnerKind ||
			(nextOwnerKind == "relay" && nextOwnerConn != nil && e.ownerConn != nextOwnerConn) ||
			(nextOwnerKind == "ssh" && e.ownerTarget != "" && e.ownerTarget != nextTarget) {
			if e.ownerKind != "" || nextOwnerKind == "relay" {
				e.ownerGen++
			}
			if e.ownerKind != "" {
				e.nodeID, e.capability, e.nextRefresh = "", nil, time.Time{}
				e.sessions, e.runtimes, e.locations, e.inputTargets, e.verifiedLocations, e.pendingLaunches, e.launchAliases = nil, nil, nil, nil, nil, nil, nil
				e.finishRefreshLocked()
			}
			e.ownerKind, e.ownerConn, e.ownerTarget = nextOwnerKind, nextOwnerConn, nextTarget
		} else {
			e.ownerKind = nextOwnerKind
			if nextOwnerConn != nil {
				e.ownerConn = nextOwnerConn
			}
			if nextOwnerKind == "ssh" && e.ownerTarget == "" {
				e.ownerTarget = nextTarget
			}
		}
		if isRelay {
			if relayActive {
				e.status = "online"
			} else {
				e.status = "offline"
			}
		} else if !e.refreshing && (e.nextRefresh.IsZero() || !now.Before(e.nextRefresh)) {
			e.startRefreshLocked()
			toRefresh = append(toRefresh, h)
		}
	}
	suppressed := ClassifyPeerNodeIDs(hosts, localNodeID, func(name string) (string, bool) {
		e := s.peers.entries[name]
		if e == nil {
			return "", false
		}
		return e.nodeID, e.status == "online"
	})
	// Pass 2: classify self/duplicate aliases and collect canonical peer data.
	for _, h := range hosts {
		e := s.peers.entries[h.Name]
		e.suppressed = suppressed[h.Name]
		if e.suppressed != "" {
			statuses[h.Name] = e.suppressed
			continue
		}
		statuses[h.Name] = e.status
		present := make(map[string]bool, len(e.sessions))
		for _, sess := range e.sessions {
			present[sess.ID] = true
			allSessions = append(allSessions, sess)
		}
		maps.Copy(allRT, e.runtimes)
		for id, pending := range e.pendingLaunches {
			if now.After(pending.expiresAt) {
				delete(e.pendingLaunches, id)
				continue
			}
			if !present[id] {
				allSessions = append(allSessions, pending.sess)
				allRT[session.Key(pending.sess)] = pending.rt
			}
		}
		allLocs = append(allLocs, e.locations...)
	}
	s.peers.mu.Unlock()
	if s.relay != nil {
		s.relay.mu.RUnlock()
	}

	if len(toRefresh) > 0 {
		for _, h := range toRefresh {
			s.startPeerRefresh(h)
		}
	}
	return allSessions, allRT, allLocs, statuses
}

func (s *Service) refreshPeerAsync(h config.Host) {
	wantTarget := sshTargetKey(h)
	for {
		s.peers.mu.Lock()
		eStart := s.peers.ensureSSHEntryLocked(h.Name, wantTarget)
		eStart.fetchSeq++
		reqSeq, startGen := eStart.fetchSeq, eStart.ownerGen
		s.peers.mu.Unlock()

		rep, err, cfg, cfgErr, targetChanged := s.fetchSSHPeerReport(context.Background(), h)
		now := time.Now()

		again, record := false, false
		if s.relay != nil {
			s.relay.mu.RLock()
		}
		s.peers.mu.Lock()
		e, ok := s.peers.entries[h.Name]
		staleOwner := !ok || e != eStart || e.ownerGen != startGen || (e.ownerTarget != "" && e.ownerTarget != wantTarget) || targetChanged || s.relayOwnsHostLocked(cfg, cfgErr, h.Name)
		if !staleOwner {
			e.ensureSSHOwnerLocked(wantTarget, reqSeq)
			if reqSeq >= e.appliedSeq {
				e.appliedSeq = reqSeq
				applyPeerReportLocked(e, h.Name, rep, err, now)
				record = cfgErr == nil && e.contactDue(now)
			}
			again = e.dirty
			e.dirty = false
			if again {
				e.startRefreshLocked()
			} else {
				e.finishRefreshLocked()
			}
		} else if ok && e == eStart {
			e.dirty = false
			e.finishRefreshLocked()
		}
		s.peers.mu.Unlock()
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}

		if record {
			s.recordSSHContact(cfg, h, rep, now)
		}
		s.NotifyRefresh()
		if !again {
			return
		}
	}
}

func peerHarnessName(name string) string {
	if name == "antigravity" {
		return "agy"
	}
	return name
}

func PeerSession(ws wire.Session, host string) session.Session {
	opened := meta.OpenedAt(host + "/" + ws.ID)
	if ws.LastOpened.After(opened) {
		opened = ws.LastOpened
	}
	if ws.Last.IsZero() {
		ws.Last = ws.IdleSince
	}
	format := strings.TrimSpace(ws.Format)
	ws.Harness = peerHarnessName(ws.Harness)
	if ws.Harness == "agy" && format == "" {
		format = "antigravity"
	}
	if !ws.Managed || ws.State != state.Live || ws.ManagedRunID == "" || ws.ObservedOnly || ws.Subagent ||
		ws.ManagedLaunchID != "" && uuid.Validate(ws.ManagedLaunchID) != nil {
		ws.ManagedLaunchID = ""
	}
	return session.Session{
		Details: ws.Details, Host: host, Format: format, LastOpened: opened,
		Managed: ws.Managed, ManagedRunID: ws.ManagedRunID, ObservedOnly: ws.ObservedOnly || peerOMPObservation(&ws),
		PeerLaunchID: ws.ManagedLaunchID,
	}
}

func peerLaunchHandoff(rows []session.Session, host, launch string) (session.Session, bool) {
	var found session.Session
	for _, row := range rows {
		if row.Host != host || row.PeerLaunchID != launch || row.ID == launch || !row.Managed ||
			row.ManagedRunID == "" || row.ObservedOnly || row.Subagent || !validPeerSessionID(row.ID) {
			continue
		}
		if found.ID != "" {
			return session.Session{}, false
		}
		found = row
	}
	return found, found.ID != ""
}

type peerVerifiedLocationEntry struct {
	wl      *wire.Location
	peerML  mux.Location
	peerKey string
	agents  map[string]bool
}

type peerReportIndex struct {
	sessCounts   map[string]int
	liveByNative map[string]peerVerifiedLocationEntry
}

// indexUnambiguousPeerReport builds a single-pass index of valid 1-hop Session
// IDs and unambiguous live concrete Location identities in rep without
// allocating discarded host-qualified Agents slices.
func indexUnambiguousPeerReport(host string, rep wire.Report) peerReportIndex {
	sessCounts := make(map[string]int, len(rep.Sessions))
	for _, ws := range rep.Sessions {
		if ws.ID == "" || strings.Contains(ws.ID, "/") {
			continue
		}
		sessCounts[ws.ID]++
	}
	if len(rep.Locations) == 0 {
		return peerReportIndex{sessCounts: sessCounts}
	}
	type candidate struct {
		nativeKey string
		peerML    mux.Location
		peerKey   string
		wl        *wire.Location
	}
	nativeCounts := make(map[string]int, len(rep.Locations))
	peerKeyCounts := make(map[string]int, len(rep.Locations))
	candidates := make([]candidate, 0, len(rep.Locations))
	for i := range rep.Locations {
		wl := &rep.Locations[i]
		if wl.SessionID == "" && wl.Session == "" {
			continue
		}
		ml := peerLocationFromLocal(host, mux.Location{
			Instance:  wl.Instance,
			SessionID: wl.SessionID,
			Session:   wl.Session,
			WindowID:  wl.WindowID,
			Window:    wl.Window,
		})
		peerKey := ml.Key()
		peerKeyCounts[peerKey]++
		native := mux.Location{Instance: wl.Instance, SessionID: wl.SessionID, WindowID: wl.WindowID}
		if !native.IsTarget() || !ml.IsTarget() {
			continue
		}
		nativeKey := native.Key()
		nativeCounts[nativeKey]++
		candidates = append(candidates, candidate{nativeKey: nativeKey, peerML: ml, peerKey: peerKey, wl: wl})
	}
	byNative := make(map[string]peerVerifiedLocationEntry, len(candidates))
	for _, c := range candidates {
		if nativeCounts[c.nativeKey] != 1 || peerKeyCounts[c.peerKey] != 1 {
			continue
		}
		agents := make(map[string]bool, len(c.wl.Agents))
		for _, id := range c.wl.Agents {
			if id == "" || strings.Contains(id, "/") {
				continue
			}
			agents[id] = true
		}
		byNative[c.nativeKey] = peerVerifiedLocationEntry{
			wl:      c.wl,
			peerML:  c.peerML,
			peerKey: c.peerKey,
			agents:  agents,
		}
	}
	return peerReportIndex{sessCounts: sessCounts, liveByNative: byNative}
}

// reportedVerifiedLocationsWithIndex extracts strictly verified host-qualified
// concrete Location keys per peer Session key ("host/id"). Only explicit
// wire.Session.LocationKeys matched to unambiguous live native concrete
// Locations where the Session is an active member of wire.Location.Agents
// qualify; display-only Location.Agents hints, legacy reports omitting
// Session.LocationKeys, observed-only rows, and ambiguous duplicate Session or
// Location identities fail closed.
func reportedVerifiedLocationsWithIndex(host string, rep wire.Report, idx peerReportIndex) map[string][]string {
	if host == "" || len(rep.Sessions) == 0 || len(idx.liveByNative) == 0 {
		return nil
	}
	var out map[string][]string
	for _, ws := range rep.Sessions {
		if ws.ID == "" || strings.Contains(ws.ID, "/") || idx.sessCounts[ws.ID] != 1 {
			continue
		}
		if ws.State != state.Live || ws.ObservedOnly || peerOMPObservation(&ws) || len(ws.LocationKeys) == 0 {
			continue
		}
		var verified []string
		for _, rawKey := range ws.LocationKeys {
			entry, ok := idx.liveByNative[rawKey]
			if !ok || !entry.agents[ws.ID] {
				continue
			}
			if !slices.Contains(verified, entry.peerKey) {
				verified = append(verified, entry.peerKey)
			}
		}
		if len(verified) == 0 {
			continue
		}
		slices.Sort(verified)
		if out == nil {
			out = make(map[string][]string)
		}
		out[host+"/"+ws.ID] = verified
	}
	return out
}

func unpackPeerSessionsWithIndex(host string, rep wire.Report, idx *peerReportIndex) ([]session.Session, map[string]state.Runtime) {
	sessions := make([]session.Session, 0, len(rep.Sessions))
	rt := make(map[string]state.Runtime, len(rep.Sessions))
	for _, ws := range rep.Sessions {
		if ws.ID == "" || strings.Contains(ws.ID, "/") {
			continue
		}
		sess := PeerSession(ws, host)
		if key := ws.PreferredLocationKey; key != "" && ws.Managed && !sess.ObservedOnly && ws.State == state.Live && slices.Contains(ws.LocationKeys, key) {
			if idx == nil {
				built := indexUnambiguousPeerReport(host, rep)
				idx = &built
			}
			if entry, ok := idx.liveByNative[key]; ok && idx.sessCounts[ws.ID] == 1 && entry.agents[ws.ID] {
				sess.PeerTarget = &session.PeerTarget{Key: entry.peerKey, Path: entry.peerML.DisplayPath(), Mux: entry.wl.Mux}
			}
		}
		sessions = append(sessions, sess)
		rt[session.Key(sess)] = ws.Runtime
	}
	return sessions, rt
}

// UnpackPeerSessions converts a peer's 1-hop wire.Report sessions into local
// Session/Runtime records, rejecting any forwarded session keys containing "/".
func UnpackPeerSessions(host string, rep wire.Report) ([]session.Session, map[string]state.Runtime) {
	return unpackPeerSessionsWithIndex(host, rep, nil)
}

// peerLocationInstance qualifies a peer's raw local mux Instance at the
// explicit local->peer boundary. It always prefixes host+"::" without
// heuristically stripping or inspecting existing backend prefixes (such as
// "tmux::" on a composite mux), preserving host isolation even when host
// equals a multiplexer name.
func peerLocationInstance(host, localInstance string) string {
	return host + "::" + cmp.Or(localInstance, "mux")
}

// peerLocationFromLocal qualifies a local mux.Location at the explicit
// local->peer boundary so gateway inventory unpacking and host-scoped peer
// AXQL transcript snapshots derive identical host-qualified Instance, Key,
// and parent Key identities.
func peerLocationFromLocal(host string, local mux.Location) mux.Location {
	return mux.Location{
		Instance:  peerLocationInstance(host, local.Instance),
		SessionID: cmp.Or(local.SessionID, local.Session),
		Session:   local.Session,
		WindowID:  local.WindowID,
		Window:    local.Window,
	}
}

// peerLocationKeyFromLocal qualifies a raw local mux.Location.Key() string
// ("<instance>\x00<sessionID>\x00<windowID>") at the explicit local->peer
// boundary to match peerLocationFromLocal(host, local).Key().
func peerLocationKeyFromLocal(host, localKey string) string {
	if localKey == "" {
		return ""
	}
	inst, rest, ok := strings.Cut(localKey, "\x00")
	if !ok {
		return peerLocationInstance(host, localKey)
	}
	return peerLocationInstance(host, inst) + "\x00" + rest
}

// UnpackPeerLocation converts a peer's 1-hop wire.Location into a host-qualified
// mux.Location and 1-hop agent key list, rejecting missing parents or forwarded
// agent IDs containing "/".
func UnpackPeerLocation(host string, wl wire.Location) (mux.Location, []string, bool) {
	if wl.SessionID == "" && wl.Session == "" {
		return mux.Location{}, nil, false
	}
	ml := peerLocationFromLocal(host, mux.Location{
		Instance:  wl.Instance,
		SessionID: wl.SessionID,
		Session:   wl.Session,
		WindowID:  wl.WindowID,
		Window:    wl.Window,
	})
	var agents []string
	for _, id := range wl.Agents {
		if id == "" || strings.Contains(id, "/") {
			continue
		}
		agents = append(agents, host+"/"+id)
	}
	return ml, agents, true
}

// unpackPeerReport converts a peer node's 1-hop wire.Report into local
// Session/Runtime/LocationView records. Strictly rejects any session or
// location that appears forwarded from a third node (contains "/").
func unpackPeerReport(host string, rep wire.Report) ([]session.Session, map[string]state.Runtime, []LocationView) {
	sessions, rt, locs, _ := unpackPeerReportWithVerified(host, rep)
	return sessions, rt, locs
}

func unpackPeerReportWithVerified(host string, rep wire.Report) ([]session.Session, map[string]state.Runtime, []LocationView, map[string][]string) {
	var (
		sessions     []session.Session
		rt           map[string]state.Runtime
		verifiedLocs map[string][]string
	)
	if len(rep.Sessions) > 0 && len(rep.Locations) > 0 {
		idx := indexUnambiguousPeerReport(host, rep)
		sessions, rt = unpackPeerSessionsWithIndex(host, rep, &idx)
		verifiedLocs = reportedVerifiedLocationsWithIndex(host, rep, idx)
	} else {
		sessions, rt = unpackPeerSessionsWithIndex(host, rep, nil)
	}

	var backend string
	if rep.Capability != nil {
		backend = rep.Capability.Mux
	}
	locs := make([]LocationView, 0, len(rep.Locations))
	for _, wl := range rep.Locations {
		ml, agents, ok := UnpackPeerLocation(host, wl)
		if !ok {
			continue
		}
		displayName := cmp.Or(wl.DisplayName, ml.DisplayName())
		displayPath := cmp.Or(wl.DisplayPath, ml.DisplayPath())
		key := ml.Key()
		locs = append(locs, LocationView{
			Key:         key,
			AXQLKey:     AXQLLocationKey(host, key),
			ParentKey:   ml.ParentKey(),
			Mux:         cmp.Or(wl.Mux, locationViewMux(backend, wl.Instance, rep.ActiveMuxes)),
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
	return sessions, rt, locs, verifiedLocs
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
