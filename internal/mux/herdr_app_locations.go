package mux

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

var _ EndpointOpener = desktop{}

func (d desktop) selectLocation(dst Location) (desktopSnapshot, error) {
	s, err := d.snapshot()
	if err != nil {
		return s, err
	}
	if _, ok := s.Windows[dst.Key()]; !ok || dst.WindowID == "" {
		return s, errors.New("Herdr Desktop tab no longer exists")
	}
	if dst.SessionID != s.active.SessionID {
		if err := desktopAction("space.select", desktopArgs{"id": dst.SessionID}, nil); err != nil {
			return s, err
		}
	}
	return s, desktopAction("tab.select", desktopArgs{"id": dst.WindowID}, nil)
}

func (d desktop) FocusLocation(dst Location) (string, error) {
	s, err := d.selectLocation(dst)
	if err != nil {
		return "", err
	}
	if focus, err := desktopFocused(); err == nil && focus.Space == dst.SessionID && focus.Tab == dst.WindowID {
		for id, pane := range s.views {
			if pane.Pane == focus.Pane && s.shown[id].Key() == dst.Key() {
				return id, nil
			}
		}
	}
	return "", nil
}

func (d desktop) StagePane(dst Location, command string) error {
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	var paneID string
	for _, p := range s.Panes {
		if p.Location.Key() == dst.Key() && p.ID != "" {
			paneID = p.ID
			break
		}
	}
	if paneID == "" {
		return d.NewPane(dst, command)
	}
	args := desktopArgs{"pane": paneID, "direction": "right"}
	if command != "" {
		args["argv"] = shell.CommandArgv(command)
	}
	return desktopAction("pane.split", args, nil)
}

func (d desktop) NewPane(dst Location, command string) error {
	if _, err := d.selectLocation(dst); err != nil {
		return err
	}
	var state struct {
		Space, Tab string
		Pane       string `json:"focused_pane"`
	}
	if err := desktopApp(&state, "status"); err != nil {
		return err
	}
	if state.Space != dst.SessionID || state.Tab != dst.WindowID || state.Pane == "" {
		return errors.New("Herdr Desktop selected tab changed")
	}
	args := desktopArgs{"pane": state.Pane, "direction": "right"}
	if command != "" {
		args["argv"] = shell.CommandArgv(command)
	}
	return desktopAction("pane.split", args, nil)
}

func (d desktop) createLocation(parent Location, name string) (Location, error) {
	s, err := d.snapshot()
	if err != nil {
		return Location{}, err
	}
	args := desktopArgs{"name": name, "focus": false}
	method := "space.new"
	if parent.SessionID != "" {
		if _, ok := s.Windows[parent.Key()]; !ok || parent.WindowID != "" {
			return Location{}, errors.New("Herdr Desktop space changed")
		}
		method = "tab.new"
		args["space"] = parent.SessionID
	} else {
		args["machine"] = ""
		if parent.Session != "" {
			args["name"] = parent.Session
		}
	}
	var r struct{ Space, Tab string }
	if err := desktopAction(method, args, &r); err != nil {
		return Location{}, err
	}
	if r.Space == "" || r.Tab == "" || parent.SessionID != "" && r.Space != parent.SessionID {
		return Location{}, fmt.Errorf("invalid Herdr Desktop response to %s", method)
	}
	loc := Location{Instance: s.instance, SessionID: r.Space, Session: name}
	if parent.SessionID != "" {
		loc = parent
		loc.WindowID, loc.Window = r.Tab, name
	} else if parent.Session != "" {
		loc.Session, loc.WindowID = parent.Session, r.Tab
		if err := desktopAction("tab.rename", desktopArgs{"id": r.Tab, "name": name}, nil); err != nil {
			return loc, err
		}
		loc.Window = name
	}
	return loc, nil
}

