package shell

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func Commands(source string) ([][]string, error) { return walkCommands(source, false, 0) }

func parseSingleCall(source string) (*syntax.CallExpr, bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(strings.TrimSpace(source)), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	return call, ok && len(call.Args) > 0
}

func staticArgs(words []*syntax.Word, noGlob bool) ([]string, bool) {
	fn := staticWord
	if noGlob {
		fn = staticWordNoGlob
	}
	argv, ok := make([]string, len(words)), true
	for i, word := range words {
		var lit bool
		argv[i], lit = fn(word)
		ok = ok && lit
	}
	return argv, ok
}

func DirectLiteralCommand(source string) ([]string, bool) {
	call, ok := parseSingleCall(source)
	if !ok || len(call.Assigns) > 0 {
		return nil, false
	}
	argv, ok := staticArgs(call.Args, true)
	if !ok {
		return nil, false
	}
	return argv, true
}

func DirectCommand(source string) ([]string, bool) {
	call, ok := parseSingleCall(source)
	if !ok {
		return nil, false
	}
	argv := literalArgs(call.Args)
	envSt := mergeEnvAssigns(EnvState{}, call.Assigns)
	idx, ok, _ := unwrapPrefixIdx(argv, true, true, true, false, &envSt)
	if !ok || idx >= len(argv) {
		return nil, false
	}
	return argv[idx:], true
}

func literalArgs(words []*syntax.Word) []string {
	argv := make([]string, len(words))
	for i, w := range words {
		argv[i] = literalWord(w)
	}
	return argv
}

func isStaticWord(word *syntax.Word) bool {
	_, ok := staticWord(word)
	return ok
}

func isShellBinary(base string) bool {
	switch base {
	case "sh", "bash", "zsh", "dash", "ksh":
		return true
	}
	return false
}

func skipExecFlags(argv []string, i int) int {
	for i++; i < len(argv); {
		switch {
		case argv[i] == "--":
			return i + 1
		case argv[i] == "-a" && i+1 < len(argv):
			i += 2
		case argv[i] == "-c" || argv[i] == "-l":
			i++
		default:
			return i
		}
	}
	return i
}

func skipWrapperFlags(argv []string, i int) int {
	for i++; i < len(argv) && (argv[i] == "--" || strings.Contains(argv[i], "=")); i++ {
	}
	return i
}

// unwrapPrefixIdx advances past leading env/exec/command/nohup wrappers according to mode.
func unwrapPrefixIdx(argv []string, allowEnv, allowExec, allowCommand, strictCommand bool, envSt *EnvState) (int, bool, bool) {
	i := 0
	for i < len(argv) {
		if allowEnv && IsEnvBinary(argv[i]) {
			rest, ok, splitString := unwrapEnvPrefixArgvWithState(argv[i:], envSt)
			if !ok {
				return len(argv), false, splitString
			}
			i = len(argv) - len(rest)
			continue
		}
		switch filepath.Base(argv[i]) {
		case "exec":
			if !allowExec {
				return i, true, false
			}
			i = skipExecFlags(argv, i)
		case "command":
			if !allowCommand {
				return i, true, false
			}
			if strictCommand {
				rel, ok := unwrapBuiltinOrCommandIdx(argv[i:])
				if !ok {
					return i, false, false
				}
				i += rel
			} else {
				i = skipWrapperFlags(argv, i)
			}
		case "nohup":
			if !allowEnv {
				return i, true, false
			}
			i = skipWrapperFlags(argv, i)
		default:
			return i, true, false
		}
	}
	return i, true, false
}

