package mux

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/shell"
)

const zellijCmdTimeout = 5 * time.Second

type zellijHelpKey struct {
	bin   string
	size  int64
	mtime int64
	old   string
}

var (
	zellijHelpMu     sync.Mutex
	zellijHelpCached zellijHelpKey
	zellijHelpResult bool
)

func checkZellijNewPaneSupport() error {
	bin, err := exec.LookPath("zellij")
	if err != nil {
		return err
	}
	key := zellijHelpKey{bin: bin, old: os.Getenv("AX_ZELLIJ_OLD")}
	if fi, err := os.Stat(bin); err == nil {
		key.size, key.mtime = fi.Size(), fi.ModTime().UnixNano()
	}
	zellijHelpMu.Lock()
	if zellijHelpResult && zellijHelpCached == key {
		zellijHelpMu.Unlock()
		return nil
	}
	zellijHelpMu.Unlock()
	help, err := zellijOutput("", "action", "new-pane", "--help")
	if err != nil {
		return err
	}
	if !strings.Contains(help, "--pane-id") || !strings.Contains(help, "--no-focus") {
		return fmt.Errorf("opening sessions requires Zellij 0.46 or newer for exact pane targeting and background tabs")
	}
	zellijHelpMu.Lock()
	zellijHelpCached, zellijHelpResult = key, true
	zellijHelpMu.Unlock()
	return nil
}

type zellij struct{}

type zellijPane struct {
	ID         int    `json:"id"`
	TabID      int    `json:"tab_id"`
	TabName    string `json:"tab_name"`
	Title      string `json:"title"`
	Command    string `json:"pane_command"`
	Start      string `json:"terminal_command"`
	Cwd        string `json:"pane_cwd"`
	Plugin     bool   `json:"is_plugin"`
	Exited     bool   `json:"exited"`
	Held       bool   `json:"is_held"`
	Suppressed bool   `json:"is_suppressed"`
	Focused    bool   `json:"is_focused"`
}

func (zellij) Active() bool     { return os.Getenv("ZELLIJ") != "" }
func (zellij) HasWindows() bool { return true }

func zellijNameFlag(name string) []string {
	if strings.HasPrefix(name, "-") {
		return []string{"--name=" + name}
	}
	return []string{"--name", name}
}

func zellijOutput(session string, args ...string) (string, error) {
	out, err := zellijText(session, args...)
	return strings.TrimSpace(out), err
}

func zellijText(session string, args ...string) (string, error) {
	if session != "" {
		args = append([]string{"--session", session}, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), zellijCmdTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "zellij", args...).Output()
	if err != nil {
		var failure *exec.ExitError
		if errors.As(err, &failure) {
			return "", fmt.Errorf("zellij: %w: %s", err, strings.TrimSpace(string(failure.Stderr)))
		}
		return "", err
	}
	return string(out), nil
}

func zellijPanes(session string) ([]zellijPane, error) {
	out, err := zellijOutput(session, "action", "list-panes", "--json", "--all")
	if err != nil {
		return nil, err
	}
	var panes []zellijPane
	if err := json.Unmarshal([]byte(out), &panes); err != nil {
		return nil, fmt.Errorf("zellij pane inventory: %w", err)
	}
	return panes, nil
}

func zellijSessions() ([]string, error) {
	out, err := zellijOutput("", "list-sessions", "--no-formatting")
	if err != nil {
		return nil, err
	}
	var sessions []string
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		i := strings.LastIndex(line, " [Created ")
		if i <= 0 {
			return nil, fmt.Errorf("unrecognized zellij session inventory")
		}
		if !strings.Contains(line[i:], "EXITED") {
			sessions = append(sessions, line[:i])
		}
	}
	return sessions, nil
}

var _ EndpointOpener = zellij{}

func (z zellij) Open(dir, title, command, sessionID, target string, focus bool) error {
	return z.OpenWithEndpoint(dir, title, command, sessionID, target, "", focus)
}

func (z zellij) OpenWithEndpoint(dir, title, command, sessionID, target, endpoint string, focus bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return z.openWithConfig(cfg, dir, prefixedName(title, cfg.MuxPrefix, "ax:"), command, sessionID, prefixedName(target, cfg.MuxPrefix, "ax:"), endpoint, true, focus)
}

