package mux

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

var ErrAlreadyLive = errors.New("session already live")

type SplitRestorer interface {
	RestoreSplit(dst Location, a AgentPlacement) error
}

type PaneRestorer interface {
	RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error
	SplitRestorer
}

type ScrollbackReader interface {
	ReadScrollback(target string, lines int) (string, error)
}

var (
	_ PaneRestorer     = tmux{}
	_ SplitRestorer    = herdr{}
	_ ScrollbackReader = tmux{}
)

func CanRestoreSplit(backend Multiplexer, dst Location) bool {
	if backend == nil {
		return false
	}
	if comp, ok := backend.(*compositeMux); ok {
		if owner, _, wrapped := unwrapCompositeLocation(dst); wrapped {
			m, found := comp.memberByName(owner)
			if !found {
				return false
			}
			backend = m.backend
		} else if m, active := comp.primaryActive(); active {
			backend = m.backend
		} else {
			return false
		}
	}
	if _, ok := backend.(*externalMux); ok {
		return false
	}
	if _, ok := backend.(SplitRestorer); ok {
		return true
	}
	_, ok := backend.(AgentPlacer)
	return ok
}

func ParseTmuxInstanceTime(instance string) int64 {
	if _, raw, ok := unwrapComposite(instance); ok {
		instance = raw
	}
	_, startStr, ok := strings.Cut(instance, ":")
	if !ok {
		return 0
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(startStr), 10, 64)
	if err != nil || ts <= 0 {
		return 0
	}
	return ts
}

func (tmux) ReadScrollback(target string, lines int) (string, error) {
	if _, raw, ok := unwrapComposite(target); ok {
		target = raw
	}
	if strings.TrimSpace(target) == "" {
		return "", errors.New("missing tmux pane target")
	}
	if lines <= 0 {
		lines = 250
	}
	out, err := tmuxStdout("capture-pane", "-p", "-t", target, "-S", "-"+strconv.Itoa(lines))
	return string(out), err
}

func canonicalPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if abs, err := filepath.Abs(raw); err == nil {
		raw = abs
	}
	cleaned := filepath.Clean(raw)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil && resolved != "" {
		return resolved
	}
	return cleaned
}

func resolvedTmuxRestoreLockPath(sock string) string {
	sock = strings.TrimSpace(sock)
	if sock == "" {
		if envSock, _, ok := strings.Cut(os.Getenv("TMUX"), ","); ok && strings.TrimSpace(envSock) != "" {
			sock = strings.TrimSpace(envSock)
		} else if out, err := tmuxOutput("display-message", "-p", "#{socket_path}"); err == nil && strings.TrimSpace(out) != "" {
			sock = strings.TrimSpace(out)
		}
	}
	sock = canonicalPath(sock)
	scope := locationScope("tmux")
	if sock != "" {
		scope = "tmux:" + sock
	}
	return locationHistoryPath(scope) + ".restore.lock"
}

func restoreAgentTag(agent string) string {
	sum := sha256.Sum256([]byte(agent))
	return hex.EncodeToString(sum[:6])
}

func RestoreWrapperMarker(agent string) string {
	return restoreWrapperMarker(agent)
}

func restoreWrapperMarker(agent string) string {
	return "ax-restore-" + restoreAgentTag(agent) + "-"
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isValidTmuxID(s string, prefix byte) bool {
	return len(s) >= 2 && s[0] == prefix && isDigits(s[1:])
}

func isValidTmuxInstance(s string) bool {
	pid, start, ok := strings.Cut(s, ":")
	return ok && isDigits(pid) && isDigits(start)
}

func tmuxQuoteArg(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\', '"', '$':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	b.WriteByte('"')
	return b.String()
}

func appendPaneTagCommands(b *strings.Builder, target string, a AgentPlacement, endpoint string) {
	if a.Agent != "" && !strings.ContainsAny(a.Agent, "\x00\r\n") {
		b.WriteString(" ; set-option -p -t ")
		b.WriteString(target)
		b.WriteString(" @ax_session ")
		b.WriteString(tmuxQuoteArg(a.Agent))
		if endpoint != "" {
			b.WriteString(" ; set-option -p -t ")
			b.WriteString(target)
			b.WriteString(" @ax_endpoint ")
			b.WriteString(tmuxQuoteArg(endpoint))
		} else {
			b.WriteString(" ; set-option -pu -t ")
			b.WriteString(target)
			b.WriteString(" @ax_endpoint")
		}
	}
	if a.Title != "" && !strings.ContainsAny(a.Title, "\x00\r\n") {
		b.WriteString(" ; select-pane -t ")
		b.WriteString(target)
		b.WriteString(" -T ")
		b.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Title)))
	}
}

