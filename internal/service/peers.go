package service

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	pendingLaunches   map[string]pendingPeerLaunch
	launchAliases     map[string]launchAlias
	status            string
	suppressed        string
	refreshing        bool
	dirty             bool
	failCount         int
	lastFetched       time.Time
	lastForcedRefresh time.Time
	nextRefresh       time.Time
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
	return id != "" && !strings.HasPrefix(id, "-") && !strings.ContainsAny(id, "/\\\x00\r\n")
}

func noControlChars(s string) bool {
	return !strings.ContainsAny(s, "\x00\r\n")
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
	host, remoteID, isPeer, err = splitPeerKey(id)
	if !isPeer || err != nil {
		return host, remoteID, isPeer, false, nil, err
	}
	if !s.hasPeerHost(cfg, host) {
		return "", "", true, false, nil, fmt.Errorf("%w: unknown host %q", ErrInvalidInput, host)
	}
	_, isSSH := findConfiguredHost(cfg, host)
	if s.relay != nil {
		s.relay.mu.RLock()
		if rp := s.relay.peers[host]; rp != nil && (!isSSH || rp.pinned) {
			useRelay = true
			relayConn = rp.conn
		} else if !isSSH && s.isConfiguredRelayPeer(cfg, host) {
			useRelay = true
		}
		if useRelay {
			if relayConn == nil {
				s.relay.mu.RUnlock()
				return "", "", true, true, nil, fmt.Errorf("%w: host %s is offline", ErrNotFound, host)
			}
			if s.peers != nil {
				s.peers.mu.Lock()
				if e := s.peers.entries[host]; e != nil && e.ownerKind == "relay" && e.ownerConn == relayConn {
					now := time.Now()
					if alias, ok := e.launchAliases[remoteID]; ok {
						if now.After(alias.expiresAt) {
							delete(e.launchAliases, remoteID)
						} else if validPeerSessionID(alias.realID) {
							remoteID = alias.realID
						}
					}
					sessions := append(slices.Clip([]session.Session(nil)), e.sessions...)
					for _, pending := range e.pendingLaunches {
						if !now.After(pending.expiresAt) && !slices.ContainsFunc(sessions, func(sv session.Session) bool { return sv.Host == host && sv.ID == pending.sess.ID }) {
							sessions = append(sessions, pending.sess)
						}
					}
					s.peers.mu.Unlock()
					s.relay.mu.RUnlock()
					sess, rErr := matchSession(sessions, host+"/"+remoteID, session.Key)
					if rErr == nil && sess.Host == host && validPeerSessionID(sess.ID) {
						return host, sess.ID, true, true, relayConn, nil
					}
					if rErr != nil && !errors.Is(rErr, ErrNotFound) {
						return "", "", true, true, relayConn, rErr
					}
					return host, remoteID, true, true, relayConn, nil
				}
				s.peers.mu.Unlock()
			}
			s.relay.mu.RUnlock()
			return host, remoteID, true, true, relayConn, nil
		}
		s.relay.mu.RUnlock()
	}
	remoteID = s.canonicalPeerIDForOwner(cfg, host, remoteID, "ssh")
	sess, _, rErr := s.resolveSessionForOwner(cfg, host+"/"+remoteID, "ssh", nil)
	if rErr == nil && sess.Host == host && validPeerSessionID(sess.ID) {
		return host, sess.ID, true, false, nil, nil
	}
	if rErr != nil && !errors.Is(rErr, ErrNotFound) {
		return "", "", true, false, nil, rErr
	}
	return host, remoteID, true, false, nil, nil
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
			if ee.ExitCode() == 2 {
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
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return nil, session.LiveStatus{}, "", fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	args := []string{"read", id, "--limit", strconv.Itoa(limit), "--format", "json"}
	if includeTools {
		args = append(args, "--trace")
	}
	cmd, err := remoteAXCommand(h, false, args...)
	if err != nil {
		return nil, session.LiveStatus{}, "", err
	}
	pctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
	out, err := execRemoteHost(pctx, cmd)
	cancel()
	if err != nil && includeTools && isUnsupportedTraceFlagErr(err) {
		fallbackCmd, fErr := remoteAXCommand(h, false, "read", id, "--limit", strconv.Itoa(limit), "--format", "json")
		if fErr != nil {
			return nil, session.LiveStatus{}, "", fErr
		}
		fctx, fCancel := context.WithTimeout(ctx, peerFetchTimeout)
		out, err = execRemoteHost(fctx, fallbackCmd)
		fCancel()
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
	if row.ID != id {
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
	if validPeerSessionID(row.ResolvedID) && row.ResolvedID != id {
		resolvedID = row.ResolvedID
	}
	return turns, ls, resolvedID, nil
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
	cmd, err := remoteAXCommand(h, false, args...)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if _, err := execRemoteHost(pctx, cmd); err != nil {
		return peerExecErr("send to peer Session", host, err)
	}
	return nil
}

func peerLaunchCommand(h config.Host, harnessName, resolvedDir, model, target string, loc *TargetLocation, yolo bool, extra []string, parent string) (remoteCmd, error) {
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
	if loc != nil {
		raw, err := json.Marshal(loc)
		if err != nil {
			return remoteCmd{}, err
		}
		args = append(args, "--location-json="+string(raw))
	} else if t := strings.TrimSpace(target); t != "" {
		args = append(args, "--target="+t)
	}
	args = append(args, "--", harnessName)
	args = append(args, extra...)
	return remoteAXCommand(h, false, args...)
}

func peerLaunchArgv(h config.Host, harnessName, resolvedDir, model, target string, loc *TargetLocation, yolo bool, extra []string) ([]string, error) {
	cmd, err := peerLaunchCommand(h, harnessName, resolvedDir, model, target, loc, yolo, extra, "")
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
		return LaunchResult{}, fmt.Errorf("%w: plain shell launch is only supported on local multiplexer Targets; choose an agent harness for remote hosts", ErrInvalidInput)
	}
	model := strings.TrimSpace(opts.Model)
	if !noControlChars(model) {
		return LaunchResult{}, fmt.Errorf("%w: invalid model", ErrInvalidInput)
	}
	target := strings.TrimSpace(opts.Target)
	var workerLoc *TargetLocation
	if opts.Location != nil {
		inst := strings.TrimSpace(opts.Location.Instance)
		if inst != "" {
			prefix, rawInst, tagged := strings.Cut(inst, "::")
			if !tagged || prefix != rh.Name {
				return LaunchResult{}, fmt.Errorf("%w: target location does not belong to host %q", ErrInvalidInput, rh.Name)
			}
			inst = rawInst
		}
		locCopy := TargetLocation{
			Instance:  inst,
			SessionID: strings.TrimSpace(opts.Location.SessionID),
			Session:   strings.TrimSpace(opts.Location.Session),
			WindowID:  strings.TrimSpace(opts.Location.WindowID),
			Window:    strings.TrimSpace(opts.Location.Window),
		}
		for _, field := range []string{locCopy.Instance, locCopy.SessionID, locCopy.Session, locCopy.WindowID, locCopy.Window} {
			if !noControlChars(field) {
				return LaunchResult{}, fmt.Errorf("%w: invalid target location", ErrInvalidInput)
			}
		}
		if locCopy.SessionID == "" && locCopy.Session == "" {
			return LaunchResult{}, fmt.Errorf("%w: target location requires a parent session or space", ErrInvalidInput)
		}
		workerLoc = &locCopy
		target = ""
	}
	if !noControlChars(target) {
		return LaunchResult{}, fmt.Errorf("%w: invalid target", ErrInvalidInput)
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
	cmd, err := peerLaunchCommand(rh, hName, resolvedDir, model, target, workerLoc, opts.Yolo, opts.Args, opts.DelegateParent)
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
		if !strings.HasPrefix(inst, rh.Name+"::") {
			res.Location.Instance = rh.Name + "::" + cmp.Or(inst, "tmux")
		}
	}
	return res, peerExecErr("launch peer Session", rh.Name, err)
}

func peerResume(ctx context.Context, cfg config.Config, host, id string, opts ResumeOptions) error {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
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
		return fmt.Errorf("%w: invalid target", ErrInvalidInput)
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
	if opts.Location != nil {
		inst := strings.TrimSpace(opts.Location.Instance)
		if inst != "" {
			prefix, rawInst, tagged := strings.Cut(inst, "::")
			if !tagged || prefix != h.Name {
				return fmt.Errorf("%w: target location does not belong to host %q", ErrInvalidInput, h.Name)
			}
			inst = rawInst
		}
		locCopy := TargetLocation{
			Instance:  inst,
			SessionID: strings.TrimSpace(opts.Location.SessionID),
			Session:   strings.TrimSpace(opts.Location.Session),
			WindowID:  strings.TrimSpace(opts.Location.WindowID),
			Window:    strings.TrimSpace(opts.Location.Window),
		}
		for _, field := range []string{locCopy.Instance, locCopy.SessionID, locCopy.Session, locCopy.WindowID, locCopy.Window} {
			if !noControlChars(field) {
				return fmt.Errorf("%w: invalid target location", ErrInvalidInput)
			}
		}
		if locCopy.SessionID != "" || locCopy.Session != "" {
			raw, err := json.Marshal(locCopy)
			if err != nil {
				return err
			}
			args = append(args, "--location-json="+string(raw))
		}
	} else if target != "" {
		args = append(args, "--target="+target)
	}
	if extra != "" {
		args = append(args, "--args="+extra)
	}
	args = append(args, "--", id)
	cmd, err := remoteAXCommand(h, false, args...)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if _, err := execRemoteHost(pctx, cmd); err != nil {
		return peerExecErr("resume peer Session", host, err)
	}
	return nil
}

func peerKill(ctx context.Context, cfg config.Config, host, id string) error {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	cmd, err := remoteAXCommand(h, false, "kill", id)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if _, err := execRemoteHost(pctx, cmd); err != nil {
		return peerExecErr("kill peer Session", host, err)
	}
	return nil
}

// UpdatePeerMeta sends a metadata edit directly to a configured transport.
// The picker already has a host-qualified row; gateway callers must first
// resolve the owner (including any connected peer) via Service.UpdateMeta.
func UpdatePeerMeta(ctx context.Context, cfg config.Config, host, id string, patch MetaPatch) error {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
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
	for _, l := range patch.AddLabels {
		if !noControlChars(l) {
			return fmt.Errorf("%w: invalid label", ErrInvalidInput)
		}
	}
	for _, l := range patch.RemoveLabels {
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
		cmd, err := remoteAXCommand(h, false, args...)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
		_, err = execRemoteHost(pctx, cmd)
		cancel()
		if err != nil {
			return peerExecErr("update peer Session metadata", host, err)
		}
	}
	if patch.Archived != nil {
		var args []string
		if *patch.Archived {
			args = []string{"archive", "--force", id}
		} else {
			args = []string{"unarchive", id}
		}
		cmd, err := remoteAXCommand(h, false, args...)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidInput, err)
		}
		pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
		_, err = execRemoteHost(pctx, cmd)
		cancel()
		if err != nil {
			return peerExecErr("update peer Session archive state", host, err)
		}
	}
	return nil
}

