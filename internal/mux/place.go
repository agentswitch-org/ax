package mux

import (
	"cmp"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
)

type AgentPlacement struct {
	NativePID                        int
	LaunchKey                        string // pending focus of a new managed viewer
	ExactTitle                       bool   // user-named child: do not add the automatic mux prefix
	CreateOnly                       bool   // saved Location: never resolve a new path to a live namesake
	Yolo                             bool
	NoRelocate                       bool
	RequireEndpoint                  bool
	AllowMismatchedTag               bool
	VerifyScreen                     func(text, cwd string) bool
	expectedRootPID                  int
	expectedRawCmd                   string
	expectedTag                      string
	hasExpectedTag                   bool
	Harness                          string
	Socket                           string
	Endpoint                         string
	Agent, Pane, Title, Dir, Command string
}

// ParentLauncher can start a new Session in a new child Target without
// advertising that it can move an existing Session (notably Zellij).
type ParentLauncher interface {
	LaunchInParent(Location, AgentPlacement) error
}

// LaunchInParent dispatches a parent launch through the destination's owning
// ParentLauncher backend (including through a composite multiplexer). It
// returns handled=false when the owning backend uses AgentPlacer/CreateLocation
// instead so callers preserve their exact-child placement checks.
func LaunchInParent(m Multiplexer, dst Location, a AgentPlacement) (handled bool, err error) {
	if c, ok := m.(*compositeMux); ok {
		member, rawDst, err := c.locationOwner(dst)
		if err != nil {
			return true, err
		}
		m, dst = member.backend, rawDst
	}
	// Prefer exact placement results when the backend can return them.
	// Otherwise a shell launch could be mistaken for another new pane.
	if _, ok := m.(PanePlacer); ok {
		return false, nil
	}
	launcher, ok := m.(ParentLauncher)
	if !ok {
		return false, nil
	}
	return true, launcher.LaunchInParent(dst, a)
}

type AgentPlacer interface {
	PlaceAgent(Location, AgentPlacement) (Location, error)
}

// PanePlacer is an optional extension of AgentPlacer that also reports the
// newly created pane ID directly, allowing shell launches to return their pane
// ID without tagging the shell as an agent Session.
type PanePlacer interface {
	PlaceAgentPane(Location, AgentPlacement) (Location, string, error)
}

func (l Location) tmuxTarget() string { return l.SessionID + ":" + l.WindowID }

func tmuxLiteralName(name string) string { return strings.ReplaceAll(name, "#", "##") }

func parseTmuxLocation(data string) (Location, error) {
	f := strings.SplitN(data, "\t", 5)
	if len(f) != 5 || !strings.HasPrefix(f[1], "$") || !strings.HasPrefix(f[3], "@") {
		return Location{}, fmt.Errorf("tmux location no longer exists")
	}
	return Location{Instance: f[0], SessionID: f[1], Session: f[2], WindowID: f[3], Window: f[4]}, nil
}

func tmuxDestination(dst Location) (Location, error) {
	if dst.SessionID == "" {
		return Location{}, fmt.Errorf("missing tmux destination")
	}
	data, err := tmuxOutput("-u", "display-message", "-p", "-t", dst.tmuxTarget(), tmuxLocationFormat)
	if err != nil {
		return Location{}, err
	}
	found, err := parseTmuxLocation(data)
	if err != nil {
		return Location{}, err
	}
	if found.ParentKey() != dst.ParentKey() || dst.WindowID != "" && found.WindowID != dst.WindowID {
		return Location{}, fmt.Errorf("tmux destination changed")
	}
	return found, nil
}

// LocationCreator is an optional exported interface for multiplexers or test
// doubles that create parent or child Locations without implementing the
// package-private locationManager interface.
type LocationCreator interface {
	CreateLocation(parent Location, name string) (Location, error)
}

