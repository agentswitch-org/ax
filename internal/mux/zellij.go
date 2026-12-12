package mux

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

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

func zellijOutput(session string, args ...string) (string, error) {
	out, err := zellijText(session, args...)
	return strings.TrimSpace(out), err
}

func zellijText(session string, args ...string) (string, error) {
	if session != "" {
		args = append([]string{"--session", session}, args...)
	}
	out, err := exec.Command("zellij", args...).Output()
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

func (z zellij) Open(dir, title, command, sessionID, target string, focus bool) error {
	return z.open(dir, prefixName(title), command, sessionID, prefixName(target), true, focus)
}

func (z zellij) LaunchInParent(parent Location, a AgentPlacement) error {
	if parent.SessionID == "" && parent.Session != "" && a.ExactTitle && parent.WindowID == "" {
		return z.launchNewPath(parent.Session, a)
	}
	if parent.SessionID == "" || parent.SessionID != parent.Session || parent.WindowID != "" {
		return errors.New("invalid Zellij session destination")
	}
	// Use the selected native ID verbatim: no project prefix, recreation, or
	// fallback to the caller's session if the selected parent disappeared.
	title := a.Title
	if !a.ExactTitle {
		title = prefixName(title)
	}
	return z.open(a.Dir, title, a.Command, a.Agent, parent.SessionID, false, true)
}

func (z zellij) open(dir, title, command, sessionID, owner string, allowCreateOwner, focus bool) error {
	if strings.TrimSpace(command) == "" {
		return fmt.Errorf("refusing to open empty zellij command for session %s", sessionID)
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	help, err := zellijOutput("", "action", "new-pane", "--help")
	if err != nil {
		return err
	}
	if !strings.Contains(help, "--pane-id") || !strings.Contains(help, "--no-focus") {
		return fmt.Errorf("opening sessions requires Zellij 0.46 or newer for exact pane targeting and background tabs")
	}
	current := os.Getenv("ZELLIJ_SESSION_NAME")
	if current == "" {
		return fmt.Errorf("run inside Zellij to open a session")
	}
	created, cleanup := false, true
	tab := -1
	defer func() {
		if !cleanup {
			return
		}
		var err error
		if created {
			_, err = zellijOutput("", "kill-session", owner)
		} else if tab >= 0 {
			_, err = zellijOutput(owner, "action", "close-tab-by-id", strconv.Itoa(tab))
		}
		if err != nil {
			axlog.Printf("zellij cleanup: %v", err)
		}
	}()
	if owner == "" {
		owner = current
	} else {
		names, err := zellijSessions()
		if err != nil {
			return err
		}
		found := false
		for _, name := range names {
			found = found || name == owner
		}
		if !found {
			if !allowCreateOwner {
				return fmt.Errorf("Zellij parent %q no longer exists", owner)
			}
			spawn := exec.Command("zellij", "attach", "--create-background", owner)
			spawn.Dir = dir
			if out, err := spawn.CombinedOutput(); err != nil {
				return fmt.Errorf("zellij create session: %w: %s", err, out)
			}
			created = true
		}
	}
	if !created {
		args := []string{"action", "new-tab", "--no-focus", "--name", title}
		if dir != "" {
			args = append(args, "--cwd", dir)
		}
		out, err := zellijOutput(owner, args...)
		if err != nil {
			return err
		}
		id, err := strconv.Atoi(out)
		if err != nil || id < 0 {
			return fmt.Errorf("zellij returned invalid tab ID %q", out)
		}
		tab = id
	}
	var anchor *zellijPane
	deadline := time.Now().Add(3 * time.Second)
	for anchor == nil {
		panes, err := zellijPanes(owner)
		if err != nil && !created {
			return err
		}
		for i := range panes {
			p := &panes[i]
			if (tab < 0 || p.TabID == tab) && !p.Plugin && !p.Exited && !p.Suppressed && (anchor == nil || p.Focused) {
				anchor = p
			}
		}
		if anchor == nil {
			if time.Now().After(deadline) {
				if err != nil {
					return fmt.Errorf("zellij pane inventory: %w", err)
				}
				return fmt.Errorf("zellij did not create a terminal pane in session %q; attach that session before opening another tab", owner)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	if created {
		tab = anchor.TabID
		if _, err := zellijOutput(owner, "action", "rename-tab-by-id", strconv.Itoa(tab), title); err != nil {
			return err
		}
	}
	if focus {
		if err := z.Focus(owner + "/terminal_" + strconv.Itoa(anchor.ID)); err != nil {
			return err
		}
	}
	if err := launchZellijPane(owner, *anchor, AgentPlacement{Dir: dir, Command: command, Agent: sessionID}, cfg); err != nil {
		return err
	}
	cleanup = false
	return nil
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
	if err != nil {
		return err
	}
	if _, _, err := splitZellijTarget(owner + "/" + pane); err != nil {
		return err
	}
	if cfg.MuxCloseOnExit {
		if _, err := zellijOutput(owner, "action", "close-pane", "--pane-id", strconv.Itoa(anchor.ID)); err != nil {
			return err
		}
	}
	rememberPane("zellij", owner, pane, a.Agent)
	return nil
}

func (z zellij) Panes() []Pane {
	inv, _ := z.Inventory()
	return inv.Panes
}

func (zellij) Inventory() (Inventory, error) {
	inv := Inventory{Scope: locationScope("zellij"), Windows: map[string]LocationRecord{}}
	names, err := zellijSessions()
	if err != nil {
		axlog.Printf("zellij sessions: %v", err)
		return inv, err
	}
	cfg, err := config.Load()
	if err != nil {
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
			if args, err := shell.Split(command); err == nil && len(args) > 0 {
				command = filepath.Base(args[0])
			}
			start := strings.TrimPrefix(p.Start, "/bin/sh -c ")
			if start == "" {
				start = p.Command
			}
			tag := ""
			if strings.HasPrefix(p.Title, "ax-session:") {
				tag = strings.TrimPrefix(p.Title, "ax-session:")
			}
			id := name + "/terminal_" + strconv.Itoa(p.ID)
			if name == os.Getenv("ZELLIJ_SESSION_NAME") && strconv.Itoa(p.ID) == os.Getenv("ZELLIJ_PANE_ID") {
				inv.Origin, inv.OriginPane = loc, id
			}
			panes = append(panes, Pane{Location: loc, ID: id,
				Window: name + "/" + strconv.Itoa(p.TabID), Locator: fmt.Sprintf("%s:%s.%d", name, p.TabName, p.ID),
				Tag: tag, Cmd: command, Start: start, Cwd: p.Cwd})
		}
	}
	inv.identify(panes, harnesses)
	return inv, firstErr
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

func (z zellij) NewPane(dst Location, command string) error {
	p, err := zellijLocationPane(dst)
	if err != nil {
		return err
	}
	if p.Cwd == "" {
		return fmt.Errorf("Zellij did not report a working directory for the selected pane")
	}
	args := []string{"action", "new-pane", "--tab-id", dst.WindowID, "--no-focus", "--cwd", p.Cwd}
	if command != "" {
		runner, argv := shell.ExecReplaceArgs(command)
		args = append(args, "--", runner)
		args = append(args, argv[1:]...)
	}
	pane, err := zellijOutput(dst.SessionID, args...)
	if err != nil {
		return err
	}
	return z.Focus(dst.SessionID + "/" + pane)
}

func (z zellij) paneAction(id, action string, args ...string) (string, error) {
	p, ok := SessionPane(z.Panes(), id)
	if !ok {
		return "", fmt.Errorf("session %q not open in zellij", id)
	}
	if isInteractiveShell(p.Cmd) {
		return "", fmt.Errorf("session %q: pane foreground is a shell (%s), not the harness", id, p.Cmd)
	}
	owner, pane, err := splitZellijTarget(p.Target())
	if err != nil {
		return "", err
	}
	return zellijOutput(owner, append([]string{"action", action, "--pane-id", pane}, args...)...)
}

func (z zellij) Send(id, text string, enter bool) error {
	if text != "" {
		action := "write-chars"
		if strings.Contains(text, "\n") {
			action = "paste"
		}
		if _, err := z.paneAction(id, action, "--", text); err != nil {
			return err
		}
	}
	if enter {
		if text != "" {
			time.Sleep(submitDelay)
		}
		_, err := z.paneAction(id, "send-keys", "Enter")
		return err
	}
	if text == "" {
		_, err := z.paneAction(id, "write-chars", "--", "")
		return err
	}
	return nil
}

func (z zellij) Interrupt(id string) error {
	_, err := z.paneAction(id, "send-keys", "Ctrl c")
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
