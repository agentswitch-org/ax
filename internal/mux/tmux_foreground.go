package mux

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
)

var museBinary = regexp.MustCompile(`^muse-bin-[0-9]+(\.[0-9]+)+(-R[0-9]+(\.[0-9]+)*)?$`)
var grokBinary = regexp.MustCompile(`^grok-[0-9]+(\.[0-9]+)+-(macos|linux|windows)-(aarch64|arm64|x86_64|amd64)(\.exe)?$`)
var ttyRow = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(-?\d+)\s+(.+)$`)

// A pane's root PID and tmux's shortened command may both describe a shell,
// rather than its foreground client. Match the configured attach route, not an
// ID in the shell wrapper, a window title, or a host with a similar name.
func inspectTmuxForeground(p *Pane, tty string, names map[string]bool, hosts []config.Host) {
	host, id, qualified := strings.Cut(p.Tag, "/")
	var attach string
	if qualified && id != "" {
		for _, h := range hosts {
			if h.Name != host {
				continue
			}
			if fields, ssh, err := h.TransportFields(true); err == nil && ssh {
				p.SessionID = "" // stale unless the foreground SSH agrees
				attach = strings.Join(append(fields, h.AXWords("attach", id)...), " ")
			}
			break
		}
	}
	// tmux may truncate the versioned executable name. Use that only as
	// a reason to inspect the tty, never to infer the conversation ID.
	checkGrok := names["grok"] && (p.Cmd == "grok" || strings.HasPrefix(p.Cmd, "grok-") || p.Shell() && strings.Contains(p.Start, "grok"))
	if checkGrok && !p.Shell() && attach == "" {
		p.SessionID = ""
	} // Grok's launch ID can outlive /resume or /new
	checkAgy := p.Cmd == "agy" && names["agy"]
	checkNative := names[p.Cmd] && (p.Cmd == "codex" || p.Cmd == "claude" || p.Cmd == "opencode" || p.Cmd == "pi")
	if !checkNative && !checkAgy && !checkGrok && attach == "" && !interpreter(p.Cmd) && p.Cmd != "muse" && !strings.HasPrefix(p.Cmd, "muse-bin-") {
		return
	}
	if !strings.HasPrefix(tty, "/dev/") {
		return
	}
	out, err := exec.Command("ps", "-ww", "-t", strings.TrimPrefix(tty, "/dev/"), "-o", "pid=,pgid=,tpgid=,args=").Output()
	if err != nil {
		return
	}
	pid, name := foregroundClient(string(out), p.Cmd, names, attach)
	if name == "" {
		return
	}
	p.Agent, p.PID = name, pid
	if name == "opencode" {
		p.SessionID = paneSessionID(*p, names, true)
	}
	if name == "ssh" && attach != "" {
		p.SessionID, p.AgentName = p.Tag, host+" · SSH"
	}
}

// ps renders argv with spaces. The SSH match uses the exact configured
// endpoint and quoted remote executable, verb and ID generated for launch.
func foregroundClient(listing, paneCmd string, names map[string]bool, attach string) (int, string) {
	var pid int
	var agent string
	for line := range strings.SplitSeq(listing, "\n") {
		f := ttyRow.FindStringSubmatch(line)
		if f == nil || f[2] != f[3] {
			continue
		}
		argv := strings.Fields(f[4])
		if len(argv) == 0 {
			continue
		}
		cmd := filepath.Base(argv[0])
		name := ""
		switch {
		case cmd == "ssh":
			if attach != "" && (f[4] == attach || strings.HasPrefix(f[4], attach+" ")) {
				name = "ssh"
			}
		case (paneCmd == "codex" || paneCmd == "claude" || paneCmd == "opencode" || paneCmd == "pi") && cmd == paneCmd && names[cmd]:
			name = cmd
		case paneCmd == "agy" && cmd == "agy" && names["agy"]:
			name = "agy"
		case names["grok"] && (cmd == "grok" || grokBinary.MatchString(cmd)):
			name = "grok"
		case cmd == "muse" || museBinary.MatchString(cmd):
			name = "muse"
		case interpreter(paneCmd):
			if interpreter(cmd) && len(argv) > 1 {
				cmd = filepath.Base(argv[1])
			}
			if names[cmd] {
				name = cmd
			}
		}
		if name == "" {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n <= 0 || pid != 0 {
			return 0, ""
		}
		pid, agent = n, name
	}
	return pid, agent
}
