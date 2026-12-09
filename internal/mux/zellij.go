package mux

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/shell"
)

type zellij struct{}

func (zellij) Active() bool     { return os.Getenv("ZELLIJ") != "" }
func (zellij) HasWindows() bool { return true }

func (zellij) Open(dir, title, cmd, sessionID, target string, focus bool) error {
	if err := exec.Command("zellij", openTabArgs(prefixName(title), dir)...).Run(); err != nil {
		return err
	}
	if cmd == "" {
		return nil
	}

	return exec.Command("zellij", runPaneArgs(sessionID, dir, cmd)...).Run()
}

func (zellij) Panes() []Pane {
	out, err := exec.Command("zellij", "action", "dump-layout").Output()
	if err != nil {
		return nil
	}
	return identifyPanes(parseLayout(string(out), os.Getenv("ZELLIJ_SESSION_NAME")), false)
}

func (zellij) Focus(window string) error {
	return exec.Command("zellij", focusArgs(window)...).Run()
}

func (z zellij) focusSession(sessionID string) error {
	p, ok := SessionPane(z.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("session %q not open in zellij", sessionID)
	}
	return z.Focus(p.Target())
}

func (z zellij) Send(sessionID, text string, enter bool) error {
	if err := z.focusSession(sessionID); err != nil {
		return err
	}
	if text != "" {
		if err := exec.Command("zellij", writeCharsArgs(text)...).Run(); err != nil {
			return err
		}
	}
	if enter {
		return exec.Command("zellij", writeBytesArgs("13")...).Run()
	}
	return nil
}

func (z zellij) Interrupt(sessionID string) error {
	if err := z.focusSession(sessionID); err != nil {
		return err
	}
	return exec.Command("zellij", writeBytesArgs("3")...).Run()
}

func (z zellij) PaneTail(sessionID string, lines int) string {
	if err := z.focusSession(sessionID); err != nil {
		return ""
	}
	f, err := os.CreateTemp("", "ax-dump-*")
	if err != nil {
		return ""
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)
	if err := exec.Command("zellij", dumpScreenArgs(path)...).Run(); err != nil {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return tailLines(string(data), lines)
}

func (zellij) MoveWindow(sessionID, target string) error {
	return fmt.Errorf("zellij backend cannot move %s: moving a tab between sessions has no CLI verb", sessionID)
}

func (z zellij) CloseWindow(sessionID string) error {
	p, ok := SessionPane(z.Panes(), sessionID)
	if !ok {
		return fmt.Errorf("no tab running %s", sessionID)
	}
	if err := z.Focus(p.Target()); err != nil {
		return err
	}
	return exec.Command("zellij", "action", "close-tab").Run()
}

func openTabArgs(title, dir string) []string {
	args := []string{"action", "new-tab"}
	if title != "" {
		args = append(args, "--name", title)
	}
	if dir != "" {
		args = append(args, "--cwd", dir)
	}
	return args
}

func runPaneArgs(sessionID, dir, cmd string) []string {
	args := []string{"run", "--in-place", "--close-on-exit"}
	if sessionID != "" {
		args = append(args, "--name", sessionID)
	}
	if dir != "" {
		args = append(args, "--cwd", dir)
	}

	tail := append([]string{"--"}, shell.Prefix()...)
	return append(args, append(tail, cmd)...)
}

func focusArgs(tab string) []string {
	return []string{"action", "go-to-tab-name", tab}
}

func writeCharsArgs(text string) []string {
	return []string{"action", "write-chars", "--", text}
}

func writeBytesArgs(bytes ...string) []string {
	return append([]string{"action", "write"}, bytes...)
}

func dumpScreenArgs(path string) []string {
	return []string{"action", "dump-screen", "--path", path}
}

func tailLines(s string, n int) string {
	if n <= 0 {
		return ""
	}
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n")
}

const kdlString = `"(?:\\.|[^"\\])*"`

var (
	kdlTabRe      = regexp.MustCompile(`^\s*tab\b`)
	kdlPaneRe     = regexp.MustCompile(`^\s*pane\b`)
	kdlAttrRe     = regexp.MustCompile(`(\w+)=(` + kdlString + `)`)
	kdlArgsRe     = regexp.MustCompile(`^\s*args\b(.*)$`)
	kdlQuoted     = regexp.MustCompile(kdlString)
	kdlTemplateRe = regexp.MustCompile(`^\s*(new_tab_template|swap_tiled_layout|swap_floating_layout)\b`)
)

func parseLayout(kdl, session string) []Pane {
	var panes []Pane
	tab := ""
	paneIdx := 0
	cur := -1
	for _, line := range strings.Split(kdl, "\n") {
		if kdlTemplateRe.MatchString(line) {
			break
		}
		switch {
		case kdlTabRe.MatchString(line):
			tab = attr(line, "name")
			paneIdx = 0
			cur = -1
		case kdlPaneRe.MatchString(line):
			name := attr(line, "name")
			cmd := attr(line, "command")
			locator := session + ":" + tab + "." + strconv.Itoa(paneIdx)
			panes = append(panes, Pane{
				Window:  tab,
				Locator: locator,
				Tag:     name,
				Cmd:     cmd,
				Cwd:     attr(line, "cwd"),
				Start:   shell.QuotePosix(cmd),
			})
			cur = len(panes) - 1
			paneIdx++
		default:
			if m := kdlArgsRe.FindStringSubmatch(line); m != nil && cur >= 0 {
				var parts []string
				for _, q := range kdlQuoted.FindAllString(m[1], -1) {
					value, err := strconv.Unquote(q)
					if err != nil {
						panes[cur].Start, parts = "", nil
						break
					}
					parts = append(parts, shell.QuotePosix(value))
				}
				if len(parts) > 0 {
					panes[cur].Start = strings.TrimSpace(panes[cur].Start + " " + strings.Join(parts, " "))
				}
			}
		}
	}
	return panes
}

func attr(line, key string) string {
	for _, m := range kdlAttrRe.FindAllStringSubmatch(line, -1) {
		if m[1] == key {
			value, _ := strconv.Unquote(m[2])
			return value
		}
	}
	return ""
}