func parseShellOpts(argv []string, allowLong, allowDashC bool, noexec, errexit, nounset *bool) (string, int, bool) {
	setOpt := func(name string, val bool) {
		switch name {
		case "noexec":
			if noexec != nil {
				*noexec = val
			}
		case "errexit":
			if errexit != nil {
				*errexit = val
			}
		case "nounset":
			if nounset != nil {
				*nounset = val
			}
		}
	}
	script, scriptIdx, hasDashC := "", -1, false
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || arg == "-" || (!strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")) {
			break
		}
		if allowLong && strings.HasPrefix(arg, "--") {
			setOpt(arg[2:], true)
			continue
		}
		if arg == "-o" || arg == "+o" {
			if i+1 < len(argv) {
				setOpt(argv[i+1], arg[0] == '-')
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "-o") || strings.HasPrefix(arg, "+o") {
			setOpt(arg[2:], arg[0] == '-')
			continue
		}
		val := arg[0] == '-'
		if (val && strings.HasPrefix(arg, "--")) || (!val && strings.HasPrefix(arg, "++")) {
			continue
		}
		for j := 1; j < len(arg); j++ {
			switch arg[j] {
			case 'n':
				setOpt("noexec", val)
			case 'e':
				setOpt("errexit", val)
			case 'u':
				setOpt("nounset", val)
			case 'c':
				if val && allowDashC {
					hasDashC = true
				}
			}
		}
		if hasDashC {
			if i+1 < len(argv) {
				script, scriptIdx = argv[i+1], i+1
			}
			break
		}
	}
	return script, scriptIdx, hasDashC
}

func shellDashCScript(argv []string) (string, bool, bool) {
	script, _, hasDashC, noexec, _, _ := shellDashCScriptIdx(argv)
	return script, hasDashC, noexec
}

func shellDashCScriptIdx(argv []string) (string, int, bool, bool, bool, bool) {
	var noexec, errexit, nounset bool
	script, scriptIdx, hasDashC := parseShellOpts(argv, true, true, &noexec, &errexit, &nounset)
	return script, scriptIdx, hasDashC, noexec, errexit, nounset
}

func unwrapBuiltinOrCommand(argv []string) ([]string, bool) {
	idx, ok := unwrapBuiltinOrCommandIdx(argv)
	if !ok {
		return nil, false
	}
	return argv[idx:], true
}

func unwrapBuiltinOrCommandIdx(argv []string) (int, bool) {
	i := 0
	for i < len(argv) {
		switch filepath.Base(argv[i]) {
		case "builtin":
			i++
		case "command":
			for i++; i < len(argv); i++ {
				arg := argv[i]
				if arg == "--" {
					i++
					break
				}
				if !strings.HasPrefix(arg, "-") || arg == "-" {
					break
				}
				if strings.ContainsAny(arg[1:], "vV") {
					return 0, false
				}
			}
		default:
			return i, true
		}
	}
	return 0, false
}

func unwrapExecCommandIdx(argv []string) (int, bool) {
	if len(argv) == 0 || filepath.Base(argv[0]) != "exec" {
		return 0, false
	}
	i := skipExecFlags(argv, 0)
	return i, i < len(argv)
}

func wordHasCommandSubst(word *syntax.Word) bool {
	if word == nil {
		return false
	}
	found := false
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.CmdSubst, *syntax.ProcSubst:
			found = true
			return false
		}
		return true
	})
	return found
}

func isSafeTmuxSetupArgs(args []string) bool {
	subcmds, expectSubcmd := 0, true
	for _, arg := range args {
		if arg == ";" {
			if expectSubcmd {
				return false
			}
			expectSubcmd = true
		} else if expectSubcmd {
			if arg != "set-option" && arg != "set-hook" {
				return false
			}
			subcmds, expectSubcmd = subcmds+1, false
		}
	}
	return subcmds > 0 && !expectSubcmd
}

func isSafeLaunchSetupCall(call *syntax.CallExpr, raw bool) bool {
	if call == nil || (raw && (len(call.Assigns) > 0 || len(call.Args) == 0)) {
		return false
	}
	for _, as := range call.Assigns {
		if as.Value != nil && wordHasCommandSubst(as.Value) {
			return false
		}
	}
	for _, w := range call.Args {
		if wordHasCommandSubst(w) {
			return false
		}
	}
	if len(call.Args) == 0 {
		return len(call.Assigns) > 0
	}
	first, ok := staticWord(call.Args[0])
	if !ok {
		return false
	}
	switch filepath.Base(first) {
	case "true", ":":
		return true
	case "cd", "pushd", "export", "unset":
		return !raw
	case "tmux":
		return isSafeTmuxSetupArgs(literalArgs(call.Args[1:]))
	}
	return false
}

