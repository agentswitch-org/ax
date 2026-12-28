package mux

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
	hostreg "github.com/agentswitch-org/ax/internal/hosts"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/shell"
)

const psForegroundTimeout = 3 * time.Second

var processArgvFn = live.ProcessArgv
var processExePathFn = live.ProcessExePath

var museBinary = regexp.MustCompile(`^muse-bin-[0-9]+(\.[0-9]+)+(-R[0-9]+(\.[0-9]+)*)?$`)
var ttyRow = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(-?\d+)\s+(.+)$`)
var batchTTYRow = regexp.MustCompile(`^\s*(\S+)\s+(\d+)\s+(\d+)\s+(-?\d+)\s+(.+)$`)

func normalizeTTYName(tty string) string {
	t := strings.TrimPrefix(strings.TrimSpace(tty), "/dev/")
	return strings.TrimPrefix(t, "tty")
}

func isEnvBinaryName(tok string) bool {
	return shell.IsEnvBinary(tok)
}

func hasEnvWrapper(fields []string) bool {
	return shell.HasEnvPrefix(fields)
}

func transportUsesDynamicEnv(fields []string) bool {
	res := shell.ParseEnvPrefix(fields, "")
	return res.UsedDynamicEnv || !res.OK
}

func HostTransportUsesDynamicEnv(h config.Host) bool {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return false
	}
	return transportUsesDynamicEnv(fields)
}

func UnwrapEnvFields(fields []string) []string {
	return unwrapEnvFields(fields)
}

func unwrapEnvFields(fields []string) []string {
	res := shell.ParseEnvPrefix(fields, "")
	if !res.OK || len(res.ExecFields) == 0 {
		return fields
	}
	return res.ExecFields
}

func envArgv0Override(fields []string) string {
	res := shell.ParseEnvPrefix(fields, "")
	if !res.OK {
		return ""
	}
	return res.Argv0Override
}

func resolveTransportExePath(wantBin, relWD string, fields []string) (string, bool) {
	if wantBin == "" {
		return "", false
	}
	if filepath.IsAbs(wantBin) {
		return filepath.Clean(wantBin), true
	}
	if isRelativePathToken(wantBin) {
		if relWD == "" {
			return "", false
		}
		return filepath.Clean(filepath.Join(relWD, wantBin)), true
	}
	res := shell.ParseEnvPrefix(fields, "")
	if !res.OK {
		return "", false
	}
	if !res.CustomPath {
		resolved, err := exec.LookPath(wantBin)
		if err != nil || !filepath.IsAbs(resolved) {
			return "", false
		}
		return filepath.Clean(resolved), true
	}
	searchPath := ""
	if res.HasAltPath {
		searchPath = res.AltPath
	} else if res.HasPath {
		searchPath = res.PathValue
	} else {
		return "", false
	}
	for _, dir := range filepath.SplitList(searchPath) {
		if dir == "" || !filepath.IsAbs(dir) {
			if relWD == "" {
				return "", false
			}
			if dir == "" {
				dir = relWD
			} else {
				dir = filepath.Join(relWD, dir)
			}
		}
		cand := filepath.Join(dir, wantBin)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return filepath.Clean(cand), true
		}
	}
	return "", false
}

func verifyArgv0ExeMatch(pid int, wantBin, relWD string, fields []string) (bool, bool) {
	if pid <= 0 {
		return false, true
	}
	exePath := processExePathFn(pid)
	if exePath == "" || !filepath.IsAbs(exePath) {
		return false, true
	}
	wantPath, known := resolveTransportExePath(wantBin, relWD, fields)
	if !known {
		return false, true
	}
	if sameCleanDir(wantPath, exePath) {
		return true, false
	}
	return false, false
}

func finalRawShellArgv(start string) []string {
	if strings.TrimSpace(start) == "" {
		return nil
	}
	argv, ok := shell.FinalRawCommand(start)
	if !ok || len(argv) == 0 {
		return nil
	}
	return argv
}

func sameCleanDir(a, b string) bool {
	ca, cb := strings.TrimSpace(a), strings.TrimSpace(b)
	if ca == "" || cb == "" {
		return false
	}
	ca, cb = filepath.Clean(ca), filepath.Clean(cb)
	if ca == cb {
		return true
	}
	ra, errA := filepath.EvalSymlinks(ca)
	rb, errB := filepath.EvalSymlinks(cb)
	return errA == nil && errB == nil && ra == rb
}

func transportExecMatches(wantBin, gotBin string, allowRelativeMatch bool) bool {
	return transportExecMatchesInDir(wantBin, gotBin, "", allowRelativeMatch)
}

func transportExecMatchesInDir(wantBin, gotBin, relWD string, allowRelativeMatch bool) bool {
	if execPathMatches(wantBin, gotBin) {
		return true
	}
	if allowRelativeMatch && strings.ContainsAny(wantBin, `/\`) && !filepath.IsAbs(wantBin) {
		if strings.ContainsAny(gotBin, `/\`) && !filepath.IsAbs(gotBin) && filepath.Clean(wantBin) == filepath.Clean(gotBin) {
			return true
		}
		wd := strings.TrimSpace(relWD)
		if wd == "" {
			wd, _ = os.Getwd()
		}
		if wd != "" && filepath.IsAbs(gotBin) {
			return filepath.Clean(filepath.Join(wd, wantBin)) == filepath.Clean(gotBin)
		}
	}
	return false
}

func effectiveTransportWD(fields, _ []string, launchWD string) string {
	res := shell.ParseEnvPrefix(fields, launchWD)
	if !res.OK {
		return strings.TrimSpace(launchWD)
	}
	return res.EffectiveWD
}

func RemoteAttachTailMatches(rest []string, h config.Host, remoteID string) bool {
	return remoteAttachTailMatchesSlice(rest, h, remoteID)
}

func startMatchesFullTransport(start string, fields []string, h config.Host, remoteID string) bool {
	return startMatchesFullTransportInDir(start, fields, h, remoteID, "", false)
}

func startMatchesFullTransportInDir(start string, fields []string, h config.Host, remoteID, relWD string, allowRelativeMatch bool) bool {
	return startMatchesFullTransportWithArgv0(start, fields, h, remoteID, relWD, "", allowRelativeMatch)
}

func startMatchesFullTransportWithArgv0(start string, fields []string, h config.Host, remoteID, relWD, argv0Override string, allowRelativeMatch bool) bool {
	argv := finalRawShellArgv(start)
	if len(fields) == 0 || len(argv) <= len(fields) {
		return false
	}
	var binMatch bool
	if argv0Override != "" {
		binMatch = argv[0] == argv0Override
	} else {
		binMatch = transportExecMatchesInDir(fields[0], argv[0], relWD, allowRelativeMatch)
	}
	if !binMatch || !slices.Equal(argv[1:len(fields)], fields[1:]) {
		return false
	}
	return remoteAttachTailMatchesSlice(argv[len(fields):], h, remoteID)
}

func isRelativePathToken(val string) bool {
	return shell.IsRelativePathToken(val)
}

func isDotRelativePathToken(val string) bool {
	v := strings.TrimSpace(val)
	return v == "." || v == ".." || strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") || strings.HasPrefix(v, `.\`) || strings.HasPrefix(v, `..\`)
}

func isPathFlagName(bin, flag string) bool {
	switch flag {
	case "--kubeconfig", "--certificate-authority",
		"--client-certificate", "--client-key", "--config", "--context-file", "--tls-ca-cert":
		return true
	case "-F", "-i", "-S", "-E":
		return bin == "ssh"
	}
	return false
}

func isSSHRelativePathValue(flag byte, val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || filepath.IsAbs(v) || strings.HasPrefix(v, "~") {
		return false
	}
	if (flag == 'F' || flag == 'S') && strings.EqualFold(v, "none") {
		return false
	}
	return true
}

func isSSHPathOptionName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "identityfile", "controlpath", "userknownhostsfile", "globalknownhostsfile",
		"certificatefile", "identityagent", "include", "pkcs11provider", "securitykeyprovider":
		return true
	}
	return false
}

func sshOptionHasRelativePath(opt string) bool {
	trimmed := strings.TrimSpace(opt)
	if trimmed == "" {
		return false
	}
	key, val, ok := strings.Cut(trimmed, "=")
	if !ok {
		idx := strings.IndexAny(trimmed, " \t")
		if idx < 0 {
			return false
		}
		key = trimmed[:idx]
		val = strings.TrimSpace(trimmed[idx+1:])
	}
	val = strings.Trim(strings.TrimSpace(val), `"'`)
	if val == "" {
		return false
	}
	if isDotRelativePathToken(val) {
		return true
	}
	if !isSSHPathOptionName(key) {
		return false
	}
	if filepath.IsAbs(val) || strings.HasPrefix(val, "~") || strings.HasPrefix(val, "$") {
		return false
	}
	if strings.EqualFold(val, "none") || strings.EqualFold(val, "SSH_AUTH_SOCK") {
		return false
	}
	return true
}

func transportHasRelativeArg(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	if isRelativePathToken(fields[0]) {
		return true
	}
	bin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(fields[0]))), ".exe")
	for i := 1; i < len(fields); i++ {
		tok := fields[i]
		if tok == "--" {
			break
		}
		if bin == "ssh" && strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") && len(tok) > 1 {
			consumed := false
			for j := 1; j < len(tok); j++ {
				ch := tok[j]
				switch ch {
				case 'F', 'i', 'S', 'E':
					consumed = true
					val := ""
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(fields) {
						i++
						val = fields[i]
					}
					if isSSHRelativePathValue(ch, val) {
						return true
					}
				case 'o':
					consumed = true
					optVal := ""
					if j+1 < len(tok) {
						optVal = tok[j+1:]
					} else if i+1 < len(fields) {
						i++
						optVal = fields[i]
					}
					if sshOptionHasRelativePath(optVal) {
						return true
					}
				case 'B', 'b', 'c', 'D', 'e', 'I', 'J', 'L', 'l', 'm', 'O', 'P', 'p', 'Q', 'R', 'W', 'w':
					consumed = true
					if j+1 == len(tok) && i+1 < len(fields) {
						i++
					}
				}
				if consumed {
					break
				}
			}
			continue
		}
		if flag, val, ok := strings.Cut(tok, "="); ok && strings.HasPrefix(flag, "-") {
			if isDotRelativePathToken(val) || (isPathFlagName(bin, flag) && val != "" && !filepath.IsAbs(val) && !strings.HasPrefix(val, "~")) {
				return true
			}
			continue
		}
		if isPathFlagName(bin, tok) && i+1 < len(fields) {
			val := strings.TrimSpace(fields[i+1])
			if val != "" && !strings.HasPrefix(val, "-") && !filepath.IsAbs(val) && !strings.HasPrefix(val, "~") {
				return true
			}
			if val != "" && !strings.HasPrefix(val, "-") {
				i++
			}
			continue
		}
		if isDotRelativePathToken(tok) {
			return true
		}
	}
	return false
}