func (d desktop) changeLocation(loc Location, verb, value string, _ Location) error {
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	if r, ok := s.Windows[loc.Key()]; !ok || r.Location != loc {
		return errors.New("Herdr Desktop location changed")
	}
	kind, id := "space", loc.SessionID
	if loc.WindowID != "" {
		kind, id = "tab", loc.WindowID
	}
	args := desktopArgs{"id": id}
	switch verb {
	case "rename":
		args["name"] = value
	case "close":
		args["confirmed"] = true
	case "left", "right":
		if kind != "tab" {
			return errors.New("select a tab to reorder")
		}
		by := 1
		if verb == "left" {
			by = -1
		}
		verb = "move"
		args["by"] = by
	default:
		return fmt.Errorf("unsupported Herdr Desktop action %q", verb)
	}
	return desktopAction(kind+"."+verb, args, nil)
}

func (s desktopSnapshot) namedSpace(name string) (Location, error) {
	if name == "" {
		if loc, ok := s.shown[os.Getenv("HC_TERMINAL_ID")]; ok {
			loc.Window, loc.WindowID = "", ""
			return loc, nil
		}
		if s.active.SessionID != "" {
			return s.active, nil
		}
		return Location{Session: "Agents"}, nil
	}
	found := Location{Session: name}
	for _, r := range s.Windows {
		if r.WindowID == "" && r.Session == name {
			if found.SessionID != "" {
				return Location{}, fmt.Errorf("multiple Herdr Desktop spaces named %q", name)
			}
			found = r.Location
		}
	}
	return found, nil
}

func (d desktop) Open(dir, title, cmd, id, target string, focus bool) error {
	return d.OpenWithEndpoint(dir, title, cmd, id, target, "", focus)
}

func (d desktop) OpenWithEndpoint(dir, title, cmd, id, target, endpoint string, focus bool) error {
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	dst, err := s.namedSpace(prefixName(target))
	if err != nil {
		return err
	}
	_, err = d.place(dst, AgentPlacement{Dir: dir, Title: prefixName(title), Command: cmd, Agent: id, Endpoint: endpoint}, focus, openDesktop)
	return err
}

func (d desktop) MoveWindow(id, target string) error {
	if strings.TrimSpace(target) == "" {
		return errors.New("missing Herdr Desktop target space")
	}
	s, err := d.snapshot()
	if err != nil {
		return err
	}
	p, ok := SessionPane(s.Panes, id)
	if !ok {
		return fmt.Errorf("no Herdr Desktop terminal for %q", id)
	}
	dst, err := s.namedSpace(target)
	if err != nil {
		return err
	}
	if dst.SessionID == "" {
		if prefixed := prefixName(target); prefixed != target {
			if match, merr := s.namedSpace(prefixed); merr != nil {
				return merr
			} else if match.SessionID != "" {
				dst = match
			} else {
				dst.Session = prefixed
			}
		}
	}
	_, err = d.place(dst, AgentPlacement{Agent: id, Pane: p.ID, Title: p.Location.Window}, false, moveDesktop)
	return err
}

func (d desktop) RestoreWindow(saved Location, a AgentPlacement, focus bool) error {
	_, err := d.place(saved, a, focus, restoreDesktop)
	return err
}

func (d desktop) PlaceAgent(dst Location, a AgentPlacement) (Location, error) {
	return d.place(dst, a, false, moveDesktop)
}

func (d desktop) waitLocation(id string, accept func(desktopSnapshot) bool) (desktopSnapshot, error) {
	deadline := time.Now().Add(4 * time.Second)
	for {
		s, err := d.snapshot()
		if errors.Is(err, errDesktopCoreMismatch) && time.Now().Before(deadline) {
			time.Sleep(60 * time.Millisecond)
			continue
		}
		if err != nil {
			return s, err
		}
		if accept(s) {
			return s, nil
		}
		if _, live := s.terminals[id]; !live {
			return s, fmt.Errorf("Herdr Core terminal %s disappeared", id)
		}
		if time.Now().After(deadline) {
			return s, fmt.Errorf("Herdr Desktop did not confirm the location of terminal %s", id)
		}
		time.Sleep(60 * time.Millisecond)
	}
}

