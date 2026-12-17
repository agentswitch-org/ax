package mux

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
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

func finalRawShellArgv(start string) []string {
	if strings.TrimSpace(start) == "" {
		return nil
	}
	commands, err := shell.RawCommands(start)
	if err != nil || len(commands) == 0 {
		return nil
	}
	return commands[len(commands)-1]
}

func startMatchesFullTransport(start string, fields []string, h config.Host, remoteID string) bool {
	argv := finalRawShellArgv(start)
	if len(fields) == 0 || len(argv) <= len(fields) {
		return false
	}
	wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(fields[0]))), ".exe")
	gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(argv[0]))), ".exe")
	if gotBin != wantBin || !slices.Equal(argv[1:len(fields)], fields[1:]) {
		return false
	}
	rest := argv[len(fields):]
	checkSeq := func(got, want []string, yoloWord string) bool {
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			return false
		}
		extra := got[len(want):]
		return len(extra) == 0 || (len(extra) == 1 && (extra[0] == "--yolo" || (yoloWord != "" && extra[0] == yoloWord)))
	}
	axWords := h.AXWords("attach", remoteID)
	yoloWords := h.AXWords("--yolo")
	yoloWord := ""
	if len(yoloWords) > 0 {
		yoloWord = yoloWords[len(yoloWords)-1]
	}
	plainWords := []string{cmp.Or(h.Ax, "ax"), "attach", remoteID}
	if checkSeq(rest, axWords, yoloWord) || checkSeq(rest, plainWords, yoloWord) {
		return true
	}
	if len(rest) == 1 {
		if inner, err := shell.Split(rest[0]); err == nil && checkSeq(inner, plainWords, "") {
			return true
		}
	}
	return false
}

func RemoteEndpointTag(h config.Host) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:8])
}

func remoteEndpointTagForSession(cfg config.Config, sessionID string) string {
	host, id, ok := strings.Cut(sessionID, "/")
	if !ok || host == "" || id == "" {
		return ""
	}
	for _, h := range hostreg.Merge(cfg.Hosts) {
		if h.Name == host {
			return RemoteEndpointTag(h)
		}
	}
	return ""
}

func startHasDifferentEnvTransport(start string, fields, execFields []string, h config.Host, remoteID string) bool {
	if len(execFields) >= len(fields) {
		return false
	}
	argv := finalRawShellArgv(start)
	if len(argv) == 0 {
		return false
	}
	argvExec := unwrapEnvFields(argv)
	if len(argvExec) == len(argv) {
		return false
	}
	if startMatchesFullTransport(start, fields, h, remoteID) {
		return false
	}
	if len(argvExec) <= len(execFields) {
		return false
	}
	wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(execFields[0]))), ".exe")
	gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(argvExec[0]))), ".exe")
	if gotBin != wantBin || !slices.Equal(argvExec[1:len(execFields)], execFields[1:]) {
		return false
	}
	return remoteAttachTailMatchesSlice(argvExec[len(execFields):], h, remoteID)
}

func remoteAttachTailMatchesSlice(rest []string, h config.Host, remoteID string) bool {
	checkSeq := func(got, want []string, yoloWord string) bool {
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			return false
		}
		extra := got[len(want):]
		return len(extra) == 0 || (len(extra) == 1 && (extra[0] == "--yolo" || (yoloWord != "" && extra[0] == yoloWord)))
	}
	axWords := h.AXWords("attach", remoteID)
	yoloWords := h.AXWords("--yolo")
	yoloWord := ""
	if len(yoloWords) > 0 {
		yoloWord = yoloWords[len(yoloWords)-1]
	}
	plainWords := []string{cmp.Or(h.Ax, "ax"), "attach", remoteID}
	if checkSeq(rest, axWords, yoloWord) || checkSeq(rest, plainWords, yoloWord) {
		return true
	}
	if len(rest) == 1 {
		if inner, err := shell.Split(rest[0]); err == nil && checkSeq(inner, plainWords, "") {
			return true
		}
	}
	return false
}

func prepareTmuxForeground(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool) {
	attach, needPS, _ = prepareTmuxForegroundEx(p, names, hosts)
	return attach, needPS
}