func splitRemoteAgent(sessionID string) (host, id string, ok bool) {
	host, id, ok = strings.Cut(sessionID, "/")
	return host, id, ok && host != "" && id != ""
}

func findHost(hosts []config.Host, name string) (config.Host, bool) {
	for _, h := range hosts {
		if h.Name == name {
			return h, true
		}
	}
	return config.Host{}, false
}

func resolveWD(dir string) string {
	if wd := strings.TrimSpace(dir); wd != "" {
		return wd
	}
	wd, _ := os.Getwd()
	return wd
}

func hashRemoteEndpoint(fields []string, h config.Host, hasExpanded bool, expanded []string, wd string) string {
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell
	if hasExpanded {
		payload += "\x01envS=" + strings.Join(expanded, "\x00")
	}
	if wd != "" {
		payload += "\x01wd=" + filepath.Clean(wd)
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:8])
}

func remoteEndpointTagWithWD(h config.Host, dir string) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	wd := resolveWD(dir)
	if wd == "" {
		return ""
	}
	return hashRemoteEndpoint(fields, h, false, nil, wd)
}

func hostHadLegacyNonSSHShortPathFlag(h config.Host) bool {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return false
	}
	execFields := unwrapEnvFields(fields)
	if len(execFields) == 0 || normalizeExecBase(execFields[0]) == "ssh" {
		return false
	}
	for i := 1; i < len(execFields); i++ {
		tok := execFields[i]
		if tok == "--" {
			break
		}
		switch tok {
		case "-F", "-i", "-S", "-E":
			if i+1 < len(execFields) {
				val := strings.TrimSpace(execFields[i+1])
				if val != "" && !filepath.IsAbs(val) && !strings.HasPrefix(val, "~") {
					return true
				}
			}
		}
	}
	return false
}

func RemoteEndpointTagMatches(h config.Host, recorded string, dirs ...string) bool {
	if recorded == "" {
		return false
	}
	cur := RemoteEndpointTag(h)
	if cur == "" {
		return false
	}
	if recorded == cur {
		return true
	}
	if !HostTransportUsesRelativePaths(h) && !HostTransportUsesDynamicEnv(h) && hostHadLegacyNonSSHShortPathFlag(h) {
		checkDir := func(d string) bool {
			if remoteEndpointTagWithWD(h, d) == recorded {
				return true
			}
			if d != "" {
				if resolved, err := filepath.EvalSymlinks(d); err == nil && resolved != "" && resolved != d {
					if remoteEndpointTagWithWD(h, resolved) == recorded {
						return true
					}
				}
			}
			return false
		}
		if wd, err := os.Getwd(); err == nil && wd != "" && checkDir(wd) {
			return true
		}
		for _, d := range dirs {
			if strings.TrimSpace(d) != "" && checkDir(d) {
				return true
			}
		}
	}
	return false
}

func HostTransportUsesRelativePaths(h config.Host) bool {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return false
	}
	res := shell.ParseEnvPrefix(fields, "")
	if !res.OK {
		return true
	}
	return res.HasRelativeEnv || transportHasRelativeArg(res.ExecFields)
}

func legacyRemoteEndpointTag(h config.Host) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	return hashRemoteEndpoint(fields, h, false, nil, "")
}

func ResolveTransportFields(fields []string) ([]string, bool) {
	if len(fields) == 0 {
		return nil, false
	}
	res := shell.ParseEnvPrefix(fields, "")
	if !res.OK {
		return nil, false
	}
	if res.UsedDynamicEnv {
		return res.Expanded, true
	}
	return fields, true
}

func ResolveHostTransport(h config.Host, dir string) ([]string, string, bool) {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return nil, "", false
	}
	res := shell.ParseEnvPrefix(fields, dir)
	if !res.OK {
		return nil, "", false
	}
	wd := ""
	if res.HasRelativeEnv || transportHasRelativeArg(res.ExecFields) {
		wd = resolveWD(dir)
	}
	endpoint := hashRemoteEndpoint(fields, h, res.UsedDynamicEnv, res.Expanded, wd)
	if res.UsedDynamicEnv {
		return res.Expanded, endpoint, true
	}
	return fields, endpoint, true
}

func RemoteEndpointTag(h config.Host) string {
	return RemoteEndpointTagInDir(h, "")
}

func RemoteEndpointTagInDir(h config.Host, dir string) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	res := shell.ParseEnvPrefix(fields, dir)
	execFields := fields
	if res.OK && len(res.ExecFields) > 0 {
		execFields = res.ExecFields
	}
	wd := ""
	if !res.OK || res.HasRelativeEnv || transportHasRelativeArg(execFields) {
		wd = resolveWD(dir)
	}
	return hashRemoteEndpoint(fields, h, res.UsedDynamicEnv && res.OK, res.Expanded, wd)
}

func remoteEndpointTagForSession(cfg config.Config, sessionID string) string {
	return remoteEndpointTagForSessionInDir(cfg, sessionID, "")
}

func remoteEndpointTagForSessionInDir(cfg config.Config, sessionID, dir string) string {
	return remoteEndpointTagForSessionHostsInDir(hostreg.Merge(cfg.Hosts), sessionID, dir)
}

func remoteEndpointTagForSessionHostsInDir(hosts []config.Host, sessionID, dir string) string {
	host, _, ok := splitRemoteAgent(sessionID)
	if !ok {
		return ""
	}
	if h, found := findHost(hosts, host); found {
		return RemoteEndpointTagInDir(h, dir)
	}
	return ""
}

func remoteEndpointUsesRelativePaths(cfg config.Config, sessionID string) bool {
	host, _, ok := splitRemoteAgent(sessionID)
	if !ok {
		return false
	}
	h, found := findHost(hostreg.Merge(cfg.Hosts), host)
	return found && HostTransportUsesRelativePaths(h)
}

func startHasDifferentEnvTransport(start string, fields, execFields []string, h config.Host, remoteID string) bool {
	if !hasEnvWrapper(fields) {
		return false
	}
	argv := finalRawShellArgv(start)
	if len(argv) == 0 || !hasEnvWrapper(argv) || startMatchesFullTransport(start, fields, h, remoteID) {
		return false
	}
	argvExec := unwrapEnvFields(argv)
	if len(argvExec) <= len(execFields) {
		return false
	}
	if !transportExecMatches(execFields[0], argvExec[0], true) || !slices.Equal(argvExec[1:len(execFields)], execFields[1:]) {
		return false
	}
	return remoteAttachTailMatchesSlice(argvExec[len(execFields):], h, remoteID)
}

func sessionEndpointMatchesHosts(hosts []config.Host, sessionID, recorded, dir string) bool {
	host, _, ok := splitRemoteAgent(sessionID)
	if !ok {
		return true
	}
	h, found := findHost(hosts, host)
	return found && RemoteEndpointTagMatches(h, recorded, dir)
}

func sessionEndpointIsLegacyRelativeHosts(hosts []config.Host, sessionID, recorded string) bool {
	if recorded == "" {
		return false
	}
	host, _, ok := splitRemoteAgent(sessionID)
	if !ok {
		return false
	}
	h, found := findHost(hosts, host)
	return found && HostTransportUsesRelativePaths(h) && recorded == legacyRemoteEndpointTag(h)
}