func isAndChain(stmt *syntax.Stmt, strict bool, checkCall func(*syntax.CallExpr) bool) bool {
	if stmt == nil || stmt.Cmd == nil || (strict && (stmt.Background || stmt.Negated)) {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return cmd.Op == syntax.AndStmt && isAndChain(cmd.X, strict, checkCall) && isAndChain(cmd.Y, strict, checkCall)
	case *syntax.CallExpr:
		return checkCall(cmd)
	}
	return false
}

func isSafeLaunchSetupStmt(stmt *syntax.Stmt, raw bool) bool {
	return isAndChain(stmt, true, func(c *syntax.CallExpr) bool { return isSafeLaunchSetupCall(c, raw) })
}

func unwrapSetCmd(argv []string) ([]string, bool) {
	rest, ok := unwrapBuiltinOrCommand(argv)
	return rest, ok && filepath.Base(rest[0]) == "set"
}

func callEnablesNoexec(argv []string) bool {
	rest, ok := unwrapSetCmd(argv)
	if !ok {
		return false
	}
	var noexec bool
	parseShellOpts(rest, false, false, &noexec, nil, nil)
	return noexec
}

func applySetFailFast(argv []string, errexit, nounset *bool) bool {
	rest, ok := unwrapSetCmd(argv)
	if !ok {
		return false
	}
	parseShellOpts(rest, false, false, nil, errexit, nounset)
	return true
}

func parseShellSource(source string, depth int) (*syntax.File, error) {
	if depth > 8 {
		return nil, fmt.Errorf("shell command nesting exceeds 8")
	}
	return syntax.NewParser().Parse(strings.NewReader(source), "")
}

func ScrollbackResumeCommands(source string) ([][]string, bool, bool, error) {
	return ScrollbackResumeCommandsInDir(source, "")
}

func ScrollbackResumeCommandsInDir(source, dir string) ([][]string, bool, bool, error) {
	var initEnv EnvState
	if trimmed := strings.TrimSpace(dir); trimmed != "" {
		initEnv.CurWD = filepath.Clean(trimmed)
	}
	return scrollbackResumeCommands(source, 0, false, false, initEnv)
}

func fileHasTopLevelDirMutation(file *syntax.File) bool {
	if file == nil {
		return false
	}
	mutates := false
	syntax.Walk(file, func(n syntax.Node) bool {
		if mutates {
			return false
		}
		switch node := n.(type) {
		case *syntax.Subshell, *syntax.FuncDecl, *syntax.CmdSubst, *syntax.ProcSubst, *syntax.CoprocClause, *syntax.Redirect:
			return false
		case *syntax.CallExpr:
			if len(node.Args) == 0 {
				return false
			}
			argv := literalArgs(node.Args)
			idx, ok := unwrapBuiltinOrCommandIdx(argv)
			if !ok {
				return false
			}
			if !isStaticWord(node.Args[idx]) {
				mutates = true
				return false
			}
			switch filepath.Base(argv[idx]) {
			case "cd", "pushd", "popd", "eval", "source", ".":
				mutates = true
			}
			return false
		}
		return true
	})
	return mutates
}

func ScrollbackLineMayMutateDir(source string) bool {
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	return err != nil || fileHasTopLevelDirMutation(file)
}

func ScrollbackResumeCommandsInFinalDir(source, finalDir string) ([][]string, bool, bool, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, false, false, err
	}
	var initEnv EnvState
	if trimmed := strings.TrimSpace(finalDir); trimmed != "" && !fileHasTopLevelDirMutation(file) {
		initEnv.CurWD = filepath.Clean(trimmed)
	} else {
		initEnv.UnknownWD = true
	}
	return scrollbackResumeCommands(source, 0, false, false, initEnv)
}