func spillRestoreScript(agent, dir, cmd string) (string, func(), error) {
	prefix := "ax-restore-"
	if agent != "" {
		prefix = restoreWrapperMarker(agent)
	}
	f, err := os.CreateTemp("", prefix+"*.sh")
	if err != nil {
		return "", func() {}, fmt.Errorf("tmux restore pane: create script: %w", err)
	}
	if err := f.Chmod(0o700); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: chmod script: %w", err)
	}
	var body strings.Builder
	body.WriteString("rm -f \"$0\"\n")
	if dir != "" {
		body.WriteString("cd ")
		body.WriteString(shell.QuotePosix(dir))
		body.WriteString(" || exit 1\n")
	}
	body.WriteString(cmd)
	body.WriteByte('\n')
	if _, err := f.WriteString(body.String()); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: write script: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", func() {}, fmt.Errorf("tmux restore pane: close script: %w", err)
	}
	name := f.Name()
	return name, func() { _ = os.Remove(name) }, nil
}

func buildAtomicRestoreCond(dst Location, expectedPID int) (string, error) {
	if !isValidTmuxID(dst.SessionID, '$') || !isValidTmuxID(dst.WindowID, '@') {
		return "", errors.New("invalid tmux Target IDs for in-place pane restore")
	}
	cond := fmt.Sprintf("#{&&:#{==:#{session_id},%s},#{&&:#{==:#{window_id},%s},#{==:#{pane_dead},1}}}", dst.SessionID, dst.WindowID)
	rawInst := dst.Instance
	if _, raw, ok := unwrapComposite(rawInst); ok {
		rawInst = raw
	}
	if rawInst != "" {
		if !isValidTmuxInstance(rawInst) {
			return "", errors.New("invalid tmux Instance ID for in-place pane restore")
		}
		cond = fmt.Sprintf("#{&&:#{==:#{pid}:#{start_time},%s},%s}", rawInst, cond)
	}
	if expectedPID > 0 {
		cond = fmt.Sprintf("#{&&:#{==:#{pane_pid},%d},%s}", expectedPID, cond)
	}
	return cond, nil
}

func buildAtomicSplitCond(dst Location) (string, error) {
	if !isValidTmuxID(dst.SessionID, '$') || !isValidTmuxID(dst.WindowID, '@') {
		return "", errors.New("invalid tmux Target IDs for live Target split")
	}
	rawInst := dst.Instance
	if _, raw, ok := unwrapComposite(rawInst); ok {
		rawInst = raw
	}
	if !isValidTmuxInstance(rawInst) {
		return "", errors.New("missing or invalid tmux Instance ID for live Target split")
	}
	return fmt.Sprintf("#{&&:#{==:#{pid}:#{start_time},%s},#{&&:#{==:#{session_id},%s},#{==:#{window_id},%s}}}", rawInst, dst.SessionID, dst.WindowID), nil
}

func IsRestoreWrapperPane(p Pane, agent string) bool {
	return isRestoreWrapperPane(p, agent)
}

func isRestoreWrapperPane(p Pane, agent string) bool {
	return isRestoreWrapperPaneForEndpoint(p, agent, "")
}

func isRestoreWrapperPaneForEndpoint(p Pane, agent, wantEndpoint string) bool {
	if agent == "" || p.Tag != agent {
		return false
	}
	if p.SessionID != "" && p.SessionID != agent {
		return false
	}
	if wantEndpoint != "" && p.Endpoint != "" && p.Endpoint != wantEndpoint {
		return false
	}
	if isSpillRestoreScriptStart(p.Start, agent) && !isInteractiveShell(p.Cmd) {
		names := loadHarnessNamesForSend()
		base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(p.Cmd))), ".exe")
		if p.Agent == "grok" || live.IsGrokBinary(base) || strings.HasPrefix(base, "grok-") || p.Agent == "agy" || base == "agy" {
			return true
		}
		if p.Agent != "" || p.Harness(names) != "" || isOpenCodePane(p, names) || interpreter(base) || semverBinaryName(base) {
			return false
		}
		return true
	}
	switch strings.ToLower(strings.TrimSpace(p.Cmd)) {
	case "sh", "rm", "tmux":
	default:
		return false
	}
	return strings.Contains(p.Start, restoreWrapperMarker(agent))
}