func parsePwshSimpleCommand(src string) ([]string, bool) {
	s := strings.TrimSpace(src)
	if s == "" {
		return nil, false
	}
	if after, ok := strings.CutPrefix(s, "&"); ok {
		if after == "" {
			return nil, false
		}
		r, _ := utf8.DecodeRuneInString(after)
		if r == '\n' || r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return nil, false
		}
		if unicode.IsSpace(r) {
			s = strings.TrimSpace(after)
		}
	}
	if s == "" {
		return nil, false
	}
	isPwshSingleQuote := func(r rune) bool {
		switch r {
		case '\'', '‘', '’', '‚', '‛':
			return true
		}
		return false
	}
	var args []string
	var cur strings.Builder
	inToken := false
	runes := []rune(s)
	for i := 0; i < len(runes); {
		r := runes[i]
		if r == '\n' || r == '\r' || r == '\u0085' || r == '\u2028' || r == '\u2029' {
			return nil, false
		}
		if unicode.IsSpace(r) {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			i++
			continue
		}
		if isPwshSingleQuote(r) {
			inToken = true
			i++
			closed := false
			for i < len(runes) {
				if isPwshSingleQuote(runes[i]) {
					if i+1 < len(runes) && isPwshSingleQuote(runes[i+1]) {
						cur.WriteRune(runes[i])
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				cur.WriteRune(runes[i])
				i++
			}
			if !closed {
				return nil, false
			}
			continue
		}
		if unicode.IsControl(r) || r == '\uFEFF' {
			return nil, false
		}
		switch r {
		case ';', '|', '&', '<', '>', '$', '`', '(', ')', '{', '}', '"', '#',
			'@', ',', '*', '?', '[', ']', '~',
			'“', '”', '„', '–', '—', '―':
			return nil, false
		}
		inToken = true
		cur.WriteRune(r)
		i++
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, len(args) > 0
}

func remoteAttachTailMatchesSlice(rest []string, h config.Host, remoteID string) bool {
	_, ok := remoteAttachIdentity(rest, h, remoteID)
	return ok
}

func hostAllowsSSHPeerMarker(h config.Host) bool {
	if h.RawArgv {
		return false
	}
	if strings.TrimSpace(h.Transport) == "" {
		return true
	}
	fields, _, err := h.TransportFields(true)
	return err == nil && h.IsSSHTransport(fields)
}

func remoteAttachIdentity(rest []string, h config.Host, remoteID string) (run string, valid bool) {
	args := rest
	marked := false
	if !h.RawArgv {
		cmd := strings.TrimSpace(strings.Join(rest, " "))
		allowMarker := hostAllowsSSHPeerMarker(h)
		var literal bool
		if h.Shell == "pwsh" {
			if allowMarker {
				if stripped, ok := config.StripSSHPeerPolicyPwshPrefix(cmd); ok {
					cmd = stripped
					marked = true
				}
			}
			args, literal = parsePwshSimpleCommand(cmd)
		} else {
			args, literal = shell.DirectLiteralCommand(cmd)
			if literal && allowMarker {
				if stripped, ok := config.StripSSHPeerPolicyPosixArgv(args); ok {
					args = stripped
					marked = true
				}
			}
		}
		if !literal {
			return "", false
		}
	}
	if len(args) < 3 || args[0] != cmp.Or(h.Ax, "ax") || args[2] != remoteID {
		return "", false
	}
	if args[1] == "__ax_view" {
		if marked || len(args) != 4 || len(args[3]) != 32 || strings.Trim(args[3], "0123456789abcdef") != "" {
			return "", false
		}
		return args[3], true
	}
	return "", args[1] == "attach" && isValidRemoteAttachTailArgv(args[3:])
}

func prepareTmuxForeground(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool) {
	attach, needPS, _ = prepareTmuxForegroundForConfig(p, names, nil, hosts)
	return attach, needPS
}

func prepareTmuxForegroundForConfig(p *Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (attach string, needPS bool, envUnverified bool) {
	attach, _, needPS, envUnverified = prepareTmuxForegroundWithArgvForConfig(p, names, harnesses, hosts)
	return attach, needPS, envUnverified
}

type tmuxAttachSpec struct {
	line           string
	markedLine     string
	envFields      []string
	execFields     []string
	axCmd          string
	rawArgv        []string
	relWD          string
	argv0          string
	isPwsh         bool
	allowSSHMarker bool
	allowRel       bool
	splitFailed    bool
}

func matchesTmuxAttachRemoteCmd(remoteCmd, axCmd string, isPwsh, allowSSHMarker bool) bool {
	if remoteCmd == axCmd || (strings.HasPrefix(remoteCmd, axCmd+" ") && isValidRemoteAttachTailStringMode(remoteCmd[len(axCmd)+1:], isPwsh)) {
		return true
	}
	if !allowSSHMarker {
		return false
	}
	var stripped string
	var ok bool
	if isPwsh {
		stripped, ok = config.StripSSHPeerPolicyPwshPrefix(remoteCmd)
	} else {
		stripped, ok = config.StripSSHPeerPolicyPosixPrefix(remoteCmd)
	}
	if !ok {
		return false
	}
	return stripped == axCmd || (strings.HasPrefix(stripped, axCmd+" ") && isValidRemoteAttachTailStringMode(stripped[len(axCmd)+1:], isPwsh))
}

func (s tmuxAttachSpec) execBin() string {
	if s.argv0 != "" {
		return s.argv0
	}
	if len(s.rawArgv) > 0 {
		return s.rawArgv[0]
	}
	if len(s.execFields) > 0 {
		return s.execFields[0]
	}
	if af := strings.Fields(s.line); len(af) > 0 {
		return af[0]
	}
	return ""
}

func (s tmuxAttachSpec) execBase() string {
	bin := s.execBin()
	if bin == "" {
		return ""
	}
	return filepath.Base(bin)
}

func isValidRemoteAttachTailArgv(extra []string) bool {
	for i := 0; i < len(extra); i++ {
		a := extra[i]
		if a == "--yolo" {
			continue
		}
		if v, ok := strings.CutPrefix(a, "--yolo="); ok {
			if _, err := strconv.ParseBool(v); err != nil {
				return false
			}
			continue
		}
		if a == "--args" {
			if i+1 >= len(extra) {
				return false
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "--args=") {
			continue
		}
		return false
	}
	return true
}

func isValidRemoteAttachTailString(tail string) bool {
	return isValidRemoteAttachTailStringMode(tail, false)
}

func isValidRemoteAttachTailStringMode(tail string, isPwsh bool) bool {
	trimmed := strings.TrimSpace(tail)
	if trimmed == "" {
		return true
	}
	if isPwsh {
		parts, ok := parsePwshSimpleCommand("ax " + trimmed)
		if !ok || len(parts) < 2 {
			return false
		}
		return isValidRemoteAttachTailArgv(parts[1:])
	}
	parts, ok := shell.DirectLiteralCommand("ax " + trimmed)
	if !ok || len(parts) < 2 {
		return false
	}
	return isValidRemoteAttachTailArgv(parts[1:])
}

func isValidFlattenedRemoteAttachTail(tail string) bool {
	trimmed := strings.TrimSpace(tail)
	if trimmed == "" {
		return true
	}
	if isValidRemoteAttachTailString(trimmed) {
		return true
	}
	fields := strings.Fields(trimmed)
	for _, f := range fields {
		tok := strings.Trim(f, `"'`)
		if tok == "--yolo" {
			continue
		}
		if v, ok := strings.CutPrefix(tok, "--yolo="); ok {
			if _, err := strconv.ParseBool(v); err != nil {
				return false
			}
			continue
		}
		if tok == "--args" || strings.HasPrefix(tok, "--args=") {
			return true
		}
		return false
	}
	return true
}

func flattenedAttachLineMatches(rawArgs, attach, attachExecBin string, allowFlattenedArgs bool) bool {
	return flattenedAttachLineMatchesMode(rawArgs, attach, attachExecBin, allowFlattenedArgs, false)
}

func flattenedAttachLineMatchesMode(rawArgs, attach, attachExecBin string, allowFlattenedArgs, isPwsh bool) bool {
	matchTail := func(got, want string) bool {
		if got == want {
			return true
		}
		if !strings.HasPrefix(got, want+" ") {
			return false
		}
		tail := got[len(want)+1:]
		if allowFlattenedArgs {
			return isValidFlattenedRemoteAttachTail(tail)
		}
		return isValidRemoteAttachTailStringMode(tail, isPwsh)
	}
	if matchTail(rawArgs, attach) {
		return true
	}
	trimmedRaw := strings.TrimSpace(rawArgs)
	trimmedAttach := strings.TrimSpace(attach)
	if attachExecBin != "" && strings.ContainsAny(attachExecBin, " \t") {
		rawHasBin := trimmedRaw == attachExecBin || strings.HasPrefix(trimmedRaw, attachExecBin+" ")
		attachHasBin := trimmedAttach == attachExecBin || strings.HasPrefix(trimmedAttach, attachExecBin+" ")
		if !rawHasBin || !attachHasBin {
			return false
		}
		return matchTail(strings.TrimSpace(strings.TrimPrefix(trimmedRaw, attachExecBin)), strings.TrimSpace(strings.TrimPrefix(trimmedAttach, attachExecBin)))
	}
	_, rawRest, rawHasRest := strings.Cut(trimmedRaw, " ")
	_, attachRest, attachHasRest := strings.Cut(trimmedAttach, " ")
	if !rawHasRest || !attachHasRest {
		return !rawHasRest && !attachHasRest
	}
	return matchTail(strings.TrimSpace(rawRest), strings.TrimSpace(attachRest))
}

func prepareTmuxForegroundWithArgvForConfig(p *Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (attach string, attachArgv []string, needPS bool, envUnverified bool) {
	spec, needPS, envUnverified := prepareTmuxForegroundWithSpecForConfig(p, names, harnesses, hosts)
	return spec.line, spec.rawArgv, needPS, envUnverified
}

func sshOptionSessionType(opt string) (string, bool) {
	s := strings.TrimLeft(opt, " \t")
	if s == "" {
		return "", false
	}
	var key, rest string
	if s[0] == '"' {
		end := strings.IndexByte(s[1:], '"')
		if end < 0 {
			return "", false
		}
		key = s[1 : 1+end]
		after := s[2+end:]
		if after != "" && after[0] != ' ' && after[0] != '\t' {
			if strings.EqualFold(key, "sessiontype") {
				return "", true
			}
			return "", false
		}
		rest = strings.TrimLeft(after, " \t")
	} else {
		idx := strings.IndexAny(s, "= \t")
		if idx <= 0 {
			if strings.EqualFold(s, "sessiontype") {
				return "", true
			}
			return "", false
		}
		key = s[:idx]
		after := strings.TrimLeft(s[idx:], " \t")
		if strings.HasPrefix(after, "=") {
			after = strings.TrimLeft(after[1:], " \t")
		}
		rest = after
	}
	if !strings.EqualFold(key, "sessiontype") {
		return "", false
	}
	tok, ok := sshParseSingleOptionArg(rest)
	if !ok {
		return "", true
	}
	switch strings.ToLower(tok) {
	case "default", "none", "subsystem":
		return strings.ToLower(tok), true
	default:
		return "", true
	}
}

func sshParseSingleOptionArg(s string) (string, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	if i >= len(s) || s[i] == '#' {
		return "", false
	}
	var buf strings.Builder
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			break
		}
		if c == '\'' {
			i++
			for i < len(s) && s[i] != '\'' {
				buf.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return "", false
			}
			i++
			continue
		}
		if c == '"' {
			i++
			for i < len(s) && s[i] != '"' {
				if s[i] == '\\' && i+1 < len(s) && s[i+1] == '"' {
					buf.WriteByte('"')
					i += 2
					continue
				}
				buf.WriteByte(s[i])
				i++
			}
			if i >= len(s) {
				return "", false
			}
			i++
			continue
		}
		if c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\'') {
			buf.WriteByte(s[i+1])
			i += 2
			continue
		}
		buf.WriteByte(c)
		i++
	}
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
		i++
	}
	if i < len(s) && s[i] != '#' {
		return "", false
	}
	return buf.String(), true
}

func sshRemoteCommandArgs(argv []string) []string {
	if len(argv) < 3 {
		return nil
	}
	i := 1
	sawEndOfOpts := false
	sessionType := ""
	parseOpts := func() bool {
		for i < len(argv) {
			arg := argv[i]
			if arg == "--" {
				sawEndOfOpts = true
				i++
				return true
			}
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				return true
			}
			takesArg := false
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case '4', '6', 'A', 'a', 'C', 'f', 'g', 'K', 'k', 'M', 'n', 'q', 'T', 't', 'v', 'X', 'x', 'Y', 'y':
				case 'o':
					var optVal string
					if j+1 < len(arg) {
						optVal = arg[j+1:]
					} else if i+1 < len(argv) {
						takesArg = true
						optVal = argv[i+1]
					} else {
						return false
					}
					if st, isST := sshOptionSessionType(optVal); isST {
						if st == "" {
							return false
						}
						if sessionType == "" {
							sessionType = st
						}
					}
					j = len(arg)
				case 'B', 'b', 'c', 'D', 'E', 'e', 'F', 'I', 'i', 'J', 'L', 'l', 'm', 'P', 'p', 'Q', 'R', 'S', 'w':
					if j+1 == len(arg) {
						takesArg = true
					}
					j = len(arg)
				case 'W':
					return false
				default:
					return false
				}
			}
			if takesArg {
				if i+1 >= len(argv) {
					return false
				}
				i += 2
			} else {
				i++
			}
		}
		return true
	}
	if !parseOpts() || i >= len(argv) {
		return nil
	}
	i++
	if !sawEndOfOpts {
		if !parseOpts() {
			return nil
		}
	}
	if sessionType == "none" || sessionType == "subsystem" {
		return nil
	}
	if i >= len(argv) {
		return nil
	}
	return argv[i:]
}