func scrollbackResumeCommands(source string, depth int, initErrexit, initNounset bool, initEnv EnvState) ([][]string, bool, bool, error) {
	file, err := parseShellSource(source, depth)
	if err != nil {
		return nil, false, false, err
	}
	var result [][]string
	safe, opaque := true, false
	type walkState struct {
		stopped, afterExec, errexit, nounset, seenUnderFailFst bool
		envSt                                                  EnvState
	}
	forkState := func(st *walkState) *walkState {
		return &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneEnvState(st.envSt)}
	}
	var walkStmt func(stmt *syntax.Stmt, st *walkState)
	var walkCmd func(cmd syntax.Command, st *walkState) bool
	walkStmts := func(stmts []*syntax.Stmt, st *walkState) {
		for _, s := range stmts {
			walkStmt(s, st)
		}
	}
	walkWordSubsts := func(word *syntax.Word, st *walkState) {
		if word == nil {
			return
		}
		syntax.Walk(word, func(n syntax.Node) bool {
			var stmts []*syntax.Stmt
			switch sub := n.(type) {
			case *syntax.CmdSubst:
				stmts = sub.Stmts
			case *syntax.ProcSubst:
				stmts = sub.Stmts
			default:
				return true
			}
			before := len(result)
			walkStmts(stmts, forkState(st))
			if len(result) > before {
				safe = false
			}
			return false
		})
	}
	walkStmt = func(stmt *syntax.Stmt, st *walkState) {
		if err != nil || st.stopped || stmt == nil {
			return
		}
		if st.afterExec || st.seenUnderFailFst || len(stmt.Redirs) > 0 {
			safe = false
		}
		for _, r := range stmt.Redirs {
			for _, w := range []*syntax.Word{r.Word, r.Hdoc} {
				if w != nil {
					walkWordSubsts(w, st)
					if st.nounset && !isStaticWord(w) {
						safe = false
					}
				}
			}
		}
		if stmt.Cmd == nil {
			if len(stmt.Redirs) > 0 && (st.errexit || st.nounset) {
				st.seenUnderFailFst = true
			}
			return
		}
		if !walkCmd(stmt.Cmd, st) && (st.errexit || st.nounset) {
			st.seenUnderFailFst = true
		}
	}
	walkCmd = func(cmd syntax.Command, st *walkState) bool {
		if err != nil || st.stopped || cmd == nil {
			return false
		}
		switch node := cmd.(type) {
		case *syntax.BinaryCmd:
			switch node.Op {
			case syntax.Pipe, syntax.PipeAll:
				safe = false
				walkStmt(node.X, &walkState{errexit: st.errexit, nounset: st.nounset})
				walkStmt(node.Y, &walkState{errexit: st.errexit, nounset: st.nounset})
			case syntax.OrStmt:
				safe = false
				walkStmt(node.X, st)
				walkStmt(node.Y, forkState(st))
			case syntax.AndStmt:
				if isSafePreResumeStmt(node.X) {
					prevSeen := st.seenUnderFailFst
					walkStmt(node.X, st)
					st.seenUnderFailFst = prevSeen
					walkStmt(node.Y, st)
				} else {
					safe = false
					walkStmt(node.X, st)
					walkStmt(node.Y, forkState(st))
				}
			default:
				walkStmt(node.X, st)
				walkStmt(node.Y, st)
			}
		case *syntax.Block:
			walkStmts(node.Stmts, st)
		case *syntax.Subshell:
			walkStmts(node.Stmts, forkState(st))
		case *syntax.TimeClause:
			walkStmt(node.Stmt, st)
		case *syntax.IfClause:
			safe = false
			for cur := node; cur != nil; cur = cur.Else {
				walkStmts(cur.Cond, forkState(st))
				walkStmts(cur.Then, forkState(st))
			}
		case *syntax.WhileClause:
			safe = false
			walkStmts(node.Cond, forkState(st))
			walkStmts(node.Do, forkState(st))
		case *syntax.ForClause:
			safe = false
			walkStmts(node.Do, forkState(st))
		case *syntax.CaseClause:
			safe = false
			for _, item := range node.Items {
				walkStmts(item.Stmts, forkState(st))
			}
		case *syntax.DeclClause:
			safe = false
			for _, as := range node.Args {
				walkWordSubsts(as.Value, st)
			}
			if node.Variant != nil && slices.Contains([]string{"export", "declare", "typeset"}, node.Variant.Value) {
				st.envSt = mergeEnvAssigns(st.envSt, node.Args)
			}
		case *syntax.CallExpr:
			for _, as := range node.Assigns {
				walkWordSubsts(as.Value, st)
				if st.nounset && as.Value != nil && !isStaticWord(as.Value) {
					safe = false
				}
			}
			for _, word := range node.Args {
				walkWordSubsts(word, st)
				if !isStaticWord(word) {
					safe = false
				}
			}
			if len(node.Args) == 0 {
				st.envSt = mergeEnvAssigns(st.envSt, node.Assigns)
				return false
			}
			argv := literalArgs(node.Args)
			if callEnablesNoexec(argv) {
				st.stopped = true
				return true
			}
			if applySetFailFast(argv, &st.errexit, &st.nounset) {
				return true
			}
			idx, ok := unwrapBuiltinOrCommandIdx(argv)
			if !ok {
				return false
			}
			unwrapped, unwrappedWords := argv[idx:], node.Args[idx:]
			callEnvSt := mergeEnvAssigns(st.envSt, node.Assigns)
			if execRel, isExec := unwrapExecCommandIdx(unwrapped); isExec {
				st.afterExec = true
				unwrapped, unwrappedWords = unwrapped[execRel:], unwrappedWords[execRel:]
				if !isStaticWord(unwrappedWords[0]) {
					safe, opaque = false, true
					return false
				}
			} else {
				switch filepath.Base(unwrapped[0]) {
				case "cd":
					if len(unwrapped) >= 2 {
						dirArg := unwrapped[len(unwrapped)-1]
						if isStaticWord(unwrappedWords[len(unwrappedWords)-1]) && !strings.HasPrefix(dirArg, "-") && dirArg != "" {
							applyEnvChdir(&st.envSt, dirArg)
							return false
						}
					}
					st.envSt.CurWD, st.envSt.UnknownWD = "", true
					return false
				case "pushd", "popd":
					st.envSt.CurWD, st.envSt.UnknownWD = "", true
					return false
				case "eval":
					safe = false
					evalArgs, evalWords := unwrapped[1:], unwrappedWords[1:]
					if len(evalArgs) > 0 && evalArgs[0] == "--" {
						evalArgs, evalWords = evalArgs[1:], evalWords[1:]
					}
					for _, w := range evalWords {
						if !isStaticWord(w) {
							opaque = true
							return false
						}
					}
					if joined := strings.TrimSpace(strings.Join(evalArgs, " ")); joined != "" {
						evalEnv := cloneEnvState(callEnvSt)
						evalEnv.AltPath = ""
						nested, _, nestedOpaque, nErr := scrollbackResumeCommands(joined, depth+1, st.errexit, st.nounset, evalEnv)
						if nErr != nil {
							opaque = true
							return false
						}
						opaque = opaque || nestedOpaque
						result = append(result, nested...)
					}
					return false
				case "source", ".":
					safe, opaque = false, true
					return false
				case "exit", "return":
					safe = false
					return false
				}
			}
			if script, scriptIdx, hasDashC, noexec, subErr, subUnset, nestedEnvSt := nestedShellScriptWordIdxWithState(unwrapped, true, cloneEnvState(callEnvSt)); hasDashC && !noexec && scriptIdx >= 0 {
				if !isStaticWord(unwrappedWords[scriptIdx]) {
					safe, opaque = false, true
					return false
				}
				if script != "" {
					nestedCmds, nestedSafe, nestedOpaque, nErr := scrollbackResumeCommands(script, depth+1, subErr, subUnset, nestedEnvSt)
					if nErr != nil {
						err = nErr
						return false
					}
					safe, opaque = safe && nestedSafe, opaque || nestedOpaque
					result = append(result, nestedCmds...)
					return false
				}
			}
			probeEnv := cloneEnvState(callEnvSt)
			if cmdOff, _, splitString := unwrapPrefixIdx(unwrapped, true, false, false, false, &probeEnv); splitString || (cmdOff < len(unwrappedWords) && !isStaticWord(unwrappedWords[cmdOff])) {
				safe, opaque = false, true
				return false
			}
			result, err = argvCommandsMode(unwrapped, false, depth, result, cloneEnvState(callEnvSt))
		default:
			safe = false
		}
		return false
	}
	walkStmts(file.Stmts, &walkState{errexit: initErrexit, nounset: initNounset, envSt: cloneEnvState(initEnv)})
	return result, safe, opaque, err
}