func isStartingRestoreWrapper(p Pane, agent string) bool {
	if agent == "" {
		return false
	}
	if isRestoreWrapperPane(p, agent) {
		return true
	}
	if p.Tag != "" && p.Tag != agent {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(p.Cmd)) {
	case "sh", "rm", "tmux":
		return strings.Contains(p.Start, restoreWrapperMarker(agent))
	}
	return false
}

func liveSessionPane(inv Inventory, agent string) (Pane, bool) {
	return liveSessionPaneForEndpoint(inv, agent, "")
}

func liveSessionPaneForEndpoint(inv Inventory, agent, wantEndpoint string) (Pane, bool) {
	return liveSessionPaneForEndpointMode(inv, agent, wantEndpoint, false, config.Config{})
}

func liveSessionPaneForEndpointMode(inv Inventory, agent, wantEndpoint string, endpointChanged bool, cfg config.Config) (Pane, bool) {
	return liveSessionPaneForEndpointHosts(inv, agent, wantEndpoint, endpointChanged, hostreg.Merge(cfg.Hosts))
}

func liveSessionPaneForEndpointHosts(inv Inventory, agent, wantEndpoint string, endpointChanged bool, hosts []config.Host) (Pane, bool) {
	if agent == "" {
		return Pane{}, false
	}
	matchesEP := func(p Pane) bool {
		if wantEndpoint == "" || !strings.Contains(agent, "/") {
			return true
		}
		if p.Endpoint == "" {
			return !endpointChanged
		}
		if p.Endpoint == wantEndpoint {
			return true
		}
		return !endpointChanged && sessionEndpointMatchesHosts(hosts, agent, p.Endpoint, p.Cwd)
	}
	if p, ok := inv.LiveSessions[agent]; ok && matchesEP(p) {
		return p, true
	}
	for _, p := range inv.Panes {
		if (p.SessionID == agent && matchesEP(p)) || isRestoreWrapperPaneForEndpoint(p, agent, wantEndpoint) {
			return p, true
		}
	}
	return Pane{}, false
}

func inventoryHasLiveSession(inv Inventory, agent string) bool {
	_, ok := liveSessionPane(inv, agent)
	return ok
}

func (t tmux) sessionAlreadyLive(sock, agent, harness, wantEndpoint, dir string, cfg config.Config) (bool, error) {
	if agent == "" {
		return false, nil
	}
	hosts := hostreg.Merge(cfg.Hosts)
	inv, err := t.inventoryWithConfigAndHosts(sock, cfg, hosts)
	if err != nil {
		return false, err
	}
	endpointChanged := wantEndpoint != "" && strings.Contains(agent, "/") && !sessionEndpointMatchesHosts(hosts, agent, wantEndpoint, dir)
	if _, ok := liveSessionPaneForEndpointHosts(inv, agent, wantEndpoint, endpointChanged, hosts); ok {
		return true, nil
	}
	if endpointChanged {
		for _, p := range inv.Panes {
			if p.Tag == agent && p.Endpoint == wantEndpoint && !p.Shell() {
				return false, fmt.Errorf("could not verify live foreground transport for %q", agent)
			}
		}
	} else {
		if inv.unverifiedTags[agent] {
			return false, fmt.Errorf("could not verify live foreground transport for %q", agent)
		}
		if strings.Contains(agent, "/") {
			for _, p := range inv.Panes {
				if p.Tag == agent && sessionEndpointIsLegacyRelativeHosts(hosts, agent, p.Endpoint) && isRestoreWrapperPaneForEndpoint(p, agent, "") {
					return false, fmt.Errorf("could not verify live foreground transport for %q", agent)
				}
			}
		}
	}
	if inv.unverifiedPi && !strings.Contains(agent, "/") && (harness == "" || isPiHarnessName(harness, nil)) {
		return false, fmt.Errorf("could not verify live Pi session for %q", agent)
	}
	return false, nil
}

