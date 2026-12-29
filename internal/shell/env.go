package shell

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// EnvBinaryFlavor classifies which `env` implementation an invocation resolves to.
type EnvBinaryFlavor int

const (
	EnvFlavorBSD EnvBinaryFlavor = iota
	EnvFlavorGNU
	EnvFlavorMissing
	EnvFlavorIndeterminate
)

// EnvState tracks environment variables, altpath (-P), and working directory
// across nested `env` invocations and shell setup statements.
type EnvState struct {
	EnvMap      map[string]string
	AltPath     string
	CurWD       string
	UnknownPath bool
	pathPrefix  string // complete literal directories before a dynamic PATH suffix
	UnknownWD   bool
	AllowOSWD   bool
}

// EnvPrefixResult is the single-pass result of parsing leading `env`/`genv`
// wrappers and leading NAME=VALUE assignments under discovery policy
// (expanding -S/--split-string up to a bounded depth and failing closed on
// unsupported, ambiguous, or malformed options).
type EnvPrefixResult struct {
	OK             bool
	Indeterminate  bool
	Expanded       []string
	ExecFields     []string
	UsedDynamicEnv bool
	HasEnvPrefix   bool
	Argv0Override  string
	EffectiveWD    string
	HasRelativeEnv bool
	CustomPath     bool
	HasPath        bool
	PathValue      string
	HasAltPath     bool
	AltPath        string
}

// IsEnvBinary reports whether tok refers to `env` or `genv`.
func IsEnvBinary(tok string) bool {
	bin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(tok))), ".exe")
	return bin == "env" || bin == "genv"
}

func isEnvAssignToken(tok string) bool {
	return strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-")
}

// HasEnvPrefix reports whether fields starts with an `env`/`genv` binary or
// a leading NAME=VALUE assignment.
func HasEnvPrefix(fields []string) bool {
	return len(fields) > 0 && (IsEnvBinary(fields[0]) || isEnvAssignToken(fields[0]))
}