func nestedShellScriptWordIdxWithState(argv []string, unwrapWrappers bool, envSt EnvState) (string, int, bool, bool, bool, bool, EnvState) {
	i, ok, _ := unwrapPrefixIdx(argv, unwrapWrappers, true, unwrapWrappers, true, &envSt)
	if !ok || i >= len(argv) || !isShellBinary(filepath.Base(argv[i])) {
		return "", -1, false, false, false, false, envSt
	}
	script, relIdx, hasDashC, noexec, errexit, nounset := shellDashCScriptIdx(argv[i:])
	envSt.AltPath = ""
	if relIdx >= 0 {
		relIdx += i
	}
	return script, relIdx, hasDashC, noexec, errexit, nounset, envSt
}

func FinalCommand(source string) ([]string, bool) {
	argv, ok, err := finalCommand(source, false, 0)
	return argv, err == nil && ok
}

func FinalRawCommand(source string) ([]string, bool) {
	if runtime.GOOS == "windows" && strings.HasPrefix(source, "&") {
		return pwshInvocationArgv(source)
	}
	argv, ok, err := finalCommand(source, true, 0)
	return argv, err == nil && ok
}

// Decode only the literal call form produced by pwshInvoke and QuotePwsh.
// CommandLineToArgvW does not understand PowerShell's doubled quotes.
func pwshInvocationArgv(source string) ([]string, bool) {
	rest, ok := strings.CutPrefix(source, "& '")
	if !ok || strings.ContainsRune(rest, 0) {
		return nil, false
	}
	var argv []string
	var word strings.Builder
	for {
		i := strings.IndexAny(rest, "'‘’‚‛")
		if i < 0 {
			return nil, false
		}
		_, size := utf8.DecodeRuneInString(rest[i:])
		quote := rest[i : i+size]
		after := rest[i+size:]
		if tail, doubled := strings.CutPrefix(after, quote); doubled {
			word.WriteString(rest[:i+size])
			rest = tail
			continue
		}
		if quote != "'" {
			return nil, false
		}
		arg := rest[:i]
		if word.Len() != 0 {
			word.WriteString(arg)
			arg = word.String()
			word.Reset()
		}
		argv = append(argv, arg)
		if after == "" {
			return argv, argv[0] != ""
		}
		rest, ok = strings.CutPrefix(after, " '")
		if !ok {
			return nil, false
		}
	}
}