func kubectlFlagTakesArg(arg string) bool {
	if strings.Contains(arg, "=") {
		return false
	}
	switch arg {
	case "-n", "--namespace", "-c", "--container", "-f", "--filename", "-s", "--server",
		"--kubeconfig", "--context", "--cluster", "--user", "--token",
		"--as", "--as-group", "--as-uid", "--cache-dir", "--certificate-authority",
		"--client-certificate", "--client-key", "--tls-server-name", "--request-timeout",
		"--pod-running-timeout", "--profile", "--profile-output", "-v", "--v", "--vmodule",
		"--log-file", "--log-flush-frequency", "--add-dir-header":
		return true
	}
	return false
}

func skipToExecSubcommand(argv []string, flagTakesArg func(string) bool) int {
	for i := 1; i < len(argv); {
		arg := argv[i]
		if arg == "--" {
			return -1
		}
		if arg == "exec" {
			return i + 1
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if flagTakesArg(arg) {
				i += 2
			} else {
				i++
			}
			continue
		}
		return -1
	}
	return -1
}

func kubectlExecCommandArgs(argv []string) []string {
	i := skipToExecSubcommand(argv, kubectlFlagTakesArg)
	if i < 0 || i >= len(argv) {
		return nil
	}
	hasPod := false
	for i < len(argv) {
		arg := argv[i]
		if arg == "--" {
			if i+1 >= len(argv) {
				return nil
			}
			return argv[i+1:]
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if kubectlFlagTakesArg(arg) {
				if i+1 >= len(argv) {
					return nil
				}
				i += 2
			} else {
				i++
			}
			continue
		}
		if !hasPod {
			hasPod = true
			i++
			continue
		}
		return argv[i:]
	}
	return nil
}

func containerGlobalFlagTakesArg(arg string) bool {
	if strings.Contains(arg, "=") {
		return false
	}
	switch arg {
	case "-H", "--host", "-c", "--context", "--config", "-l", "--log-level",
		"--tlscacert", "--tlscert", "--tlskey", "--url", "--connection", "--identity":
		return true
	}
	return false
}

func containerExecCommandArgs(argv []string, skipPostContainerDashDash bool) []string {
	i := skipToExecSubcommand(argv, containerGlobalFlagTakesArg)
	if i < 0 || i >= len(argv) {
		return nil
	}
	for i < len(argv) {
		arg := argv[i]
		if arg == "--" {
			i++
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		if !strings.Contains(arg, "=") {
			switch arg {
			case "-e", "--env", "--env-file", "-u", "--user", "-w", "--workdir", "--detach-keys", "--preserve-fds":
				if i+1 >= len(argv) {
					return nil
				}
				i += 2
				continue
			}
		}
		i++
	}
	if i+1 >= len(argv) {
		return nil
	}
	i++
	if skipPostContainerDashDash && argv[i] == "--" {
		if i+1 >= len(argv) {
			return nil
		}
		i++
	}
	return argv[i:]
}

func startHasForeignRemoteAttach(start, cmd, remoteID string, hosts []config.Host, hostName string) bool {
	argv := finalRawShellArgv(start)
	if len(argv) < 2 {
		return false
	}
	execArgv := unwrapEnvFields(argv)
	if len(execArgv) < 2 {
		return false
	}
	gotHead := normalizeExecBase(execArgv[0])
	if cmd != "" {
		cmdBase := normalizeExecBase(cmd)
		argv0 := envArgv0Override(argv)
		argv0Base := ""
		if argv0 != "" {
			argv0Base = normalizeExecBase(argv0)
		}
		if cmdBase != gotHead && (argv0Base == "" || cmdBase != argv0Base) && !isEnvBinaryName(cmdBase) && cmdBase != "sh" {
			return false
		}
	}
	configuredAx := ""
	matchesHostBin := gotHead == "ssh"
	hostExecLen := 0
	hostEndsDashDash := false
	hostRawArgv := false
	if h, found := findHost(hosts, hostName); found {
		configuredAx = strings.TrimSpace(h.Ax)
		hostRawArgv = h.RawArgv
		if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
			if ef := unwrapEnvFields(fields); len(ef) > 0 && gotHead == normalizeExecBase(ef[0]) {
				matchesHostBin = true
				hostExecLen = len(ef)
				hostEndsDashDash = ef[len(ef)-1] == "--"
			}
		}
	}
	isAXBin := func(tok string) bool {
		t := strings.TrimSpace(tok)
		if t == "" || strings.HasPrefix(t, "-") {
			return false
		}
		base := normalizeExecBase(t)
		if base == "ax" {
			return true
		}
		if configuredAx != "" {
			if t == configuredAx {
				return true
			}
			if cfgBase := normalizeExecBase(configuredAx); cfgBase != "" && base == cfgBase {
				return true
			}
		}
		return false
	}
	matchesAttachArgv := func(parsed []string) bool {
		return len(parsed) >= 3 && isAXBin(parsed[0]) && parsed[1] == "attach" && parsed[2] == remoteID && isValidRemoteAttachTailArgv(parsed[3:])
	}
	matchesShellCommand := func(raw string) bool {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return false
		}
		if parsed, ok := shell.DirectLiteralCommand(trimmed); ok {
			if matchesAttachArgv(parsed) {
				return true
			}
			if stripped, marked := config.StripSSHPeerPolicyPosixArgv(parsed); marked && matchesAttachArgv(stripped) {
				return true
			}
		}
		if parsed, ok := parsePwshSimpleCommand(trimmed); ok && matchesAttachArgv(parsed) {
			return true
		}
		if stripped, marked := config.StripSSHPeerPolicyPwshPrefix(trimmed); marked {
			if parsed, ok := parsePwshSimpleCommand(stripped); ok && matchesAttachArgv(parsed) {
				return true
			}
		}
		return false
	}
	matchesRemoteSlice := func(remArgs []string, allowShellJoin bool) bool {
		if len(remArgs) == 0 {
			return false
		}
		if matchesAttachArgv(remArgs) {
			return true
		}
		if !allowShellJoin {
			return false
		}
		return matchesShellCommand(strings.Join(remArgs, " "))
	}
	switch gotHead {
	case "ssh":
		remArgs := sshRemoteCommandArgs(execArgv)
		if len(remArgs) == 0 {
			return false
		}
		return matchesShellCommand(strings.Join(remArgs, " "))
	case "kubectl":
		return matchesRemoteSlice(kubectlExecCommandArgs(execArgv), false)
	case "docker", "podman":
		return matchesRemoteSlice(containerExecCommandArgs(execArgv, false), false)
	case "nerdctl":
		return matchesRemoteSlice(containerExecCommandArgs(execArgv, true), false)
	}
	if !matchesHostBin {
		return false
	}
	if hostEndsDashDash {
		if sep := slices.Index(execArgv[1:], "--"); sep >= 0 {
			return matchesRemoteSlice(execArgv[sep+2:], !hostRawArgv)
		}
		return false
	}
	if hostExecLen > 0 {
		return hostExecLen < len(execArgv) && matchesRemoteSlice(execArgv[hostExecLen:], !hostRawArgv)
	}
	return !hostRawArgv && matchesShellCommand(execArgv[len(execArgv)-1])
}