func (z zellij) LaunchInParent(parent Location, a AgentPlacement) error {
	if parent.Instance != "" {
		return fmt.Errorf("location belongs to another multiplexer instance %q", parent.Instance)
	}
	if parent.SessionID == "" && parent.Session != "" && a.ExactTitle && parent.WindowID == "" {
		return z.withOpenLock(a.Agent, func() error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if err := z.checkRemoteOpenAllowed(cfg, a.Dir, a.Agent, a.Endpoint, true); err != nil {
				if errors.Is(err, errZellijAlreadyFocused) {
					return nil
				}
				return err
			}
			return z.launchNewPath(parent.Session, a, true)
		})
	}
	if parent.SessionID == "" || parent.SessionID != parent.Session || parent.WindowID != "" {
		return errors.New("invalid Zellij session destination")
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	// Use the selected native ID verbatim: no project prefix, recreation, or
	// fallback to the caller's session if the selected parent disappeared.
	title := a.Title
	if !a.ExactTitle {
		title = prefixedName(title, cfg.MuxPrefix, "ax:")
	}
	return z.openWithConfig(cfg, a.Dir, title, a.Command, a.Agent, parent.SessionID, a.Endpoint, false, true)
}

func (z zellij) open(dir, title, command, sessionID, owner string, allowCreateOwner, focus bool) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	return z.openWithConfig(cfg, dir, title, command, sessionID, owner, "", allowCreateOwner, focus)
}

var errZellijAlreadyFocused = errors.New("zellij session already focused")

func (zellij) withOpenLock(sessionID string, fn func() error) error {
	if sessionID == "" || !strings.Contains(sessionID, "/") {
		return fn()
	}
	lockPath := filepath.Join(axdir.State("locks"), "zellij-open-"+restoreAgentTag(sessionID)+".lock")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return err
	}
	return axdir.WithLock(lockPath, fn)
}

func (z zellij) checkRemoteOpenAllowed(cfg config.Config, dir, sessionID, endpoint string, focus bool) error {
	if sessionID == "" || !strings.Contains(sessionID, "/") {
		return nil
	}
	hosts := hostreg.Merge(cfg.Hosts)
	if endpoint != "" {
		if !sessionEndpointMatchesHosts(hosts, sessionID, endpoint, dir) {
			return fmt.Errorf("remote host endpoint for %q changed before launch", sessionID)
		}
	}
	inv, err := z.inventoryWithConfigAndHosts(cfg, hosts)
	if err != nil {
		return err
	}
	if inv.HasUnverifiedTag(sessionID) {
		return fmt.Errorf("could not verify live foreground transport for %q", sessionID)
	}
	if p, ok := SessionPane(inv.Panes, sessionID); ok {
		if focus {
			if err := z.Focus(p.Target()); err != nil {
				return err
			}
		}
		return errZellijAlreadyFocused
	}
	return nil
}

func (z zellij) openWithConfig(cfg config.Config, dir, title, command, sessionID, owner, endpoint string, allowCreateOwner, focus bool) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("refusing to open empty zellij command for session %s", sessionID)
	}
	if err := checkZellijNewPaneSupport(); err != nil {
		return err
	}
	return z.withOpenLock(sessionID, func() error {
		if sessionID != "" && strings.Contains(sessionID, "/") {
			freshCfg, err := config.Load()
			if err != nil {
				return err
			}
			cfg = freshCfg
			if err := z.checkRemoteOpenAllowed(cfg, dir, sessionID, endpoint, focus); err != nil {
				if errors.Is(err, errZellijAlreadyFocused) {
					return nil
				}
				return err
			}
		}
		current := os.Getenv("ZELLIJ_SESSION_NAME")
		if current == "" {
			return fmt.Errorf("run inside Zellij to open a session")
		}
		a := AgentPlacement{Title: title, Dir: dir, Command: command, Agent: sessionID, Endpoint: endpoint}
		if owner == "" {
			owner = current
		} else {
			names, err := zellijSessions()
			if err != nil {
				return err
			}
			if !slices.Contains(names, owner) {
				if !allowCreateOwner {
					return fmt.Errorf("Zellij session %q no longer exists", owner)
				}
				return z.launchNewPath(owner, a, focus)
			}
		}
		args := append([]string{"action", "new-tab", "--no-focus"}, zellijNameFlag(title)...)
		if dir != "" {
			args = append(args, "--cwd", dir)
		}
		out, err := zellijOutput(owner, args...)
		if err != nil {
			return err
		}
		tab, err := strconv.Atoi(out)
		if err != nil || tab < 0 {
			return fmt.Errorf("zellij returned invalid tab ID %q", out)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			panes, err := zellijPanes(owner)
			if err != nil {
				return rollbackZellijTab(owner, tab, err)
			}
			var anchor *zellijPane
			for i := range panes {
				p := &panes[i]
				if p.TabID == tab && !p.Plugin && !p.Exited && !p.Suppressed && (anchor == nil || p.Focused) {
					anchor = p
				}
			}
			if anchor != nil {
				if focus {
					if err := z.Focus(owner + "/terminal_" + strconv.Itoa(anchor.ID)); err != nil {
						return rollbackZellijTab(owner, tab, err)
					}
				}
				return launchZellijPane(owner, *anchor, a, cfg)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("Zellij did not confirm a terminal in session %q, tab %d. Check the tab before retrying", owner, tab)
			}
			time.Sleep(25 * time.Millisecond)
		}
	})
}