func peerSetPermissions(ctx context.Context, cfg config.Config, host, id, mode string) error {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
	}
	if mode != "on" && mode != "off" {
		return fmt.Errorf("%w: mode must be \"on\" or \"off\"", ErrInvalidInput)
	}
	cmd, err := remoteAXCommand(h, false, "permissions", id, mode)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidInput, err)
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	if _, err := execRemoteHost(pctx, cmd); err != nil {
		return peerExecErr("update peer Session permissions", host, err)
	}
	return nil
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
	for _, h := range hosts {
		h := h
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd, err := remoteAXCommand(h, false, "search", "--json", "--", query)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("search on %s: %w", h.Name, err)
				}
				mu.Unlock()
				return
			}
			pctx, cancel := context.WithTimeout(ctx, peerFetchTimeout)
			defer cancel()
			out, err := execRemoteHost(pctx, cmd)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = peerExecErr("search peer Sessions", h.Name, err)
				}
				mu.Unlock()
				return
			}
			var payload struct {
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
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("search on %s: invalid JSON response: %w", h.Name, err)
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			defer mu.Unlock()
			okCount++
			for _, r := range payload.Results {
				if !validPeerSessionID(r.ID) {
					continue
				}
				m := r.Hits
				if m < 1 {
					m = 1
				}
				hits = append(hits, SearchHit{
					ID:      r.ID,
					Host:    h.Name,
					Harness: r.Harness,
					Title:   r.Title,
					Name:    r.Name,
					Dir:     r.Dir,
					Matches: m,
				})
			}
		}()
	}
	wg.Wait()
	return hits, okCount, firstErr
}