type desktopPlacement int

const (
	openDesktop desktopPlacement = iota
	moveDesktop
	restoreDesktop
)

func (s desktopSnapshot) restoreTarget(saved Location) (Location, error) {
	if saved.Instance != s.instance || saved.SessionID == "" || saved.WindowID == "" || saved.Session == "" || saved.Window == "" {
		return Location{}, errors.New("invalid remembered Herdr Desktop location for this Core")
	}
	if existing, ok := s.Windows[saved.Key()]; ok {
		return existing.Location, nil
	}
	parent := saved
	parent.WindowID, parent.Window = "", ""
	if existing, ok := s.Windows[parent.Key()]; ok {
		parent = existing.Location
	} else {
		match, err := s.namedSpace(saved.Session)
		if err != nil {
			return Location{}, err
		}
		if match.SessionID != "" {
			parent = match
		}
	}
	var match Location
	for _, r := range s.Windows {
		if r.WindowID == saved.WindowID && r.ParentKey() != parent.ParentKey() {
			return Location{}, errors.New("remembered Herdr Desktop tab belongs to another space")
		}
		if r.ParentKey() != parent.ParentKey() || r.WindowID == "" || r.Window != saved.Window {
			continue
		}
		if match.WindowID != "" {
			return Location{}, fmt.Errorf("multiple Herdr Desktop tabs named %q in %q", saved.Window, parent.Session)
		}
		match = r.Location
	}
	if match.WindowID != "" {
		return match, nil
	}
	parent.WindowID, parent.Window = saved.WindowID, saved.Window
	return parent, nil
}

