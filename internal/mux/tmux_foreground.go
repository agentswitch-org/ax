package mux

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

const psForegroundTimeout = 3 * time.Second

var museBinary = regexp.MustCompile(`^muse-bin-[0-9]+(\.[0-9]+)+(-R[0-9]+(\.[0-9]+)*)?$`)
var ttyRow = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(-?\d+)\s+(.+)$`)
var batchTTYRow = regexp.MustCompile(`^\s*(\S+)\s+(\d+)\s+(\d+)\s+(-?\d+)\s+(.+)$`)

func normalizeTTYName(tty string) string {
	t := strings.TrimPrefix(strings.TrimSpace(tty), "/dev/")
	return strings.TrimPrefix(t, "tty")
}

func unwrapEnvFields(fields []string) []string {
	i := 0
	for i < len(fields) {
		bin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(fields[i]))), ".exe")
		if bin == "env" {
			i++
			for i < len(fields) {
				arg := fields[i]
				if arg == "--" {
					i++
					break
				}
				if arg == "-i" || arg == "-" || arg == "-0" || arg == "-v" {
					i++
					continue
				}
				if (arg == "-u" || arg == "-C" || arg == "-S" || arg == "-P") && i+1 < len(fields) {
					i += 2
					continue
				}
				if strings.HasPrefix(arg, "-u") || strings.HasPrefix(arg, "-C") {
					i++
					continue
				}
				if strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-") {
					i++
					continue
				}
				break
			}
			continue
		}
		if strings.Contains(fields[i], "=") && !strings.HasPrefix(fields[i], "-") {
			i++
			continue
		}
		break
	}
	if i >= len(fields) {
		return fields
	}
	return fields[i:]
}

func prepareTmuxForeground(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool) {
	host, id, qualified := strings.Cut(p.Tag, "/")
	if qualified && id != "" {
		for _, h := range hosts {
			if h.Name != host {
				continue
			}
			if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
				execFields := unwrapEnvFields(fields)
				p.SessionID = ""
				attach = strings.Join(append(execFields, h.AXWords("attach", id)...), " ")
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
	needPS = checkNative || checkAgy || checkGrok || attach != "" || interpreter(p.Cmd) || p.Cmd == "muse" || strings.HasPrefix(p.Cmd, "muse-bin-")
	return attach, needPS
}

func applyTmuxForegroundListing(p *Pane, listing string, names map[string]bool, attach string) {
	pid, name := foregroundClient(listing, p.Cmd, names, attach)
	if name == "" {
		return
	}
	p.Agent, p.PID = name, pid
	if name == "opencode" {
		p.SessionID = paneSessionID(*p, names, true)
	}
	if attach != "" {
		attachFields := strings.Fields(attach)
		if len(attachFields) > 0 && name == filepath.Base(attachFields[0]) {
			host, _, _ := strings.Cut(p.Tag, "/")
			label := strings.ToUpper(name)
			if name == "ssh" {
				label = "SSH"
			}
			p.SessionID, p.AgentName = p.Tag, host+" · "+label
		}
	}
}

func runPSForTTYs(ttys []string, withTTYCol bool) (string, error) {
	cols := "pid=,pgid=,tpgid=,args="
	if withTTYCol {
		cols = "tty=," + cols
	}
	ctx, cancel := context.WithTimeout(context.Background(), psForegroundTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "ps", "-ww", "-t", strings.Join(ttys, ","), "-o", cols).Output()
	return string(out), err
}

func inspectTmuxForegroundBatch(panes []Pane, ttys []string, names map[string]bool, hosts []config.Host) {
	type pending struct {
		idx    int
		tty    string
		norm   string
		attach string
	}
	var want []pending
	seen := map[string]bool{}
	var ttyArgs []string
	for i := range panes {
		attach, needPS := prepareTmuxForeground(&panes[i], names, hosts)
		if !needPS || i >= len(ttys) || !strings.HasPrefix(ttys[i], "/dev/") {
			continue
		}
		short := strings.TrimPrefix(ttys[i], "/dev/")
		want = append(want, pending{idx: i, tty: short, norm: normalizeTTYName(short), attach: attach})
		if !seen[short] {
			seen[short] = true
			ttyArgs = append(ttyArgs, short)
		}
	}
	if len(want) == 0 {
		return
	}
	if len(ttyArgs) == 1 {
		out, err := runPSForTTYs(ttyArgs, false)
		if err != nil {
			return
		}
		for _, w := range want {
			applyTmuxForegroundListing(&panes[w.idx], out, names, w.attach)
		}
		return
	}
	if out, err := runPSForTTYs(ttyArgs, true); err == nil {
		grouped := map[string]*strings.Builder{}
		for line := range strings.SplitSeq(out, "\n") {
			f := batchTTYRow.FindStringSubmatch(line)
			if f == nil {
				continue
			}
			norm := normalizeTTYName(f[1])
			b := grouped[norm]
			if b == nil {
				b = &strings.Builder{}
				grouped[norm] = b
			}
			b.WriteString(f[2])
			b.WriteByte(' ')
			b.WriteString(f[3])
			b.WriteByte(' ')
			b.WriteString(f[4])
			b.WriteByte(' ')
			b.WriteString(f[5])
			b.WriteByte('\n')
		}
		for _, w := range want {
			if b := grouped[w.norm]; b != nil {
				applyTmuxForegroundListing(&panes[w.idx], b.String(), names, w.attach)
			}
		}
		return
	}
	// Fallback per-tty if a disappearing tty caused the batched ps call to error.
	byTTY := map[string]string{}
	for _, w := range want {
		listing, ok := byTTY[w.tty]
		if !ok {
			out, err := runPSForTTYs([]string{w.tty}, false)
			if err == nil {
				listing = out
			}
			byTTY[w.tty] = listing
		}
		if listing != "" {
			applyTmuxForegroundListing(&panes[w.idx], listing, names, w.attach)
		}
	}
}

// ps renders argv with spaces. The SSH match uses the exact configured
// endpoint and quoted remote executable, verb and ID generated for launch.
func foregroundClient(listing, paneCmd string, names map[string]bool, attach string) (int, string) {
	var pid int
	var agent string
	attachCmd := ""
	if af := strings.Fields(attach); len(af) > 0 {
		attachCmd = filepath.Base(af[0])
	}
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
		case attachCmd != "" && cmd == attachCmd:
			if f[4] == attach || strings.HasPrefix(f[4], attach+" ") {
				name = attachCmd
			}
		case (paneCmd == "codex" || paneCmd == "claude" || paneCmd == "opencode" || paneCmd == "pi") && cmd == paneCmd && names[cmd]:
			name = cmd
		case paneCmd == "agy" && cmd == "agy" && names["agy"]:
			name = "agy"
		case names["grok"] && live.IsGrokBinary(cmd):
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