func (s *Service) invalidatePeer(cfg config.Config, host string) {
	if s.peers == nil {
		return
	}
	if s.isRelayHost(cfg, host) {
		go func() { _ = s.relayRefreshNow(context.Background(), host, nil) }()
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
		e.refreshing = true
		start = true
	}
	s.peers.mu.Unlock()
	if start {
		go s.refreshPeerAsync(h)
	}
	s.NotifyRefresh()
}

func (s *Service) recordLaunchedPeerSession(host string, res LaunchResult, ownerKind string, ownerConn any, ownerTarget string) {
	if s.peers == nil || host == "" || ownerKind == "" || !validPeerSessionID(res.ID) {
		return
	}
	if ownerKind == "relay" && ownerConn == nil {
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
	key := host + "/" + res.ID
	now := time.Now().UTC()
	sess := session.Session{
		Details: session.Details{
			ID:      res.ID,
			Harness: res.Harness,
			Title:   filepath.Base(res.Dir),
			Dir:     res.Dir,
			Last:    now,
		},
		Host:       host,
		Format:     res.Format,
		LastOpened: now,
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
	} else if ownerKind == "relay" && e.ownerConn != nil && e.ownerConn != ownerConn {
		return
	} else if ownerKind == "ssh" && e.ownerTarget != "" && e.ownerTarget != curTarget {
		return
	} else {
		if e.ownerKind == "" {
			e.ownerKind = ownerKind
			e.ownerConn = ownerConn
		}
		if ownerKind == "ssh" && e.ownerTarget == "" {
			e.ownerTarget = curTarget
		}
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
		other.priorAgents[host+"/"+res.ID] = true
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
	now := time.Now()
	s.peers.mu.Lock()
	defer s.peers.mu.Unlock()
	e := s.peers.entries[host]
	if e == nil || len(e.launchAliases) == 0 {
		return id
	}
	if e.ownerKind != "" && e.ownerKind != wantOwner {
		return id
	}
	if wantOwner == "ssh" && !sshOwnerTargetMatches(cfg, host, e) {
		return id
	}
	if alias, ok := e.launchAliases[id]; ok {
		if now.After(alias.expiresAt) {
			delete(e.launchAliases, id)
			return id
		}
		if validPeerSessionID(alias.realID) {
			return alias.realID
		}
	}
	return id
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
	if s.peers == nil || host == "" || ownerKind == "" || !validPeerSessionID(launchID) || !validPeerSessionID(realID) || launchID == realID {
		return
	}
	if ownerKind == "relay" && ownerConn == nil {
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
	now := time.Now()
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
	} else if ownerKind == "relay" && e.ownerConn != ownerConn {
		return
	} else if ownerKind == "ssh" && e.ownerTarget != "" && e.ownerTarget != curTarget {
		return
	} else if e.ownerKind == "" {
		e.ownerKind = ownerKind
		e.ownerConn = ownerConn
		if ownerKind == "ssh" {
			e.ownerTarget = curTarget
		}
	} else if ownerKind == "ssh" && e.ownerTarget == "" {
		e.ownerTarget = curTarget
	}
	if e.launchAliases == nil {
		e.launchAliases = map[string]launchAlias{}
	}
	e.launchAliases[launchID] = launchAlias{realID: realID, expiresAt: now.Add(launchAliasTTL)}
	delete(e.pendingLaunches, launchID)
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
	if err != nil || rep.SchemaVersion < wire.MinSchemaVersion || rep.SchemaVersion > wire.SchemaVersion {
		e.sessions, e.runtimes, e.locations = nil, nil, nil
		e.failCount++
		e.status = "offline"
		if err == nil {
			e.status = "stale"
		}
		e.nextRefresh = now.Add(peerBackoff(e.failCount))
		return
	}
	sessions, rt, locs := unpackPeerReport(host, rep)
	if e.ownerKind == "relay" && rep.Capability != nil && rep.Capability.TernLocations {
		for i := range locs {
			locs[i].RelayActions = locs[i].Mux == "tern"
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
			if format := cmp.Or(cur.Format, cur.Harness); !found || format == "pi" || format == "omp" {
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
	e.nodeID = strings.TrimSpace(rep.NodeID)
	if rep.Capability != nil {
		cp := *rep.Capability
		e.capability = &cp
	}
	e.sessions = sessions
	e.runtimes = rt
	e.locations = locs
	e.status = "online"
	e.failCount = 0
	e.lastFetched = now
	e.nextRefresh = now.Add(peerRefreshInterval)
}

func (s *Service) refreshPeerNow(ctx context.Context, h config.Host) bool {
	if s.peers == nil || h.Name == "" {
		return false
	}
	if h.Transport == relayTransportMarker {
		return s.relayRefreshNow(ctx, h.Name, nil)
	}
	wantTarget := sshTargetKey(h)
	now := time.Now()
	s.peers.mu.Lock()
	if s.peers.entries == nil {
		s.peers.entries = map[string]*peerSnapshot{}
	}
	e, ok := s.peers.entries[h.Name]
	if !ok {
		e = &peerSnapshot{ownerKind: "ssh", ownerTarget: wantTarget}
		s.peers.entries[h.Name] = e
	} else if e.ownerKind == "ssh" && e.ownerTarget == "" {
		e.ownerTarget = wantTarget
	}
	expired := e.lastFetched.IsZero() || e.nextRefresh.IsZero() || now.After(e.nextRefresh) || now.Sub(e.lastFetched) > peerRefreshInterval
	if !expired && !e.lastForcedRefresh.IsZero() && now.Sub(e.lastForcedRefresh) < 2*time.Second {
		s.peers.mu.Unlock()
		return false
	}
	e.lastForcedRefresh = now
	e.fetchSeq++
	reqSeq := e.fetchSeq
	eStart := e
	startGen := e.ownerGen
	s.peers.mu.Unlock()

	fetch := s.fetchPeerFn
	if fetch == nil {
		fetch = defaultFetchPeer
	}
	rep, err := fetch(ctx, h)
	fetchOK := err == nil && rep.SchemaVersion >= wire.MinSchemaVersion && rep.SchemaVersion <= wire.SchemaVersion
	done := time.Now()
	cfg, _, cfgErr := s.configAndMux()
	targetChanged := false
	if cfgErr == nil {
		if curHost, isSSH := findConfiguredHost(cfg, h.Name); isSSH && sshTargetKey(curHost) != wantTarget {
			targetChanged = true
		}
	}

	if s.relay != nil {
		s.relay.mu.RLock()
	}
	s.peers.mu.Lock()
	e, ok = s.peers.entries[h.Name]
	if !ok || e != eStart || e.ownerGen != startGen || (e.ownerTarget != "" && e.ownerTarget != wantTarget) || targetChanged || s.relayOwnsHostLocked(cfg, cfgErr, h.Name) {
		s.peers.mu.Unlock()
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}
		return false
	}
	if e.ownerKind != "" && e.ownerKind != "ssh" {
		e.ownerKind = "ssh"
		e.ownerConn = nil
		e.ownerTarget = wantTarget
		e.ownerGen++
		e.fetchSeq = reqSeq
		e.appliedSeq = 0
		e.pendingLaunches = nil
		e.launchAliases = nil
	} else {
		e.ownerKind = "ssh"
		e.ownerTarget = wantTarget
	}
	if !fetchOK {
		if reqSeq >= e.appliedSeq {
			e.appliedSeq = reqSeq
			e.lastFetched = time.Time{}
		}
		s.peers.mu.Unlock()
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}
		return false
	}
	applied := false
	if reqSeq >= e.appliedSeq {
		e.appliedSeq = reqSeq
		applyPeerReportLocked(e, h.Name, rep, nil, done)
		applied = true
	}
	okOnline := e.status == "online" && !e.lastFetched.IsZero() && !e.nextRefresh.IsZero()
	s.peers.mu.Unlock()
	if s.relay != nil {
		s.relay.mu.RUnlock()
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

func peerTerminalPlan(cfg config.Config, host, id string, opts TerminalOptions) (TerminalPlan, error) {
	h, ok := findConfiguredHost(cfg, host)
	if !ok || !validPeerSessionID(id) {
		return TerminalPlan{}, fmt.Errorf("%w: invalid peer Session key", ErrInvalidInput)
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
		cmd, err := remoteAXCommand(h, true, "attach", id)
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
	seenNodeIDs := map[string]string{}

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
				e.nodeID = ""
				e.capability = nil
				e.sessions = nil
				e.runtimes = nil
				e.locations = nil
				e.pendingLaunches = nil
				e.launchAliases = nil
				e.nextRefresh = time.Time{}
			}
			e.ownerKind = nextOwnerKind
			e.ownerConn = nextOwnerConn
			e.ownerTarget = nextTarget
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
			e.refreshing = true
			toRefresh = append(toRefresh, h)
		}
		if e.nodeID != "" && e.status == "online" && (localNodeID == "" || e.nodeID != localNodeID) {
			if _, exists := seenNodeIDs[e.nodeID]; !exists {
				seenNodeIDs[e.nodeID] = h.Name
			}
		}
	}
	// Pass 2: classify self/duplicate aliases and collect canonical peer data.
	for _, h := range hosts {
		e := s.peers.entries[h.Name]
		e.suppressed = ""
		if e.nodeID != "" {
			if localNodeID != "" && e.nodeID == localNodeID {
				e.suppressed = "self"
				statuses[h.Name] = "self"
				continue
			}
			if prevHost, dup := seenNodeIDs[e.nodeID]; dup && prevHost != h.Name {
				e.suppressed = "duplicate"
				statuses[h.Name] = "duplicate"
				continue
			}
			if _, exists := seenNodeIDs[e.nodeID]; !exists {
				seenNodeIDs[e.nodeID] = h.Name
			}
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
	wantTarget := sshTargetKey(h)
	for {
		s.peers.mu.Lock()
		if s.peers.entries == nil {
			s.peers.entries = map[string]*peerSnapshot{}
		}
		eStart, okStart := s.peers.entries[h.Name]
		if !okStart {
			eStart = &peerSnapshot{ownerKind: "ssh", ownerTarget: wantTarget}
			s.peers.entries[h.Name] = eStart
		} else if eStart.ownerKind == "ssh" && eStart.ownerTarget == "" {
			eStart.ownerTarget = wantTarget
		}
		eStart.fetchSeq++
		reqSeq := eStart.fetchSeq
		startGen := eStart.ownerGen
		s.peers.mu.Unlock()

		rep, err := fetch(context.Background(), h)
		now := time.Now()
		cfg, _, cfgErr := s.configAndMux()
		targetChanged := false
		if cfgErr == nil {
			if curHost, isSSH := findConfiguredHost(cfg, h.Name); isSSH && sshTargetKey(curHost) != wantTarget {
				targetChanged = true
			}
		}

		again := false
		if s.relay != nil {
			s.relay.mu.RLock()
		}
		s.peers.mu.Lock()
		e, ok := s.peers.entries[h.Name]
		staleOwner := !ok || e != eStart || e.ownerGen != startGen || (e.ownerTarget != "" && e.ownerTarget != wantTarget) || targetChanged || s.relayOwnsHostLocked(cfg, cfgErr, h.Name)
		if !staleOwner {
			if e.ownerKind != "" && e.ownerKind != "ssh" {
				e.ownerKind = "ssh"
				e.ownerConn = nil
				e.ownerTarget = wantTarget
				e.ownerGen++
				e.fetchSeq = reqSeq
				e.appliedSeq = 0
				e.pendingLaunches = nil
				e.launchAliases = nil
			} else {
				e.ownerKind = "ssh"
				e.ownerTarget = wantTarget
			}
			if reqSeq >= e.appliedSeq {
				e.appliedSeq = reqSeq
				applyPeerReportLocked(e, h.Name, rep, err, now)
			}
			if e.dirty {
				e.dirty = false
				e.refreshing = true
				again = true
			} else {
				e.dirty = false
				e.refreshing = false
			}
		} else if ok && e == eStart {
			e.dirty = false
			e.refreshing = false
		}
		s.peers.mu.Unlock()
		if s.relay != nil {
			s.relay.mu.RUnlock()
		}

		s.NotifyRefresh()
		if !again {
			return
		}
	}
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
	if ws.Harness == "antigravity" {
		ws.Harness = "agy"
		if format == "" {
			format = "antigravity"
		}
	} else if ws.Harness == "agy" && format == "" {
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

	var backend string
	if rep.Capability != nil {
		backend = rep.Capability.Mux
	}
	locs := make([]LocationView, 0, len(rep.Locations))
	for _, wl := range rep.Locations {
		if wl.SessionID == "" && wl.Session == "" {
			continue
		}
		ml := mux.Location{
			Instance:  host + "::" + cmp.Or(wl.Instance, "mux"),
			SessionID: cmp.Or(wl.SessionID, wl.Session),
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