func (d desktop) place(dst Location, a AgentPlacement, focus bool, mode desktopPlacement) (Location, error) {
	s, err := d.snapshot()
	if err != nil {
		return Location{}, err
	}
	lock, err := os.OpenFile(locationHistoryPath(s.Scope)+".placement.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return Location{}, err
	}
	defer lock.Close()
	if err = axdir.Lock(lock, true); err != nil {
		return Location{}, err
	}
	s, err = d.snapshot()
	if err != nil {
		return Location{}, err
	}
	if mode == restoreDesktop {
		dst, err = s.restoreTarget(dst)
		if err != nil {
			return Location{}, err
		}
	} else if dst.SessionID != "" {
		if _, ok := s.Windows[dst.Key()]; !ok {
			return Location{}, errors.New("Herdr Desktop destination changed")
		}
	} else if dst.WindowID != "" || strings.TrimSpace(dst.Session) == "" {
		return Location{}, errors.New("missing Herdr Desktop destination")
	}
	if dst.SessionID == "" {
		dst.Instance = s.instance
		dst.SessionID = "sp" + strings.ReplaceAll(uuid.NewString(), "-", "")
	}
	cfg, err := config.Load()
	if err != nil {
		return Location{}, err
	}
	hosts := hostreg.Merge(cfg.Hosts)
	isRemote := strings.Contains(a.Agent, "/")
	wantEP := cmp.Or(a.Endpoint, remoteEndpointTagForSessionHostsInDir(hosts, a.Agent, a.Dir))
	endpointChanged := wantEP != "" && isRemote && !sessionEndpointMatchesHosts(hosts, a.Agent, wantEP, a.Dir)
	id := a.Pane
	harnessNames := cfg.HarnessNames()
	if a.NoRelocate {
		if p, ok := liveSessionPaneForEndpointHosts(s.Inventory, a.Agent, wantEP, endpointChanged, hosts); ok {
			codexMismatch := false
			if !isRemote && !p.SessionVerified && a.VerifyScreen != nil && isCodexPaneForConfig(p, harnessNames, cfg.Harnesses) {
				text, sErr := d.ReadScreen(p.ID)
				if sErr != nil {
					return Location{}, fmt.Errorf("cannot verify Herdr Desktop terminal %s screen: %w", p.ID, sErr)
				}
				if !a.VerifyScreen(text, p.Cwd) {
					codexMismatch = true
				}
			}
			if !codexMismatch {
				if !p.Location.IsTarget() {
					return Location{}, fmt.Errorf("Herdr Desktop terminal %s has no confirmed Target", p.ID)
				}
				return p.Location, ErrAlreadyLive
			}
		}
		if err := desktopCheckUnverified(s.Inventory, a, wantEP, endpointChanged, cfg.Harnesses, hosts); err != nil {
			return Location{}, err
		}
	} else if isRemote {
		if p, ok := liveSessionPaneForEndpointHosts(s.Inventory, a.Agent, wantEP, endpointChanged, hosts); ok {
			if mode != moveDesktop {
				if !p.Location.IsTarget() {
					return Location{}, fmt.Errorf("Herdr Desktop terminal %s has no confirmed Target", p.ID)
				}
				if focus {
					err = d.Focus(p.ID)
				} else if mode == restoreDesktop {
					err = ErrAlreadyLive
				}
				return p.Location, err
			}
			if id != "" && id != p.ID {
				return Location{}, errors.New("Herdr Desktop agent terminal changed")
			}
			id = p.ID
		} else if id != "" {
			return Location{}, errors.New("cannot verify the Herdr Desktop agent process")
		} else {
			if err := desktopCheckUnverified(s.Inventory, a, wantEP, endpointChanged, cfg.Harnesses, hosts); err != nil {
				return Location{}, err
			}
		}
	} else if p, ok := SessionPane(s.Panes, a.Agent); ok {
		codexMismatch := false
		if !p.SessionVerified && a.VerifyScreen != nil && isCodexPaneForConfig(p, harnessNames, cfg.Harnesses) {
			text, sErr := d.ReadScreen(p.ID)
			if sErr != nil {
				return Location{}, fmt.Errorf("cannot verify Herdr Desktop terminal %s screen: %w", p.ID, sErr)
			}
			if !a.VerifyScreen(text, p.Cwd) {
				codexMismatch = true
			}
		}
		if !codexMismatch {
			if mode != moveDesktop {
				if !p.Location.IsTarget() {
					return Location{}, fmt.Errorf("Herdr Desktop terminal %s has no confirmed Target", p.ID)
				}
				if focus {
					err = d.Focus(p.ID)
				} else if mode == restoreDesktop {
					err = ErrAlreadyLive
				}
				return p.Location, err
			}
			if id != "" && id != p.ID {
				return Location{}, errors.New("Herdr Desktop agent terminal changed")
			}
			id = p.ID
			if a.NativePID == 0 && p.PID > 0 {
				a.NativePID = p.PID
			}
		} else if id != "" && id == p.ID {
			return Location{}, errors.New("Herdr Desktop terminal no longer displays expected Session")
		}
	}
	if mode == moveDesktop && id != "" && dst.WindowID == "" {
		if loc, ok := s.shown[id]; ok && loc.IsTarget() && loc.ParentKey() == dst.ParentKey() {
			sole := true
			for otherID, other := range s.shown {
				if otherID != id && other.Key() == loc.Key() {
					sole = false
					break
				}
			}
			if sole {
				dst = loc
			}
		}
	}
	if dst.WindowID == "" {
		dst.WindowID = "tb" + strings.ReplaceAll(uuid.NewString(), "-", "")
		dst.Window = a.Title
	}
	_, spaceExists := s.Windows[(Location{Instance: s.instance, SessionID: dst.SessionID}).Key()]
	_, tabExists := s.Windows[dst.Key()]
	newSpace, newTab := !spaceExists, !tabExists
	src := s.shown[id]
	labels := map[string]string{"herdr.space": dst.SessionID, "herdr.tab": dst.WindowID, desktopAgent: a.Agent}
	if wantEP != "" && isRemote {
		labels[desktopEndpoint] = wantEP
	}
	launched := id == ""
	if launched {
		if endpointChanged {
			return Location{}, fmt.Errorf("remote host endpoint for %q changed before launch", a.Agent)
		}
		id, err = s.launch(a, labels)
	} else {
		err = d.relocate(s, id, src, dst, a, labels, hosts, wantEP, endpointChanged)
	}
	if err != nil {
		return Location{}, err
	}
	launchHarnessNames := cfg.HarnessNames()
	isConfirmed := func(now desktopSnapshot) bool {
		if a.Agent == "" {
			return true
		}
		if isRemote {
			if p, found := liveSessionPaneForEndpointHosts(now.Inventory, a.Agent, wantEP, endpointChanged, hosts); found && p.ID == id {
				return true
			}
			if launched {
				if t, exists := now.terminals[id]; exists && t.State == "live" {
					p := t.paneWithHosts(now.shown[id], launchHarnessNames, hosts)
					if p.SessionID == a.Agent && (wantEP == "" || p.Endpoint == "" || p.Endpoint == wantEP) {
						return true
					}
				}
			}
			return false
		}
		if launched {
			for _, pane := range now.Panes {
				if pane.ID == id && !pane.Shell() && (pane.SessionID == a.Agent || (pane.SessionID == "" && pane.Tag == a.Agent)) {
					return true
				}
			}
			return false
		}
		if a.VerifyScreen != nil {
			t, exists := now.terminals[id]
			if !exists || t.Foreground == nil || a.NativePID <= 0 || t.Foreground.PID != a.NativePID {
				return false
			}
			for _, pane := range now.Panes {
				if pane.ID != id {
					continue
				}
				if pane.SessionVerified {
					return pane.SessionID == a.Agent
				}
				if isCodexPaneForConfig(pane, launchHarnessNames, cfg.Harnesses) {
					if text, sErr := d.ReadScreen(id); sErr == nil && a.VerifyScreen(text, cmp.Or(pane.Cwd, t.Cwd)) {
						return true
					}
				}
				return false
			}
			return false
		}
		p, found := SessionPane(now.Panes, a.Agent)
		if found && p.ID == id {
			if !launched && a.Harness != "" && !p.SessionVerified && !PaneCmdMayOwnHarnessForConfig(p, a.Harness, launchHarnessNames, cfg.Harnesses) {
				return false
			}
			return true
		}
		return false
	}
	s, err = d.waitLocation(id, func(now desktopSnapshot) bool {
		if now.shown[id].Key() != dst.Key() {
			return false
		}
		return isConfirmed(now)
	})
	if err != nil {
		return Location{}, d.recoverMove(id, src, err)
	}
	if newSpace && dst.Session != "" {
		if err = desktopAction("space.rename", desktopArgs{"id": dst.SessionID, "name": dst.Session}, nil); err != nil {
			return s.shown[id], err
		}
	}
	if newTab && dst.Window != "" {
		if err = desktopAction("tab.rename", desktopArgs{"id": dst.WindowID, "name": dst.Window}, nil); err != nil {
			return s.shown[id], err
		}
	}
	if newSpace || newTab {
		s, err = d.waitLocation(id, func(now desktopSnapshot) bool {
			l := now.shown[id]
			return l.Key() == dst.Key() && (!newSpace || l.Session == dst.Session) && (!newTab || dst.Window == "" || l.Window == dst.Window)
		})
		if err != nil {
			return Location{}, err
		}
	}
	if a.Agent != "" && !isConfirmed(s) {
		exitErr := errors.New("Herdr Desktop agent process exited before confirmation")
		if !launched {
			return Location{}, d.recoverMove(id, src, exitErr)
		}
		return Location{}, exitErr
	}
	loc := s.shown[id]
	s.add(loc, a.Agent)
	if a.Agent != "" {
		hasBinding := false
		for _, pr := range s.Windows[loc.Key()].Panes {
			if pr.PaneID == id && pr.SessionID == a.Agent {
				hasBinding = true
				break
			}
		}
		if !hasBinding && launched {
			ep := wantEP
			if ep == "" {
				ep = strings.TrimSpace(s.terminals[id].Labels[desktopEndpoint])
			}
			s.RecordPaneBinding(Pane{Location: loc, ID: id, Cwd: cmp.Or(s.terminals[id].Cwd, a.Dir), Title: a.Title, Endpoint: ep}, a.Agent, a.Harness, a.Yolo, time.Now().UTC())
		}
	}
	if _, err = RememberLocations(s.Inventory); err != nil {
		return loc, err
	}
	if focus {
		err = desktopAction("pane.focus", desktopArgs{"terminal": id}, nil)
	}
	return loc, err
}