func prepareTmuxForegroundEx(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool, envUnverified bool) {
	host, id, qualified := strings.Cut(p.Tag, "/")
	if qualified && id != "" {
		for _, h := range hosts {
			if h.Name != host {
				continue
			}
			if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
				execFields := unwrapEnvFields(fields)
				p.SessionID = ""
				wantEP := RemoteEndpointTag(h)
				epMismatch := p.Endpoint != "" && wantEP != "" && p.Endpoint != wantEP
				if !epMismatch {
					if len(execFields) == len(fields) || (p.Endpoint != "" && p.Endpoint == wantEP) || (p.Endpoint == "" && startMatchesFullTransport(p.Start, fields, h, id)) {
						attach = strings.Join(append(execFields, h.AXWords("attach", id)...), " ")
					} else if p.Endpoint == "" && !startHasDifferentEnvTransport(p.Start, fields, execFields, h, id) {
						attach = strings.Join(append(execFields, h.AXWords("attach", id)...), " ")
						envUnverified = true
					}
				}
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
	return attach, needPS, envUnverified
}

func applyTmuxForegroundListing(p *Pane, listing string, names map[string]bool, attach string) {
	pid, name := foregroundClient(listing, p.Cmd, names, attach)
	if name == "" {
		return
	}
	p.Agent, p.PID = name, pid
	if isOpenCodePane(*p, names) || (p.SessionID == "" && p.Tag != "" && !strings.Contains(p.Tag, "/") && name != "grok") {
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

func hasForegroundTTYRow(listing string) bool {
	for line := range strings.SplitSeq(listing, "\n") {
		f := ttyRow.FindStringSubmatch(line)
		if f != nil && f[2] == f[3] {
			return true
		}
	}
	return false
}

func inspectTmuxForegroundBatch(panes []Pane, ttys []string, names map[string]bool, hosts []config.Host) map[string]bool {
	type pending struct {
		idx           int
		tty           string
		norm          string
		attach        string
		envUnverified bool
	}
	var want []pending
	seen := map[string]bool{}
	var ttyArgs []string
	var unverified map[string]bool
	markUnverified := func(tag string) {
		if tag == "" {
			return
		}
		if unverified == nil {
			unverified = map[string]bool{}
		}
		unverified[tag] = true
	}
	applyPending := func(w pending, listing string) {
		if w.envUnverified {
			_, name := foregroundClient(listing, panes[w.idx].Cmd, names, w.attach)
			attachFields := strings.Fields(w.attach)
			if name != "" && len(attachFields) > 0 && name == filepath.Base(attachFields[0]) {
				markUnverified(panes[w.idx].Tag)
			}
			return
		}
		applyTmuxForegroundListing(&panes[w.idx], listing, names, w.attach)
	}
	for i := range panes {
		attach, needPS, envUnverified := prepareTmuxForegroundEx(&panes[i], names, hosts)
		if !needPS {
			continue
		}
		if i >= len(ttys) || !strings.HasPrefix(ttys[i], "/dev/") {
			if attach != "" {
				markUnverified(panes[i].Tag)
			}
			continue
		}
		short := strings.TrimPrefix(ttys[i], "/dev/")
		want = append(want, pending{idx: i, tty: short, norm: normalizeTTYName(short), attach: attach, envUnverified: envUnverified})
		if !seen[short] {
			seen[short] = true
			ttyArgs = append(ttyArgs, short)
		}
	}
	if len(want) == 0 {
		return unverified
	}
	var retry []pending
	if len(ttyArgs) == 1 {
		retry = want
	} else if out, err := runPSForTTYs(ttyArgs, true); err == nil {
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
			if b := grouped[w.norm]; b != nil && hasForegroundTTYRow(b.String()) {
				applyPending(w, b.String())
			} else {
				retry = append(retry, w)
			}
		}
	} else {
		retry = want
	}
	if len(retry) == 0 {
		return unverified
	}
	byTTY := map[string]string{}
	byErr := map[string]bool{}
	for _, w := range retry {
		listing, ok := byTTY[w.tty]
		if !ok && !byErr[w.tty] {
			out, err := runPSForTTYs([]string{w.tty}, false)
			if err == nil && hasForegroundTTYRow(out) {
				listing = out
				byTTY[w.tty] = listing
			} else {
				byErr[w.tty] = true
			}
		}
		if byErr[w.tty] {
			if w.attach != "" {
				markUnverified(panes[w.idx].Tag)
			}
			continue
		}
		applyPending(w, listing)
	}
	return unverified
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