// IsRelativePathToken reports whether val looks like a non-absolute path token.
func IsRelativePathToken(val string) bool {
	v := strings.TrimSpace(val)
	if v == "" || strings.HasPrefix(v, "~") {
		return false
	}
	if v == "." || v == ".." || strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") || strings.HasPrefix(v, `.\`) || strings.HasPrefix(v, `..\`) {
		return true
	}
	return strings.ContainsAny(v, `/\`) && !filepath.IsAbs(v)
}

func isPathEnvVarName(name string) bool {
	switch strings.ToUpper(strings.TrimSpace(name)) {
	case "KUBECONFIG", "SSH_AUTH_SOCK", "DOCKER_CONFIG", "AWS_SHARED_CREDENTIALS_FILE",
		"AWS_CONFIG_FILE", "GOOGLE_APPLICATION_CREDENTIALS", "TALOSCONFIG",
		"HELM_KUBECONFIG", "KUBECTL_KUBERC", "XDG_CONFIG_HOME", "XDG_STATE_HOME",
		"XDG_DATA_HOME", "HOME", "PWD", "PATH":
		return true
	}
	return false
}

// Drive letters contain a colon on Windows. Split native path lists
// without discarding empty elements, which depend on the launch cwd.
func pathListHasRelative(val string, emptyMeansCwd, requireAbs bool) bool {
	for part := range strings.SplitSeq(val, string(os.PathListSeparator)) {
		if emptyMeansCwd && part == "" || IsRelativePathToken(part) {
			return true
		}
		if requireAbs && part != "" && !filepath.IsAbs(part) && !strings.HasPrefix(part, "~") {
			return true
		}
	}
	return false
}

func assignHasRelativePath(key, val string) bool {
	return pathListHasRelative(val, strings.EqualFold(strings.TrimSpace(key), "PATH"), isPathEnvVarName(key))
}

func cloneProcessEnvMap() map[string]string {
	raw := os.Environ()
	m := make(map[string]string, len(raw))
	for _, kv := range raw {
		if k, v, ok := strings.Cut(kv, "="); ok {
			if runtime.GOOS == "windows" && strings.EqualFold(k, "PATH") {
				k = "PATH"
			}
			m[k] = v
		}
	}
	return m
}

func cloneEnvState(st EnvState) EnvState {
	st.EnvMap = maps.Clone(st.EnvMap)
	return st
}

func (st EnvState) effectiveWD() string {
	if st.CurWD == "" && st.AllowOSWD && !st.UnknownWD {
		wd, _ := os.Getwd()
		return wd
	}
	return st.CurWD
}

func applyEnvChdir(st *EnvState, dir string) {
	d := strings.TrimSpace(dir)
	if st == nil || d == "" {
		return
	}
	if filepath.IsAbs(d) {
		st.CurWD, st.UnknownWD = filepath.Clean(d), false
		return
	}
	if st.UnknownWD {
		return
	}
	base := st.effectiveWD()
	if base == "" {
		st.UnknownWD = true
		return
	}
	st.CurWD = filepath.Clean(filepath.Join(base, d))
}

func isGNUEnvPath(p string) bool {
	if p == "" {
		return false
	}
	cleaned := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	return strings.Contains(cleaned, "/gnubin/") || strings.Contains(cleaned, "/coreutils/") || strings.HasSuffix(cleaned, "/genv")
}

func searchEnvPathList(tok, pathList, curWD string, unknownWD bool) (string, bool) {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) {
			if unknownWD || curWD == "" {
				return "", true
			}
			dir = filepath.Join(curWD, dir)
		}
		cand := filepath.Join(dir, tok)
		if runtime.GOOS == "windows" {
			// Search this directory only, honoring PATHEXT rather than Unix mode bits.
			if found, err := exec.LookPath(cand); err == nil {
				return found, false
			}
			continue
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return filepath.Clean(cand), false
		}
	}
	return "", false
}

// ClassifyEnvBinary determines whether envToken resolves to GNU env, BSD env,
// a missing executable, or an indeterminate target under st.
func ClassifyEnvBinary(envToken string, st *EnvState) EnvBinaryFlavor {
	tok := strings.TrimSpace(envToken)
	if tok == "" {
		return EnvFlavorMissing
	}
	if strings.TrimSuffix(strings.ToLower(filepath.Base(tok)), ".exe") == "genv" || isGNUEnvPath(tok) {
		return EnvFlavorGNU
	}
	var cur EnvState
	if st != nil {
		cur = *st
	}
	effectiveWD := cur.effectiveWD()

	var resolved string
	var indeterminate bool
	switch {
	case strings.ContainsAny(tok, `/\`):
		if filepath.IsAbs(tok) {
			resolved = filepath.Clean(tok)
		} else if cur.UnknownWD || effectiveWD == "" {
			return EnvFlavorIndeterminate
		} else {
			resolved = filepath.Clean(filepath.Join(effectiveWD, tok))
		}
	case cur.AltPath != "":
		resolved, indeterminate = searchEnvPathList(tok, cur.AltPath, effectiveWD, cur.UnknownWD)
	case cur.UnknownPath:
		// On Linux a resolved env is GNU, even if later PATH entries
		// are dynamic. A miss in the known prefix proves nothing.
		if runtime.GOOS == "linux" && cur.pathPrefix != "" {
			if found, _ := searchEnvPathList(tok, cur.pathPrefix, effectiveWD, cur.UnknownWD); found != "" {
				return EnvFlavorGNU
			}
		}
		return EnvFlavorIndeterminate
	case cur.EnvMap != nil:
		if pathVal, ok := cur.EnvMap["PATH"]; ok {
			resolved, indeterminate = searchEnvPathList(tok, pathVal, effectiveWD, cur.UnknownWD)
		} else if runtime.GOOS != "windows" {
			resolved, indeterminate = searchEnvPathList(tok, "/usr/bin:/bin:/usr/sbin:/sbin", effectiveWD, cur.UnknownWD)
		}
	case effectiveWD != "" || cur.UnknownWD:
		resolved, indeterminate = searchEnvPathList(tok, os.Getenv("PATH"), effectiveWD, cur.UnknownWD)
	default:
		if found, err := exec.LookPath(tok); err == nil {
			resolved = filepath.Clean(found)
		}
	}
	if indeterminate {
		return EnvFlavorIndeterminate
	}
	if resolved == "" {
		return EnvFlavorMissing
	}
	// Linux defaults to GNU semantics only after PATH resolution succeeds.
	if runtime.GOOS == "linux" || isGNUEnvPath(resolved) {
		return EnvFlavorGNU
	}
	if target, err := filepath.EvalSymlinks(resolved); err == nil && isGNUEnvPath(target) {
		return EnvFlavorGNU
	}
	return EnvFlavorBSD
}

func parseEnvVarName(s string, start int) (string, int, bool) {
	if start+2 >= len(s) || s[start] != '$' || s[start+1] != '{' {
		return "", 0, false
	}
	end := strings.IndexByte(s[start+2:], '}')
	if end <= 0 {
		return "", 0, false
	}
	name := s[start+2 : start+2+end]
	for i := 0; i < len(name); i++ {
		c := name[i]
		letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
		if !letter && (i == 0 || c < '0' || c > '9') {
			return "", 0, false
		}
	}
	return name, start + 2 + end + 1, true
}

func decodeEnvEscape(c byte) (byte, bool) {
	switch c {
	case 'n':
		return '\n', true
	case 'r':
		return '\r', true
	case 't':
		return '\t', true
	case 'f':
		return '\f', true
	case 'v':
		return '\v', true
	}
	return 0, false
}

func splitEnvString(s string, envMap map[string]string, preserveEmpty bool) ([]string, bool, bool) {
	var parts []string
	var cur strings.Builder
	inToken, usedEnv := false, false
	flush := func() {
		if inToken {
			parts = append(parts, cur.String())
			cur.Reset()
			inToken = false
		}
	}
	for i := 0; i < len(s); {
		switch c := s[i]; c {
		case ' ', '\t', '\n', '\r':
			flush()
			i++
		case '#':
			if !inToken {
				return parts, usedEnv, true
			}
			cur.WriteByte(c)
			i++
		case '\'':
			inToken = true
			i++
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '\\') {
					cur.WriteByte(s[i+1])
					i += 2
				} else if s[i] == '\'' {
					i++
					closed = true
					break
				} else {
					cur.WriteByte(s[i])
					i++
				}
			}
			if !closed {
				return nil, usedEnv, false
			}
		case '"':
			inToken = true
			i++
			closed := false
			for i < len(s) {
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				if s[i] == '\\' {
					if i+1 >= len(s) {
						return nil, usedEnv, false
					}
					i++
					if esc, ok := decodeEnvEscape(s[i]); ok {
						cur.WriteByte(esc)
					} else if s[i] == '_' {
						cur.WriteByte(' ')
					} else if s[i] == 'c' {
						return nil, usedEnv, false
					} else {
						cur.WriteByte(s[i])
					}
					i++
				} else if s[i] == '$' {
					name, nextIdx, ok := parseEnvVarName(s, i)
					if !ok {
						return nil, true, false
					}
					usedEnv = true
					cur.WriteString(envMap[name])
					i = nextIdx
				} else {
					cur.WriteByte(s[i])
					i++
				}
			}
			if !closed {
				return nil, usedEnv, false
			}
		case '\\':
			if i+1 >= len(s) {
				return nil, usedEnv, false
			}
			i++
			if esc, ok := decodeEnvEscape(s[i]); ok {
				inToken = true
				cur.WriteByte(esc)
			} else {
				switch s[i] {
				case '_':
					flush()
				case 'c':
					flush()
					return parts, usedEnv, true
				case ' ', '\t', '"', '\'', '\\', '$', '#':
					inToken = true
					cur.WriteByte(s[i])
				default:
					return nil, usedEnv, false
				}
			}
			i++
		case '$':
			name, nextIdx, ok := parseEnvVarName(s, i)
			if !ok {
				return nil, true, false
			}
			usedEnv = true
			if val, exists := envMap[name]; exists && (val != "" || preserveEmpty) {
				inToken = true
				cur.WriteString(val)
			}
			i = nextIdx
		default:
			inToken = true
			cur.WriteByte(c)
			i++
		}
	}
	flush()
	return parts, usedEnv, true
}

type envInvocation struct {
	flavor        EnvBinaryFlavor
	rest          []string
	prefixTokens  []string
	ignoreEnv     bool
	unsets        []string
	assigns       [][2]string
	altPath       string
	hasAltPath    bool
	chdir         string
	hasChdir      bool
	argv0         string
	hasArgv0      bool
	hasRelOption  bool
	splitFound    bool
	splitValue    string
	splitPrefix   string
	splitAfter    []string
	rejected      bool
	indeterminate bool
}

// parseEnvInvocation parses a single `env`/`genv` invocation starting at argv[0].
// Both strict scrollback restore (allowSplit=false) and live discovery
// (allowSplit=true) share this parser so GNU/BSD flag handling, -0/--null
// rejection, -P platform validation, and unknown-option fail-closed behavior
// stay consistent.
func parseEnvInvocation(argv []string, st *EnvState, allowSplit bool) envInvocation {
	var inv envInvocation
	if len(argv) == 0 {
		inv.rejected = true
		return inv
	}
	inv.flavor = ClassifyEnvBinary(argv[0], st)

	checkDashP := func() bool {
		if inv.flavor == EnvFlavorBSD {
			return true
		}
		inv.rejected = true
		inv.indeterminate = inv.flavor == EnvFlavorIndeterminate
		return false
	}
	applyValOpt := func(code byte, val string) {
		switch code {
		case 'P':
			inv.hasAltPath, inv.altPath = true, val
			if pathListHasRelative(val, true, true) {
				inv.hasRelOption = true
			}
		case 'u':
			inv.unsets = append(inv.unsets, val)
		case 'C':
			inv.hasChdir, inv.chdir = true, val
			if !filepath.IsAbs(val) {
				inv.hasRelOption = true
			}
		case 'a':
			inv.hasArgv0, inv.argv0 = true, val
		}
	}
	recordSplit := func(val, shortPrefix string, after []string) envInvocation {
		if !allowSplit {
			inv.rejected, inv.indeterminate = true, true
			return inv
		}
		switch inv.flavor {
		case EnvFlavorGNU, EnvFlavorBSD:
			inv.splitFound, inv.splitValue, inv.splitPrefix, inv.splitAfter = true, val, shortPrefix, after
		case EnvFlavorIndeterminate:
			inv.rejected, inv.indeterminate = true, true
		default:
			inv.rejected = true
		}
		return inv
	}

	rest, inAssigns := argv[1:], false
	for len(rest) > 0 {
		arg := rest[0]
		if inAssigns || !strings.HasPrefix(arg, "-") {
			if k, v, ok := strings.Cut(arg, "="); ok && !strings.HasPrefix(arg, "-") {
				inAssigns = true
				inv.assigns = append(inv.assigns, [2]string{k, v})
				inv.prefixTokens, rest = append(inv.prefixTokens, arg), rest[1:]
				continue
			}
			break
		}
		if arg == "--" || arg == "-" {
			if arg == "--" {
				inAssigns = true
			} else {
				inv.ignoreEnv = true
			}
			inv.prefixTokens, rest = append(inv.prefixTokens, arg), rest[1:]
			continue
		}
		if strings.HasPrefix(arg, "--") {
			name, val, hasEq := strings.Cut(arg, "=")
			takeVal := func() (string, []string, bool) {
				if hasEq {
					return val, rest[1:], true
				}
				if len(rest) < 2 {
					inv.rejected = true
					return "", nil, false
				}
				return rest[1], rest[2:], true
			}
			switch name {
			case "--ignore-environment", "--debug", "--list-signal-handling":
				if hasEq {
					inv.rejected = true
					return inv
				}
				if name == "--ignore-environment" {
					inv.ignoreEnv = true
				}
			case "--block-signal", "--default-signal", "--ignore-signal":
			case "--split-string":
				v, after, ok := takeVal()
				if !ok {
					return inv
				}
				return recordSplit(v, "", after)
			case "--unset", "--chdir", "--argv0":
				v, after, ok := takeVal()
				if !ok {
					return inv
				}
				if hasEq {
					inv.prefixTokens = append(inv.prefixTokens, arg)
				} else {
					inv.prefixTokens = append(inv.prefixTokens, arg, v)
				}
				rest = after
				applyValOpt(map[string]byte{"--unset": 'u', "--chdir": 'C', "--argv0": 'a'}[name], v)
				continue
			default:
				// Reject --null and any unknown long option (e.g. --help, --version, --bogus).
				inv.rejected = true
				return inv
			}
			inv.prefixTokens, rest = append(inv.prefixTokens, arg), rest[1:]
			continue
		}
		takesNext := false
		var shortPrefix strings.Builder
		for j := 1; j < len(arg); j++ {
			ch := arg[j]
			switch ch {
			case 'i':
				inv.ignoreEnv = true
				shortPrefix.WriteByte(ch)
			case 'v':
				shortPrefix.WriteByte(ch)
			case 'S', 'P', 'u', 'C', 'a':
				if ch == 'P' && !checkDashP() {
					return inv
				}
				var val string
				nextRest := rest[1:]
				if j+1 < len(arg) {
					val = arg[j+1:]
				} else if len(rest) >= 2 {
					takesNext, val, nextRest = true, rest[1], rest[2:]
				} else {
					inv.rejected = true
					return inv
				}
				if ch == 'S' {
					return recordSplit(val, shortPrefix.String(), nextRest)
				}
				applyValOpt(ch, val)
				j = len(arg)
			default:
				// Reject -0 and any unknown short option.
				inv.rejected = true
				return inv
			}
		}
		if takesNext {
			inv.prefixTokens, rest = append(inv.prefixTokens, arg, rest[1]), rest[2:]
		} else {
			inv.prefixTokens, rest = append(inv.prefixTokens, arg), rest[1:]
		}
	}
	inv.rest = rest
	return inv
}

func applyEnvInvocationState(st *EnvState, inv envInvocation) {
	if st == nil {
		return
	}
	if inv.ignoreEnv || len(inv.unsets) > 0 || len(inv.assigns) > 0 {
		if st.EnvMap == nil {
			st.EnvMap = cloneProcessEnvMap()
		}
		if inv.ignoreEnv {
			clear(st.EnvMap)
			st.UnknownPath = false
		}
		for _, u := range inv.unsets {
			delete(st.EnvMap, u)
			if u == "PATH" {
				st.UnknownPath = false
			}
		}
		for _, kv := range inv.assigns {
			st.EnvMap[kv[0]] = kv[1]
			if kv[0] == "PATH" {
				st.UnknownPath = false
			}
		}
	}
	if inv.hasChdir {
		applyEnvChdir(st, inv.chdir)
	}
	st.AltPath = inv.altPath
}

// unwrapEnvPrefixArgvWithState implements strict scrollback/command policy:
// it never expands -S/--split-string (marking it opaque) and never falls back
// to the current process working directory when historic cwd is unknown.
func unwrapEnvPrefixArgvWithState(argv []string, st *EnvState) ([]string, bool, bool) {
	inv := parseEnvInvocation(argv, st, false)
	if inv.rejected {
		return nil, false, inv.indeterminate
	}
	applyEnvInvocationState(st, inv)
	return inv.rest, len(inv.rest) > 0, false
}

// ParseEnvPrefix parses and expands leading `env`/`genv` wrappers and leading
// NAME=VALUE assignments under live discovery policy.
func ParseEnvPrefix(fields []string, launchWD string) EnvPrefixResult {
	return parseEnvPrefixDepth(fields, strings.TrimSpace(launchWD), 0)
}

func parseEnvPrefixDepth(fields []string, launchWD string, depth int) EnvPrefixResult {
	if depth > 4 {
		return EnvPrefixResult{EffectiveWD: launchWD}
	}
	pathVal, hasPath := os.LookupEnv("PATH")
	if !HasEnvPrefix(fields) {
		return EnvPrefixResult{
			OK: true, Expanded: fields, ExecFields: fields,
			EffectiveWD: launchWD, HasPath: hasPath, PathValue: pathVal,
		}
	}

	st := EnvState{CurWD: launchWD, AllowOSWD: true}
	ensureEnv := func() map[string]string {
		if st.EnvMap == nil {
			st.EnvMap = cloneProcessEnvMap()
		}
		return st.EnvMap
	}

	effWD := launchWD
	var out []string
	res := EnvPrefixResult{HasEnvPrefix: true, HasPath: hasPath, PathValue: pathVal}
	fail := func(indet, dyn bool, wd string) EnvPrefixResult {
		return EnvPrefixResult{
			Indeterminate: indet, HasEnvPrefix: true,
			UsedDynamicEnv: res.UsedDynamicEnv || dyn, EffectiveWD: wd, HasRelativeEnv: true,
		}
	}
	trackAssign := func(k, v string) {
		if assignHasRelativePath(k, v) {
			res.HasRelativeEnv = true
		}
		if k == "PATH" {
			res.CustomPath, res.HasPath, res.PathValue = true, true, v
		}
	}

	cur := fields
	for len(cur) > 0 {
		if IsEnvBinary(cur[0]) {
			inv := parseEnvInvocation(cur, &st, true)
			if inv.rejected {
				return fail(inv.indeterminate, false, launchWD)
			}
			if inv.splitFound {
				parts, partUsedEnv, ok := splitEnvString(inv.splitValue, ensureEnv(), inv.flavor == EnvFlavorGNU)
				if !ok {
					return fail(false, partUsedEnv, launchWD)
				}
				out = append(out, cur[0])
				out = append(out, inv.prefixTokens...)
				if inv.splitPrefix != "" {
					out = append(out, "-"+inv.splitPrefix)
				}
				out = append(out, parts...)
				out = append(out, inv.splitAfter...)
				next := parseEnvPrefixDepth(out, launchWD, depth+1)
				next.UsedDynamicEnv = next.UsedDynamicEnv || res.UsedDynamicEnv || partUsedEnv
				return next
			}

			out = append(out, cur[0])
			out = append(out, inv.prefixTokens...)

			// Update effective argv0 (reset on nested env).
			res.Argv0Override = ""
			if inv.hasArgv0 {
				res.Argv0Override = inv.argv0
			}
			if inv.hasRelOption {
				res.HasRelativeEnv = true
			}
			if inv.ignoreEnv || slices.Contains(inv.unsets, "PATH") {
				res.CustomPath, res.HasPath, res.PathValue = true, false, ""
			}
			for _, kv := range inv.assigns {
				trackAssign(kv[0], kv[1])
			}
			res.HasAltPath, res.AltPath = inv.hasAltPath, inv.altPath
			if inv.hasAltPath {
				res.CustomPath = true
			}
			if inv.hasChdir {
				if d := strings.TrimSpace(inv.chdir); filepath.IsAbs(d) {
					effWD = filepath.Clean(d)
				} else if d != "" && effWD != "" {
					effWD = filepath.Clean(filepath.Join(effWD, d))
				}
			}

			applyEnvInvocationState(&st, inv)
			cur = inv.rest
			continue
		}
		if k, v, ok := strings.Cut(cur[0], "="); ok && !strings.HasPrefix(cur[0], "-") {
			ensureEnv()[k] = v
			trackAssign(k, v)
			out, cur = append(out, cur[0]), cur[1:]
			continue
		}
		break
	}

	if len(cur) == 0 {
		// Env prefix with no command to execute: fail closed.
		return fail(false, false, effWD)
	}
	execStart := len(out)
	out = append(out, cur...)
	res.OK, res.Expanded, res.ExecFields, res.EffectiveWD = true, out, out[execStart:], effWD
	return res
}

func unwrapEnvFields(in []string) ([]string, bool) {
	if res := ParseEnvPrefix(in, ""); res.HasEnvPrefix {
		if !res.OK || len(res.ExecFields) == 0 {
			return nil, false
		}
		return res.ExecFields, true
	}
	return in, true
}

// LastCommandArgv extracts the final command argv from a native argv slice
// (preferred when non-empty) or a shell command string, unwrapping any
// leading env/genv/assignment prefixes.
func LastCommandArgv(argv []string, text string) ([]string, bool) {
	var (
		cmds [][]string
		err  error
	)
	if len(argv) > 0 {
		in, ok := unwrapEnvFields(argv)
		if !ok {
			return nil, false
		}
		cmds, err = ArgvCommands(in)
	} else {
		cmds, err = Commands(text)
	}
	if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) == 0 {
		return nil, false
	}
	final, ok := unwrapEnvFields(cmds[len(cmds)-1])
	if !ok {
		return nil, false
	}
	return slices.Clone(final), len(final) > 0
}