func rollbackZellijTab(owner string, tab int, cause error) error {
	_, err := zellijOutput(owner, "action", "close-tab-by-id", strconv.Itoa(tab))
	return errors.Join(cause, err)
}

func launchZellijPane(owner string, anchor zellijPane, a AgentPlacement, cfg config.Config) error {
	args := []string{"action", "new-pane", "--in-place", "--pane-id", strconv.Itoa(anchor.ID), "--no-focus", "--close-on-exit"}
	if cfg.MuxCloseOnExit {
		args = []string{"action", "new-pane", "--tab-id", strconv.Itoa(anchor.TabID), "--no-focus", "--close-on-exit"}
	}
	if a.Agent != "" {
		args = append(args, "--name", "ax-session:"+a.Agent)
	}
	if a.Dir != "" {
		args = append(args, "--cwd", a.Dir)
	}
	runner, argv := shell.ExecReplaceArgs(a.Command)
	args = append(args, "--", runner)
	args = append(args, argv[1:]...)
	pane, err := zellijOutput(owner, args...)
	if err == nil {
		_, _, err = splitZellijTarget(owner + "/" + pane)
	}
	if err != nil {
		return fmt.Errorf("Zellij launch unconfirmed in %q, tab %d. Check the tab before retrying: %w", owner, anchor.TabID, err)
	}
	if cfg.MuxCloseOnExit {
		if _, err := zellijOutput(owner, "action", "close-pane", "--pane-id", strconv.Itoa(anchor.ID)); err != nil {
			return fmt.Errorf("Zellij started %s in %q, tab %d but could not close the initial pane: %w", pane, owner, anchor.TabID, err)
		}
	}
	rememberPane("zellij", owner, pane, a.Agent)
	return nil
}

func (z zellij) Panes() []Pane {
	inv, _ := z.Inventory()
	return inv.Panes
}

func (z zellij) Inventory() (Inventory, error) {
	cfg, err := config.Load()
	if err != nil {
		return Inventory{Scope: locationScope("zellij"), Windows: map[string]LocationRecord{}}, err
	}
	return z.inventoryWithConfigAndHosts(cfg, hostreg.Merge(cfg.Hosts))
}

