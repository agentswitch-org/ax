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
	"runtime"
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
	bin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(tok))), ".exe")
	return bin == "env" || bin == "genv"
}

func searchExecutableInPathList(tok, pathList, curWD string) string {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) && curWD != "" {
			dir = filepath.Join(curWD, dir)
		}
		cand := filepath.Join(dir, tok)
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return filepath.Clean(cand)
		}
	}
	return ""
}

func lookupEnvBinaryPath(envToken string, envMap map[string]string, altPath, curWD string) string {
	tok := strings.TrimSpace(envToken)
	if tok == "" {
		return ""
	}
	if strings.ContainsAny(tok, `/\`) {
		if !filepath.IsAbs(tok) && curWD != "" {
			return filepath.Clean(filepath.Join(curWD, tok))
		}
		return filepath.Clean(tok)
	}
	if altPath != "" {
		return searchExecutableInPathList(tok, altPath, curWD)
	}
	if envMap != nil {
		if pathVal, ok := envMap["PATH"]; ok {
			return searchExecutableInPathList(tok, pathVal, curWD)
		}
		if runtime.GOOS != "windows" {
			return searchExecutableInPathList(tok, "/usr/bin:/bin:/usr/sbin:/sbin", curWD)
		}
		return ""
	}
	if curWD != "" {
		return searchExecutableInPathList(tok, os.Getenv("PATH"), curWD)
	}
	if resolved, err := exec.LookPath(tok); err == nil {
		return filepath.Clean(resolved)
	}
	return ""
}

func envSplitPreservesEmptyVar(envToken string, envMap map[string]string, altPath, curWD string) bool {
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(envToken))), ".exe")
	if base == "genv" {
		return true
	}
	if runtime.GOOS == "linux" {
		return true
	}
	isGNUPath := func(p string) bool {
		if p == "" {
			return false
		}
		cleaned := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
		return strings.Contains(cleaned, "/gnubin/") || strings.Contains(cleaned, "/coreutils/") || strings.HasSuffix(cleaned, "/genv")
	}
	if isGNUPath(envToken) {
		return true
	}
	resolved := lookupEnvBinaryPath(envToken, envMap, altPath, curWD)
	if isGNUPath(resolved) {
		return true
	}
	if resolved != "" {
		if target, err := filepath.EvalSymlinks(resolved); err == nil && isGNUPath(target) {
			return true
		}
	}
	return false
}

func hasEnvWrapper(fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	return isEnvBinaryName(fields[0]) || (strings.Contains(fields[0], "=") && !strings.HasPrefix(fields[0], "-"))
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
		if i == 0 {
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
				return "", 0, false
			}
		} else if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return "", 0, false
		}
	}
	return name, start + 2 + end + 1, true
}

func splitGNUEnvString(s string, envMap map[string]string, preserveEmpty bool) ([]string, bool, bool) {
	var parts []string
	var cur strings.Builder
	inToken := false
	usedEnv := false
	for i := 0; i < len(s); {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			if inToken {
				parts = append(parts, cur.String())
				cur.Reset()
				inToken = false
			}
			i++
			continue
		}
		if c == '#' && !inToken {
			break
		}
		if c == '\'' {
			inToken = true
			i++
			closed := false
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '\\') {
					cur.WriteByte(s[i+1])
					i += 2
					continue
				}
				if s[i] == '\'' {
					i++
					closed = true
					break
				}
				cur.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, usedEnv, false
			}
			continue
		}
		if c == '"' {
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
					switch s[i] {
					case 'n':
						cur.WriteByte('\n')
					case 'r':
						cur.WriteByte('\r')
					case 't':
						cur.WriteByte('\t')
					case 'f':
						cur.WriteByte('\f')
					case 'v':
						cur.WriteByte('\v')
					case '_':
						cur.WriteByte(' ')
					case 'c':
						return nil, usedEnv, false
					default:
						cur.WriteByte(s[i])
					}
					i++
					continue
				}
				if s[i] == '$' {
					name, nextIdx, ok := parseEnvVarName(s, i)
					if !ok {
						return nil, true, false
					}
					usedEnv = true
					cur.WriteString(envMap[name])
					i = nextIdx
					continue
				}
				cur.WriteByte(s[i])
				i++
			}
			if !closed {
				return nil, usedEnv, false
			}
			continue
		}
		if c == '\\' {
			if i+1 >= len(s) {
				return nil, usedEnv, false
			}
			i++
			switch s[i] {
			case '_':
				if inToken {
					parts = append(parts, cur.String())
					cur.Reset()
					inToken = false
				}
			case 'c':
				if inToken {
					parts = append(parts, cur.String())
				}
				return parts, usedEnv, true
			case 'n':
				inToken = true
				cur.WriteByte('\n')
			case 'r':
				inToken = true
				cur.WriteByte('\r')
			case 't':
				inToken = true
				cur.WriteByte('\t')
			case 'f':
				inToken = true
				cur.WriteByte('\f')
			case 'v':
				inToken = true
				cur.WriteByte('\v')
			case ' ', '\t', '"', '\'', '\\', '$', '#':
				inToken = true
				cur.WriteByte(s[i])
			default:
				return nil, usedEnv, false
			}
			i++
			continue
		}
		if c == '$' {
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
			continue
		}
		inToken = true
		cur.WriteByte(c)
		i++
	}
	if inToken {
		parts = append(parts, cur.String())
	}
	return parts, usedEnv, true
}

func currentEnvMap() map[string]string {
	env := os.Environ()
	m := make(map[string]string, len(env))
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func expandEnvSplitString(fields []string) ([]string, bool) {
	expanded, _, ok := expandEnvSplitStringWithMeta(fields)
	return expanded, ok
}

func expandEnvSplitStringWithMeta(fields []string) ([]string, bool, bool) {
	return expandEnvSplitStringDepth(fields, 0)
}

func expandEnvSplitStringDepth(fields []string, depth int) ([]string, bool, bool) {
	if depth > 4 || len(fields) == 0 {
		return fields, false, depth <= 4
	}
	if !hasEnvWrapper(fields) {
		return fields, false, true
	}
	var envMap map[string]string
	ensureEnv := func() map[string]string {
		if envMap == nil {
			envMap = currentEnvMap()
		}
		return envMap
	}
	var out []string
	i := 0
	expandedAny := false
	usedEnvAny := false
	nextAltPath := ""
	curWD := ""
	for i < len(fields) {
		if isEnvBinaryName(fields[i]) {
			preserveEmpty := envSplitPreservesEmptyVar(fields[i], envMap, nextAltPath, curWD)
			out = append(out, fields[i])
			i++
			pendingIgnore := false
			inAssigns := false
			pendingAltPath := ""
			pendingChdir := ""
			var pendingUnset []string
			var pendingAssigns [][2]string
			for i < len(fields) {
				arg := fields[i]
				if inAssigns {
					if k, v, ok := strings.Cut(arg, "="); ok && !strings.HasPrefix(arg, "-") {
						pendingAssigns = append(pendingAssigns, [2]string{k, v})
						out = append(out, arg)
						i++
						continue
					}
					break
				}
				if arg == "--" {
					out = append(out, arg)
					i++
					break
				}
				switch arg {
				case "-i", "-", "--ignore-environment":
					pendingIgnore = true
					out = append(out, arg)
					i++
					continue
				case "-0", "-v", "--null", "--debug", "--list-signal-handling",
					"--block-signal", "--default-signal", "--ignore-signal":
					out = append(out, arg)
					i++
					continue
				case "-u", "--unset":
					out = append(out, arg)
					if i+1 < len(fields) {
						pendingUnset = append(pendingUnset, fields[i+1])
						out = append(out, fields[i+1])
						i += 2
						continue
					}
					i++
					continue
				case "-P":
					out = append(out, arg)
					if i+1 < len(fields) {
						pendingAltPath = fields[i+1]
						out = append(out, fields[i+1])
						i += 2
						continue
					}
					i++
					continue
				case "-C", "--chdir":
					out = append(out, arg)
					if i+1 < len(fields) {
						pendingChdir = fields[i+1]
						out = append(out, fields[i+1])
						i += 2
						continue
					}
					i++
					continue
				case "-a", "--argv0":
					out = append(out, arg)
					if i+1 < len(fields) {
						out = append(out, fields[i+1])
						i += 2
						continue
					}
					i++
					continue
				case "-S", "--split-string":
					if i+1 >= len(fields) {
						return fields, usedEnvAny, false
					}
					parts, partUsedEnv, ok := splitGNUEnvString(fields[i+1], ensureEnv(), preserveEmpty)
					if !ok {
						return fields, usedEnvAny || partUsedEnv, false
					}
					usedEnvAny = usedEnvAny || partUsedEnv
					rest := append(slices.Clone(parts), fields[i+2:]...)
					out = append(out, rest...)
					expandedAny = true
					i = len(fields)
					break
				}
				if expandedAny {
					break
				}
				if v, ok := strings.CutPrefix(arg, "--split-string="); ok {
					parts, partUsedEnv, ok := splitGNUEnvString(v, ensureEnv(), preserveEmpty)
					if !ok {
						return fields, usedEnvAny || partUsedEnv, false
					}
					usedEnvAny = usedEnvAny || partUsedEnv
					rest := append(slices.Clone(parts), fields[i+1:]...)
					out = append(out, rest...)
					expandedAny = true
					i = len(fields)
					break
				}
				if v, ok := strings.CutPrefix(arg, "--unset="); ok {
					pendingUnset = append(pendingUnset, v)
					out = append(out, arg)
					i++
					continue
				}
				if v, ok := strings.CutPrefix(arg, "--chdir="); ok {
					pendingChdir = v
					out = append(out, arg)
					i++
					continue
				}
				if strings.HasPrefix(arg, "--argv0=") ||
					strings.HasPrefix(arg, "--block-signal=") ||
					strings.HasPrefix(arg, "--default-signal=") ||
					strings.HasPrefix(arg, "--ignore-signal=") {
					out = append(out, arg)
					i++
					continue
				}
				if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
					validShort := true
					takesNext := false
					splitFound := false
					var prefixFlags strings.Builder
					var splitVal string
					var shortUnset string
					var shortAltPath string
					var shortChdir string
					shortIgnore := false
					for j := 1; j < len(arg); j++ {
						switch arg[j] {
						case 'i':
							shortIgnore = true
							prefixFlags.WriteByte(arg[j])
						case '0', 'v':
							prefixFlags.WriteByte(arg[j])
						case 'S':
							splitFound = true
							if j+1 < len(arg) {
								splitVal = arg[j+1:]
							} else if i+1 < len(fields) {
								takesNext = true
								splitVal = fields[i+1]
							} else {
								return fields, usedEnvAny, false
							}
							j = len(arg)
						case 'u':
							if j+1 < len(arg) {
								shortUnset = arg[j+1:]
							} else if i+1 < len(fields) {
								takesNext = true
								shortUnset = fields[i+1]
							}
							j = len(arg)
						case 'P':
							if j+1 < len(arg) {
								shortAltPath = arg[j+1:]
							} else if i+1 < len(fields) {
								takesNext = true
								shortAltPath = fields[i+1]
							}
							j = len(arg)
						case 'C':
							if j+1 < len(arg) {
								shortChdir = arg[j+1:]
							} else if i+1 < len(fields) {
								takesNext = true
								shortChdir = fields[i+1]
							}
							j = len(arg)
						case 'a':
							if j+1 == len(arg) {
								takesNext = true
							}
							j = len(arg)
						default:
							validShort = false
						}
						if !validShort {
							break
						}
					}
					if validShort && splitFound {
						if prefixFlags.Len() > 0 {
							out = append(out, "-"+prefixFlags.String())
						}
						parts, partUsedEnv, ok := splitGNUEnvString(splitVal, ensureEnv(), preserveEmpty)
						if !ok {
							return fields, usedEnvAny || partUsedEnv, false
						}
						usedEnvAny = usedEnvAny || partUsedEnv
						nextIdx := i + 1
						if takesNext {
							nextIdx = i + 2
						}
						rest := append(slices.Clone(parts), fields[nextIdx:]...)
						out = append(out, rest...)
						expandedAny = true
						i = len(fields)
						break
					}
					if validShort {
						if shortIgnore {
							pendingIgnore = true
						}
						if shortUnset != "" {
							pendingUnset = append(pendingUnset, shortUnset)
						}
						if shortAltPath != "" {
							pendingAltPath = shortAltPath
						}
						if shortChdir != "" {
							pendingChdir = shortChdir
						}
						out = append(out, arg)
						if takesNext && i+1 < len(fields) {
							out = append(out, fields[i+1])
							i += 2
						} else {
							i++
						}
						continue
					}
				}
				if k, v, ok := strings.Cut(arg, "="); ok && !strings.HasPrefix(arg, "-") {
					inAssigns = true
					pendingAssigns = append(pendingAssigns, [2]string{k, v})
					out = append(out, arg)
					i++
					continue
				}
				break
			}
			if expandedAny {
				break
			}
			if pendingIgnore || len(pendingUnset) > 0 || len(pendingAssigns) > 0 {
				m := ensureEnv()
				if pendingIgnore {
					clear(m)
				}
				for _, u := range pendingUnset {
					delete(m, u)
				}
				for _, kv := range pendingAssigns {
					m[kv[0]] = kv[1]
				}
			}
			if d := strings.TrimSpace(pendingChdir); d != "" {
				if filepath.IsAbs(d) {
					curWD = filepath.Clean(d)
				} else {
					base := curWD
					if base == "" {
						base, _ = os.Getwd()
					}
					if base != "" {
						curWD = filepath.Clean(filepath.Join(base, d))
					} else {
						curWD = filepath.Clean(d)
					}
				}
			}
			nextAltPath = pendingAltPath
			continue
		}
		if k, v, ok := strings.Cut(fields[i], "="); ok && !strings.HasPrefix(fields[i], "-") {
			ensureEnv()[k] = v
			out = append(out, fields[i])
			i++
			continue
		}
		break
	}
	if expandedAny {
		nextOut, nextUsedEnv, ok := expandEnvSplitStringDepth(out, depth+1)
		return nextOut, usedEnvAny || nextUsedEnv, ok
	}
	if i < len(fields) {
		out = append(out, fields[i:]...)
	}
	return out, usedEnvAny, true
}

func transportUsesDynamicEnv(fields []string) bool {
	_, usedEnv, ok := expandEnvSplitStringWithMeta(fields)
	return usedEnv || !ok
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
	expanded, ok := expandEnvSplitString(fields)
	if !ok {
		return fields
	}
	return unwrapEnvFieldsExpanded(expanded)
}

func unwrapEnvFieldsExpanded(fields []string) []string {
	i := 0
	for i < len(fields) {
		if isEnvBinaryName(fields[i]) {
			i++
			inAssigns := false
			for i < len(fields) {
				arg := fields[i]
				if inAssigns {
					if strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-") {
						i++
						continue
					}
					break
				}
				if arg == "--" {
					i++
					break
				}
				switch arg {
				case "-i", "-", "-0", "-v", "--ignore-environment", "--null", "--debug", "--list-signal-handling",
					"--block-signal", "--default-signal", "--ignore-signal":
					i++
					continue
				case "-u", "-C", "-S", "-P", "-a", "--unset", "--chdir", "--split-string", "--argv0":
					if i+1 < len(fields) {
						i += 2
						continue
					}
					i++
					continue
				}
				if strings.HasPrefix(arg, "--unset=") ||
					strings.HasPrefix(arg, "--chdir=") ||
					strings.HasPrefix(arg, "--split-string=") ||
					strings.HasPrefix(arg, "--argv0=") ||
					strings.HasPrefix(arg, "--block-signal=") ||
					strings.HasPrefix(arg, "--default-signal=") ||
					strings.HasPrefix(arg, "--ignore-signal=") {
					i++
					continue
				}
				if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
					validShort := true
					takesNext := false
					for j := 1; j < len(arg); j++ {
						switch arg[j] {
						case 'i', '0', 'v':
						case 'u', 'C', 'S', 'P', 'a':
							if j+1 == len(arg) {
								takesNext = true
							}
							j = len(arg)
						default:
							validShort = false
						}
						if !validShort {
							break
						}
					}
					if validShort {
						if takesNext && i+1 < len(fields) {
							i += 2
						} else {
							i++
						}
						continue
					}
				}
				if strings.Contains(arg, "=") && !strings.HasPrefix(arg, "-") {
					inAssigns = true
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

func envArgv0Override(fields []string) string {
	expanded, ok := expandEnvSplitString(fields)
	if !ok {
		return ""
	}
	execFields := unwrapEnvFieldsExpanded(expanded)
	envPrefixLen := len(expanded) - len(execFields)
	if envPrefixLen <= 0 {
		return ""
	}
	envTokens := expanded[:envPrefixLen]
	override := ""
	for i := 0; i < len(envTokens); {
		if isEnvBinaryName(envTokens[i]) {
			override = ""
			i++
			inAssigns := false
			for i < len(envTokens) {
				tok := envTokens[i]
				if inAssigns {
					if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-") {
						i++
						continue
					}
					break
				}
				if tok == "--" {
					i++
					break
				}
				switch tok {
				case "-i", "-", "-0", "-v", "--ignore-environment", "--null", "--debug", "--list-signal-handling",
					"--block-signal", "--default-signal", "--ignore-signal":
					i++
					continue
				case "-a", "--argv0":
					if i+1 < len(envTokens) {
						override = envTokens[i+1]
						i += 2
						continue
					}
					i++
					continue
				case "-u", "-C", "-S", "-P", "--unset", "--chdir", "--split-string":
					if i+1 < len(envTokens) {
						i += 2
						continue
					}
					i++
					continue
				}
				if v, ok := strings.CutPrefix(tok, "--argv0="); ok {
					override = v
					i++
					continue
				}
				if strings.HasPrefix(tok, "--unset=") ||
					strings.HasPrefix(tok, "--chdir=") ||
					strings.HasPrefix(tok, "--split-string=") ||
					strings.HasPrefix(tok, "--block-signal=") ||
					strings.HasPrefix(tok, "--default-signal=") ||
					strings.HasPrefix(tok, "--ignore-signal=") {
					i++
					continue
				}
				if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") && len(tok) > 1 {
					for j := 1; j < len(tok); j++ {
						switch tok[j] {
						case 'i', '0', 'v':
						case 'a':
							if j+1 < len(tok) {
								override = tok[j+1:]
							} else if i+1 < len(envTokens) {
								i++
								override = envTokens[i]
							}
							j = len(tok)
						case 'u', 'C', 'S', 'P':
							if j+1 == len(tok) && i+1 < len(envTokens) {
								i++
							}
							j = len(tok)
						default:
							j = len(tok)
						}
					}
					i++
					continue
				}
				if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-") {
					inAssigns = true
					i++
					continue
				}
				break
			}
			continue
		}
		if strings.Contains(envTokens[i], "=") && !strings.HasPrefix(envTokens[i], "-") {
			i++
			continue
		}
		break
	}
	return override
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
	expanded, ok := expandEnvSplitString(fields)
	if !ok {
		return "", false
	}
	execFields := unwrapEnvFieldsExpanded(expanded)
	envTokens := expanded[:len(expanded)-len(execFields)]
	pathVal, hasPath := os.LookupEnv("PATH")
	altPath := ""
	customPath := false
	for i := 0; i < len(envTokens); {
		if isEnvBinaryName(envTokens[i]) {
			i++
			clearEnv := false
			unsetPath := false
			setPath := false
			setPathVal := ""
			localAltPath := ""
			inAssigns := false
			for i < len(envTokens) {
				tok := envTokens[i]
				if inAssigns {
					if k, v, ok := strings.Cut(tok, "="); ok && !strings.HasPrefix(tok, "-") {
						if k == "PATH" {
							setPath = true
							setPathVal = v
							customPath = true
						}
						i++
						continue
					}
					break
				}
				if tok == "--" {
					i++
					break
				}
				switch tok {
				case "-i", "-", "--ignore-environment":
					clearEnv = true
					customPath = true
					i++
					continue
				case "-0", "-v", "--null", "--debug", "--list-signal-handling",
					"--block-signal", "--default-signal", "--ignore-signal":
					i++
					continue
				case "-u", "--unset":
					if i+1 < len(envTokens) {
						if envTokens[i+1] == "PATH" {
							unsetPath = true
							customPath = true
						}
						i += 2
						continue
					}
					i++
					continue
				case "-P":
					if i+1 < len(envTokens) {
						localAltPath = envTokens[i+1]
						customPath = true
						i += 2
						continue
					}
					i++
					continue
				case "-C", "-S", "-a", "--chdir", "--split-string", "--argv0":
					if i+1 < len(envTokens) {
						i += 2
						continue
					}
					i++
					continue
				}
				if v, ok := strings.CutPrefix(tok, "--unset="); ok {
					if v == "PATH" {
						unsetPath = true
						customPath = true
					}
					i++
					continue
				}
				if strings.HasPrefix(tok, "--chdir=") ||
					strings.HasPrefix(tok, "--split-string=") ||
					strings.HasPrefix(tok, "--argv0=") ||
					strings.HasPrefix(tok, "--block-signal=") ||
					strings.HasPrefix(tok, "--default-signal=") ||
					strings.HasPrefix(tok, "--ignore-signal=") {
					i++
					continue
				}
				if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") && len(tok) > 1 {
					for j := 1; j < len(tok); j++ {
						switch tok[j] {
						case 'i':
							clearEnv = true
							customPath = true
						case '0', 'v':
						case 'P':
							customPath = true
							if j+1 < len(tok) {
								localAltPath = tok[j+1:]
							} else if i+1 < len(envTokens) {
								i++
								localAltPath = envTokens[i]
							}
							j = len(tok)
						case 'u':
							uName := ""
							if j+1 < len(tok) {
								uName = tok[j+1:]
							} else if i+1 < len(envTokens) {
								i++
								uName = envTokens[i]
							}
							if uName == "PATH" {
								unsetPath = true
								customPath = true
							}
							j = len(tok)
						case 'C', 'S', 'a':
							if j+1 == len(tok) && i+1 < len(envTokens) {
								i++
							}
							j = len(tok)
						default:
							j = len(tok)
						}
					}
					i++
					continue
				}
				if k, v, ok := strings.Cut(tok, "="); ok && !strings.HasPrefix(tok, "-") {
					inAssigns = true
					if k == "PATH" {
						setPath = true
						setPathVal = v
						customPath = true
					}
					i++
					continue
				}
				break
			}
			if clearEnv || unsetPath {
				hasPath = false
				pathVal = ""
			}
			if setPath {
				hasPath = true
				pathVal = setPathVal
			}
			altPath = localAltPath
			continue
		}
		if k, v, ok := strings.Cut(envTokens[i], "="); ok && !strings.HasPrefix(envTokens[i], "-") {
			if k == "PATH" {
				hasPath = true
				pathVal = v
				customPath = true
			}
			i++
			continue
		}
		break
	}
	if !customPath {
		resolved, err := exec.LookPath(wantBin)
		if err != nil || !filepath.IsAbs(resolved) {
			return "", false
		}
		return filepath.Clean(resolved), true
	}
	searchPath := ""
	if altPath != "" {
		searchPath = altPath
	} else if hasPath {
		searchPath = pathVal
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
	cur := strings.TrimSpace(launchWD)
	expanded, ok := expandEnvSplitString(fields)
	if !ok {
		return cur
	}
	expExec := unwrapEnvFieldsExpanded(expanded)
	envPrefixLen := len(expanded) - len(expExec)
	if envPrefixLen <= 0 {
		return cur
	}
	envTokens := expanded[:envPrefixLen]
	applyDir := func(d string) {
		d = strings.TrimSpace(d)
		if d == "" {
			return
		}
		if filepath.IsAbs(d) {
			cur = filepath.Clean(d)
		} else if cur != "" {
			cur = filepath.Clean(filepath.Join(cur, d))
		}
	}
	i := 0
	for i < len(envTokens) {
		if !isEnvBinaryName(envTokens[i]) {
			if strings.Contains(envTokens[i], "=") && !strings.HasPrefix(envTokens[i], "-") {
				i++
				continue
			}
			break
		}
		i++
		pendingDir := ""
		inAssigns := false
		for i < len(envTokens) {
			tok := envTokens[i]
			if inAssigns {
				if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-") {
					i++
					continue
				}
				break
			}
			if tok == "--" {
				i++
				break
			}
			switch tok {
			case "-i", "-", "-0", "-v", "--ignore-environment", "--null", "--debug",
				"--list-signal-handling", "--block-signal", "--default-signal", "--ignore-signal":
				i++
				continue
			case "-C", "--chdir":
				if i+1 < len(envTokens) {
					pendingDir = envTokens[i+1]
					i += 2
				} else {
					i++
				}
				continue
			case "-u", "--unset", "-P", "-a", "--argv0", "-S", "--split-string":
				if i+1 < len(envTokens) {
					i += 2
				} else {
					i++
				}
				continue
			}
			if v, ok := strings.CutPrefix(tok, "--chdir="); ok {
				pendingDir = v
				i++
				continue
			}
			if strings.HasPrefix(tok, "--unset=") ||
				strings.HasPrefix(tok, "--argv0=") ||
				strings.HasPrefix(tok, "--split-string=") ||
				strings.HasPrefix(tok, "--block-signal=") ||
				strings.HasPrefix(tok, "--default-signal=") ||
				strings.HasPrefix(tok, "--ignore-signal=") {
				i++
				continue
			}
			if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") && len(tok) > 1 {
				takesNext := false
				for j := 1; j < len(tok); j++ {
					switch tok[j] {
					case 'i', '0', 'v':
					case 'C':
						if j+1 < len(tok) {
							pendingDir = tok[j+1:]
						} else if i+1 < len(envTokens) {
							takesNext = true
							pendingDir = envTokens[i+1]
						}
						j = len(tok)
					case 'u', 'S', 'P', 'a':
						if j+1 == len(tok) && i+1 < len(envTokens) {
							takesNext = true
						}
						j = len(tok)
					default:
						j = len(tok)
					}
				}
				if takesNext {
					i += 2
				} else {
					i++
				}
				continue
			}
			if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-") {
				inAssigns = true
				i++
				continue
			}
			break
		}
		applyDir(pendingDir)
	}
	return cur
}

func RemoteAttachTailMatches(rest []string, h config.Host, remoteID string) bool {
	return remoteAttachTailMatchesSlice(rest, h, remoteID)
}

func startMatchesFullTransport(start string, fields []string, h config.Host, remoteID string) bool {
	return startMatchesFullTransportMode(start, fields, h, remoteID, false)
}

func startMatchesFullTransportMode(start string, fields []string, h config.Host, remoteID string, allowRelativeMatch bool) bool {
	return startMatchesFullTransportInDir(start, fields, h, remoteID, "", allowRelativeMatch)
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

func pathListHasRelativeEntry(val string, emptyMeansCwd bool) bool {
	// Drive letters contain a colon on Windows. Split native path lists
	// without discarding empty elements, which depend on the launch cwd.
	for part := range strings.SplitSeq(val, string(os.PathListSeparator)) {
		if emptyMeansCwd && part == "" {
			return true
		}
		if isRelativePathToken(part) {
			return true
		}
		if part != "" && !filepath.IsAbs(part) && !strings.HasPrefix(part, "~") {
			return true
		}
	}
	return false
}

func transportHasRelativeEnv(fields, _ []string) bool {
	expanded, ok := expandEnvSplitString(fields)
	if !ok {
		return true
	}
	expExec := unwrapEnvFieldsExpanded(expanded)
	envPrefixLen := len(expanded) - len(expExec)
	if envPrefixLen <= 0 {
		return false
	}
	envTokens := expanded[:envPrefixLen]
	for i := 0; i < len(envTokens); i++ {
		tok := envTokens[i]
		if (tok == "-C" || tok == "--chdir") && i+1 < len(envTokens) {
			if !filepath.IsAbs(envTokens[i+1]) {
				return true
			}
			i++
			continue
		}
		if strings.HasPrefix(tok, "--chdir=") {
			if !filepath.IsAbs(tok[len("--chdir="):]) {
				return true
			}
			continue
		}
		if strings.HasPrefix(tok, "-") && !strings.HasPrefix(tok, "--") && len(tok) > 1 {
			for j := 1; j < len(tok); j++ {
				switch tok[j] {
				case 'i', '0', 'v':
				case 'C':
					val := ""
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(envTokens) {
						i++
						val = envTokens[i]
					}
					if !filepath.IsAbs(val) {
						return true
					}
					j = len(tok)
				case 'P':
					val := ""
					if j+1 < len(tok) {
						val = tok[j+1:]
					} else if i+1 < len(envTokens) {
						i++
						val = envTokens[i]
					}
					if pathListHasRelativeEntry(val, true) {
						return true
					}
					j = len(tok)
				case 'u', 'a':
					if j+1 == len(tok) && i+1 < len(envTokens) {
						i++
					}
					j = len(tok)
				default:
					j = len(tok)
				}
			}
			continue
		}
		key, val, ok := strings.Cut(tok, "=")
		if !ok || strings.HasPrefix(tok, "-") {
			continue
		}
		isPathVar := isPathEnvVarName(key)
		isPATH := strings.EqualFold(strings.TrimSpace(key), "PATH")
		for part := range strings.SplitSeq(val, string(os.PathListSeparator)) {
			if isPATH && part == "" {
				return true
			}
			if isRelativePathToken(part) {
				return true
			}
			if isPathVar && part != "" && !filepath.IsAbs(part) && !strings.HasPrefix(part, "~") {
				return true
			}
		}
	}
	return false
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

func remoteEndpointTagWithWD(h config.Host, dir string) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	wd := strings.TrimSpace(dir)
	if wd == "" {
		wd, _ = os.Getwd()
	}
	if wd == "" {
		return ""
	}
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell + "\x01wd=" + filepath.Clean(wd)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:8])
}

func hostHadLegacyNonSSHShortPathFlag(h config.Host) bool {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return false
	}
	execFields := unwrapEnvFields(fields)
	if len(execFields) == 0 {
		return false
	}
	bin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(execFields[0]))), ".exe")
	if bin == "ssh" {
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
	execFields := unwrapEnvFields(fields)
	return transportHasRelativeEnv(fields, execFields) || transportHasRelativeArg(execFields)
}

func legacyRemoteEndpointTag(h config.Host) string {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return ""
	}
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:8])
}

func ResolveTransportFields(fields []string) ([]string, bool) {
	if len(fields) == 0 {
		return nil, false
	}
	expanded, usedEnv, ok := expandEnvSplitStringWithMeta(fields)
	if !ok {
		return nil, false
	}
	if usedEnv {
		return expanded, true
	}
	return fields, true
}

func ResolveHostTransport(h config.Host, dir string) ([]string, string, bool) {
	fields, _, err := h.TransportFields(true)
	if err != nil || len(fields) == 0 {
		return nil, "", false
	}
	expanded, usedEnv, ok := expandEnvSplitStringWithMeta(fields)
	if !ok {
		return nil, "", false
	}
	execFields := unwrapEnvFieldsExpanded(expanded)
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell
	if usedEnv {
		payload += "\x01envS=" + strings.Join(expanded, "\x00")
	}
	if transportHasRelativeEnv(fields, execFields) || transportHasRelativeArg(execFields) {
		wd := strings.TrimSpace(dir)
		if wd == "" {
			wd, _ = os.Getwd()
		}
		if wd != "" {
			payload += "\x01wd=" + filepath.Clean(wd)
		}
	}
	sum := sha256.Sum256([]byte(payload))
	endpoint := hex.EncodeToString(sum[:8])
	if usedEnv {
		return expanded, endpoint, true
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
	expanded, usedEnv, ok := expandEnvSplitStringWithMeta(fields)
	execFields := fields
	if ok {
		execFields = unwrapEnvFieldsExpanded(expanded)
	}
	payload := strings.Join(fields, "\x00") + "\x01" + cmp.Or(h.Ax, "ax") + "\x01" + h.Shell
	if usedEnv && ok {
		payload += "\x01envS=" + strings.Join(expanded, "\x00")
	}
	if transportHasRelativeEnv(fields, execFields) || transportHasRelativeArg(execFields) {
		wd := strings.TrimSpace(dir)
		if wd == "" {
			wd, _ = os.Getwd()
		}
		if wd != "" {
			payload += "\x01wd=" + filepath.Clean(wd)
		}
	}
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:8])
}

func remoteEndpointTagForSession(cfg config.Config, sessionID string) string {
	return remoteEndpointTagForSessionInDir(cfg, sessionID, "")
}

func remoteEndpointTagForSessionInDir(cfg config.Config, sessionID, dir string) string {
	return remoteEndpointTagForSessionHostsInDir(hostreg.Merge(cfg.Hosts), sessionID, dir)
}

func remoteEndpointTagForSessionHostsInDir(hosts []config.Host, sessionID, dir string) string {
	host, id, ok := strings.Cut(sessionID, "/")
	if !ok || host == "" || id == "" {
		return ""
	}
	for _, h := range hosts {
		if h.Name == host {
			return RemoteEndpointTagInDir(h, dir)
		}
	}
	return ""
}

func remoteEndpointUsesRelativePaths(cfg config.Config, sessionID string) bool {
	host, id, ok := strings.Cut(sessionID, "/")
	if !ok || host == "" || id == "" {
		return false
	}
	for _, h := range hostreg.Merge(cfg.Hosts) {
		if h.Name == host {
			return HostTransportUsesRelativePaths(h)
		}
	}
	return false
}

func startHasDifferentEnvTransport(start string, fields, execFields []string, h config.Host, remoteID string) bool {
	if !hasEnvWrapper(fields) {
		return false
	}
	argv := finalRawShellArgv(start)
	if len(argv) == 0 {
		return false
	}
	if !hasEnvWrapper(argv) {
		return false
	}
	argvExec := unwrapEnvFields(argv)
	if startMatchesFullTransport(start, fields, h, remoteID) {
		return false
	}
	if len(argvExec) <= len(execFields) {
		return false
	}
	if !transportExecMatches(execFields[0], argvExec[0], true) || !slices.Equal(argvExec[1:len(execFields)], execFields[1:]) {
		return false
	}
	return remoteAttachTailMatchesSlice(argvExec[len(execFields):], h, remoteID)
}

func sessionEndpointMatchesConfig(cfg config.Config, sessionID, recorded, dir string) bool {
	return sessionEndpointMatchesHosts(hostreg.Merge(cfg.Hosts), sessionID, recorded, dir)
}

func sessionEndpointMatchesHosts(hosts []config.Host, sessionID, recorded, dir string) bool {
	host, id, ok := strings.Cut(sessionID, "/")
	if !ok || host == "" || id == "" {
		return true
	}
	for _, h := range hosts {
		if h.Name == host {
			return RemoteEndpointTagMatches(h, recorded, dir)
		}
	}
	return false
}

func sessionEndpointIsLegacyRelative(cfg config.Config, sessionID, recorded string) bool {
	return sessionEndpointIsLegacyRelativeHosts(hostreg.Merge(cfg.Hosts), sessionID, recorded)
}

func sessionEndpointIsLegacyRelativeHosts(hosts []config.Host, sessionID, recorded string) bool {
	if recorded == "" {
		return false
	}
	host, id, ok := strings.Cut(sessionID, "/")
	if !ok || host == "" || id == "" {
		return false
	}
	for _, h := range hosts {
		if h.Name == host {
			return HostTransportUsesRelativePaths(h) && recorded == legacyRemoteEndpointTag(h)
		}
	}
	return false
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
	checkSeq := func(got, want []string) bool {
		if len(got) < len(want) || !slices.Equal(got[:len(want)], want) {
			return false
		}
		return isValidRemoteAttachTailArgv(got[len(want):])
	}
	plainWords := []string{cmp.Or(h.Ax, "ax"), "attach", remoteID}
	if h.RawArgv {
		return checkSeq(rest, h.AXWords("attach", remoteID))
	}
	remoteCmd := strings.TrimSpace(strings.Join(rest, " "))
	if remoteCmd == "" {
		return false
	}
	if h.Shell == "pwsh" {
		if parsed, ok := parsePwshSimpleCommand(remoteCmd); ok && checkSeq(parsed, plainWords) {
			return true
		}
		return false
	}
	if parsed, ok := shell.DirectLiteralCommand(remoteCmd); ok && checkSeq(parsed, plainWords) {
		return true
	}
	return false
}

func prepareTmuxForeground(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool) {
	attach, needPS, _ = prepareTmuxForegroundForConfig(p, names, nil, hosts)
	return attach, needPS
}

func prepareTmuxForegroundEx(p *Pane, names map[string]bool, hosts []config.Host) (attach string, needPS bool, envUnverified bool) {
	return prepareTmuxForegroundForConfig(p, names, nil, hosts)
}

func prepareTmuxForegroundForConfig(p *Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (attach string, needPS bool, envUnverified bool) {
	attach, _, needPS, envUnverified = prepareTmuxForegroundWithArgvForConfig(p, names, harnesses, hosts)
	return attach, needPS, envUnverified
}

type tmuxAttachSpec struct {
	line        string
	envFields   []string
	execFields  []string
	axCmd       string
	rawArgv     []string
	relWD       string
	argv0       string
	isPwsh      bool
	allowRel    bool
	splitFailed bool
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
	checkTail := func(tail string) bool {
		if allowFlattenedArgs {
			return isValidFlattenedRemoteAttachTail(tail)
		}
		return isValidRemoteAttachTailString(tail)
	}
	if rawArgs == attach {
		return true
	}
	if strings.HasPrefix(rawArgs, attach+" ") {
		return checkTail(rawArgs[len(attach)+1:])
	}
	trimmedRaw := strings.TrimSpace(rawArgs)
	trimmedAttach := strings.TrimSpace(attach)
	if attachExecBin != "" && strings.ContainsAny(attachExecBin, " \t") {
		rawHasBin := trimmedRaw == attachExecBin || strings.HasPrefix(trimmedRaw, attachExecBin+" ")
		attachHasBin := trimmedAttach == attachExecBin || strings.HasPrefix(trimmedAttach, attachExecBin+" ")
		if !rawHasBin || !attachHasBin {
			return false
		}
		rawRest := strings.TrimSpace(strings.TrimPrefix(trimmedRaw, attachExecBin))
		attachRest := strings.TrimSpace(strings.TrimPrefix(trimmedAttach, attachExecBin))
		if rawRest == attachRest {
			return true
		}
		if strings.HasPrefix(rawRest, attachRest+" ") {
			return checkTail(rawRest[len(attachRest)+1:])
		}
		return false
	}
	_, rawRest, rawHasRest := strings.Cut(trimmedRaw, " ")
	_, attachRest, attachHasRest := strings.Cut(trimmedAttach, " ")
	if !rawHasRest || !attachHasRest {
		return !rawHasRest && !attachHasRest
	}
	rawRest = strings.TrimSpace(rawRest)
	attachRest = strings.TrimSpace(attachRest)
	if rawRest == attachRest {
		return true
	}
	if strings.HasPrefix(rawRest, attachRest+" ") {
		return checkTail(rawRest[len(attachRest)+1:])
	}
	return false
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

func kubectlExecCommandArgs(argv []string) []string {
	i := 1
	for i < len(argv) {
		arg := argv[i]
		if arg == "--" {
			return nil
		}
		if arg == "exec" {
			i++
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if kubectlFlagTakesArg(arg) {
				i += 2
			} else {
				i++
			}
			continue
		}
		return nil
	}
	if i >= len(argv) {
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

func containerExecCommandArgs(argv []string, skipPostContainerDashDash bool) []string {
	i := 1
	for i < len(argv) {
		arg := argv[i]
		if arg == "--" {
			return nil
		}
		if arg == "exec" {
			i++
			break
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			if !strings.Contains(arg, "=") {
				switch arg {
				case "-H", "--host", "-c", "--context", "--config", "-l", "--log-level",
					"--tlscacert", "--tlscert", "--tlskey", "--url", "--connection", "--identity":
					i += 2
					continue
				}
			}
			i++
			continue
		}
		return nil
	}
	if i >= len(argv) {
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
	gotHead := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(execArgv[0]))), ".exe")
	if cmd != "" {
		cmdBase := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(cmd))), ".exe")
		argv0 := envArgv0Override(argv)
		argv0Base := ""
		if argv0 != "" {
			argv0Base = strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(argv0))), ".exe")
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
	for _, h := range hosts {
		if h.Name != hostName {
			continue
		}
		configuredAx = strings.TrimSpace(h.Ax)
		hostRawArgv = h.RawArgv
		if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
			if ef := unwrapEnvFields(fields); len(ef) > 0 {
				wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(ef[0])), ".exe")
				if gotHead == wantBin {
					matchesHostBin = true
					hostExecLen = len(ef)
					hostEndsDashDash = ef[len(ef)-1] == "--"
				}
			}
		}
		break
	}
	isAXBin := func(tok string) bool {
		t := strings.TrimSpace(tok)
		if t == "" || strings.HasPrefix(t, "-") {
			return false
		}
		base := strings.TrimSuffix(strings.ToLower(filepath.Base(t)), ".exe")
		if base == "ax" {
			return true
		}
		if configuredAx != "" {
			if t == configuredAx {
				return true
			}
			cfgBase := strings.TrimSuffix(strings.ToLower(filepath.Base(configuredAx)), ".exe")
			if cfgBase != "" && base == cfgBase {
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
		if parsed, ok := shell.DirectLiteralCommand(trimmed); ok && matchesAttachArgv(parsed) {
			return true
		}
		if parsed, ok := parsePwshSimpleCommand(trimmed); ok && matchesAttachArgv(parsed) {
			return true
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
		gotBin := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(p.Cmd))), ".exe")
		for _, h := range hosts {
			if h.Name != hostName {
				continue
			}
			fields, _, err := h.TransportFields(true)
			if err != nil || len(fields) == 0 {
				break
			}
			execFields := unwrapEnvFields(fields)
			if len(execFields) == 0 {
				break
			}
			wantBin := strings.TrimSuffix(strings.ToLower(filepath.Base(execFields[0])), ".exe")
			argv0 := envArgv0Override(fields)
			if gotBin == wantBin || (argv0 != "" && gotBin == strings.TrimSuffix(strings.ToLower(filepath.Base(argv0)), ".exe")) {
				return true
			}
			break
		}
	}
	return false
}

func prepareTmuxForegroundWithSpecForConfig(p *Pane, names map[string]bool, harnesses []config.Harness, hosts []config.Host) (spec tmuxAttachSpec, needPS bool, envUnverified bool) {
	host, id, qualified := strings.Cut(p.Tag, "/")
	if qualified && id != "" {
		p.SessionID = ""
		foundHost := false
		for _, h := range hosts {
			if h.Name != host {
				continue
			}
			foundHost = true
			if fields, _, err := h.TransportFields(true); err == nil && len(fields) > 0 {
				expanded, usedEnv, splitOK := expandEnvSplitStringWithMeta(fields)
				execFields := fields
				if splitOK {
					execFields = unwrapEnvFieldsExpanded(expanded)
				}
				wantEP := RemoteEndpointTag(h)
				relEnv := transportHasRelativeEnv(fields, execFields)
				relArg := transportHasRelativeArg(execFields)
				dynEnv := usedEnv || !splitOK
				wdMatch := true
				relWD := ""
				if relEnv || relArg {
					wdMatch = false
					if wd, wdErr := os.Getwd(); wdErr == nil && wd != "" {
						relWD = effectiveTransportWD(fields, execFields, wd)
						if p.Cwd != "" && relWD != "" {
							wdMatch = sameCleanDir(p.Cwd, relWD)
						}
					}
				}
				epTagMatched := p.Endpoint != "" && RemoteEndpointTagMatches(h, p.Endpoint, p.Cwd)
				epMatches := epTagMatched && wdMatch
				legacyEP := ""
				if relEnv || relArg {
					legacyEP = legacyRemoteEndpointTag(h)
				}
				epLegacyRel := (relEnv || relArg) && p.Endpoint != "" && legacyEP != "" && p.Endpoint == legacyEP && !epTagMatched
				epMismatch := p.Endpoint != "" && wantEP != "" && !epTagMatched && !epLegacyRel
				if epMismatch {
					if paneLooksLikeForeignRemoteAttach(*p, p.Tag, hosts) {
						p.foreignTag = p.Tag
					}
				} else if !splitOK {
					if !p.Shell() || isStartingRestoreWrapper(*p, p.Tag) {
						spec.splitFailed = true
						envUnverified = true
					}
				} else {
					axWords := h.AXWords("attach", id)
					argv0 := envArgv0Override(fields)
					words := append(slices.Clone(execFields), axWords...)
					if argv0 != "" && len(words) > 0 {
						words[0] = argv0
					}
					wrappedEnv := hasEnvWrapper(fields)
					if epMatches || (!relEnv && !relArg && !dynEnv && (!wrappedEnv || (p.Endpoint == "" && startMatchesFullTransport(p.Start, fields, h, id)))) {
						spec = tmuxAttachSpec{
							line:       strings.Join(words, " "),
							envFields:  slices.Clone(fields),
							execFields: slices.Clone(execFields),
							axCmd:      strings.Join(axWords, " "),
							relWD:      relWD,
							argv0:      argv0,
							isPwsh:     h.Shell == "pwsh",
							allowRel:   epMatches,
						}
						if h.RawArgv {
							spec.rawArgv = words
						}
					} else if (p.Endpoint == "" || epLegacyRel || (epTagMatched && !wdMatch)) && (relEnv || relArg || dynEnv || !startHasDifferentEnvTransport(p.Start, fields, execFields, h, id)) {
						spec = tmuxAttachSpec{
							line:       strings.Join(words, " "),
							envFields:  slices.Clone(fields),
							execFields: slices.Clone(execFields),
							axCmd:      strings.Join(axWords, " "),
							relWD:      relWD,
							argv0:      argv0,
							isPwsh:     h.Shell == "pwsh",
							allowRel:   true,
						}
						if h.RawArgv {
							spec.rawArgv = words
						}
						envUnverified = true
					}
				}
			}
			break
		}
		if !foundHost && paneLooksLikeForeignRemoteAttach(*p, p.Tag, hosts) {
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

func applyTmuxForegroundListing(p *Pane, listing string, names map[string]bool, attach string) {
	applyTmuxForegroundListingForConfig(p, listing, names, nil, attach)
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
			if spec.line == "" {
				if sid := directStartSessionIDForConfig(panes[i], names, harnesses); sid != "" {
					panes[i].SessionID = sid
					continue
				}
			}
			markUnverified(panes[i].Tag)
			panes[i].markUnverified(panes[i].Tag)
			if maybePi && spec.line == "" {
				expiredPi = true
				panes[i].paneUnverifiedPi = true
			}
			if spec.line == "" && !panes[i].Shell() {
				panes[i].fgRejected = true
			}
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
			if w.spec.line == "" {
				if sid := directStartSessionIDForConfig(panes[w.idx], names, harnesses); sid != "" {
					panes[w.idx].SessionID = sid
					continue
				}
			}
			markUnverified(panes[w.idx].Tag)
			panes[w.idx].markUnverified(panes[w.idx].Tag)
			if w.maybePi && w.spec.line == "" {
				expiredPi = true
				panes[w.idx].paneUnverifiedPi = true
			}
			if w.spec.line == "" && !panes[w.idx].Shell() {
				panes[w.idx].fgRejected = true
			}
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
		for _, spec := range []struct {
			argv []string
			text string
		}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
			cmds, err := shell.ArgvCommands(spec.argv)
			if len(spec.argv) == 0 {
				cmds, err = shell.Commands(spec.text)
			}
			if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) == 0 {
				continue
			}
			argv := unwrapEnvFields(cmds[len(cmds)-1])
			if len(argv) == 0 {
				continue
			}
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
		for _, spec := range []struct {
			argv []string
			text string
		}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
			cmds, err := shell.ArgvCommands(spec.argv)
			if len(spec.argv) == 0 {
				cmds, err = shell.Commands(spec.text)
			}
			if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) == 0 {
				continue
			}
			argv := unwrapEnvFields(cmds[len(cmds)-1])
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
		for _, spec := range []struct {
			argv []string
			text string
		}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
			cmds, err := shell.ArgvCommands(spec.argv)
			if len(spec.argv) == 0 {
				cmds, err = shell.Commands(spec.text)
			}
			if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) == 0 {
				continue
			}
			argv := unwrapEnvFields(cmds[len(cmds)-1])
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
			if val != "" && !strings.HasSuffix(val, ".jsonl") && !isCanonicalSessionIDToken(val) {
				for k := i + 1; k < len(fields); k++ {
					if isFlattenedPathStopToken(fields[k]) {
						break
					}
					if strings.HasSuffix(fields[k], ".jsonl") {
						if cand := sessionArgumentID(fields[k]); cand != fields[k] {
							val = cand
							i = k
						}
						break
					}
				}
			}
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
	name := filepath.Base(args[0])
	baseLower := normalizeExecBase(args[0])
	ax := baseLower == "ax"
	effective := name
	var restArgs []string
	recognized := (!interpreter(name) && names[name]) || ax ||
		(names["claude"] && isClaudeVersionedPath(args[0])) ||
		(names["grok"] && live.IsGrokBinary(name))
	if recognized {
		restArgs = args[1:]
	}
	if !recognized && !interpreter(name) && !isInteractiveShell(name) {
		if hName := harnessNameForExec(name, harnesses); hName != "" {
			recognized = true
			effective = hName
			restArgs = args[1:]
		}
	}
	if !recognized && interpreter(name) && len(args) > 1 {
		if script, idx := interpreterScriptArgIndex(name, args[1:]); idx >= 0 {
			if hName := matchInterpreterScriptHarness(script, names, harnesses); hName != "" {
				recognized = true
				effective = hName
				restArgs = args[idx+2:]
			}
		}
		if !recognized {
			if hName, _, tail, ambig := matchFlattenedInterpreterScript(rawCmd, name, args, harnesses); !ambig && hName != "" && (len(names) == 0 || names[hName]) {
				recognized = true
				effective = hName
				restArgs = strings.Fields(tail)
			}
		}
	}
	if !recognized {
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
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if name == "opencode" {
		return true
	}
	return buildFormatHarnessMatcher(harnesses, "opencode").names[name]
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
	return foregroundClientStatusWithAttachArgvForConfig(listing, paneCmd, paneTag, names, harnesses, attach, nil)
}

func foregroundClientStatusWithAttachArgvForConfig(listing, paneCmd, paneTag string, names map[string]bool, harnesses []config.Harness, attach string, attachArgv []string) (int, string, string, []string, bool, bool, bool, []string) {
	return foregroundClientStatusWithAttachSpecForConfig(listing, paneCmd, paneTag, names, harnesses, tmuxAttachSpec{line: attach, rawArgv: attachArgv})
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
						if remoteCmd == spec.axCmd || (strings.HasPrefix(remoteCmd, spec.axCmd+" ") && isValidRemoteAttachTailStringMode(remoteCmd[len(spec.axCmd)+1:], spec.isPwsh)) {
							matchedAttach = true
						}
					}
				} else if binMatches(attachExecBin, argv[0], spec.allowRel) &&
					flattenedAttachLineMatches(rawArgs, attach, attachExecBin, false) {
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
				if execOK && flattenedAttachLineMatches(rawArgs, attach, attachExecBin, len(attachArgv) > 0) {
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
		case !isInteractiveShell(paneCmd) && !interpreter(paneCmd) && interpreter(cmd) && len(argv) > 1:
			if exactArgv {
				if a, ok := interpreterScriptArg(cmd, argv[1:]); ok && filepath.Base(a) == paneCmd {
					if hName := matchInterpreterScriptHarness(a, names, harnesses); hName != "" {
						name = hName
					} else if hName := harnessNameForExec(paneCmd, harnesses); hName != "" {
						name = hName
					}
				}
			} else {
				a, idx := interpreterScriptArgIndex(cmd, argv[1:])
				soleScript := idx == 0 && len(argv) == 2
				if soleScript && filepath.Base(a) == paneCmd {
					if hName := matchInterpreterScriptHarness(a, names, harnesses); hName != "" {
						name = hName
					} else if hName := harnessNameForExec(paneCmd, harnesses); hName != "" {
						name = hName
					}
				} else if reg := harnessFromRegisteredPID(paneTag, n, rawArgs, names, harnesses); reg != "" {
					name = reg
				} else if ocID, _ := live.OpenCodeRoute(n); ocID != "" && idx >= 0 && filepath.Base(a) == paneCmd {
					if hName := matchInterpreterScriptHarness(a, names, harnesses); isOpenCodeHarnessName(hName, harnesses) {
						name = hName
					}
				} else if launch, active := live.PiRoute(n); launch != "" && active != "" && idx >= 0 && filepath.Base(a) == paneCmd {
					if hName := matchInterpreterScriptHarness(a, names, harnesses); isPiHarnessName(hName, harnesses) {
						name = hName
					}
				}
				if name == "" {
					maybeMatch := false
					if idx >= 0 && filepath.Base(a) == paneCmd {
						if matchInterpreterScriptHarness(a, names, harnesses) != "" || harnessNameForExec(paneCmd, harnesses) != "" {
							maybeMatch = true
						}
					}
					if !maybeMatch && spacedConfigured {
						hName, script, _, ambig := matchFlattenedInterpreterScript(rawArgs, cmd, argv, harnesses)
						if ambig || (hName != "" && filepath.Base(script) == paneCmd) {
							maybeMatch = true
						}
					}
					if maybeMatch {
						interpUnverified = true
						collectRowCandidates(&unvCandidates, n, rawArgs, argv, false)
					}
				}
			}
		case interpreter(paneCmd):
			if interpreter(cmd) && len(argv) > 1 {
				if exactArgv {
					if a, ok := interpreterScriptArg(cmd, argv[1:]); ok {
						if hName := matchInterpreterScriptHarness(a, names, harnesses); hName != "" {
							name = hName
						}
					}
				} else {
					a, idx := interpreterScriptArgIndex(cmd, argv[1:])
					soleScript := idx == 0 && len(argv) == 2
					if soleScript {
						if hName := matchInterpreterScriptHarness(a, names, harnesses); hName != "" {
							name = hName
						}
					} else if reg := harnessFromRegisteredPID(paneTag, n, rawArgs, names, harnesses); reg != "" {
						name = reg
					} else if ocID, _ := live.OpenCodeRoute(n); ocID != "" && idx >= 0 {
						if hName := matchInterpreterScriptHarness(a, names, harnesses); isOpenCodeHarnessName(hName, harnesses) {
							name = hName
						}
					} else if launch, active := live.PiRoute(n); launch != "" && active != "" && idx >= 0 {
						if hName := matchInterpreterScriptHarness(a, names, harnesses); isPiHarnessName(hName, harnesses) {
							name = hName
						}
					}
					if name == "" {
						maybeMatch := spacedConfigured
						if !maybeMatch && idx >= 0 && matchInterpreterScriptHarness(a, names, harnesses) != "" {
							maybeMatch = true
						}
						if maybeMatch {
							interpUnverified = true
							collectRowCandidates(&unvCandidates, n, rawArgs, argv, false)
						}
					}
				}
			} else if !interpreter(cmd) && names[cmd] {
				name = cmd
			}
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
