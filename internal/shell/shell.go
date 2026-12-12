package shell

import (
	"runtime"
	"strings"
)

type Op struct {
	unset []string
	name  string
	value string
}

func Unset(names ...string) Op { return Op{unset: names} }

func SetLiteral(name, value string) Op { return Op{name: name, value: value} }

func QuotePosix(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func inheritEnv(ops []Op, cmd string, statement func(Op) string) string {
	if len(ops) == 0 {
		return cmd
	}
	parts := make([]string, len(ops)+1)
	for i, op := range ops {
		parts[i] = statement(op)
	}
	parts[len(ops)] = cmd
	return strings.Join(parts, "; ")
}

func (op Op) posixStmt() string {
	if len(op.unset) > 0 {
		return "unset " + strings.Join(op.unset, " ")
	}
	return "export " + op.name + "=" + QuotePosix(op.value)
}

var pwshQuoteEsc = strings.NewReplacer(
	"'", "''",
	"‘", "‘‘",
	"’", "’’",
	"‚", "‚‚",
	"‛", "‛‛",
)

func QuotePwsh(s string) string {
	return "'" + pwshQuoteEsc.Replace(s) + "'"
}

func (op Op) pwshStmt() string {
	if len(op.unset) > 0 {
		items := make([]string, len(op.unset))
		for i, n := range op.unset {
			items[i] = "Env:" + n
		}

		return "Remove-Item " + strings.Join(items, ", ") + " -ErrorAction SilentlyContinue"
	}
	return "$env:" + op.name + " = " + QuotePwsh(op.value)
}

func pwshInvoke(path string) string { return "& " + QuotePwsh(path) }

func pwshBackgroundScript(shellPath, cmd string) string {
	return "Start-Process -FilePath " + QuotePwsh(shellPath) +
		" -ArgumentList '-NoProfile','-EncodedCommand'," + QuotePwsh(encodePwshCommand(cmd)) +
		" -WindowStyle Hidden"
}

func MergeEnv(base, extra []string, unset ...string) []string {
	return mergeEnv(base, extra, runtime.GOOS == "windows", unset...)
}

func mergeEnv(base, extra []string, foldCase bool, unset ...string) []string {
	if len(extra) == 0 && len(unset) == 0 {
		return base
	}
	norm := func(k string) string {
		if foldCase {
			return strings.ToUpper(k)
		}
		return k
	}
	keys := map[string]bool{}
	for _, kv := range extra {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[norm(k)] = true
		}
	}
	unsetKeys := map[string]bool{}
	for _, u := range unset {
		unsetKeys[norm(u)] = true
	}
	out := base[:0:0]
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		nk := norm(k)
		if ok && keys[nk] || unsetKeys[nk] {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}