func (zellij) inventoryWithConfigAndHosts(cfg config.Config, hosts []config.Host) (Inventory, error) {
	inv := Inventory{Scope: locationScope("zellij"), Windows: map[string]LocationRecord{}}
	names, err := zellijSessions()
	if err != nil {
		axlog.Printf("zellij sessions: %v", err)
		return inv, err
	}
	harnesses := cfg.HarnessNames()
	var panes []Pane
	var firstErr error
	for _, name := range names {
		rows, err := zellijPanes(name)
		if err != nil {
			axlog.Printf("zellij panes: %v", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, p := range rows {
			loc := zellijLocation(name, p)
			inv.add(loc, "")
			if p.Plugin || p.Exited || p.Held || p.Suppressed {
				continue
			}
			command := p.Command
			if args, err := shell.SplitPosix(command); err == nil && len(args) > 0 {
				command = filepath.Base(args[0])
			}
			start := p.Start
			if start == "" {
				start = p.Command
			}
			tag := ""
			if strings.HasPrefix(p.Title, "ax-session:") {
				tag = strings.TrimPrefix(p.Title, "ax-session:")
			}
			id := name + "/terminal_" + strconv.Itoa(p.ID)
			if name == os.Getenv("ZELLIJ_SESSION_NAME") && strconv.Itoa(p.ID) == strings.TrimPrefix(os.Getenv("ZELLIJ_PANE_ID"), "terminal_") {
				inv.Origin, inv.OriginPane = loc, id
			}
			pane := Pane{Location: loc, ID: id,
				Window: name + "/" + strconv.Itoa(p.TabID), Locator: fmt.Sprintf("%s:%s.%d", name, p.TabName, p.ID),
				Tag: tag, Cmd: command, Start: start, Cwd: p.Cwd}
			if strings.Contains(tag, "/") {
				if matched, unv, matchedBin := zellijPaneMatchesRemoteTransportStatus(pane, p.Command, p.Start, tag, hosts); matched {
					pane.SessionID = tag
					if matchedBin != "" && (pane.Cmd == "" || strings.EqualFold(pane.Cmd, "sh")) {
						pane.Cmd = matchedBin
					}
				} else if unv {
					if inv.unverifiedTags == nil {
						inv.unverifiedTags = map[string]bool{}
					}
					inv.unverifiedTags[tag] = true
					pane.markUnverified(tag)
				}
			}
			panes = append(panes, pane)
		}
	}
	inv.Finalize(panes, harnesses, cfg.Harnesses)
	inv.Complete = firstErr == nil
	return inv, firstErr
}

func cutShellSpace(s string) (string, string, bool) {
	s = strings.TrimSpace(s)
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' {
			return s[:i], strings.TrimSpace(s[i+1:]), true
		}
	}
	return s, "", false
}

func zellijDashCScript(raw string) (string, bool) {
	first, rest, ok := cutShellSpace(raw)
	if !ok {
		return "", false
	}
	if strings.TrimSuffix(strings.ToLower(filepath.Base(first)), ".exe") != "sh" {
		return "", false
	}
	flag, script, ok := cutShellSpace(rest)
	if !ok || flag != "-c" || script == "" {
		return "", false
	}
	return script, true
}

func unwrapHoldLaunchFailureScript(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	inner, ok := strings.CutPrefix(trimmed, "(\n(\n")
	if !ok {
		return "", false
	}
	cmd, tail, ok := strings.Cut(inner, "\n)\nax_status=$?\n")
	if !ok || strings.TrimSpace(cmd) == "" {
		return "", false
	}
	if !strings.Contains(tail, `if [ "$ax_status" -ne 0 ]; then`) || !strings.HasSuffix(strings.TrimSpace(tail), "exit \"$ax_status\"\n)") {
		return "", false
	}
	return strings.TrimSpace(cmd), true
}

func zellijCommandCandidates(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var cands []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(cands, s) {
			cands = append(cands, s)
		}
	}
	add(trimmed)
	if unwrapped, ok := unwrapHoldLaunchFailureScript(trimmed); ok {
		add(unwrapped)
	}
	if script, ok := zellijDashCScript(trimmed); ok {
		add(script)
		if unwrapped, ok := unwrapHoldLaunchFailureScript(script); ok {
			add(unwrapped)
		}
	}
	return cands
}

func zellijTextMatchesTransport(raw string, fields, expanded, execFields []string, usedEnv bool, h config.Host, remoteID, relWD string, allowRel bool) (bool, bool) {
	sawUnv := false
	for _, cand := range zellijCommandCandidates(raw) {
		if usedEnv {
			if startMatchesFullTransportInDir(cand, expanded, h, remoteID, relWD, allowRel) {
				return true, false
			}
			if startMatchesFullTransportInDir(cand, fields, h, remoteID, relWD, true) {
				sawUnv = true
			}
			continue
		}
		if startMatchesFullTransportInDir(cand, fields, h, remoteID, relWD, allowRel) {
			return true, false
		}
		if !hasEnvWrapper(fields) && startMatchesFullTransportInDir(cand, execFields, h, remoteID, relWD, allowRel) {
			return true, false
		}
	}
	return false, sawUnv
}

func zellijTextMatchesExecTransport(raw string, execFields []string, h config.Host, remoteID, relWD, argv0 string, allowRel bool) bool {
	for _, cand := range zellijCommandCandidates(raw) {
		if startMatchesFullTransportWithArgv0(cand, execFields, h, remoteID, relWD, argv0, allowRel) {
			return true
		}
	}
	return false
}