func paneLooksLikeForeignRemoteAttach(p Pane, sessionID string, hosts []config.Host) bool {
	if p.Endpoint == "" {
		return false
	}
	hostName, remoteID, ok := strings.Cut(sessionID, "/")
	if !ok || hostName == "" || remoteID == "" {
		return false
	}
	if sessionEndpointMatchesHosts(hosts, sessionID, p.Endpoint, cmp.Or(p.fgCwd, p.Cwd)) {
		return false
	}
	if isStartingRestoreWrapper(p, sessionID) {
		return true
	}
	if p.Shell() {
		return false
	}
	if strings.TrimSpace(p.Start) != "" {
		return startHasForeignRemoteAttach(p.Start, p.Cmd, remoteID, hosts, hostName)
	}
	if p.Cmd != "" {
		gotBin := normalizeExecBase(p.Cmd)
		if h, found := findHost(hosts, hostName); found {
			if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
				if execFields := unwrapEnvFields(fields); len(execFields) > 0 {
					argv0 := envArgv0Override(fields)
					if gotBin == normalizeExecBase(execFields[0]) || (argv0 != "" && gotBin == normalizeExecBase(argv0)) {
						return true
					}
				}
			}
		}
	}
	return false
}

type remoteTransportEval struct {
	envRes       shell.EnvPrefixResult
	execFields   []string
	wantEP       string
	relEnv       bool
	relArg       bool
	dynEnv       bool
	wdMatch      bool
	relWD        string
	epTagMatched bool
	epMatches    bool
	epLegacyRel  bool
	epMismatch   bool
}

func evalRemoteTransport(h config.Host, fields []string, endpoint, wdCheckCwd, epMatchCwd string) remoteTransportEval {
	wd, wdErr := os.Getwd()
	envRes := shell.ParseEnvPrefix(fields, wd)
	execFields := fields
	if envRes.OK && len(envRes.ExecFields) > 0 {
		execFields = envRes.ExecFields
	}
	wantEP := RemoteEndpointTag(h)
	relEnv := !envRes.OK || envRes.HasRelativeEnv
	relArg := transportHasRelativeArg(execFields)
	dynEnv := envRes.UsedDynamicEnv || !envRes.OK
	wdMatch := true
	relWD := ""
	if relEnv || relArg {
		wdMatch = false
		if wdErr == nil && wd != "" {
			relWD = envRes.EffectiveWD
			if wdCheckCwd != "" && relWD != "" {
				wdMatch = sameCleanDir(wdCheckCwd, relWD)
			}
		}
	}
	epTagMatched := endpoint != "" && RemoteEndpointTagMatches(h, endpoint, epMatchCwd)
	epMatches := epTagMatched && wdMatch
	legacyEP := ""
	if relEnv || relArg {
		legacyEP = legacyRemoteEndpointTag(h)
	}
	epLegacyRel := (relEnv || relArg) && endpoint != "" && legacyEP != "" && endpoint == legacyEP && !epTagMatched
	epMismatch := endpoint != "" && wantEP != "" && !epTagMatched && !epLegacyRel
	return remoteTransportEval{
		envRes: envRes, execFields: execFields, wantEP: wantEP,
		relEnv: relEnv, relArg: relArg, dynEnv: dynEnv,
		wdMatch: wdMatch, relWD: relWD,
		epTagMatched: epTagMatched, epMatches: epMatches,
		epLegacyRel: epLegacyRel, epMismatch: epMismatch,
	}
}

func prepareTmuxForegroundWithSpecForConfig(p *Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (spec tmuxAttachSpec, needPS bool, envUnverified bool) {
	if host, id, qualified := strings.Cut(p.Tag, "/"); qualified && id != "" {
		p.SessionID = ""
		if h, foundHost := findHost(hosts, host); foundHost {
			if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
				ev := evalRemoteTransport(h, fields, p.Endpoint, p.Cwd, p.Cwd)
				if ev.epMismatch {
					if paneLooksLikeForeignRemoteAttach(*p, p.Tag, hosts) {
						p.foreignTag = p.Tag
					}
				} else if !ev.envRes.OK {
					if !p.Shell() || isStartingRestoreWrapper(*p, p.Tag) {
						spec.splitFailed = true
						envUnverified = true
					}
				} else {
					axWords := h.AXWords("attach", id)
					argv0 := ev.envRes.Argv0Override
					words := append(slices.Clone(ev.execFields), axWords...)
					if argv0 != "" && len(words) > 0 {
						words[0] = argv0
					}
					allowSSHMarker := h.IsSSHTransport(fields)
					markedLine := ""
					if allowSSHMarker {
						mWords := append(slices.Clone(ev.execFields), h.PrefixSSHPeerPolicy(axWords)...)
						if argv0 != "" && len(mWords) > 0 {
							mWords[0] = argv0
						}
						markedLine = strings.Join(mWords, " ")
					}
					directMatch := ev.epMatches || (!ev.relEnv && !ev.relArg && !ev.dynEnv && (!ev.envRes.HasEnvPrefix || (p.Endpoint == "" && startMatchesFullTransport(p.Start, fields, h, id))))
					unverifiedMatch := !directMatch && (p.Endpoint == "" || ev.epLegacyRel || (ev.epTagMatched && !ev.wdMatch)) && (ev.relEnv || ev.relArg || ev.dynEnv || !startHasDifferentEnvTransport(p.Start, fields, ev.execFields, h, id))
					if directMatch || unverifiedMatch {
						spec = tmuxAttachSpec{
							line:           strings.Join(words, " "),
							markedLine:     markedLine,
							envFields:      slices.Clone(fields),
							execFields:     slices.Clone(ev.execFields),
							axCmd:          strings.Join(axWords, " "),
							relWD:          ev.relWD,
							argv0:          argv0,
							isPwsh:         h.Shell == "pwsh",
							allowSSHMarker: allowSSHMarker,
							allowRel:       ev.epMatches || unverifiedMatch,
						}
						if h.RawArgv {
							spec.rawArgv = words
						}
						envUnverified = unverifiedMatch
					}
				}
			}
		} else if paneLooksLikeForeignRemoteAttach(*p, p.Tag, hosts) {
			p.foreignTag = p.Tag
		}
	}
	// tmux may truncate the versioned executable name. Use that only as
	// a reason to inspect the tty, never to infer the conversation ID.
	checkGrok := names["grok"] && (p.Cmd == "grok" || strings.HasPrefix(p.Cmd, "grok-") || p.Shell() && strings.Contains(p.Start, "grok"))
	checkOpenCode := isOpenCodePaneForConfig(*p, names, harnesses)
	checkAgy := p.Cmd == "agy" && names["agy"]
	cmdBase := normalizeExecBase(p.Cmd)
	versioned := (names["claude"] || names["omp"]) && semverBinaryName(cmdBase)
	checkNative := (!interpreter(p.Cmd) && !p.Shell() && (names[p.Cmd] || versioned || harnessNameForExec(p.Cmd, harnesses) != "")) ||
		checkOpenCode || isCodexPaneForConfig(*p, names, harnesses)
	needPS = checkNative || checkAgy || checkGrok || spec.line != "" || interpreter(p.Cmd) || p.Cmd == "muse" || strings.HasPrefix(p.Cmd, "muse-bin-")
	if needPS && spec.line == "" && !p.Shell() {
		p.SessionID = ""
	}
	return spec, needPS, envUnverified
}

func applyTmuxForegroundListingForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, attach string) {
	_ = applyTmuxForegroundListingStatusForConfig(p, listing, names, harnesses, attach)
}

func applyTmuxForegroundListingStatusForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, attach string) bool {
	ambig, _, _ := applyTmuxForegroundListingDetailForConfig(p, listing, names, harnesses, attach)
	return ambig
}

func applyTmuxForegroundListingFullForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, attach string) (bool, []string) {
	ambig, unv, _ := applyTmuxForegroundListingDetailForConfig(p, listing, names, harnesses, attach)
	return ambig, unv
}

func applyTmuxForegroundListingDetailForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, attach string) (bool, []string, bool) {
	return applyTmuxForegroundListingDetailWithAttachArgvForConfig(p, listing, names, harnesses, attach, nil)
}

func applyTmuxForegroundListingDetailWithAttachArgvForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, attach string, attachArgv []string) (bool, []string, bool) {
	spec := tmuxAttachSpec{line: attach, rawArgv: attachArgv, allowRel: p.Endpoint != ""}
	return applyTmuxForegroundListingDetailWithSpecForConfig(p, listing, names, harnesses, spec)
}