func desktopCheckUnverified(inv Inventory, a AgentPlacement, wantEP string, endpointChanged bool, harnesses []config.Harness, hosts []config.Host) error {
	if a.Agent == "" {
		return nil
	}
	if endpointChanged {
		for _, p := range inv.Panes {
			if p.Tag == a.Agent && p.Endpoint == wantEP && !p.Shell() {
				return fmt.Errorf("could not verify live foreground transport for %q", a.Agent)
			}
		}
	} else {
		if inv.unverifiedTags[a.Agent] {
			return fmt.Errorf("could not verify live foreground transport for %q", a.Agent)
		}
		if strings.Contains(a.Agent, "/") {
			for _, p := range inv.Panes {
				if p.Tag == a.Agent && sessionEndpointIsLegacyRelativeHosts(hosts, a.Agent, p.Endpoint) && isStartingRestoreWrapper(p, a.Agent) {
					return fmt.Errorf("could not verify live foreground transport for %q", a.Agent)
				}
			}
		}
	}
	if inv.unverifiedPi && !strings.Contains(a.Agent, "/") && (a.Harness == "" || isPiHarnessName(a.Harness, harnesses)) {
		return fmt.Errorf("could not verify live Pi session for %q", a.Agent)
	}
	return nil
}

func (s desktopSnapshot) launch(a AgentPlacement, labels map[string]string) (string, error) {
	wantEP := labels[desktopEndpoint]
	for _, t := range s.terminals {
		if a.Agent != "" && t.Labels[desktopAgent] == a.Agent && (t.Foreground == nil || t.Labels[desktopPID] == "") {
			if wantEP != "" && t.Labels[desktopEndpoint] != "" && t.Labels[desktopEndpoint] != wantEP {
				continue
			}
			return "", fmt.Errorf("terminal %s is already starting or recovering this conversation", t.Address)
		}
	}
	if strings.TrimSpace(a.Command) == "" {
		return "", errors.New("empty Herdr Desktop command")
	}
	cfg, err := config.Load()
	if err != nil {
		return "", err
	}
	if a.Dir == "" && a.Endpoint == "" && remoteEndpointUsesRelativePaths(cfg, a.Agent) {
		wd, wdErr := os.Getwd()
		if wdErr != nil || wd == "" {
			return "", fmt.Errorf("resolve working directory for remote Herdr Desktop launch %q: %w", a.Agent, wdErr)
		}
		a.Dir = wd
	}
	argv := shell.CommandArgv(a.Command)
	if !cfg.MuxCloseOnExit {
		if runtime.GOOS == "windows" {
			argv = shell.CommandArgv(a.Command + "\nhc label $env:HC_TERMINAL_ID ax.session= ax.foreground= ax.endpoint=\n& " + shell.QuotePwsh(argv[0]) + " -NoLogo -NoExit")
		} else {
			argv = append([]string{"/bin/sh", "-c", `"$@"; hc label "$HC_TERMINAL_ID" ax.session= ax.foreground= ax.endpoint= >/dev/null 2>&1; exec "${SHELL:-/bin/sh}" -l`, "ax"}, argv...)
		}
	}
	args := desktopArgs{"argv": argv, "labels": labels, "no_parent": true, "keep": true}
	if a.Dir != "" {
		args["cwd"] = a.Dir
	}
	var t desktopTerminal
	if err := desktopCore("terminal.run", args, &t); err != nil {
		return "", fmt.Errorf("Herdr Desktop launch unconfirmed. Check the Target before retrying: %w", err)
	}
	if !desktopAddress(t.Address) {
		return "", errors.New("Herdr Core did not start a live local terminal")
	}
	if t.State != "live" {
		return "", fmt.Errorf("Herdr Core did not confirm whether terminal %s is live", t.Address)
	}
	return t.Address, nil
}