func zellijPaneMatchesRemoteTransportStatus(pane Pane, rawCmd, rawStart, agent string, hosts []config.Host) (bool, bool, string) {
	hostName, remoteID, isRem := strings.Cut(agent, "/")
	if !isRem || hostName == "" || remoteID == "" {
		return false, false, ""
	}
	rawCmd = strings.TrimSpace(rawCmd)
	rawStart = strings.TrimSpace(rawStart)
	var cmdArgs []string
	if rawCmd != "" {
		// Zellij reports sh command text, not a native Windows command line.
		if parsed, err := shell.SplitPosix(rawCmd); err == nil && len(parsed) > 0 {
			cmdArgs = parsed
		} else {
			cmdArgs = strings.Fields(rawCmd)
		}
	}
	for _, h := range hosts {
		if h.Name != hostName {
			continue
		}
		fields, _, err := h.TransportFields(true)
		if err != nil || len(fields) == 0 {
			return false, false, ""
		}
		expanded, usedEnv, splitOK := expandEnvSplitStringWithMeta(fields)
		if !splitOK {
			if rawCmd == "" && rawStart == "" {
				return false, false, ""
			}
			if len(cmdArgs) > 0 {
				gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(cmdArgs[0])), ".exe")
				if gotBin == "sh" {
					src := rawStart
					if len(cmdArgs) > 1 {
						src = rawCmd
					}
					if _, isDashC := zellijDashCScript(src); !isDashC {
						return false, false, ""
					}
				} else if isInteractiveShell(gotBin) {
					return false, false, ""
				}
			}
			return false, true, ""
		}
		execFields := unwrapEnvFieldsExpanded(expanded)
		if len(execFields) == 0 {
			return false, false, ""
		}
		argv0 := envArgv0Override(fields)
		wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(execFields[0])), ".exe")
		cmdMatchesHead := func(tok string) bool {
			gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(tok))), ".exe")
			return gotBin == wantBin ||
				(argv0 != "" && gotBin == strings.TrimSuffix(strings.ToLower(filepath.Base(argv0)), ".exe")) ||
				(hasEnvWrapper(fields) && isEnvBinaryName(gotBin))
		}
		verifyRaw := ""
		needEnvStartAlso := false
		switch {
		case len(cmdArgs) == 0:
			if rawStart == "" {
				return false, false, ""
			}
			verifyRaw = rawStart
		case len(cmdArgs) == 1:
			gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(cmdArgs[0])), ".exe")
			if gotBin == "sh" {
				if _, isDashC := zellijDashCScript(rawStart); !isDashC {
					return false, false, ""
				}
				verifyRaw = rawStart
			} else if isInteractiveShell(gotBin) {
				return false, false, ""
			} else {
				if !cmdMatchesHead(cmdArgs[0]) {
					return false, false, ""
				}
				if rawStart == "" {
					return false, true, ""
				}
				verifyRaw = rawStart
			}
		default:
			gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(cmdArgs[0])), ".exe")
			if gotBin == "sh" {
				if _, isDashC := zellijDashCScript(rawCmd); !isDashC {
					return false, false, ""
				}
				verifyRaw = rawCmd
			} else if isInteractiveShell(gotBin) {
				return false, false, ""
			} else {
				if !cmdMatchesHead(cmdArgs[0]) {
					return false, false, ""
				}
				verifyRaw = rawCmd
				if hasEnvWrapper(fields) && !isEnvBinaryName(gotBin) {
					needEnvStartAlso = true
				}
			}
		}
		relEnv := transportHasRelativeEnv(fields, execFields)
		relArg := transportHasRelativeArg(execFields)
		relWD := ""
		missingRelCwd := false
		if relEnv || relArg {
			wd, wdErr := os.Getwd()
			if wdErr != nil || wd == "" || pane.Cwd == "" {
				missingRelCwd = true
			} else {
				relWD = effectiveTransportWD(fields, execFields, wd)
				if relWD == "" || !sameCleanDir(pane.Cwd, relWD) {
					return false, false, ""
				}
			}
		}
		checkMatch := func(wd string, allowRel bool) (bool, bool) {
			if needEnvStartAlso {
				if !zellijTextMatchesExecTransport(verifyRaw, execFields, h, remoteID, wd, argv0, allowRel) {
					return false, false
				}
				if rawStart == "" {
					return false, true
				}
				return zellijTextMatchesTransport(rawStart, fields, expanded, execFields, usedEnv, h, remoteID, wd, allowRel)
			}
			return zellijTextMatchesTransport(verifyRaw, fields, expanded, execFields, usedEnv, h, remoteID, wd, allowRel)
		}
		if missingRelCwd {
			m, u := checkMatch("", true)
			if m || u {
				return false, true, ""
			}
			return false, false, ""
		}
		m, u := checkMatch(relWD, relEnv || relArg)
		if m {
			return true, false, wantBin
		}
		return false, u, ""
	}
	return false, false, ""
}