func applyTmuxForegroundListingDetailWithSpecForConfig(p *Pane, listing string, names map[string]bool, harnesses []config.Harness, spec tmuxAttachSpec) (bool, []string, bool) {
	attach := spec.line
	pid, name, fgArgs, fgArgv, ambiguous, interpUnverified, expiredPi, unvCandidates := foregroundClientStatusWithAttachSpecForConfig(listing, p.Cmd, p.Tag, names, harnesses, spec)
	if name == "" {
		if attach == "" && !p.Shell() {
			p.fgRejected = true
		}
		var unverified []string
		if ambiguous || interpUnverified {
			if p.Tag != "" {
				unverified = append(unverified, p.Tag)
			}
			unverified = append(unverified, unvCandidates...)
		}
		return ambiguous, unverified, expiredPi
	}
	p.fgRejected = false
	origOpenCode := isOpenCodePaneForConfig(*p, names, harnesses)
	origCodex := isCodexPaneForConfig(*p, names, harnesses)
	origHarness := p.harnessForConfig(names, harnesses)
	p.Agent, p.PID = name, pid
	nowOpenCode := isOpenCodePaneForConfig(*p, names, harnesses)
	nowCodex := isCodexPaneForConfig(*p, names, harnesses)
	harnessSwitched := (origOpenCode && !nowOpenCode) ||
		(origHarness != "" && origHarness != name && !(origOpenCode && nowOpenCode) && !(origCodex && nowCodex))
	var unverified []string
	for _, id := range unvCandidates {
		if id != "" && !slices.Contains(unverified, id) {
			unverified = append(unverified, id)
		}
	}
	if attach == "" {
		fgSessionID := ""
		if len(fgArgv) > 0 {
			fgSessionID = sessionIDFromArgvForConfig(fgArgv, names, harnesses)
		}
		pidOwnsTag := func() bool {
			if p.Tag == "" || strings.Contains(p.Tag, "/") || p.PID <= 0 {
				return false
			}
			entry, ok := live.Lookup(p.Tag)
			if !ok || !live.Running(entry) || entry.PID != p.PID {
				return false
			}
			if len(fgArgv) > 0 {
				return registeredEntryMatchesArgv(entry.Cmd, fgArgv)
			}
			return registeredEntryMatchesFlattenedArgs(entry.Cmd, fgArgs)
		}
		verified := false
		if nowOpenCode {
			if id, observed := live.OpenCodeRoute(p.PID); observed {
				p.SessionID = id
				verified = true
			} else if fgSessionID != "" {
				p.SessionID = fgSessionID
				verified = true
			} else if !harnessSwitched && pidOwnsTag() {
				p.SessionID = p.Tag
				verified = true
			} else {
				p.SessionID = ""
			}
		} else if name == "grok" || name == "omp" {
			p.SessionID = ""
		} else if fgSessionID != "" {
			p.SessionID = fgSessionID
			verified = true
		} else if !harnessSwitched && p.Tag != "" && !strings.Contains(p.Tag, "/") && pidOwnsTag() {
			p.SessionID = p.Tag
			verified = true
		} else {
			p.SessionID = ""
		}
		if len(fgArgv) == 0 && !verified {
			if p.Tag != "" {
				unverified = append(unverified, p.Tag)
			}
			if cand := sessionIDFromFlattenedPSForConfig(fgArgs, names, harnesses); cand != "" {
				unverified = append(unverified, cand)
			}
		}
	}
	if attach != "" {
		if wantBase := spec.execBase(); wantBase != "" && name == wantBase {
			host, _, _ := strings.Cut(p.Tag, "/")
			label := strings.ToUpper(name)
			if name == "ssh" {
				label = "SSH"
			}
			p.SessionID, p.AgentName = p.Tag, host+" · "+label
		}
	}
	return false, unverified, expiredPi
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

func directStartSessionIDForConfig(p Pane, names map[string]bool, harnesses []config.Harness) string {
	if p.Start == "" || p.Cmd == "" || p.Shell() || interpreter(p.Cmd) ||
		isOpenCodePaneForConfig(p, names, harnesses) ||
		isCodexPaneForConfig(p, names, harnesses) ||
		isFormatPaneForConfig(p, names, harnesses, "pi") ||
		p.Cmd == "pi" ||
		p.Cmd == "grok" || strings.HasPrefix(p.Cmd, "grok-") {
		return ""
	}
	args, ok := shell.DirectCommand(p.Start)
	if !ok || len(args) < 2 {
		return ""
	}
	if filepath.Base(args[0]) != filepath.Base(strings.TrimSpace(p.Cmd)) {
		return ""
	}
	if semverBinaryName(normalizeExecBase(args[0])) && !isClaudeVersionedPath(args[0]) {
		return ""
	}
	if isNonInteractiveHarnessArgv(filepath.Base(args[0]), args, harnesses, true) {
		return ""
	}
	sid := sessionIDFromArgvForConfig(args, names, harnesses)
	if sid == "" || (p.Tag != "" && p.Tag != sid) {
		return ""
	}
	return sid
}

func inspectTmuxForegroundBatch(panes []Pane, ttys []string, names map[string]bool, hosts []config.Host) map[string]bool {
	return inspectTmuxForegroundBatchForConfig(panes, ttys, names, nil, hosts)
}

func inspectTmuxForegroundBatchForConfig(panes []Pane, ttys []string, names map[string]bool, harnesses []config.Harness, hosts []config.Host) map[string]bool {
	unv, _ := inspectTmuxForegroundBatchStatusForConfig(panes, ttys, names, harnesses, hosts)
	return unv
}

func inspectTmuxForegroundBatchStatusForConfig(panes []Pane, ttys []string, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (map[string]bool, bool) {
	type pending struct {
		idx           int
		tty           string
		norm          string
		spec          tmuxAttachSpec
		envUnverified bool
		isOpenCode    bool
		isInterp      bool
		maybePi       bool
	}
	var want []pending
	seen := map[string]bool{}
	var ttyArgs []string
	var unverified map[string]bool
	expiredPi := false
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
			_, name, _, _, _, interpUnv, _, _ := foregroundClientStatusWithAttachSpecForConfig(listing, panes[w.idx].Cmd, "", names, harnesses, w.spec)
			wantBase := w.spec.execBase()
			if interpUnv || (name != "" && wantBase != "" && name == wantBase) {
				markUnverified(panes[w.idx].Tag)
				panes[w.idx].markUnverified(panes[w.idx].Tag)
			}
			return
		}
		ambig, unvIDs, rowExpiredPi := applyTmuxForegroundListingDetailWithSpecForConfig(&panes[w.idx], listing, names, harnesses, w.spec)
		if rowExpiredPi {
			expiredPi = true
			panes[w.idx].paneUnverifiedPi = true
		}
		for _, id := range unvIDs {
			markUnverified(id)
			panes[w.idx].markUnverified(id)
		}
		if (w.isOpenCode && panes[w.idx].Agent == "") || (w.isInterp && ambig) {
			markUnverified(panes[w.idx].Tag)
			panes[w.idx].markUnverified(panes[w.idx].Tag)
		}
	}
	handleMissingPS := func(idx int, spec tmuxAttachSpec, maybePi bool) {
		if spec.line == "" {
			if sid := directStartSessionIDForConfig(panes[idx], names, harnesses); sid != "" {
				panes[idx].SessionID = sid
				return
			}
		}
		markUnverified(panes[idx].Tag)
		panes[idx].markUnverified(panes[idx].Tag)
		if maybePi && spec.line == "" {
			expiredPi = true
			panes[idx].paneUnverifiedPi = true
		}
		if spec.line == "" && !panes[idx].Shell() {
			panes[idx].fgRejected = true
		}
	}
	for i := range panes {
		isOC := isOpenCodePaneForConfig(panes[i], names, harnesses)
		isInterp := interpreter(panes[i].Cmd)
		maybePi := isInterp || panes[i].Cmd == "pi" || isFormatPaneForConfig(panes[i], names, harnesses, "pi")
		spec, needPS, envUnverified := prepareTmuxForegroundWithSpecForConfig(&panes[i], names, harnesses, hosts)
		if spec.splitFailed {
			markUnverified(panes[i].Tag)
			panes[i].markUnverified(panes[i].Tag)
			continue
		}
		if !needPS {
			continue
		}
		if i >= len(ttys) || !strings.HasPrefix(ttys[i], "/dev/") {
			handleMissingPS(i, spec, maybePi)
			continue
		}
		short := strings.TrimPrefix(ttys[i], "/dev/")
		want = append(want, pending{idx: i, tty: short, norm: normalizeTTYName(short), spec: spec, envUnverified: envUnverified, isOpenCode: isOC, isInterp: isInterp, maybePi: maybePi})
		if !seen[short] {
			seen[short] = true
			ttyArgs = append(ttyArgs, short)
		}
	}
	if len(want) == 0 {
		return unverified, expiredPi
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
		return unverified, expiredPi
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
			handleMissingPS(w.idx, w.spec, w.maybePi)
			continue
		}
		applyPending(w, listing)
	}
	return unverified, expiredPi
}

func harnessNameForExec(cmd string, harnesses []config.Harness) string {
	want := normalizeExecBase(cmd)
	if want == "" || interpreter(want) || isInteractiveShell(want) {
		return ""
	}
	matched := ""
	for _, h := range harnesses {
		for _, argv := range harnessCommandArgvs(h) {
			if normalizeExecBase(argv[0]) == want {
				if matched != "" && matched != h.Name {
					return ""
				}
				matched = h.Name
				break
			}
		}
	}
	return matched
}