func (d desktop) relocate(s desktopSnapshot, id string, src, dst Location, a AgentPlacement, labels map[string]string, hosts []config.Host, wantEP string, endpointChanged bool) error {
	agent := a.Agent
	t, ok := s.terminals[id]
	if !ok || t.Foreground == nil {
		return errors.New("Herdr Desktop agent process disappeared")
	}
	verifyDesktopLocal := func(snap desktopSnapshot, fgPID int) bool {
		cfg := config.Default()
		if loaded, cErr := config.Load(); cErr == nil {
			cfg = loaded
		}
		names := cfg.HarnessNames()
		var curPane Pane
		foundPane := false
		for _, p := range snap.Panes {
			if p.ID == id {
				curPane = p
				foundPane = true
				break
			}
		}
		if a.VerifyScreen != nil {
			if !foundPane {
				return false
			}
			if curPane.SessionVerified {
				return curPane.SessionID == agent
			}
			if isCodexPaneForConfig(curPane, names, cfg.Harnesses) && a.NativePID > 0 && fgPID == a.NativePID {
				if text, sErr := d.ReadScreen(id); sErr == nil && a.VerifyScreen(text, curPane.Cwd) {
					return true
				}
			}
			return false
		}
		if foundPane {
			if isOpenCodePaneForConfig(curPane, names, cfg.Harnesses) {
				if fgPID <= 0 {
					return false
				}
				if active, observed := live.OpenCodeRoute(fgPID); observed && active != agent {
					return false
				}
				if curPane.SessionID == "" {
					return false
				}
			}
			if isFormatPaneForConfig(curPane, names, cfg.Harnesses, "pi") || curPane.Agent == "pi" {
				if launch, active, fresh := live.PiRouteStatus(fgPID); launch != "" && (!fresh || active != agent) {
					return false
				}
				if curPane.SessionID == "" {
					return false
				}
			}
			if a.Harness != "" && !curPane.SessionVerified && !PaneCmdMayOwnHarnessForConfig(curPane, a.Harness, names, cfg.Harnesses) {
				return false
			}
			if curPane.SessionID == agent {
				return true
			}
			if curPane.SessionID != "" && curPane.SessionID != agent {
				return false
			}
		}
		if p, identified := SessionPane(snap.Panes, agent); identified && p.ID == id {
			if a.Harness != "" && !p.SessionVerified && !PaneCmdMayOwnHarnessForConfig(p, a.Harness, names, cfg.Harnesses) {
				return false
			}
			return true
		}
		if !foundPane {
			return false
		}
		var fgArgv []string
		if term, okT := snap.terminals[id]; okT && term.Foreground != nil {
			fgArgv = term.Foreground.Argv
		}
		entry := live.Snapshot()[agent]
		return PaneMatchesRegisteredEntryWithArgv(curPane, fgArgv, entry, a.Harness, names, cfg.Harnesses)
	}
	if a.NativePID != 0 && t.Foreground.PID != a.NativePID {
		return errors.New("Herdr Desktop agent process changed")
	}
	if agent != "" {
		if strings.Contains(agent, "/") {
			if a.Endpoint != "" && t.Labels[desktopEndpoint] != "" && t.Labels[desktopEndpoint] != a.Endpoint {
				return errors.New("Herdr Desktop agent terminal endpoint changed")
			}
			if p, identified := liveSessionPaneForEndpointHosts(s.Inventory, agent, wantEP, endpointChanged, hosts); !identified || p.ID != id {
				return errors.New("cannot verify the Herdr Desktop agent process")
			}
		} else if !verifyDesktopLocal(s, t.Foreground.PID) {
			return errors.New("cannot verify the Herdr Desktop agent process")
		}
	}
	pid := strconv.Itoa(t.Foreground.PID)
	if agent != "" && (t.Labels[desktopAgent] != agent || t.Labels[desktopPID] != pid) {
		if err := desktopCore("terminal.label", desktopArgs{"terminal": id, "labels": map[string]string{desktopAgent: agent, desktopPID: pid}}, nil); err != nil {
			return err
		}
	}
	if src.Key() == dst.Key() {
		return nil
	}
	if src.WindowID != "" {
		if err := desktopAction("terminal.park", desktopArgs{"terminal": id}, nil); err != nil {
			return err
		}
		parked, err := d.waitLocation(id, func(now desktopSnapshot) bool {
			_, visible := now.shown[id]
			return !visible && now.terminals[id].Labels["herdr.space"] == ""
		})
		if err != nil {
			return d.recoverMove(id, src, fmt.Errorf("parking terminal: %w", err))
		}
		pt, stillExists := parked.terminals[id]
		if !stillExists || pt.Foreground == nil || pt.Foreground.PID != t.Foreground.PID {
			return d.recoverMove(id, src, errors.New("Herdr Desktop agent process changed during move"))
		}
		if agent != "" {
			if strings.Contains(agent, "/") {
				if p, identified := liveSessionPaneForEndpointHosts(parked.Inventory, agent, wantEP, endpointChanged, hosts); !identified || p.ID != id {
					return d.recoverMove(id, src, errors.New("Herdr Desktop agent process changed during move"))
				}
			} else if !verifyDesktopLocal(parked, pt.Foreground.PID) {
				return d.recoverMove(id, src, errors.New("Herdr Desktop agent process changed during move"))
			}
		}
	}
	if agent != "" {
		labels[desktopPID] = pid
		if ep := strings.TrimSpace(t.Labels[desktopEndpoint]); ep != "" {
			labels[desktopEndpoint] = ep
		}
	} else {
		delete(labels, desktopAgent)
		delete(labels, desktopEndpoint)
	}
	if err := desktopCore("terminal.label", desktopArgs{"terminal": id, "labels": labels}, nil); err != nil {
		return d.recoverMove(id, src, err)
	}
	return nil
}