func splitZellijTarget(target string) (string, string, error) {
	i := strings.LastIndex(target, "/terminal_")
	if i <= 0 {
		return "", "", fmt.Errorf("invalid zellij pane target %q", target)
	}
	if n, err := strconv.Atoi(target[i+len("/terminal_"):]); err != nil || n < 0 {
		return "", "", fmt.Errorf("invalid zellij pane target %q", target)
	}
	return target[:i], target[i+1:], nil
}

func (zellij) Focus(target string) error {
	owner, pane, err := splitZellijTarget(target)
	if err != nil {
		return err
	}
	return focusZellijPane(owner, pane)
}

func focusZellijPane(owner, pane string) error {
	current := os.Getenv("ZELLIJ_SESSION_NAME")
	if current == "" {
		return fmt.Errorf("run inside Zellij to focus a pane")
	}
	if owner != current {
		_, err := zellijOutput(current, "action", "switch-session", "--pane-id", pane, "--", owner)
		return err
	}
	_, err := zellijOutput(owner, "action", "focus-pane-id", pane)
	return err
}

func zellijLocationPane(dst Location) (zellijPane, error) {
	if dst.Instance != "" {
		return zellijPane{}, fmt.Errorf("location belongs to another multiplexer instance %q", dst.Instance)
	}
	if os.Getenv("ZELLIJ_SESSION_NAME") == "" || dst.SessionID == "" || dst.WindowID == "" {
		return zellijPane{}, fmt.Errorf("missing Zellij session or tab")
	}
	panes, err := zellijPanes(dst.SessionID)
	if err != nil {
		return zellijPane{}, err
	}
	for _, p := range panes {
		if strconv.Itoa(p.TabID) == dst.WindowID && p.Focused && !p.Suppressed {
			return p, nil
		}
	}
	return zellijPane{}, fmt.Errorf("Zellij tab no longer has a focused pane")
}

func (zellij) FocusLocation(dst Location) (string, error) {
	p, err := zellijLocationPane(dst)
	if err != nil {
		return "", err
	}
	kind := "terminal_"
	if p.Plugin {
		kind = "plugin_"
	}
	id := kind + strconv.Itoa(p.ID)
	return dst.SessionID + "/" + id, focusZellijPane(dst.SessionID, id)
}

func (z zellij) StagePane(dst Location, command string) error {
	return z.splitPane(dst, command, false)
}

func (z zellij) NewPane(dst Location, command string) error {
	return z.splitPane(dst, command, true)
}

func (z zellij) splitPane(dst Location, command string, focus bool) error {
	p, err := zellijLocationPane(dst)
	if err != nil {
		return err
	}
	if p.Plugin || p.Cwd == "" {
		if panes, perr := zellijPanes(dst.SessionID); perr == nil {
			for _, candidate := range panes {
				if strconv.Itoa(candidate.TabID) == dst.WindowID && !candidate.Plugin && !candidate.Exited && !candidate.Suppressed && candidate.Cwd != "" {
					p = candidate
					break
				}
			}
		}
	}
	if p.Cwd == "" {
		return fmt.Errorf("Zellij did not report a working directory for the selected pane")
	}
	args := []string{"action", "new-pane", "--tab-id", dst.WindowID, "--no-focus", "--cwd", p.Cwd}
	if !focus {
		args = append(args, "--close-on-exit")
	}
	if command != "" {
		runner, argv := shell.ExecReplaceArgs(command)
		args = append(args, "--", runner)
		args = append(args, argv[1:]...)
	}
	pane, err := zellijOutput(dst.SessionID, args...)
	if err != nil {
		return err
	}
	if !focus {
		return nil
	}
	return z.Focus(dst.SessionID + "/" + pane)
}

func (z zellij) resolvePane(id string) (owner, pane string, err error) {
	p, ok := SessionPane(z.Panes(), id)
	if !ok {
		return "", "", fmt.Errorf("session %q not open in zellij", id)
	}
	if isInteractiveShell(p.Cmd) {
		return "", "", fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", id, p.Cmd)
	}
	return splitZellijTarget(p.Target())
}