func RestoreSplitWithAgentPlacer(backend Multiplexer, dst Location, req AgentPlacement) error {
	if _, ok := backend.(*externalMux); ok {
		return errors.New("multiplexer does not support splitting live Targets for restore")
	}
	if sr, ok := backend.(SplitRestorer); ok {
		return sr.RestoreSplit(dst, req)
	}
	placer, ok := backend.(AgentPlacer)
	if !ok {
		return errors.New("multiplexer does not support splitting live Targets for restore")
	}
	lockKey := "default"
	if req.Agent != "" {
		lockKey = restoreAgentTag(req.Agent)
	}
	lockPath := filepath.Join(axdir.State("locks"), "restore-split-"+lockKey+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	return axdir.WithLock(lockPath, func() error {
		if checker, ok := backend.(interface {
			hasLiveSessionForRestore(string, string, string, string) (bool, error)
		}); ok {
			liveNow, err := checker.hasLiveSessionForRestore(req.Agent, req.Harness, req.Endpoint, req.Dir)
			if err != nil {
				return err
			}
			if liveNow {
				return ErrAlreadyLive
			}
		}
		if insp, ok := backend.(Inspector); ok {
			inv, err := insp.Inventory()
			if err != nil {
				return err
			}
			if _, hasStrictChecker := backend.(interface {
				hasLiveSessionForRestore(string, string, string, string) (bool, error)
			}); !hasStrictChecker {
				if _, ok := liveSessionPaneForEndpoint(inv, req.Agent, req.Endpoint); ok {
					return ErrAlreadyLive
				}
				if inv.unverifiedTags[req.Agent] {
					return fmt.Errorf("could not verify live foreground transport for %q", req.Agent)
				}
				if inv.unverifiedPi && !strings.Contains(req.Agent, "/") && (req.Harness == "" || isPiHarnessName(req.Harness, nil)) {
					return fmt.Errorf("could not verify live Pi session for %q", req.Agent)
				}
			}
			if _, exists := inv.Windows[dst.Key()]; !exists {
				return errors.New("confirmed target no longer exists")
			}
		}
		req.NoRelocate = true
		_, err := placer.PlaceAgent(dst, req)
		return err
	})
}

func (t tmux) RestorePane(dst Location, paneID string, expectedPID int, a AgentPlacement) error {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || !isValidTmuxID(rawPane, '%') || strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux pane restore request")
	}
	cond, err := buildAtomicRestoreCond(dst, expectedPID)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if a.Dir == "" && a.Endpoint == "" && remoteEndpointUsesRelativePaths(cfg, a.Agent) {
		wd, wdErr := os.Getwd()
		if wdErr != nil || wd == "" {
			return fmt.Errorf("resolve working directory for remote restore %q: %w", a.Agent, wdErr)
		}
		a.Dir = wd
	}
	endpoint := cmp.Or(a.Endpoint, remoteEndpointTagForSessionInDir(cfg, a.Agent, a.Dir))
	a.Endpoint = endpoint
	command, err := tmuxWindowCommandWithEndpoint(a.Command, a.Agent, endpoint, cfg)
	if err != nil {
		return err
	}
	scriptPath, cleanup, err := spillRestoreScript(a.Agent, a.Dir, command)
	if err != nil {
		return err
	}
	qualifiedPane := dst.SessionID + ":" + dst.WindowID + "." + rawPane
	var respawn strings.Builder
	respawn.WriteString("respawn-pane -t ")
	respawn.WriteString(qualifiedPane)
	if a.Dir != "" && !strings.ContainsAny(a.Dir, "\x00\r\n") {
		respawn.WriteString(" -c ")
		respawn.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Dir)))
	}
	respawn.WriteString(" /bin/sh ")
	respawn.WriteString(tmuxQuoteArg(scriptPath))
	appendPaneTagCommands(&respawn, qualifiedPane, a, endpoint)

	sock := a.Socket
	lockPath := resolvedTmuxRestoreLockPath(sock)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		cleanup()
		return err
	}
	alreadyLive := false
	if err := axdir.WithLock(lockPath, func() error {
		invCfg, cfgErr := config.Load()
		if cfgErr != nil {
			return cfgErr
		}
		liveNow, err := t.sessionAlreadyLive(sock, a.Agent, a.Harness, endpoint, a.Dir, invCfg)
		if err != nil {
			return err
		}
		if liveNow {
			alreadyLive = true
			return nil
		}
		out, err := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", qualifiedPane, cond, respawn.String(), "display-message -p AX_RESTORE_REJECTED")...)
		if err != nil {
			return err
		}
		if strings.TrimSpace(out) == "AX_RESTORE_REJECTED" {
			return errors.New("target pane moved or is still active; refusing to overwrite")
		}
		_, err = rememberPlacedPaneWithPlacement(dst, rawPane, a)
		return err
	}); err != nil {
		cleanup()
		return err
	}
	if alreadyLive {
		cleanup()
		return ErrAlreadyLive
	}
	return nil
}