// ValidateParentName validates a literal parent Location name against
// backend-specific constraints without mutating multiplexer state.
func ValidateParentName(backend, name string) error {
	if name == "" || strings.TrimSpace(name) != name || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 128 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("invalid location name %q", name)
	}
	if strings.Contains(name, compositeSep) {
		return fmt.Errorf("location name %q cannot contain %q", name, compositeSep)
	}
	switch backend {
	case "tmux":
		if tmuxSessionName(name) != name {
			return fmt.Errorf("tmux session names cannot contain . or :")
		}
	case "zellij":
		if strings.HasPrefix(name, "-") || strings.Contains(name, "://") || strings.ContainsAny(name, `/\`) {
			return fmt.Errorf("invalid Zellij session name %q", name)
		}
	case "rex":
		return rexPlaceName(name)
	}
	return nil
}

// CanCreateLocation validates that backend supports creating a Location under
// parent with literal name, without performing any mutation.
func CanCreateLocation(backend Multiplexer, cfg config.Config, parent Location, name string) error {
	if backend == nil || !backend.Active() {
		return errNoMux
	}
	memberName := BackendName(backend, cfg)
	target := backend
	rawParent := parent
	if c, ok := backend.(*compositeMux); ok {
		owner, _, explicit := unwrapCompositeLocation(parent)
		if !explicit || owner == "" {
			return fmt.Errorf("destination Client is ambiguous; specify the Client type")
		}
		m, unwrapped, err := c.locationOwner(parent)
		if err != nil {
			return err
		}
		memberName, target, rawParent = m.name, m.backend, unwrapped
	} else if owner, unwrapped, explicit := unwrapCompositeLocation(parent); explicit && owner != "" {
		memberName, rawParent = owner, unwrapped
	}
	if _, ok := target.(locationManager); !ok {
		if _, ok := target.(LocationCreator); !ok {
			return fmt.Errorf("Client %q does not support creating locations", memberName)
		}
	}
	if rawParent.SessionID == "" {
		if err := ValidateParentName(memberName, name); err != nil {
			return err
		}
		if memberName == "zellij" {
			if err := checkNewZellijSession(name); err != nil {
				return err
			}
		}
	} else if strings.TrimSpace(name) == "" {
		return fmt.Errorf("enter a name")
	}
	return nil
}

// CanPlaceAgent reports whether backend supports placing or moving a Session
// into its own concrete child Target under dst via AgentPlacer.
func CanPlaceAgent(backend Multiplexer, cfg config.Config, dst Location) error {
	if backend == nil || !backend.Active() {
		return errNoMux
	}
	memberName := BackendName(backend, cfg)
	target := backend
	if c, ok := backend.(*compositeMux); ok {
		owner, _, explicit := unwrapCompositeLocation(dst)
		if !explicit && !strings.HasPrefix(dst.Instance, "rex:") && !rexNativeID(dst.SessionID, "session") {
			return fmt.Errorf("destination Client is ambiguous; select a verified live Location")
		}
		m, _, err := c.locationOwner(dst)
		if err != nil {
			return err
		}
		memberName, target = m.name, m.backend
		_ = owner
	} else if owner, _, explicit := unwrapCompositeLocation(dst); explicit && owner != "" {
		memberName = owner
	}
	if _, ok := target.(AgentPlacer); !ok {
		return fmt.Errorf("Client %q does not support placing Sessions into a parent Location", memberName)
	}
	return nil
}

func CreateLocation(backend Multiplexer, parent Location, name string) (Location, error) {
	if strings.TrimSpace(name) == "" {
		return Location{}, fmt.Errorf("enter a name")
	}
	if manager, ok := backend.(locationManager); ok {
		return manager.createLocation(parent, name)
	}
	if creator, ok := backend.(LocationCreator); ok {
		return creator.CreateLocation(parent, name)
	}
	return Location{}, fmt.Errorf("%T does not support editing locations", backend)
}

func (tmux) createLocation(parent Location, name string) (Location, error) {
	owner := name
	pair := parent.SessionID == "" && parent.Session != ""
	if pair {
		owner = parent.Session
	}
	args := []string{"new-session", "-d", "-s", tmuxLiteralName(owner)}
	if pair {
		args = append(args, "-n", tmuxLiteralName(name))
	}
	if parent.SessionID != "" {
		if _, err := tmuxDestination(parent); err != nil {
			return Location{}, err
		}
		args = []string{"new-window", "-d", "-t", parent.SessionID + ":", "-n", tmuxLiteralName(name)}
	} else if tmuxSessionName(owner) != owner {
		return Location{}, fmt.Errorf("tmux session names cannot contain . or :")
	}
	data, err := tmuxOutput(append(args, "-P", "-F", tmuxLocationFormat)...)
	if err != nil {
		return Location{}, err
	}
	loc, err := parseTmuxLocation(data)
	if err == nil && parent.SessionID == "" && !pair {
		loc.WindowID, loc.Window = "", ""
	}
	return loc, err
}

func (z zellij) createLocation(parent Location, name string) (Location, error) {
	if parent.Instance != "" {
		return Location{}, fmt.Errorf("location belongs to another Client instance %q", parent.Instance)
	}
	owner := parent.Session
	tab := -1
	pair := parent.SessionID == "" && parent.Session != ""
	if pair {
		if err := z.launchNewPath(parent.Session, AgentPlacement{Title: name, ExactTitle: true}, false); err != nil {
			return Location{}, err
		}
		panes, err := zellijPanes(parent.Session)
		if err != nil {
			return Location{}, err
		}
		for _, p := range panes {
			if !p.Plugin && p.TabName == name {
				return zellijLocation(parent.Session, p), nil
			}
		}
		return Location{}, fmt.Errorf("Zellij did not confirm %q in session %q", name, parent.Session)
	}
	if parent.SessionID == "" {
		if strings.HasPrefix(name, "-") || strings.Contains(name, "://") {
			return Location{}, fmt.Errorf("enter a local Zellij session name")
		}
		if err := checkNewZellijSession(name); err != nil {
			return Location{}, err
		}
		if _, err := zellijOutput("", "attach", "--create-background", name); err != nil {
			return Location{}, err
		}
		owner = name
	} else {
		tabArgs := append([]string{"action", "new-tab"}, zellijNameFlag(name)...)
		tabArgs = append(tabArgs, "--no-focus")
		out, err := zellijOutput(owner, tabArgs...)
		if err != nil {
			return Location{}, err
		}
		tab, err = strconv.Atoi(out)
		if err != nil || tab < 0 {
			return Location{}, fmt.Errorf("Zellij did not return a tab ID for %q", owner)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		panes, err := zellijPanes(owner)
		if err != nil && tab >= 0 {
			return Location{}, rollbackZellijTab(owner, tab, err)
		}
		for _, p := range panes {
			if tab < 0 {
				return Location{SessionID: owner, Session: owner}, nil
			}
			if p.TabID == tab && p.TabName == name {
				return zellijLocation(owner, p), nil
			}
		}
		if time.Now().After(deadline) {
			if err != nil {
				return Location{}, err
			}
			return Location{}, fmt.Errorf("Zellij did not confirm %q in session %q. Check the session before retrying", name, owner)
		}
		time.Sleep(35 * time.Millisecond)
	}
}

type movePaneReject int

const (
	movePaneOK movePaneReject = iota
	movePaneOtherSession
	movePaneWrongDisplay
	movePaneWrongHarness
	movePaneNoActiveSession
	movePaneUnidentified
)

func verifyLocalMovePane(
	livePane Pane,
	paneID, rawTag string,
	wantPID int,
	a AgentPlacement,
	cfg config.Config,
	readScreen func(string) (string, error),
	allowUnlabeledMove bool,
) (allowMismatchedTag bool, reject movePaneReject) {
	harnessNames := cfg.HarnessNames()
	if a.VerifyScreen != nil {
		if livePane.SessionVerified {
			if livePane.SessionID == a.Agent {
				return true, movePaneOK
			}
			return false, movePaneOtherSession
		}
		if readScreen != nil && isCodexPaneForConfig(livePane, harnessNames, cfg.Harnesses) && wantPID > 0 && livePane.PID == wantPID {
			if text, sErr := readScreen(paneID); sErr == nil && a.VerifyScreen(text, livePane.Cwd) {
				return true, movePaneOK
			}
		}
		return false, movePaneWrongDisplay
	}
	if a.Harness != "" && !livePane.SessionVerified && !PaneCmdMayOwnHarnessForConfig(livePane, a.Harness, harnessNames, cfg.Harnesses) {
		return false, movePaneWrongHarness
	}
	if livePane.SessionID == a.Agent {
		return true, movePaneOK
	}
	if livePane.SessionID != "" {
		return false, movePaneOtherSession
	}
	if isOpenCodePaneForConfig(livePane, harnessNames, cfg.Harnesses) || isFormatPaneForConfig(livePane, harnessNames, cfg.Harnesses, "pi") || livePane.Agent == "pi" || livePane.Agent == "opencode" {
		return false, movePaneNoActiveSession
	}
	if rawTag != "" && rawTag != a.Agent {
		return false, movePaneOtherSession
	}
	if rawTag == "" {
		if !allowUnlabeledMove && !PaneMatchesRegisteredEntry(livePane, live.Snapshot()[a.Agent], a.Harness, harnessNames, cfg.Harnesses) {
			return false, movePaneUnidentified
		}
	} else if livePane.fgRejected || livePane.paneUnverified || livePane.paneUnverifiedPi {
		return false, movePaneNoActiveSession
	}
	return false, movePaneOK
}

func (t tmux) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	loc, _, err := t.PlaceAgentPane(dst, a)
	return loc, err
}

func (t tmux) PlaceAgentPane(dst Location, a AgentPlacement) (Location, string, error) {
	if dst.SessionID == "" && (dst.Session == "" || tmuxSessionName(dst.Session) != dst.Session || dst.WindowID != "") {
		return Location{}, "", fmt.Errorf("invalid new tmux session name %q", dst.Session)
	}
	if a.CreateOnly {
		if dst.WindowID != "" || a.Pane != "" || a.NativePID != 0 || a.Command == "" && a.Agent != "" {
			return Location{}, "", errClosedChanged
		}
	} else if dst.SessionID != "" {
		if _, err := tmuxDestination(dst); err != nil {
			return Location{}, "", err
		}
	}
	cfg, err := config.Load()
	if err != nil {
		return Location{}, "", err
	}
	if dst.WindowID == "" && !a.ExactTitle {
		a.Title = prefixedName(a.Title, cfg.MuxPrefix, "")
	}
	pane := a.Pane
	if pane == "" {
		pane, err = launchAtLocation(dst, a, cfg)
	} else {
		hosts := hostreg.Merge(cfg.Hosts)
		inv, invErr := t.inventoryWithConfigAndHosts(a.Socket, cfg, hosts)
		if invErr != nil {
			return Location{}, "", invErr
		}
		var livePane Pane
		foundLive := false
		for _, p := range inv.Panes {
			if p.ID == a.Pane {
				livePane = p
				foundLive = true
				break
			}
		}
		if !foundLive || livePane.Dead {
			return Location{}, "", fmt.Errorf("source pane %s is no longer available", a.Pane)
		}
		if a.NativePID != 0 && livePane.PID != a.NativePID {
			return Location{}, "", fmt.Errorf("source pane %s process changed before move", a.Pane)
		}
		if a.Agent != "" {
			if strings.Contains(a.Agent, "/") {
				if livePane.SessionID != a.Agent {
					return Location{}, "", fmt.Errorf("source pane %s Session identity changed before move", a.Pane)
				}
				if a.Endpoint != "" && ((a.RequireEndpoint && livePane.Endpoint != a.Endpoint) || (!a.RequireEndpoint && livePane.Endpoint != "" && livePane.Endpoint != a.Endpoint)) {
					return Location{}, "", fmt.Errorf("source pane %s endpoint changed before move", a.Pane)
				}
			} else {
				allowMismatch, reject := verifyLocalMovePane(livePane, a.Pane, livePane.Tag, a.NativePID, a, cfg, t.ReadScreen, false)
				switch reject {
				case movePaneOtherSession:
					return Location{}, "", fmt.Errorf("source pane %s belongs to another Session", a.Pane)
				case movePaneWrongDisplay:
					return Location{}, "", fmt.Errorf("source pane %s no longer displays Session %q", a.Pane, a.Agent)
				case movePaneWrongHarness:
					return Location{}, "", fmt.Errorf("source pane %s is no longer running harness %q", a.Pane, a.Harness)
				case movePaneNoActiveSession:
					return Location{}, "", fmt.Errorf("source pane %s has no active Session", a.Pane)
				case movePaneUnidentified:
					return Location{}, "", fmt.Errorf("source pane %s does not identify Session %q", a.Pane, a.Agent)
				}
				if allowMismatch {
					a.AllowMismatchedTag = true
				}
			}
		}
		if a.NativePID == 0 && livePane.PID > 0 {
			a.NativePID = livePane.PID
		}
		a.expectedRootPID = livePane.rootPID
		a.expectedRawCmd = cmp.Or(livePane.rawCmd, livePane.Cmd)
		a.expectedTag = livePane.Tag
		a.hasExpectedTag = true
		err = movePaneToLocation(dst, a)
	}
	if err != nil {
		return Location{}, "", err
	}

	loc, err := rememberPlacedPaneWithPlacement(dst, pane, a)
	return loc, pane, err
}

func (t tmux) FocusLocation(dst Location) (string, error) {
	if !dst.IsTarget() {
		return "", errors.New("select a concrete Location to focus")
	}
	window, err := tmuxDestination(dst)
	if err != nil {
		return "", err
	}
	target := window.tmuxTarget()
	if err := t.Focus(target); err != nil {
		return "", err
	}
	pane, _ := tmuxOutput("display-message", "-p", "-t", target, "#{pane_id}")
	return pane, nil
}

func (t tmux) NewPane(dst Location, command string) error { return t.splitTarget(dst, command, true) }

// StagePane leaves the current client and picker alone. A focus error after
// split-window succeeded must not look like a failed permission request.
func (t tmux) StagePane(dst Location, command string) error {
	return t.splitTarget(dst, command, false)
}

// DisarmTmuxPaneExit clears AX's remain-on-exit respawn hook on paneID when
// its root process is expectedPID (or a non-shell wrapper ancestor such as a
// node launcher spawning a native harness binary), so replacing an AX-launched
// pane closes cleanly instead of leaving a stray shell split. Returns a restore
// func if the caller aborts before stopping the process.
func DisarmTmuxPaneExit(paneID string, expectedPID int) func() {
	paneID, ok := RawTmuxPaneID(paneID)
	if !ok || expectedPID <= 0 {
		return nil
	}
	out, err := tmuxOutput("display-message", "-p", "-t", paneID, "#{pane_pid}\t#{remain-on-exit}\t#{pane_current_command}")
	if err != nil {
		return nil
	}
	parts := strings.SplitN(out, "\t", 3)
	if len(parts) < 2 {
		return nil
	}
	panePID, err := strconv.Atoi(parts[0])
	remain := parts[1]
	paneCmd := ""
	if len(parts) == 3 {
		paneCmd = parts[2]
	}
	if err != nil || panePID <= 0 || (remain != "on" && remain != "1") {
		return nil
	}
	if panePID != expectedPID && (isInteractiveShell(paneCmd) || !live.IsAncestorPID(panePID, expectedPID)) {
		return nil
	}
	oldHook, _ := tmuxOutput("show-hooks", "-pv", "-t", paneID, "pane-died")
	_ = runTmux("set-hook", "-pu", "-t", paneID, "pane-died")
	_ = runTmux("set-option", "-pu", "-t", paneID, "remain-on-exit")
	return func() {
		_ = runTmux("set-option", "-p", "-t", paneID, "remain-on-exit", "on")
		if oldHook != "" {
			_ = runTmux("set-hook", "-p", "-t", paneID, "pane-died", oldHook)
		}
	}
}

func tmuxWithSocket(sock string, args ...string) []string {
	if sock == "" {
		return args
	}
	return append([]string{"-S", sock}, args...)
}

func RawTmuxPaneID(paneID string) (string, bool) {
	if owner, raw, ok := unwrapComposite(paneID); ok {
		if owner != "tmux" {
			return "", false
		}
		paneID = raw
	}
	if !strings.HasPrefix(paneID, "%") {
		return "", false
	}
	return paneID, true
}

func IsTmuxPaneID(paneID string) bool {
	_, ok := RawTmuxPaneID(paneID)
	return ok
}

func PrepareTmuxPaneReplace(sock, sessionID, windowID, paneID string, expectedPID int) (int, func(), error) {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || expectedPID <= 0 || sessionID == "" || windowID == "" {
		return 0, nil, errors.New("invalid tmux pane replacement Location")
	}
	out, err := tmuxOutput(tmuxWithSocket(sock, "display-message", "-p", "-t", rawPane, "#{session_id}\t#{window_id}\t#{pane_pid}\t#{remain-on-exit}\t#{pane_dead}")...)
	if err != nil {
		return 0, nil, err
	}
	parts := strings.SplitN(out, "\t", 5)
	if len(parts) != 5 {
		return 0, nil, errors.New("unexpected tmux pane state")
	}
	panePID, err := strconv.Atoi(parts[2])
	if err != nil || panePID <= 0 || parts[0] != sessionID || parts[1] != windowID || parts[4] != "0" {
		return 0, nil, errors.New("original pane or Location changed; nothing stopped")
	}
	if panePID != expectedPID && !live.IsAncestorPID(panePID, expectedPID) {
		return 0, nil, errors.New("original pane process changed; nothing stopped")
	}
	origRemain := parts[3]
	origHook, _ := tmuxOutput(tmuxWithSocket(sock, "show-hooks", "-pv", "-t", rawPane, "pane-died")...)
	if err := runTmux(tmuxWithSocket(sock, "set-hook", "-pu", "-t", rawPane, "pane-died")...); err != nil {
		return 0, nil, err
	}
	if err := runTmux(tmuxWithSocket(sock, "set-option", "-p", "-t", rawPane, "remain-on-exit", "on")...); err != nil {
		if origHook != "" {
			_ = runTmux(tmuxWithSocket(sock, "set-hook", "-p", "-t", rawPane, "pane-died", origHook)...)
		}
		return 0, nil, err
	}
	restore := func() {
		if origRemain == "on" || origRemain == "1" {
			_ = runTmux(tmuxWithSocket(sock, "set-option", "-p", "-t", rawPane, "remain-on-exit", "on")...)
		} else {
			_ = runTmux(tmuxWithSocket(sock, "set-option", "-pu", "-t", rawPane, "remain-on-exit")...)
		}
		if origHook != "" {
			_ = runTmux(tmuxWithSocket(sock, "set-hook", "-p", "-t", rawPane, "pane-died", origHook)...)
		} else {
			_ = runTmux(tmuxWithSocket(sock, "set-hook", "-pu", "-t", rawPane, "pane-died")...)
		}
	}
	return panePID, restore, nil
}

func RespawnTmuxPane(sock, sessionID, windowID, paneID string, origPanePID int, dir, command string) error {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok || strings.TrimSpace(command) == "" {
		return errors.New("invalid tmux respawn request")
	}
	out, err := tmuxOutput(tmuxWithSocket(sock, "display-message", "-p", "-t", rawPane, "#{session_id}\t#{window_id}\t#{pane_pid}\t#{pane_dead}")...)
	if err != nil {
		return err
	}
	parts := strings.SplitN(out, "\t", 4)
	if len(parts) != 4 || parts[0] != sessionID || parts[1] != windowID {
		return errors.New("original pane or Location changed before respawn")
	}
	gotPID, _ := strconv.Atoi(parts[2])
	if parts[3] != "1" && (origPanePID <= 0 || gotPID != origPanePID) {
		return errors.New("original pane process changed before respawn")
	}
	cmd, cleanup, err := spillLongCmd(command)
	if err != nil {
		return err
	}
	args := []string{"respawn-pane", "-k", "-t", rawPane}
	if dir != "" {
		args = append(args, "-c", tmuxLiteralName(dir))
	}
	args = append(args, "/bin/sh", "-c", cmd)
	if err := runTmux(tmuxWithSocket(sock, args...)...); err != nil {
		cleanup()
		return err
	}
	return nil
}

func RespawnTmuxShell(sock, paneID, dir string) (bool, error) {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok {
		return false, nil
	}
	dead, err := tmuxOutput(tmuxWithSocket(sock, "display-message", "-p", "-t", rawPane, "#{pane_dead}")...)
	if err != nil || dead != "1" {
		return false, err
	}
	_ = runTmux(tmuxWithSocket(sock, "set-hook", "-pu", "-t", rawPane, "pane-died")...)
	_ = runTmux(tmuxWithSocket(sock, "set-option", "-pu", "-t", rawPane, "@ax_session")...)
	_ = runTmux(tmuxWithSocket(sock, "set-option", "-pu", "-t", rawPane, "@ax_endpoint")...)
	_ = runTmux(tmuxWithSocket(sock, "set-option", "-pu", "-t", rawPane, "remain-on-exit")...)
	args := []string{"respawn-pane", "-k", "-t", rawPane}
	if dir != "" {
		args = append(args, "-c", tmuxLiteralName(dir))
	}
	args = append(args, "/bin/sh", "-c", `exec "${SHELL:-/bin/sh}" -l`)
	if err := runTmux(tmuxWithSocket(sock, args...)...); err != nil {
		return false, err
	}
	return true, nil
}

func tagTmuxPane(pane, sessionID, endpoint string) {
	if sessionID != "" {
		_ = runTmux("set-option", "-p", "-t", pane, "@ax_session", sessionID)
		if endpoint != "" {
			_ = runTmux("set-option", "-p", "-t", pane, "@ax_endpoint", endpoint)
		} else {
			_ = runTmux("set-option", "-pu", "-t", pane, "@ax_endpoint")
		}
		return
	}
	_ = runTmux("set-option", "-pu", "-t", pane, "@ax_session")
	_ = runTmux("set-option", "-pu", "-t", pane, "@ax_endpoint")
}

// ArmTmuxPaneExit configures a freshly staged replacement pane with the same
// @ax_session tag and shell-respawn hook used by normal AX launches.
func ArmTmuxPaneExit(paneID, sessionID string, cfg config.Config) {
	rawPane, ok := RawTmuxPaneID(paneID)
	if !ok {
		return
	}
	ep := ""
	if sessionID != "" {
		ep = remoteEndpointTagForSession(cfg, sessionID)
	}
	tagTmuxPane(rawPane, sessionID, ep)
	if !cfg.TmuxCloseOnExit && !cfg.MuxCloseOnExit {
		hook := tmuxPaneDiedHook()
		_ = runTmux("set-option", "-p", "-t", rawPane, "remain-on-exit", "on")
		_ = runTmux("set-hook", "-p", "-t", rawPane, "pane-died", hook)
	} else {
		_ = runTmux("set-hook", "-pu", "-t", rawPane, "pane-died")
		_ = runTmux("set-option", "-pu", "-t", rawPane, "remain-on-exit")
	}
}

func (t tmux) splitTarget(dst Location, command string, focus bool) error {
	if !dst.IsTarget() {
		return errors.New("select a concrete Location to split")
	}
	window, err := tmuxDestination(dst)
	if err != nil {
		return err
	}
	args := []string{"split-window", "-hdP", "-F", "#{pane_id}", "-t", window.tmuxTarget(), "-c", "#{pane_current_path}"}
	if command != "" {
		args = append(args, "/bin/sh", "-c", command)
	}
	pane, err := tmuxOutput(args...)
	if err != nil {
		return err
	}
	if !focus {
		return nil
	}
	return t.Focus(window.tmuxTarget() + "." + pane)
}

func rememberPlacedPaneWithPlacement(dst Location, pane string, a AgentPlacement) (Location, error) {
	found, detail, sock, ok, err := paneAtDestinationDetail(dst, pane, a.Socket)
	if err != nil {
		return Location{}, err
	}
	if !ok {
		return Location{}, fmt.Errorf("agent pane %s was not found in the requested location", pane)
	}
	scope := locationScope("tmux")
	if sock != "" {
		scope = "tmux:" + sock
	} else if a.Socket != "" {
		scope = "tmux:" + a.Socket
	}
	inv := Inventory{Scope: scope, Windows: map[string]LocationRecord{}}
	inv.add(found, a.Agent)
	if a.Agent != "" {
		detail.Location = found
		detail.ID = pane
		if detail.Cwd == "" && a.Dir != "" {
			detail.Cwd = a.Dir
		}
		if detail.Title == "" && a.Title != "" {
			detail.Title = a.Title
		}
		if a.Pane == "" && detail.Endpoint == "" && strings.Contains(a.Agent, "/") {
			if a.Endpoint != "" {
				detail.Endpoint = a.Endpoint
			} else if cfg, cErr := config.Load(); cErr == nil {
				detail.Endpoint = remoteEndpointTagForSessionInDir(cfg, a.Agent, a.Dir)
			}
		}
		inv.RecordPaneBinding(detail, a.Agent, a.Harness, a.Yolo, time.Now().UTC())
	}
	_, err = RememberLocations(inv)
	return found, err
}

type WindowRestorer interface {
	RestoreWindow(Location, AgentPlacement, bool) error
}

func (t tmux) RestoreWindow(saved Location, a AgentPlacement, focus bool) error {
	return withEnsuredLock(resolvedTmuxRestoreLockPath(a.Socket), func() error {
		cfg, err := config.Load()
		if err != nil {
			return err
		}
		hosts := hostreg.Merge(cfg.Hosts)
		inv, err := t.inventoryWithConfigAndHosts(a.Socket, cfg, hosts)
		if err != nil {
			return err
		}
		wantEP := cmp.Or(a.Endpoint, remoteEndpointTagForSessionHostsInDir(hosts, a.Agent, a.Dir))
		endpointChanged := wantEP != "" && strings.Contains(a.Agent, "/") && !sessionEndpointMatchesHosts(hosts, a.Agent, wantEP, a.Dir)
		if pane, ok := liveSessionPaneForEndpointHosts(inv, a.Agent, wantEP, endpointChanged, hosts); ok {
			if focus {
				return t.Focus(pane.Target())
			}
			return ErrAlreadyLive
		}
		if err := checkUnverifiedRestoreSession(inv, a.Agent, a.Harness, wantEP, endpointChanged, cfg.Harnesses, hosts, isRestoreWrapperPane); err != nil {
			return err
		}
		dst, err := restoreDestination(saved, inv.Windows)
		if err != nil {
			return err
		}
		if dst.SessionID != "" {
			if _, err := tmuxDestination(dst); err != nil {
				return err
			}
		}
		if a.Endpoint == "" && wantEP != "" {
			a.Endpoint = wantEP
		}
		pane, err := launchAtLocation(dst, a, cfg)
		if err != nil {
			return err
		}
		placed, err := rememberPlacedPaneWithPlacement(dst, pane, a)
		if err != nil {
			return err
		}
		if focus {
			return t.Focus(placed.tmuxTarget() + "." + pane)
		}
		return nil
	})
}

func restoreDestination(saved Location, windows map[string]LocationRecord) (Location, error) {
	if saved.WindowID == "" || saved.Session == "" || saved.Window == "" {
		return Location{}, errors.New("missing recorded tmux session or window")
	}
	if window, ok := windows[saved.Key()]; ok {
		return window.Location, nil
	}
	var parent Location
	for _, window := range windows {
		if window.ParentKey() == saved.ParentKey() {
			parent = window.Location
			break
		}
		if window.Session == saved.Session {
			parent = window.Location
		}
	}
	if parent.SessionID == "" {
		return Location{Session: saved.Session}, nil
	}
	parent.WindowID, parent.Window = "", ""
	var match Location
	for _, window := range windows {
		if window.ParentKey() == parent.ParentKey() && window.Window == saved.Window {
			if match.WindowID != "" {
				return Location{}, fmt.Errorf("multiple tmux windows named %q in %q; select the destination with M", saved.Window, parent.Session)
			}
			match = window.Location
		}
	}
	if match.WindowID != "" {
		return match, nil
	}
	return parent, nil
}

func paneAtDestination(dst Location, pane string) (Location, bool, error) {
	found, _, _, ok, err := paneAtDestinationDetail(dst, pane, "")
	return found, ok, err
}

func paneAtDestinationDetail(dst Location, pane, sock string) (Location, Pane, string, bool, error) {
	sessionTarget := dst.SessionID
	if sessionTarget == "" {
		sessionTarget = "=" + dst.Session
	}
	out, err := tmuxOutput(tmuxWithSocket(sock, "-u", "list-panes", "-s", "-t", sessionTarget+":", "-F", "#{pane_id}\t"+tmuxPaneDetailFormat)...)
	if err != nil {
		return Location{}, Pane{}, "", false, err
	}
	for _, row := range strings.Split(out, "\n") {
		id, data, _ := strings.Cut(row, "\t")
		if id != pane {
			continue
		}
		found, detail, gotSock, err := parseTmuxPaneDetail(pane, data)
		if err != nil {
			return Location{}, Pane{}, "", false, err
		}
		if dst.SessionID == "" && found.Session != dst.Session || dst.SessionID != "" && found.ParentKey() != dst.ParentKey() {
			return Location{}, Pane{}, "", false, fmt.Errorf("tmux destination changed")
		}
		return found, detail, gotSock, dst.WindowID == "" || dst.WindowID == found.WindowID, nil
	}
	return Location{}, Pane{}, "", false, nil
}

// Read native names at the last possible point, under the closed launch lock.
// A linked window counts in every parent. new-session itself refuses a
// duplicate parent name; new-window would silently add a duplicate child.
func createTmuxChild(dst Location, title string, args []string) (string, error) {
	if dst.WindowID != "" || dst.Session == "" || title == "" {
		return "", errClosedChanged
	}
	out, err := tmuxStdout("-u", "list-windows", "-a", "-F", tmuxLocationFormat)
	if err != nil {
		return "", err
	}
	found := false
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\n"), "\n") {
		loc, err := parseTmuxLocation(line)
		if err != nil || loc.Instance != dst.Instance {
			return "", errClosedChanged
		}
		if loc.SessionID == dst.SessionID {
			if loc.Session != dst.Session || loc.Window == title {
				return "", errClosedChanged
			}
			found = true
		} else if loc.Session == dst.Session {
			return "", errClosedChanged
		}
	}
	if dst.SessionID != "" && !found {
		return "", errClosedChanged
	}
	return tmuxOutput(args...)
}

func launchAtLocation(dst Location, a AgentPlacement, cfg config.Config) (string, error) {
	var err error
	a.Dir, err = resolveRemoteLaunchDir(cfg, a.Agent, a.Endpoint, a.Dir, "remote launch")
	if err != nil {
		return "", err
	}
	endpoint := cmp.Or(a.Endpoint, remoteEndpointTagForSessionInDir(cfg, a.Agent, a.Dir))
	args := []string{"new-window", "-d", "-t", dst.tmuxTarget(), "-n", tmuxLiteralName(a.Title)}
	if dst.SessionID == "" {
		args = []string{"new-session", "-d", "-s", tmuxLiteralName(dst.Session), "-n", tmuxLiteralName(a.Title)}
	} else if dst.WindowID != "" {
		args = []string{"split-window", "-d", "-t", dst.tmuxTarget()}
	}
	args = append(args, "-P", "-F", "#{pane_id}")
	if a.Dir != "" {
		args = append(args, "-c", tmuxLiteralName(a.Dir))
	}
	if a.CreateOnly && a.Command == "" {
		// No command arguments: let tmux start its configured shell.
		return createTmuxChild(dst, a.Title, args)
	}
	command, err := tmuxWindowCommandWithEndpoint(a.Command, a.Agent, endpoint, cfg)
	if err != nil {
		return "", err
	}
	command, cleanup, err := spillLongCmd(command)
	if err != nil {
		return "", err
	}
	args = append(args, "/bin/sh", "-c", command)
	if a.Agent != "" {
		args = append(args, restoreWrapperMarker(a.Agent))
	}
	var pane string
	if a.CreateOnly {
		pane, err = createTmuxChild(dst, a.Title, args)
	} else {
		pane, err = tmuxOutput(args...)
	}
	if err != nil {
		cleanup()
		return "", err
	}
	if pane != "" && a.Agent != "" {
		tagTmuxPane(pane, a.Agent, endpoint)
	}
	if dst.WindowID != "" {
		if err = runTmux("select-pane", "-t", pane, "-T", tmuxLiteralName(a.Title)); err != nil {
			return "", err
		}
	}
	return pane, nil
}

func escapeTmuxFormatLiteral(s string) string {
	return strings.NewReplacer("#", "##", ",", "#,", "}", "#}").Replace(s)
}

func tmuxMoveGuardCondition(a AgentPlacement, gotSession, paneCmd string, panePID int, strictEP bool) string {
	var parts []string
	if panePID > 0 && (a.Agent != "" || a.NativePID != 0) {
		parts = append(parts, "#{==:#{pane_dead},0}", fmt.Sprintf("#{==:#{pane_pid},%d}", panePID))
		if paneCmd != "" {
			parts = append(parts, fmt.Sprintf("#{==:#{pane_current_command},%s}", escapeTmuxFormatLiteral(paneCmd)))
		}
	}
	if a.Agent != "" {
		if strings.Contains(a.Agent, "/") {
			parts = append(parts, fmt.Sprintf("#{==:#{@ax_session},%s}", escapeTmuxFormatLiteral(a.Agent)))
			if a.Endpoint != "" {
				escEP := escapeTmuxFormatLiteral(a.Endpoint)
				if strictEP {
					parts = append(parts, fmt.Sprintf("#{==:#{@ax_endpoint},%s}", escEP))
				} else {
					parts = append(parts, fmt.Sprintf("#{||:#{==:#{@ax_endpoint},},#{==:#{@ax_endpoint},%s}}", escEP))
				}
			}
		} else {
			parts = append(parts, fmt.Sprintf("#{==:#{@ax_session},%s}", escapeTmuxFormatLiteral(gotSession)))
		}
	} else if a.NativePID != 0 {
		parts = append(parts, fmt.Sprintf("#{==:#{@ax_session},%s}", escapeTmuxFormatLiteral(gotSession)))
	}
	if len(parts) == 0 {
		return ""
	}
	cond := parts[0]
	for _, p := range parts[1:] {
		cond = fmt.Sprintf("#{&&:%s,%s}", cond, p)
	}
	return cond
}

func runGuardedTmuxMove(a AgentPlacement, gotSession, paneCmd string, panePID int, strictEP bool, moveArgs []string) error {
	cond := tmuxMoveGuardCondition(a, gotSession, paneCmd, panePID, strictEP)
	if cond == "" {
		return runTmux(moveArgs...)
	}
	quoted := make([]string, len(moveArgs))
	for i, arg := range moveArgs {
		quoted[i] = tmuxQuoteArg(arg)
	}
	trueCmd := strings.Join(quoted, " ") + " ; display-message -p MOVED"
	out, err := tmuxOutput("if-shell", "-t", a.Pane, "-F", cond, trueCmd, "display-message -p MISMATCH")
	if err != nil {
		return err
	}
	if out != "MOVED" {
		return fmt.Errorf("source pane %s identity changed before move", a.Pane)
	}
	return nil
}

func tmuxPaneForegroundPIDMatches(paneTTY string, panePID, wantPID int) bool {
	if wantPID <= 0 || panePID <= 0 {
		return false
	}
	if panePID == wantPID {
		return true
	}
	if !live.IsAncestorPID(panePID, wantPID) {
		return false
	}
	normTTY := normalizeTTYName(paneTTY)
	if normTTY == "" {
		return false
	}
	listing, err := runPSForTTYs([]string{normTTY}, false)
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(listing, "\n") {
		f := ttyRow.FindStringSubmatch(line)
		if f == nil || f[2] != f[3] {
			continue
		}
		if pid, err := strconv.Atoi(f[1]); err == nil && pid == wantPID {
			return true
		}
	}
	return false
}

func movePaneToLocation(dst Location, a AgentPlacement) error {
	info, err := tmuxOutput("-u", "display-message", "-p", "-t", a.Pane, "#{pane_id}\t#{window_panes}\t#{@ax_session}\t#{@ax_endpoint}\t#{pane_pid}\t#{pane_dead}\t#{pane_current_command}\t#{pane_tty}\tok")
	if err != nil {
		return err
	}
	parts := strings.SplitN(info, "\t", 9)
	if len(parts) < 9 || parts[0] != a.Pane || parts[8] != "ok" {
		return fmt.Errorf("source pane %s is no longer available", a.Pane)
	}
	count := parts[1]
	gotSession := strings.TrimSpace(parts[2])
	gotEndpoint := strings.TrimSpace(parts[3])
	panePID, _ := strconv.Atoi(strings.TrimSpace(parts[4]))
	paneDead := strings.TrimSpace(parts[5])
	paneCmd := strings.TrimSpace(parts[6])
	paneTTY := strings.TrimSpace(parts[7])
	if a.expectedRootPID > 0 && panePID != a.expectedRootPID {
		return fmt.Errorf("source pane %s process changed before move", a.Pane)
	}
	if a.expectedRawCmd != "" && paneCmd != a.expectedRawCmd {
		return fmt.Errorf("source pane %s command changed before move", a.Pane)
	}
	if a.hasExpectedTag && gotSession != a.expectedTag {
		return fmt.Errorf("source pane %s Session identity changed before move", a.Pane)
	}
	strictEP := a.RequireEndpoint
	if a.NativePID != 0 {
		if paneDead != "0" || !tmuxPaneForegroundPIDMatches(paneTTY, panePID, a.NativePID) {
			return fmt.Errorf("source pane %s process changed before move", a.Pane)
		}
	}
	if a.Agent != "" {
		if strings.Contains(a.Agent, "/") {
			if gotSession != a.Agent {
				return fmt.Errorf("source pane %s endpoint changed before move", a.Pane)
			}
			if a.Endpoint != "" {
				if a.RequireEndpoint || gotEndpoint != "" {
					if gotEndpoint != a.Endpoint {
						return fmt.Errorf("source pane %s endpoint changed before move", a.Pane)
					}
					strictEP = true
				}
			}
		} else if gotSession != "" && gotSession != a.Agent && !a.AllowMismatchedTag {
			return fmt.Errorf("source pane %s belongs to another Session", a.Pane)
		}
	}
	if dst.SessionID != "" {
		_, present, err := paneAtDestination(dst, a.Pane)
		if err != nil {
			return err
		}
		if present && (dst.WindowID != "" || count == "1") {
			return nil
		}
		if dst.WindowID != "" {
			return runGuardedTmuxMove(a, gotSession, paneCmd, panePID, strictEP, []string{"join-pane", "-d", "-s", a.Pane, "-t", dst.tmuxTarget()})
		}
	}
	var seed string
	if dst.SessionID == "" {
		out, err := tmuxOutput("-u", "new-session", "-d", "-s", tmuxLiteralName(dst.Session), "-P", "-F", "#{session_id}\t#{pane_id}", "/bin/cat")
		if err != nil {
			return err
		}
		var ok bool
		dst.SessionID, seed, ok = strings.Cut(out, "\t")
		if !ok {
			return fmt.Errorf("invalid tmux session creation result")
		}
	}
	args := []string{"break-pane", "-d", "-s", a.Pane, "-t", dst.SessionID + ":"}
	if count != "1" {
		// Unlike new-window -n, tmux break-pane -n treats the name literally.
		args = append(args, "-n", a.Title)
	}
	err = runGuardedTmuxMove(a, gotSession, paneCmd, panePID, strictEP, args)
	if seed != "" {
		err = errors.Join(err, runTmux("kill-pane", "-t", seed))
	}
	return err
}