func (d desktop) recoverMove(id string, src Location, cause error) error {
	if src.WindowID == "" {
		return fmt.Errorf("terminal %s: %w", id, cause)
	}
	s, err := d.snapshot()
	if err != nil || s.shown[id].WindowID != "" {
		return fmt.Errorf("terminal %s: %w", id, errors.Join(cause, err))
	}
	_, spaceExists := s.Windows[(Location{Instance: src.Instance, SessionID: src.SessionID}).Key()]
	_, tabExists := s.Windows[src.Key()]
	labels := map[string]string{"herdr.space": src.SessionID, "herdr.tab": src.WindowID}
	err = desktopCore("terminal.label", desktopArgs{"terminal": id, "labels": labels}, nil)
	if err == nil {
		_, err = d.waitLocation(id, func(now desktopSnapshot) bool { return now.shown[id].Key() == src.Key() })
	}
	if err == nil && !spaceExists {
		err = desktopAction("space.rename", desktopArgs{"id": src.SessionID, "name": src.Session}, nil)
	}
	if err == nil && !tabExists {
		err = desktopAction("tab.rename", desktopArgs{"id": src.WindowID, "name": src.Window}, nil)
	}
	if err != nil {
		return fmt.Errorf("terminal %s: %w; restore original location: %v", id, cause, err)
	}
	return fmt.Errorf("terminal %s returned to %s / %s: %w", id, src.Session, src.Window, cause)
}