func (t tmux) RestoreSplit(dst Location, a AgentPlacement) error {
	if strings.TrimSpace(a.Command) == "" {
		return errors.New("invalid tmux split restore request")
	}
	cond, err := buildAtomicSplitCond(dst)
	if err != nil {
		return err
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if a.Dir == "" && a.Endpoint == "" && remoteEndpointUsesRelativePaths(cfg, a.Agent) {
		wd, wdErr := os.Getwd()
		if wdErr != nil || wd == "" {
			return fmt.Errorf("resolve working directory for remote split restore %q: %w", a.Agent, wdErr)
		}
		a.Dir = wd
	}
	endpoint := cmp.Or(a.Endpoint, remoteEndpointTagForSessionInDir(cfg, a.Agent, a.Dir))
	a.Endpoint = endpoint
	command, err := tmuxWindowCommandWithEndpoint(a.Command, a.Agent, endpoint, cfg)
	if err != nil {
		return err
	}
	scriptPath, cleanup, err := spillRestoreScript(a.Agent, a.Dir, command)
	if err != nil {
		return err
	}
	target := dst.SessionID + ":" + dst.WindowID
	var split strings.Builder
	split.WriteString("split-window -d -t ")
	split.WriteString(target)
	if a.Dir != "" && !strings.ContainsAny(a.Dir, "\x00\r\n") {
		split.WriteString(" -c ")
		split.WriteString(tmuxQuoteArg(tmuxLiteralName(a.Dir)))
	}
	split.WriteString(" -P -F '#{pane_id}' /bin/sh ")
	split.WriteString(tmuxQuoteArg(scriptPath))

	sock := a.Socket
	lockPath := resolvedTmuxRestoreLockPath(sock)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		cleanup()
		return err
	}
	alreadyLive := false
	if err := axdir.WithLock(lockPath, func() error {
		invCfg, cfgErr := config.Load()
		if cfgErr != nil {
			return cfgErr
		}
		liveNow, err := t.sessionAlreadyLive(sock, a.Agent, a.Harness, endpoint, a.Dir, invCfg)
		if err != nil {
			return err
		}
		if liveNow {
			alreadyLive = true
			return nil
		}
		out, err := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", target, cond, split.String(), "display-message -p AX_RESTORE_REJECTED")...)
		if err != nil {
			return err
		}
		pane := strings.TrimSpace(out)
		if pane == "AX_RESTORE_REJECTED" || !isValidTmuxID(pane, '%') {
			return errors.New("confirmed tmux target changed or no longer exists")
		}
		qualifiedPane := target + "." + pane
		var tagCmd strings.Builder
		appendPaneTagCommands(&tagCmd, qualifiedPane, a, endpoint)
		if cmds := strings.TrimPrefix(tagCmd.String(), " ; "); cmds != "" {
			tagOut, tagErr := tmuxOutput(tmuxWithSocket(sock, "if-shell", "-F", "-t", qualifiedPane, cond, cmds, "display-message -p AX_RESTORE_REJECTED")...)
			if tagErr != nil {
				return tagErr
			}
			if strings.TrimSpace(tagOut) == "AX_RESTORE_REJECTED" {
				return errors.New("confirmed tmux target changed before tagging restored pane")
			}
		}
		_, err = rememberPlacedPaneWithPlacement(dst, pane, a)
		return err
	}); err != nil {
		cleanup()
		return err
	}
	if alreadyLive {
		cleanup()
		return ErrAlreadyLive
	}
	return nil
}