func (z zellij) paneAction(id, action string, args ...string) (string, error) {
	owner, pane, err := z.resolvePane(id)
	if err != nil {
		return "", err
	}
	return zellijOutput(owner, append([]string{"action", action, "--pane-id", pane}, args...)...)
}

func (z zellij) resolvePaneChecked(id, expectedSessionID string, names map[string]bool, verify PaneVerifier) (owner, pane string, got Pane, err error) {
	inv, err := z.Inventory()
	if err != nil {
		return "", "", Pane{}, err
	}
	p, ok := SessionPane(inv.Panes, id)
	if !ok {
		return "", "", Pane{}, fmt.Errorf("session %q not open in zellij", cmp.Or(expectedSessionID, id))
	}
	if isInteractiveShell(p.Cmd) {
		return "", "", Pane{}, fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", cmp.Or(expectedSessionID, id), p.Cmd)
	}
	if isOpenCodePane(p, names) && p.PID <= 0 {
		return "", "", Pane{}, fmt.Errorf("session %q: opencode pane in zellij cannot verify active tab without PID", cmp.Or(expectedSessionID, id))
	}
	effectiveExpected := effectiveExpectedSessionID(p, id, expectedSessionID)
	if err := verifyPaneOwner(p, effectiveExpected, names, verify); err != nil {
		return "", "", Pane{}, err
	}
	owner, pane, err = splitZellijTarget(p.Target())
	return owner, pane, p, err
}

func (z zellij) Send(id, text string, enter bool) error {
	return z.SendChecked(id, "", text, enter, nil)
}

func (z zellij) SendVerified(target, expectedSessionID, text string, enter bool) error {
	return z.SendChecked(target, expectedSessionID, text, enter, nil)
}

func (z zellij) SendChecked(id, expectedSessionID, text string, enter bool, verify PaneVerifier) error {
	names := loadHarnessNamesForSend()
	owner, pane, orig, err := z.resolvePaneChecked(id, expectedSessionID, names, verify)
	if err != nil {
		return err
	}
	if text != "" {
		action := "write-chars"
		if strings.Contains(text, "\n") {
			action = "paste"
		}
		if _, err := zellijOutput(owner, "action", action, "--pane-id", pane, "--", text); err != nil {
			return err
		}
	}
	if enter {
		if text != "" {
			time.Sleep(submitDelay)
			curOwner, curPane, cur, err := z.resolvePaneChecked(id, expectedSessionID, names, verify)
			if err != nil {
				return err
			}
			if curOwner != owner || curPane != pane || cur.Cmd != orig.Cmd || (orig.PID > 0 && cur.PID != orig.PID) {
				return fmt.Errorf("session %q: zellij pane changed before input delivery", cmp.Or(expectedSessionID, id))
			}
		}
		_, err := zellijOutput(owner, "action", "send-keys", "--pane-id", pane, "Enter")
		return err
	}
	if text == "" {
		_, err := zellijOutput(owner, "action", "write-chars", "--pane-id", pane, "--", "")
		return err
	}
	return nil
}

func (z zellij) Interrupt(id string) error {
	return z.InterruptChecked(id, "", nil)
}

func (z zellij) InterruptVerified(target, expectedSessionID string) error {
	return z.InterruptChecked(target, expectedSessionID, nil)
}

func (z zellij) InterruptChecked(id, expectedSessionID string, verify PaneVerifier) error {
	names := loadHarnessNamesForSend()
	owner, pane, _, err := z.resolvePaneChecked(id, expectedSessionID, names, verify)
	if err != nil {
		return err
	}
	_, err = zellijOutput(owner, "action", "send-keys", "--pane-id", pane, "Ctrl c")
	return err
}

func (zellij) ReadScreen(target string) (string, error) {
	owner, pane, err := splitZellijTarget(target)
	if err != nil {
		return "", err
	}
	return zellijText(owner, "action", "dump-screen", "--pane-id", pane)
}

func (z zellij) PaneTail(id string, lines int) string {
	out, err := z.paneAction(id, "dump-screen", "--full")
	if err != nil {
		return ""
	}
	return tailLines(out, lines)
}

func (zellij) MoveWindow(id, target string) error {
	return fmt.Errorf("zellij cannot move a running pane between sessions")
}

func (z zellij) CloseWindow(id string) error {
	_, err := z.paneAction(id, "close-pane")
	return err
}

func tailLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n")
}