func harnessNameForScript(script string, harnesses []config.Harness) string {
	clean := filepath.Clean(script)
	base := filepath.Base(script)
	exact := ""
	byBase := ""
	baseAmbig := false
	for _, h := range harnesses {
		for _, argv := range harnessCommandArgvs(h) {
			if len(argv) < 2 || !interpreter(normalizeExecBase(argv[0])) {
				continue
			}
			if arg, ok := interpreterScriptArg(argv[0], argv[1:]); ok {
				if filepath.Clean(arg) == clean {
					if exact != "" && exact != h.Name {
						return ""
					}
					exact = h.Name
				} else if !strings.ContainsAny(arg, `/\`) && filepath.Base(arg) == base {
					if byBase != "" && byBase != h.Name {
						baseAmbig = true
					} else {
						byBase = h.Name
					}
				}
			}
		}
	}
	if exact != "" {
		return exact
	}
	if !baseAmbig {
		return byBase
	}
	return ""
}

type spacedInterpreterScript struct {
	name   string
	script string
}

func configuredSpacedInterpreterScripts(harnesses []config.Harness) []spacedInterpreterScript {
	var out []spacedInterpreterScript
	for _, h := range harnesses {
		for _, argv := range harnessCommandArgvs(h) {
			if len(argv) < 2 || !interpreter(normalizeExecBase(argv[0])) {
				continue
			}
			if arg, ok := interpreterScriptArg(argv[0], argv[1:]); ok && strings.ContainsAny(arg, " \t") {
				out = append(out, spacedInterpreterScript{name: h.Name, script: arg})
			}
		}
	}
	return out
}

func hasSpacedInterpreterScript(harnesses []config.Harness) bool {
	return len(configuredSpacedInterpreterScripts(harnesses)) > 0
}

func stripRawTokensPrefix(raw string, tokens []string) (string, bool) {
	pos := 0
	for _, tok := range tokens {
		for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t') {
			pos++
		}
		if !strings.HasPrefix(raw[pos:], tok) {
			return "", false
		}
		pos += len(tok)
	}
	for pos < len(raw) && (raw[pos] == ' ' || raw[pos] == '\t') {
		pos++
	}
	return raw[pos:], true
}

func matchFlattenedInterpreterScript(rawLine, cmd string, argv []string, harnesses []config.Harness) (string, string, string, bool) {
	_, idx := interpreterScriptArgIndex(cmd, argv[1:])
	if idx < 0 {
		return "", "", "", false
	}
	rest, ok := stripRawTokensPrefix(strings.TrimSpace(rawLine), argv[:1+idx])
	if !ok || rest == "" {
		return "", "", "", false
	}
	matchedName := ""
	matchedScript := ""
	matchedTail := ""
	for _, entry := range configuredSpacedInterpreterScripts(harnesses) {
		for _, cand := range []string{entry.script, filepath.Clean(entry.script)} {
			if cand == "" {
				continue
			}
			if rest == cand || (strings.HasPrefix(rest, cand) && (rest[len(cand)] == ' ' || rest[len(cand)] == '\t')) {
				if matchedName != "" && matchedName != entry.name {
					return "", "", "", true
				}
				matchedName = entry.name
				matchedScript = cand
				matchedTail = strings.TrimSpace(rest[len(cand):])
				break
			}
		}
	}
	return matchedName, matchedScript, matchedTail, false
}

func scanUnmatchedSpacedCandidateIDs(rawLine string) []string {
	fields := strings.Fields(rawLine)
	var out []string
	for i := 0; i < len(fields); i++ {
		if fields[i] == "--" {
			break
		}
		flag, val, inline := strings.Cut(fields[i], "=")
		switch flag {
		case "--resume", "--conversation", "-r", "--session", "--session-id", "-s":
			if !inline && i+1 < len(fields) {
				i++
				val = fields[i]
			}
			val, i = resolveFlattenedJSONLArg(fields, i, val)
			val = sessionArgumentID(val)
			if val != "" && !strings.HasPrefix(val, "-") && !slices.Contains(out, val) {
				out = append(out, val)
			}
		}
	}
	return out
}

func sessionIDFromFlattenedPSForConfig(fgArgs string, names map[string]bool, harnesses []config.Harness) string {
	raw := strings.TrimSpace(fgArgs)
	if raw == "" {
		return ""
	}
	fields := strings.Fields(raw)
	if len(fields) == 0 {
		return ""
	}
	args := unwrapEnvFields(fields)
	if len(args) == 0 {
		return ""
	}
	if harnesses == nil {
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
		}
	}
	rawCmd := raw
	if skipped := len(fields) - len(args); skipped > 0 {
		if stripped, ok := stripRawTokensPrefix(raw, fields[:skipped]); ok {
			rawCmd = stripped
		}
	}
	effective, ax, argStart, recognized := recognizeHarnessExec(args, names, func() []config.Harness { return harnesses })
	var restArgs []string
	if recognized {
		restArgs = args[argStart:]
	} else if name := filepath.Base(args[0]); interpreter(name) && len(args) > 1 {
		if hName, _, tail, ambig := matchFlattenedInterpreterScript(rawCmd, name, args, harnesses); !ambig && hName != "" && (len(names) == 0 || names[hName]) {
			recognized = true
			effective = hName
			restArgs = strings.Fields(tail)
		}
	}
	if !recognized {
		return ""
	}
	if !ax && isNonInteractiveHarnessArgv(effective, args, harnesses, false) {
		return ""
	}
	id, ok := sessionIDFromFlagArgsForConfig(effective, ax, restArgs, harnesses, true)
	if !ok {
		return ""
	}
	return id
}

// ps renders argv with spaces. The SSH match uses the exact configured
// endpoint and quoted remote executable, verb and ID generated for launch.
func foregroundClient(listing, paneCmd string, names map[string]bool, attach string) (int, string) {
	return foregroundClientForConfig(listing, paneCmd, names, nil, attach)
}

func foregroundClientForConfig(listing, paneCmd string, names map[string]bool, harnesses []config.Harness, attach string) (int, string) {
	pid, agent, _, _, _, _, _, _ := foregroundClientStatusForConfig(listing, paneCmd, "", names, harnesses, attach)
	return pid, agent
}

func isOpenCodeHarnessName(name string, harnesses []config.Harness) bool {
	return isFormatHarnessName(name, "opencode", harnesses, false)
}

func execPathMatches(launchBin, fgBin string) bool {
	if launchBin == "" || fgBin == "" {
		return false
	}
	launchHasPath := strings.ContainsAny(launchBin, `/\`)
	fgHasPath := strings.ContainsAny(fgBin, `/\`)
	if launchHasPath {
		if !filepath.IsAbs(launchBin) || !filepath.IsAbs(fgBin) {
			return false
		}
		return filepath.Clean(launchBin) == filepath.Clean(fgBin)
	}
	if fgHasPath {
		if !filepath.IsAbs(fgBin) {
			return false
		}
		if resolved, err := exec.LookPath(launchBin); err == nil && filepath.IsAbs(resolved) {
			return filepath.Clean(resolved) == filepath.Clean(fgBin)
		}
		return false
	}
	return launchBin == fgBin
}

func registeredEntryMatchesArgv(entryCmd string, fgArgv []string) bool {
	if len(fgArgv) == 0 {
		return false
	}
	cmd, ok := shell.FinalCommand(entryCmd)
	if !ok || len(cmd) == 0 {
		return false
	}
	launchArgs := unwrapEnvFields(cmd)
	fgArgs := unwrapEnvFields(fgArgv)
	if len(launchArgs) == 0 || len(launchArgs) != len(fgArgs) {
		return false
	}
	if !execPathMatches(launchArgs[0], fgArgs[0]) {
		return false
	}
	if bin := filepath.Base(launchArgs[0]); interpreter(bin) {
		script, idx := interpreterScriptArgIndex(bin, launchArgs[1:])
		if idx < 0 || !filepath.IsAbs(script) {
			return false
		}
	}
	return slices.Equal(fgArgs[1:], launchArgs[1:])
}

func registeredEntryMatchesFlattenedArgs(entryCmd, rawArgs string) bool {
	cmd, ok := shell.FinalCommand(entryCmd)
	if !ok || len(cmd) == 0 {
		return false
	}
	launchArgs := unwrapEnvFields(cmd)
	if len(launchArgs) == 0 {
		return false
	}
	for _, tok := range launchArgs {
		if strings.ContainsAny(tok, " \t") {
			return false
		}
	}
	bin := filepath.Base(launchArgs[0])
	post := launchArgs[1:]
	if interpreter(bin) {
		script, idx := interpreterScriptArgIndex(bin, launchArgs[1:])
		if idx != 0 || !filepath.IsAbs(script) {
			return false
		}
		post = launchArgs[2:]
	}
	if len(post) != 0 {
		return false
	}
	trimmedRaw := strings.TrimSpace(rawArgs)
	if trimmedRaw == "" {
		return false
	}
	if len(launchArgs) == 1 {
		if strings.ContainsAny(trimmedRaw, " \t") {
			return false
		}
		return execPathMatches(launchArgs[0], trimmedRaw)
	}
	firstTok, rest, found := strings.Cut(trimmedRaw, " ")
	if !found || !execPathMatches(launchArgs[0], firstTok) {
		return false
	}
	return rest == launchArgs[1]
}

func harnessFromRegisteredPID(paneTag string, pid int, rawArgs string, names map[string]bool, harnesses []config.Harness) string {
	if paneTag == "" || strings.Contains(paneTag, "/") || pid <= 0 {
		return ""
	}
	entry, ok := live.Lookup(paneTag)
	if !ok || entry.PID != pid || !live.Running(entry) {
		return ""
	}
	if !registeredEntryMatchesFlattenedArgs(entry.Cmd, rawArgs) {
		return ""
	}
	cmd, ok := shell.FinalCommand(entry.Cmd)
	if !ok || len(cmd) == 0 {
		return ""
	}
	args := unwrapEnvFields(cmd)
	if len(args) == 0 {
		return ""
	}
	bin := filepath.Base(args[0])
	if !interpreter(bin) {
		if names[bin] {
			return bin
		}
		return harnessNameForExec(bin, harnesses)
	}
	if script, ok := interpreterScriptArg(bin, args[1:]); ok {
		return matchInterpreterScriptHarness(script, names, harnesses)
	}
	return ""
}

func isClaudeVersionedForeground(argv0 string, pid int, harnesses []config.Harness) bool {
	if !semverBinaryName(normalizeExecBase(argv0)) {
		return false
	}
	if pid > 0 {
		birth := live.ProcessStartedAt(pid)
		for _, h := range harnesses {
			if h.Format == "claude" {
				if live.ClaudeSession(h, pid, birth) != "" {
					return true
				}
			}
		}
	}
	return isClaudeVersionedPath(argv0)
}

func foregroundClientStatusForConfig(listing, paneCmd, paneTag string, names map[string]bool, harnesses []config.Harness, attach string) (int, string, string, []string, bool, bool, bool, []string) {
	return foregroundClientStatusWithAttachSpecForConfig(listing, paneCmd, paneTag, names, harnesses, tmuxAttachSpec{line: attach})
}

func resolveInterpreterForeground(
	pid int,
	cmd, paneTag, rawArgs string,
	argv []string,
	exactArgv bool,
	requireScriptBase string,
	spacedConfigured bool,
	names map[string]bool,
	harnesses []config.Harness,
) (name string, unverified bool) {
	baseMatches := func(script string) bool {
		return requireScriptBase == "" || filepath.Base(script) == requireScriptBase
	}
	matchScript := func(script string) string {
		if hName := matchInterpreterScriptHarness(script, names, harnesses); hName != "" {
			return hName
		}
		if requireScriptBase != "" {
			return harnessNameForExec(requireScriptBase, harnesses)
		}
		return ""
	}
	if exactArgv {
		if a, ok := interpreterScriptArg(cmd, argv[1:]); ok && baseMatches(a) {
			return matchScript(a), false
		}
		return "", false
	}
	a, idx := interpreterScriptArgIndex(cmd, argv[1:])
	soleScript := idx == 0 && len(argv) == 2
	switch {
	case soleScript && baseMatches(a):
		name = matchScript(a)
	case harnessFromRegisteredPID(paneTag, pid, rawArgs, names, harnesses) != "":
		name = harnessFromRegisteredPID(paneTag, pid, rawArgs, names, harnesses)
	case idx >= 0 && baseMatches(a):
		if ocID, _ := live.OpenCodeRoute(pid); ocID != "" {
			if hName := matchInterpreterScriptHarness(a, names, harnesses); isOpenCodeHarnessName(hName, harnesses) {
				name = hName
			}
		} else if launch, active := live.PiRoute(pid); launch != "" && active != "" {
			if hName := matchInterpreterScriptHarness(a, names, harnesses); isPiHarnessName(hName, harnesses) {
				name = hName
			}
		}
	}
	if name != "" {
		if isNonInteractiveHarnessArgv(name, argv, harnesses, exactArgv) {
			return "", false
		}
		return name, false
	}
	maybeMatch := false
	if requireScriptBase != "" {
		if idx >= 0 && filepath.Base(a) == requireScriptBase {
			if cand := matchScript(a); cand != "" && !isNonInteractiveHarnessArgv(cand, argv, harnesses, false) {
				maybeMatch = true
			}
		}
		if !maybeMatch && spacedConfigured {
			hName, script, _, ambig := matchFlattenedInterpreterScript(rawArgs, cmd, argv, harnesses)
			if ambig || (hName != "" && filepath.Base(script) == requireScriptBase) {
				maybeMatch = true
			}
		}
	} else {
		if spacedConfigured {
			maybeMatch = true
		} else if idx >= 0 {
			if cand := matchInterpreterScriptHarness(a, names, harnesses); cand != "" && !isNonInteractiveHarnessArgv(cand, argv, harnesses, false) {
				maybeMatch = true
			}
		}
	}
	return "", maybeMatch
}

func foregroundClientStatusWithAttachSpecForConfig(listing, paneCmd, paneTag string, names map[string]bool, harnesses []config.Harness, spec tmuxAttachSpec) (int, string, string, []string, bool, bool, bool, []string) {
	attach := spec.line
	attachArgv := spec.rawArgv
	if harnesses == nil {
		if cfg, err := config.Load(); err == nil {
			harnesses = cfg.Harnesses
		}
	}
	var pid int
	var agent string
	var fgArgs string
	var fgArgv []string
	ambiguous := false
	interpUnverified := false
	expiredPi := false
	var matchedCandidates []string
	var unvCandidates []string
	addUnique := func(dst *[]string, id string) {
		if id != "" && !slices.Contains(*dst, id) {
			*dst = append(*dst, id)
		}
	}
	spacedConfigured := hasSpacedInterpreterScript(harnesses)
	collectRowCandidates := func(dst *[]string, rowPID int, rawArgs string, argv []string, exactArgv bool) {
		if rowPID > 0 {
			if ocID, _ := live.OpenCodeRoute(rowPID); ocID != "" {
				addUnique(dst, ocID)
			}
			if launch, active, fresh := live.PiRouteStatus(rowPID); launch != "" {
				if active != "" {
					addUnique(dst, active)
				}
				if !fresh {
					expiredPi = true
				}
			}
		}
		if exactArgv {
			addUnique(dst, sessionIDFromArgvForConfig(argv, names, harnesses))
			return
		}
		cand := sessionIDFromFlattenedPSForConfig(rawArgs, names, harnesses)
		if cand != "" {
			addUnique(dst, cand)
			return
		}
		if spacedConfigured {
			for _, id := range scanUnmatchedSpacedCandidateIDs(rawArgs) {
				addUnique(dst, id)
			}
		}
	}
	attachExecBin := spec.execBin()
	attachCmd := spec.execBase()
	for line := range strings.SplitSeq(listing, "\n") {
		f := ttyRow.FindStringSubmatch(line)
		if f == nil || f[2] != f[3] {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n <= 0 {
			continue
		}
		if launch, _, fresh := live.PiRouteStatus(n); launch != "" && !fresh {
			expiredPi = true
		}
		rawArgs := strings.TrimSpace(f[4])
		psFields := strings.Fields(f[4])
		var argv []string
		exactArgv := false
		if realArgv := processArgvFn(n); len(realArgv) > 0 {
			argv = realArgv
			rawArgs = strings.TrimSpace(strings.Join(realArgv, " "))
			exactArgv = true
		} else {
			argv = psFields
		}
		if len(argv) == 0 {
			continue
		}
		cmd := filepath.Base(argv[0])
		name := ""
		switch {
		case attachCmd != "" && (cmd == attachCmd || (!exactArgv && strings.ContainsAny(attachExecBin, " \t") && (rawArgs == attachExecBin || strings.HasPrefix(rawArgs, attachExecBin+" ")))):
			binMatches := func(wantBin, gotBin string, allowRel bool) bool {
				if spec.argv0 != "" {
					return gotBin == spec.argv0
				}
				return transportExecMatchesInDir(wantBin, gotBin, spec.relWD, allowRel)
			}
			if exactArgv {
				matchedAttach := false
				if len(attachArgv) > 0 {
					if len(argv) >= len(attachArgv) &&
						binMatches(attachArgv[0], argv[0], spec.allowRel) &&
						slices.Equal(argv[1:len(attachArgv)], attachArgv[1:]) &&
						isValidRemoteAttachTailArgv(argv[len(attachArgv):]) {
						matchedAttach = true
					}
				} else if len(spec.execFields) > 0 && spec.axCmd != "" {
					if len(argv) > len(spec.execFields) &&
						binMatches(spec.execFields[0], argv[0], spec.allowRel) &&
						slices.Equal(argv[1:len(spec.execFields)], spec.execFields[1:]) {
						remoteCmd := strings.TrimSpace(strings.Join(argv[len(spec.execFields):], " "))
						if matchesTmuxAttachRemoteCmd(remoteCmd, spec.axCmd, spec.isPwsh, spec.allowSSHMarker) {
							matchedAttach = true
						}
					}
				} else if binMatches(attachExecBin, argv[0], spec.allowRel) &&
					(flattenedAttachLineMatchesMode(rawArgs, attach, attachExecBin, false, spec.isPwsh) ||
						(spec.markedLine != "" && flattenedAttachLineMatchesMode(rawArgs, spec.markedLine, attachExecBin, false, spec.isPwsh))) {
					matchedAttach = true
				}
				if matchedAttach {
					if spec.argv0 != "" {
						realBin := ""
						if len(spec.execFields) > 0 {
							realBin = spec.execFields[0]
						}
						okExe, unvExe := verifyArgv0ExeMatch(n, realBin, spec.relWD, spec.envFields)
						if okExe {
							name = attachCmd
						} else if unvExe {
							interpUnverified = true
						}
					} else {
						name = attachCmd
					}
				}
			} else {
				gotBin := argv[0]
				execOK := false
				if strings.ContainsAny(attachExecBin, " \t") {
					if rawArgs == attachExecBin || strings.HasPrefix(rawArgs, attachExecBin+" ") {
						execOK = binMatches(attachExecBin, attachExecBin, true)
					}
				} else {
					execOK = binMatches(attachExecBin, gotBin, true)
				}
				if execOK && (flattenedAttachLineMatchesMode(rawArgs, attach, attachExecBin, len(attachArgv) > 0, spec.isPwsh) ||
					(spec.markedLine != "" && flattenedAttachLineMatchesMode(rawArgs, spec.markedLine, attachExecBin, false, spec.isPwsh))) {
					interpUnverified = true
				}
			}
		case paneCmd == "agy" && cmd == "agy" && names["agy"]:
			name = "agy"
		case names["grok"] && live.IsGrokBinary(cmd):
			name = "grok"
		case cmd == "muse" || museBinary.MatchString(cmd):
			name = "muse"
		case !isInteractiveShell(paneCmd) && !interpreter(paneCmd) && cmd == paneCmd && names[cmd]:
			name = cmd
		case names["omp"] && cmd == "omp" && semverBinaryName(normalizeExecBase(paneCmd)):
			// macOS reports the versioned executable as comm, but argv[0]
			// remains omp. Only the adapter's fresh PID route supplies an ID.
			name = "omp"
		case names["claude"] && !isInteractiveShell(paneCmd) && !interpreter(paneCmd) && cmd == paneCmd && isClaudeVersionedForeground(argv[0], n, harnesses):
			name = "claude"
		case !isInteractiveShell(paneCmd) && !interpreter(paneCmd) && cmd == paneCmd && harnessNameForExec(cmd, harnesses) != "":
			name = harnessNameForExec(cmd, harnesses)
		case !isInteractiveShell(paneCmd) && interpreter(cmd) && len(argv) > 1:
			reqBase := paneCmd
			if interpreter(paneCmd) {
				reqBase = ""
			}
			var unv bool
			name, unv = resolveInterpreterForeground(n, cmd, paneTag, rawArgs, argv, exactArgv, reqBase, spacedConfigured, names, harnesses)
			if unv {
				interpUnverified = true
				collectRowCandidates(&unvCandidates, n, rawArgs, argv, false)
			}
		case interpreter(paneCmd) && !interpreter(cmd) && names[cmd]:
			name = cmd
		}
		if name != "" && attachCmd == "" && isNonInteractiveHarnessArgv(name, argv, harnesses, exactArgv) {
			name = ""
		}
		if name == "" {
			continue
		}
		collectRowCandidates(&matchedCandidates, n, rawArgs, argv, exactArgv)
		if pid != 0 {
			ambiguous = true
			continue
		}
		pid, agent, fgArgs = n, name, rawArgs
		if exactArgv {
			fgArgv = argv
		} else {
			fgArgv = nil
		}
	}
	if ambiguous || (pid != 0 && interpUnverified) {
		for _, id := range unvCandidates {
			addUnique(&matchedCandidates, id)
		}
		return 0, "", "", nil, true, interpUnverified, expiredPi, matchedCandidates
	}
	if pid != 0 {
		return pid, agent, fgArgs, fgArgv, false, false, expiredPi, unvCandidates
	}
	return 0, "", "", nil, false, interpUnverified, expiredPi, unvCandidates
}