func prependAssignArgv(assigns []*syntax.Assign, args []string, requireStatic bool) ([]string, bool) {
	out := make([]string, 0, len(assigns)+len(args))
	for _, as := range assigns {
		if as.Name == nil {
			continue
		}
		val := ""
		if as.Value != nil {
			v, lit := staticWord(as.Value)
			if requireStatic && !lit {
				return nil, false
			}
			val = v
		}
		out = append(out, as.Name.Value+"="+val)
	}
	return append(out, args...), true
}

func finalCommand(source string, raw bool, depth int) ([]string, bool, error) {
	file, err := parseShellSource(source, depth)
	if err != nil {
		return nil, false, err
	}
	var main []string
	seenMain, indeterminate := false, false
	var walkStmt func(stmt *syntax.Stmt, stopped *bool)
	walkStmt = func(stmt *syntax.Stmt, stopped *bool) {
		if err != nil || indeterminate || *stopped || stmt == nil || stmt.Cmd == nil {
			return
		}
		if stmt.Background || stmt.Negated {
			indeterminate = true
			return
		}
		switch node := stmt.Cmd.(type) {
		case *syntax.BinaryCmd:
			if node.Op == syntax.AndStmt && !seenMain && isSafeLaunchSetupStmt(node.X, raw) {
				walkStmt(node.X, stopped)
				walkStmt(node.Y, stopped)
				return
			}
			indeterminate = true
		case *syntax.Block:
			for _, s := range node.Stmts {
				walkStmt(s, stopped)
			}
		case *syntax.TimeClause:
			walkStmt(node.Stmt, stopped)
		case *syntax.CallExpr:
			plainArgv, allArgsLiteral := staticArgs(node.Args, false)
			if callEnablesNoexec(plainArgv) {
				*stopped = true
				return
			}
			if !seenMain && isSafeLaunchSetupCall(node, raw) {
				return
			}
			if len(node.Args) == 0 || seenMain || !allArgsLiteral {
				indeterminate = true
				return
			}
			if idx, ok := unwrapBuiltinOrCommandIdx(plainArgv); ok {
				switch filepath.Base(plainArgv[idx]) {
				case "eval", "exit", "return", "source", ".":
					indeterminate = true
					return
				}
			}
			if !raw || len(node.Assigns) == 0 {
				if script, scriptIdx, hasDashC, noexec, _, _, _ := nestedShellScriptWordIdxWithState(plainArgv, !raw, EnvState{}); hasDashC || noexec {
					if noexec {
						return
					}
					if scriptIdx < 0 || !isStaticWord(node.Args[scriptIdx]) {
						indeterminate = true
						return
					}
					if script == "" {
						return
					}
					subMain, subOK, subErr := finalCommand(script, raw, depth+1)
					if subErr != nil {
						err = subErr
						return
					}
					if !subOK {
						indeterminate = true
						return
					}
					main, seenMain = subMain, true
					return
				}
			}
			argv := plainArgv
			if raw {
				var ok bool
				if argv, ok = prependAssignArgv(node.Assigns, plainArgv, true); !ok {
					indeterminate = true
					return
				}
			}
			cmds, cErr := argvCommandsMode(argv, raw, depth, nil, EnvState{})
			if cErr != nil {
				err = cErr
				return
			}
			if len(cmds) == 1 {
				main, seenMain = cmds[0], true
			} else if len(cmds) > 1 {
				indeterminate = true
			}
		default:
			indeterminate = true
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	if err != nil || indeterminate || !seenMain || len(main) == 0 {
		return nil, false, err
	}
	return main, true, nil
}

func isSafePreResumeStmt(stmt *syntax.Stmt) bool {
	return isAndChain(stmt, false, func(cmd *syntax.CallExpr) bool {
		if len(cmd.Args) == 0 {
			return len(cmd.Assigns) > 0
		}
		switch filepath.Base(literalWord(cmd.Args[0])) {
		case "cd", "pushd", "export", "unset":
			return true
		}
		return false
	})
}

func ArgvCommands(argv []string) ([][]string, error) {
	return argvCommandsMode(argv, false, 0, nil, EnvState{})
}

func commands(source string, depth int) ([][]string, error) {
	return walkCommands(source, false, depth)
}

func walkCommands(source string, raw bool, depth int) ([][]string, error) {
	file, err := parseShellSource(source, depth)
	if err != nil {
		return nil, err
	}
	var result [][]string
	var walkStmt func(stmt *syntax.Stmt, stopped *bool)
	walkStmt = func(stmt *syntax.Stmt, stopped *bool) {
		if err != nil || *stopped || stmt == nil || stmt.Cmd == nil {
			return
		}
		switch node := stmt.Cmd.(type) {
		case *syntax.BinaryCmd:
			walkStmt(node.X, stopped)
			if node.Op == syntax.AndStmt && isSafeLaunchSetupStmt(node.X, false) {
				walkStmt(node.Y, stopped)
			}
		case *syntax.Block:
			for _, s := range node.Stmts {
				walkStmt(s, stopped)
			}
		case *syntax.Subshell:
			subStopped := false
			for _, s := range node.Stmts {
				walkStmt(s, &subStopped)
			}
		case *syntax.TimeClause:
			walkStmt(node.Stmt, stopped)
		case *syntax.CallExpr:
			argv := literalArgs(node.Args)
			var envSt EnvState
			if raw {
				argv, _ = prependAssignArgv(node.Assigns, argv, false)
			} else {
				envSt = mergeEnvAssigns(EnvState{}, node.Assigns)
			}
			if callEnablesNoexec(argv) {
				*stopped = true
				return
			}
			result, err = argvCommandsMode(argv, raw, depth, result, envSt)
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	return result, err
}

func argvCommandsMode(argv []string, raw bool, depth int, result [][]string, envSt EnvState) ([][]string, error) {
	idx, ok, _ := unwrapPrefixIdx(argv, !raw, true, !raw, false, &envSt)
	if !ok || idx >= len(argv) {
		return result, nil
	}
	argv = argv[idx:]
	if isShellBinary(filepath.Base(argv[0])) {
		script, hasDashC, noexec := shellDashCScript(argv)
		if hasDashC && !noexec && script != "" {
			nested, err := walkCommands(script, raw, depth+1)
			return append(result, nested...), err
		}
		if raw && !noexec {
			return append(result, argv), nil
		}
		return result, nil
	}
	return append(result, argv), nil
}

// Only complete PATH components before the first expansion are known.
// Preserve quoting while decoding them; never substitute the viewer's PATH.
func literalPathPrefix(word *syntax.Word) string {
	prefix := *word
parts:
	for i, part := range word.Parts {
		switch p := part.(type) {
		case *syntax.Lit, *syntax.SglQuoted:
		case *syntax.DblQuoted:
			for j, sub := range p.Parts {
				if _, ok := sub.(*syntax.Lit); !ok {
					q := *p
					q.Parts = p.Parts[:j]
					prefix.Parts = append(word.Parts[:i:i], &q)
					break parts
				}
			}
		default:
			prefix.Parts = word.Parts[:i]
			break parts
		}
	}
	value, ok := staticWord(&prefix)
	if end := strings.LastIndexByte(value, ':'); ok && end >= 0 {
		return value[:end]
	}
	return ""
}

func mergeEnvAssigns(base EnvState, assigns []*syntax.Assign) EnvState {
	st := cloneEnvState(base)
	for _, as := range assigns {
		if as == nil || as.Name == nil {
			continue
		}
		val := ""
		if as.Value != nil {
			lit, ok := staticWord(as.Value)
			if !ok {
				if as.Name.Value == "PATH" {
					st.UnknownPath = true
					st.pathPrefix = ""
					if runtime.GOOS == "linux" && !as.Append {
						st.pathPrefix = literalPathPrefix(as.Value)
					}
				}
				continue
			}
			val = lit
		}
		if st.EnvMap == nil {
			st.EnvMap = cloneProcessEnvMap()
		}
		st.EnvMap[as.Name.Value] = val
		if as.Name.Value == "PATH" {
			st.UnknownPath = false
		}
	}
	return st
}

func literalWord(word *syntax.Word) string {
	value, _ := staticWord(word)
	return value
}

func staticWordNoGlob(word *syntax.Word) (string, bool) {
	for _, part := range word.Parts {
		if lit, ok := part.(*syntax.Lit); ok && hasUnescapedShellGlob(lit.Value) {
			return "", false
		}
	}
	return staticWord(word)
}

func hasUnescapedShellGlob(s string) bool {
	escaped := false
	for i := 0; i < len(s); i++ {
		if escaped {
			escaped = false
			continue
		}
		switch s[i] {
		case '\\':
			escaped = true
		case '*', '?', '[', ']', '{', '}', '~':
			return true
		}
	}
	return false
}

func staticWord(word *syntax.Word) (string, bool) {
	literal := true
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case nil, *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted:
			return true
		default:
			literal = false
			return false
		}
	})
	if !literal {
		return "", false
	}
	parts := append([]syntax.WordPart{&syntax.SglQuoted{}}, word.Parts...)
	values, err := expand.Fields(&expand.Config{}, &syntax.Word{Parts: parts})
	if err != nil || len(values) != 1 {
		return "", false
	}
	return values[0], true
}

// SplitPosix parses literal shell words for formats (such as tmux bindings)
// that use Unix quoting regardless of the OS on which AX reads them.
func SplitPosix(source string) ([]string, error) {
	var argv []string
	for word, err := range syntax.NewParser().WordsSeq(strings.NewReader(source)) {
		if err != nil {
			return nil, err
		}
		value, ok := staticWord(word)
		if !ok {
			return nil, fmt.Errorf("command prefix requires literal arguments")
		}
		argv = append(argv, value)
	}
	return argv, nil
}

func Split(source string) ([]string, error) {
	if !strings.ContainsAny(source, `"'`) {
		return strings.Fields(source), nil
	}
	return splitQuoted(source)
}
