package shell

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func Commands(source string) ([][]string, error) { return commands(source, 0) }

func DirectLiteralCommand(source string) ([]string, bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(strings.TrimSpace(source)), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return nil, false
	}
	argv := make([]string, len(call.Args))
	for i, word := range call.Args {
		lit, ok := staticWordNoGlob(word)
		if !ok {
			return nil, false
		}
		argv[i] = lit
	}
	return argv, true
}

func DirectCommand(source string) ([]string, bool) {
	file, err := syntax.NewParser().Parse(strings.NewReader(strings.TrimSpace(source)), "")
	if err != nil || len(file.Stmts) != 1 {
		return nil, false
	}
	stmt := file.Stmts[0]
	if stmt == nil || stmt.Background || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, false
	}
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 {
		return nil, false
	}
	argv := make([]string, len(call.Args))
	for i, word := range call.Args {
		argv[i] = literalWord(word)
	}
	envSt := envStateFromAssigns(call.Assigns)
	for len(argv) > 0 {
		switch filepath.Base(argv[0]) {
		case "exec":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if argv[0] == "-a" && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if argv[0] == "-c" || argv[0] == "-l" {
					argv = argv[1:]
					continue
				}
				break
			}
		case "env", "genv":
			rest, ok, _ := unwrapEnvPrefixArgvWithState(argv, &envSt)
			if !ok {
				return nil, false
			}
			argv = rest
		case "command", "nohup":
			argv = argv[1:]
			for len(argv) > 0 && (argv[0] == "--" || strings.Contains(argv[0], "=")) {
				argv = argv[1:]
			}
		default:
			return argv, len(argv) > 0
		}
	}
	return nil, false
}

func shellDashCScript(argv []string) (string, bool, bool) {
	script, _, hasDashC, noexec, _, _ := shellDashCScriptIdx(argv)
	return script, hasDashC, noexec
}

func shellDashCScriptIdx(argv []string) (string, int, bool, bool, bool, bool) {
	noexec := false
	errexit := false
	nounset := false
	hasDashC := false
	script := ""
	scriptIdx := -1
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || arg == "-" || (!strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")) {
			break
		}
		if arg == "--noexec" {
			noexec = true
			continue
		}
		if arg == "--errexit" {
			errexit = true
			continue
		}
		if arg == "--nounset" {
			nounset = true
			continue
		}
		if arg == "-o" {
			if i+1 < len(argv) {
				switch argv[i+1] {
				case "noexec":
					noexec = true
				case "errexit":
					errexit = true
				case "nounset":
					nounset = true
				}
				i++
			}
			continue
		}
		if arg == "+o" {
			if i+1 < len(argv) {
				switch argv[i+1] {
				case "noexec":
					noexec = false
				case "errexit":
					errexit = false
				case "nounset":
					nounset = false
				}
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "-o") {
			switch arg[2:] {
			case "noexec":
				noexec = true
			case "errexit":
				errexit = true
			case "nounset":
				nounset = true
			}
			continue
		}
		if strings.HasPrefix(arg, "+o") {
			switch arg[2:] {
			case "noexec":
				noexec = false
			case "errexit":
				errexit = false
			case "nounset":
				nounset = false
			}
			continue
		}
		if strings.HasPrefix(arg, "+") && !strings.HasPrefix(arg, "++") {
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'n':
					noexec = false
				case 'e':
					errexit = false
				case 'u':
					nounset = false
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'n':
					noexec = true
				case 'e':
					errexit = true
				case 'u':
					nounset = true
				case 'c':
					hasDashC = true
				}
			}
			if hasDashC {
				if i+1 < len(argv) {
					script = argv[i+1]
					scriptIdx = i + 1
				}
				break
			}
		}
	}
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
		base := filepath.Base(argv[i])
		if base == "builtin" {
			i++
			continue
		}
		if base == "command" {
			i++
			for i < len(argv) {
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
				i++
			}
			continue
		}
		break
	}
	if i >= len(argv) {
		return 0, false
	}
	return i, true
}

func unwrapExecCommandIdx(argv []string) (int, bool) {
	if len(argv) == 0 || filepath.Base(argv[0]) != "exec" {
		return 0, false
	}
	i := 1
	for i < len(argv) {
		if argv[i] == "--" {
			i++
			break
		}
		if argv[i] == "-a" && i+1 < len(argv) {
			i += 2
			continue
		}
		if argv[i] == "-c" || argv[i] == "-l" {
			i++
			continue
		}
		break
	}
	if i >= len(argv) {
		return 0, false
	}
	return i, true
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
	if len(args) == 0 {
		return false
	}
	subcmds := 0
	expectSubcmd := true
	for _, arg := range args {
		if arg == ";" {
			if expectSubcmd {
				return false
			}
			expectSubcmd = true
			continue
		}
		if expectSubcmd {
			if arg != "set-option" && arg != "set-hook" {
				return false
			}
			subcmds++
			expectSubcmd = false
		}
	}
	return subcmds > 0 && !expectSubcmd
}

func isSafeLaunchSetupCall(call *syntax.CallExpr) bool {
	if call == nil {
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
	case "cd", "pushd", "export", "unset", "true", ":":
		return true
	case "tmux":
		args := make([]string, len(call.Args)-1)
		for i, w := range call.Args[1:] {
			args[i] = literalWord(w)
		}
		return isSafeTmuxSetupArgs(args)
	}
	return false
}

func isSafeRawLaunchSetupCall(call *syntax.CallExpr) bool {
	if call == nil || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return false
	}
	for _, w := range call.Args {
		if wordHasCommandSubst(w) {
			return false
		}
	}
	first, ok := staticWord(call.Args[0])
	if !ok {
		return false
	}
	switch filepath.Base(first) {
	case "true", ":":
		return true
	case "tmux":
		args := make([]string, len(call.Args)-1)
		for i, w := range call.Args[1:] {
			args[i] = literalWord(w)
		}
		return isSafeTmuxSetupArgs(args)
	}
	return false
}

func isSafeRawLaunchSetupStmt(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Cmd == nil || stmt.Background || stmt.Negated {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return cmd.Op == syntax.AndStmt && isSafeRawLaunchSetupStmt(cmd.X) && isSafeRawLaunchSetupStmt(cmd.Y)
	case *syntax.CallExpr:
		return isSafeRawLaunchSetupCall(cmd)
	}
	return false
}

func isSafeLaunchSetupStmt(stmt *syntax.Stmt) bool {
	if stmt == nil || stmt.Cmd == nil || stmt.Background || stmt.Negated {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return cmd.Op == syntax.AndStmt && isSafeLaunchSetupStmt(cmd.X) && isSafeLaunchSetupStmt(cmd.Y)
	case *syntax.CallExpr:
		return isSafeLaunchSetupCall(cmd)
	}
	return false
}

func callEnablesNoexec(argv []string) bool {
	rest, ok := unwrapBuiltinOrCommand(argv)
	if !ok || filepath.Base(rest[0]) != "set" {
		return false
	}
	noexec := false
	for j := 1; j < len(rest); j++ {
		arg := rest[j]
		if arg == "--" || arg == "-" || (!strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")) {
			break
		}
		if arg == "-o" {
			if j+1 < len(rest) {
				if rest[j+1] == "noexec" {
					noexec = true
				}
				j++
			}
			continue
		}
		if arg == "+o" {
			if j+1 < len(rest) {
				if rest[j+1] == "noexec" {
					noexec = false
				}
				j++
			}
			continue
		}
		if strings.HasPrefix(arg, "-o") {
			if arg[2:] == "noexec" {
				noexec = true
			}
			continue
		}
		if strings.HasPrefix(arg, "+o") {
			if arg[2:] == "noexec" {
				noexec = false
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			if strings.ContainsRune(arg[1:], 'n') {
				noexec = true
			}
		} else if strings.HasPrefix(arg, "+") && !strings.HasPrefix(arg, "++") {
			if strings.ContainsRune(arg[1:], 'n') {
				noexec = false
			}
		}
	}
	return noexec
}

func applySetFailFast(argv []string, errexit, nounset *bool) bool {
	rest, ok := unwrapBuiltinOrCommand(argv)
	if !ok || filepath.Base(rest[0]) != "set" {
		return false
	}
	for j := 1; j < len(rest); j++ {
		arg := rest[j]
		if arg == "--" || arg == "-" || (!strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")) {
			break
		}
		if arg == "-o" {
			if j+1 < len(rest) {
				switch rest[j+1] {
				case "errexit":
					*errexit = true
				case "nounset":
					*nounset = true
				}
				j++
			}
			continue
		}
		if arg == "+o" {
			if j+1 < len(rest) {
				switch rest[j+1] {
				case "errexit":
					*errexit = false
				case "nounset":
					*nounset = false
				}
				j++
			}
			continue
		}
		if strings.HasPrefix(arg, "-o") {
			switch arg[2:] {
			case "errexit":
				*errexit = true
			case "nounset":
				*nounset = true
			}
			continue
		}
		if strings.HasPrefix(arg, "+o") {
			switch arg[2:] {
			case "errexit":
				*errexit = false
			case "nounset":
				*nounset = false
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			for k := 1; k < len(arg); k++ {
				switch arg[k] {
				case 'e':
					*errexit = true
				case 'u':
					*nounset = true
				}
			}
		} else if strings.HasPrefix(arg, "+") && !strings.HasPrefix(arg, "++") {
			for k := 1; k < len(arg); k++ {
				switch arg[k] {
				case 'e':
					*errexit = false
				case 'u':
					*nounset = false
				}
			}
		}
	}
	return true
}

func ScrollbackResumeCommands(source string) ([][]string, bool, bool, error) {
	return ScrollbackResumeCommandsInDir(source, "")
}

func ScrollbackResumeCommandsInDir(source, dir string) ([][]string, bool, bool, error) {
	var initEnv shellEnvState
	if trimmed := strings.TrimSpace(dir); trimmed != "" {
		initEnv.curWD = filepath.Clean(trimmed)
	}
	return scrollbackResumeCommands(source, 0, false, false, initEnv)
}

func fileHasTopLevelDirMutation(file *syntax.File) bool {
	if file == nil {
		return false
	}
	mutates := false
	var walkStmt func(*syntax.Stmt)
	var walkCmd func(syntax.Command)
	walkStmt = func(stmt *syntax.Stmt) {
		if mutates || stmt == nil || stmt.Cmd == nil {
			return
		}
		walkCmd(stmt.Cmd)
	}
	walkCmd = func(cmd syntax.Command) {
		if mutates || cmd == nil {
			return
		}
		switch node := cmd.(type) {
		case *syntax.BinaryCmd:
			walkStmt(node.X)
			walkStmt(node.Y)
		case *syntax.Block:
			for _, s := range node.Stmts {
				walkStmt(s)
			}
		case *syntax.Subshell:
			return
		case *syntax.TimeClause:
			walkStmt(node.Stmt)
		case *syntax.IfClause:
			for cur := node; cur != nil; cur = cur.Else {
				for _, s := range cur.Cond {
					walkStmt(s)
				}
				for _, s := range cur.Then {
					walkStmt(s)
				}
			}
		case *syntax.WhileClause:
			for _, s := range node.Cond {
				walkStmt(s)
			}
			for _, s := range node.Do {
				walkStmt(s)
			}
		case *syntax.ForClause:
			for _, s := range node.Do {
				walkStmt(s)
			}
		case *syntax.CaseClause:
			for _, item := range node.Items {
				for _, s := range item.Stmts {
					walkStmt(s)
				}
			}
		case *syntax.CallExpr:
			if len(node.Args) == 0 {
				return
			}
			argv := make([]string, len(node.Args))
			for i, w := range node.Args {
				argv[i] = literalWord(w)
			}
			idx, ok := unwrapBuiltinOrCommandIdx(argv)
			if !ok {
				return
			}
			if _, lit := staticWord(node.Args[idx]); !lit {
				mutates = true
				return
			}
			switch filepath.Base(argv[idx]) {
			case "cd", "pushd", "popd", "eval", "source", ".":
				mutates = true
			}
		}
	}
	for _, stmt := range file.Stmts {
		walkStmt(stmt)
	}
	return mutates
}

func ScrollbackLineMayMutateDir(source string) bool {
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return true
	}
	return fileHasTopLevelDirMutation(file)
}

func ScrollbackResumeCommandsInFinalDir(source, finalDir string) ([][]string, bool, bool, error) {
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, false, false, err
	}
	var initEnv shellEnvState
	if trimmed := strings.TrimSpace(finalDir); trimmed != "" && !fileHasTopLevelDirMutation(file) {
		initEnv.curWD = filepath.Clean(trimmed)
	} else {
		initEnv.unknownWD = true
	}
	return scrollbackResumeCommands(source, 0, false, false, initEnv)
}

func unwrapExecEnvPrefixesIdx(argv []string) (int, bool) {
	return unwrapExecEnvPrefixesIdxWithState(argv, shellEnvState{})
}

func unwrapExecEnvPrefixesIdxWithState(argv []string, envSt shellEnvState) (int, bool) {
	i := 0
	for i < len(argv) {
		switch filepath.Base(argv[i]) {
		case "env", "genv":
			rest, ok, splitString := unwrapEnvPrefixArgvWithState(argv[i:], &envSt)
			if !ok {
				return len(argv), splitString
			}
			i = len(argv) - len(rest)
		case "nohup":
			i++
			for i < len(argv) && (argv[i] == "--" || strings.Contains(argv[i], "=")) {
				i++
			}
		default:
			return i, false
		}
	}
	return i, false
}

func scrollbackResumeCommands(source string, depth int, initErrexit, initNounset bool, initEnv shellEnvState) ([][]string, bool, bool, error) {
	if depth > 8 {
		return nil, false, false, fmt.Errorf("shell command nesting exceeds 8")
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, false, false, err
	}
	var result [][]string
	safe := true
	opaque := false
	type walkState struct {
		stopped          bool
		afterExec        bool
		errexit          bool
		nounset          bool
		seenUnderFailFst bool
		envSt            shellEnvState
	}
	var walkStmt func(stmt *syntax.Stmt, st *walkState)
	var walkCmd func(cmd syntax.Command, st *walkState) bool
	walkWordSubsts := func(word *syntax.Word, st *walkState) {
		if word == nil {
			return
		}
		syntax.Walk(word, func(n syntax.Node) bool {
			switch sub := n.(type) {
			case *syntax.CmdSubst:
				beforeLen := len(result)
				subSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				for _, s := range sub.Stmts {
					walkStmt(s, subSt)
				}
				if len(result) > beforeLen {
					safe = false
				}
				return false
			case *syntax.ProcSubst:
				beforeLen := len(result)
				subSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				for _, s := range sub.Stmts {
					walkStmt(s, subSt)
				}
				if len(result) > beforeLen {
					safe = false
				}
				return false
			}
			return true
		})
	}
	walkStmt = func(stmt *syntax.Stmt, st *walkState) {
		if err != nil || st.stopped || stmt == nil {
			return
		}
		if st.afterExec || st.seenUnderFailFst {
			safe = false
		}
		if len(stmt.Redirs) > 0 {
			safe = false
		}
		for _, r := range stmt.Redirs {
			if r.Word != nil {
				walkWordSubsts(r.Word, st)
				if st.nounset {
					if _, lit := staticWord(r.Word); !lit {
						safe = false
					}
				}
			}
			if r.Hdoc != nil {
				walkWordSubsts(r.Hdoc, st)
				if st.nounset {
					if _, lit := staticWord(r.Hdoc); !lit {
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
		isSet := walkCmd(stmt.Cmd, st)
		if !isSet && (st.errexit || st.nounset) {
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
				lSt := &walkState{errexit: st.errexit, nounset: st.nounset}
				rSt := &walkState{errexit: st.errexit, nounset: st.nounset}
				walkStmt(node.X, lSt)
				walkStmt(node.Y, rSt)
			case syntax.OrStmt:
				safe = false
				walkStmt(node.X, st)
				rSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				walkStmt(node.Y, rSt)
			case syntax.AndStmt:
				if isSafePreResumeStmt(node.X) {
					prevSeen := st.seenUnderFailFst
					walkStmt(node.X, st)
					st.seenUnderFailFst = prevSeen
					walkStmt(node.Y, st)
				} else {
					safe = false
					walkStmt(node.X, st)
					rSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
					walkStmt(node.Y, rSt)
				}
			default:
				walkStmt(node.X, st)
				walkStmt(node.Y, st)
			}
		case *syntax.Block:
			for _, s := range node.Stmts {
				walkStmt(s, st)
			}
		case *syntax.Subshell:
			subSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
			for _, s := range node.Stmts {
				walkStmt(s, subSt)
			}
		case *syntax.TimeClause:
			walkStmt(node.Stmt, st)
		case *syntax.IfClause:
			safe = false
			for cur := node; cur != nil; cur = cur.Else {
				condSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				for _, s := range cur.Cond {
					walkStmt(s, condSt)
				}
				thenSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				for _, s := range cur.Then {
					walkStmt(s, thenSt)
				}
			}
		case *syntax.WhileClause:
			safe = false
			condSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
			for _, s := range node.Cond {
				walkStmt(s, condSt)
			}
			doSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
			for _, s := range node.Do {
				walkStmt(s, doSt)
			}
		case *syntax.ForClause:
			safe = false
			doSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
			for _, s := range node.Do {
				walkStmt(s, doSt)
			}
		case *syntax.CaseClause:
			safe = false
			for _, item := range node.Items {
				itemSt := &walkState{errexit: st.errexit, nounset: st.nounset, envSt: cloneShellEnvState(st.envSt)}
				for _, s := range item.Stmts {
					walkStmt(s, itemSt)
				}
			}
		case *syntax.DeclClause:
			safe = false
			for _, as := range node.Args {
				walkWordSubsts(as.Value, st)
			}
			if node.Variant != nil && (node.Variant.Value == "export" || node.Variant.Value == "declare" || node.Variant.Value == "typeset") {
				st.envSt = mergeEnvAssigns(st.envSt, node.Args)
			}
		case *syntax.CallExpr:
			for _, as := range node.Assigns {
				walkWordSubsts(as.Value, st)
				if st.nounset && as.Value != nil {
					if _, lit := staticWord(as.Value); !lit {
						safe = false
					}
				}
			}
			for _, word := range node.Args {
				walkWordSubsts(word, st)
				if _, lit := staticWord(word); !lit {
					safe = false
				}
			}
			if len(node.Args) == 0 {
				st.envSt = mergeEnvAssigns(st.envSt, node.Assigns)
				return false
			}
			argv := make([]string, len(node.Args))
			for i, word := range node.Args {
				argv[i] = literalWord(word)
			}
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
			unwrapped := argv[idx:]
			unwrappedWords := node.Args[idx:]
			callEnvSt := mergeEnvAssigns(st.envSt, node.Assigns)
			execRel, isExec := unwrapExecCommandIdx(unwrapped)
			if isExec {
				st.afterExec = true
				unwrapped = unwrapped[execRel:]
				unwrappedWords = unwrappedWords[execRel:]
				if _, lit := staticWord(unwrappedWords[0]); !lit {
					safe = false
					opaque = true
					return false
				}
			} else {
				switch filepath.Base(unwrapped[0]) {
				case "cd":
					if len(unwrapped) >= 2 {
						dirArg := unwrapped[len(unwrapped)-1]
						if _, lit := staticWord(unwrappedWords[len(unwrappedWords)-1]); !lit {
							st.envSt.curWD = ""
							st.envSt.unknownWD = true
						} else if !strings.HasPrefix(dirArg, "-") && dirArg != "" {
							applyShellChdir(&st.envSt, dirArg)
						} else {
							st.envSt.curWD = ""
							st.envSt.unknownWD = true
						}
					} else {
						st.envSt.curWD = ""
						st.envSt.unknownWD = true
					}
					return false
				case "pushd", "popd":
					st.envSt.curWD = ""
					st.envSt.unknownWD = true
					return false
				case "eval":
					safe = false
					evalArgs := unwrapped[1:]
					evalWords := unwrappedWords[1:]
					if len(evalArgs) > 0 && evalArgs[0] == "--" {
						evalArgs = evalArgs[1:]
						evalWords = evalWords[1:]
					}
					allLit := true
					for _, w := range evalWords {
						if _, lit := staticWord(w); !lit {
							allLit = false
							break
						}
					}
					if !allLit {
						opaque = true
						return false
					}
					if joined := strings.TrimSpace(strings.Join(evalArgs, " ")); joined != "" {
						evalEnv := cloneShellEnvState(callEnvSt)
						evalEnv.altPath = ""
						nested, _, nestedOpaque, nErr := scrollbackResumeCommands(joined, depth+1, st.errexit, st.nounset, evalEnv)
						if nErr != nil {
							opaque = true
							return false
						}
						if nestedOpaque {
							opaque = true
						}
						result = append(result, nested...)
					}
					return false
				case "source", ".":
					safe = false
					opaque = true
					return false
				case "exit", "return":
					safe = false
					return false
				}
			}
			if script, scriptIdx, hasDashC, noexec, subErr, subUnset, nestedEnvSt := nestedShellScriptWordIdxWithState(unwrapped, true, cloneShellEnvState(callEnvSt)); hasDashC && !noexec {
				if scriptIdx >= 0 {
					if _, lit := staticWord(unwrappedWords[scriptIdx]); !lit {
						safe = false
						opaque = true
						return false
					}
					if script != "" {
						nestedCmds, nestedSafe, nestedOpaque, nErr := scrollbackResumeCommands(script, depth+1, subErr, subUnset, nestedEnvSt)
						if nErr != nil {
							err = nErr
							return false
						}
						if !nestedSafe {
							safe = false
						}
						if nestedOpaque {
							opaque = true
						}
						result = append(result, nestedCmds...)
						return false
					}
				}
			}
			if cmdOff, splitString := unwrapExecEnvPrefixesIdxWithState(unwrapped, cloneShellEnvState(callEnvSt)); splitString {
				safe = false
				opaque = true
				return false
			} else if cmdOff < len(unwrappedWords) {
				if _, lit := staticWord(unwrappedWords[cmdOff]); !lit {
					safe = false
					opaque = true
					return false
				}
			}
			result, err = argvCommandsWithState(unwrapped, depth, result, cloneShellEnvState(callEnvSt))
		default:
			safe = false
		}
		return false
	}
	rootSt := &walkState{errexit: initErrexit, nounset: initNounset, envSt: cloneShellEnvState(initEnv)}
	for _, s := range file.Stmts {
		walkStmt(s, rootSt)
	}
	return result, safe, opaque, err
}

func IsSafeScrollbackResumeSyntax(source string) bool {
	_, safe, opaque, err := scrollbackResumeCommands(source, 0, false, false, shellEnvState{})
	return err == nil && safe && !opaque
}

func nestedShellScriptWordIdx(argv []string, unwrapWrappers bool) (string, int, bool, bool, bool, bool) {
	s, idx, hasC, noexec, errexit, nounset, _ := nestedShellScriptWordIdxWithState(argv, unwrapWrappers, shellEnvState{})
	return s, idx, hasC, noexec, errexit, nounset
}

func nestedShellScriptWordIdxWithState(argv []string, unwrapWrappers bool, envSt shellEnvState) (string, int, bool, bool, bool, bool, shellEnvState) {
	i := 0
	for i < len(argv) {
		switch filepath.Base(argv[i]) {
		case "exec":
			i++
			for i < len(argv) {
				if argv[i] == "--" {
					i++
					break
				}
				if argv[i] == "-a" && i+1 < len(argv) {
					i += 2
					continue
				}
				if argv[i] == "-c" || argv[i] == "-l" {
					i++
					continue
				}
				break
			}
		case "env", "genv":
			if !unwrapWrappers {
				return "", -1, false, false, false, false, envSt
			}
			rest, ok, _ := unwrapEnvPrefixArgvWithState(argv[i:], &envSt)
			if !ok {
				return "", -1, false, false, false, false, envSt
			}
			i = len(argv) - len(rest)
		case "command":
			if !unwrapWrappers {
				return "", -1, false, false, false, false, envSt
			}
			rel, ok := unwrapBuiltinOrCommandIdx(argv[i:])
			if !ok {
				return "", -1, false, false, false, false, envSt
			}
			i += rel
		case "nohup":
			if !unwrapWrappers {
				return "", -1, false, false, false, false, envSt
			}
			i++
			for i < len(argv) && (argv[i] == "--" || strings.Contains(argv[i], "=")) {
				i++
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			script, relIdx, hasDashC, noexec, errexit, nounset := shellDashCScriptIdx(argv[i:])
			envSt.altPath = ""
			if relIdx >= 0 {
				return script, i + relIdx, hasDashC, noexec, errexit, nounset, envSt
			}
			return script, -1, hasDashC, noexec, errexit, nounset, envSt
		default:
			return "", -1, false, false, false, false, envSt
		}
	}
	return "", -1, false, false, false, false, envSt
}

func FinalCommand(source string) ([]string, bool) {
	argv, ok, err := finalCommand(source, false, 0)
	if err != nil || !ok {
		return nil, false
	}
	return argv, true
}

func FinalRawCommand(source string) ([]string, bool) {
	argv, ok, err := finalCommand(source, true, 0)
	if err != nil || !ok {
		return nil, false
	}
	return argv, true
}

func finalCommand(source string, raw bool, depth int) ([]string, bool, error) {
	if depth > 8 {
		return nil, false, fmt.Errorf("shell command nesting exceeds 8")
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, false, err
	}
	var main []string
	seenMain := false
	indeterminate := false
	var walkStmt func(stmt *syntax.Stmt, stopped *bool)
	var walkCmd func(cmd syntax.Command, stopped *bool)
	walkStmt = func(stmt *syntax.Stmt, stopped *bool) {
		if err != nil || indeterminate || *stopped || stmt == nil || stmt.Cmd == nil {
			return
		}
		if stmt.Background || stmt.Negated {
			indeterminate = true
			return
		}
		walkCmd(stmt.Cmd, stopped)
	}
	walkCmd = func(cmd syntax.Command, stopped *bool) {
		if err != nil || indeterminate || *stopped || cmd == nil {
			return
		}
		switch node := cmd.(type) {
		case *syntax.BinaryCmd:
			setupOK := !seenMain && ((!raw && isSafeLaunchSetupStmt(node.X)) || (raw && isSafeRawLaunchSetupStmt(node.X)))
			if node.Op == syntax.AndStmt && setupOK {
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
			plainArgv := make([]string, len(node.Args))
			allArgsLiteral := true
			for i, word := range node.Args {
				val, lit := staticWord(word)
				if !lit {
					allArgsLiteral = false
				}
				plainArgv[i] = val
			}
			if callEnablesNoexec(plainArgv) {
				*stopped = true
				return
			}
			if len(node.Args) == 0 {
				if !seenMain && !raw && isSafeLaunchSetupCall(node) {
					return
				}
				indeterminate = true
				return
			}
			if !seenMain && ((!raw && isSafeLaunchSetupCall(node)) || (raw && isSafeRawLaunchSetupCall(node))) {
				return
			}
			if seenMain || !allArgsLiteral {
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
			if raw {
				if len(node.Assigns) == 0 {
					if script, scriptIdx, hasDashC, noexec, _, _ := nestedShellScriptWordIdx(plainArgv, false); hasDashC || noexec {
						if noexec {
							return
						}
						if scriptIdx < 0 {
							indeterminate = true
							return
						}
						if _, lit := staticWord(node.Args[scriptIdx]); !lit {
							indeterminate = true
							return
						}
						if script == "" {
							return
						}
						subMain, subOK, subErr := finalCommand(script, true, depth+1)
						if subErr != nil {
							err = subErr
							return
						}
						if !subOK {
							indeterminate = true
							return
						}
						main = subMain
						seenMain = true
						return
					}
				}
				argv := make([]string, 0, len(node.Assigns)+len(node.Args))
				for _, as := range node.Assigns {
					if as.Name != nil {
						val := ""
						if as.Value != nil {
							v, lit := staticWord(as.Value)
							if !lit {
								indeterminate = true
								return
							}
							val = v
						}
						argv = append(argv, as.Name.Value+"="+val)
					}
				}
				argv = append(argv, plainArgv...)
				cmds, cErr := rawArgvCommands(argv, depth, nil)
				if cErr != nil {
					err = cErr
					return
				}
				if len(cmds) == 1 {
					main = cmds[0]
					seenMain = true
				} else if len(cmds) > 1 {
					indeterminate = true
				}
				return
			}
			if script, scriptIdx, hasDashC, noexec, _, _ := nestedShellScriptWordIdx(plainArgv, true); hasDashC || noexec {
				if noexec {
					return
				}
				if scriptIdx < 0 {
					indeterminate = true
					return
				}
				if _, lit := staticWord(node.Args[scriptIdx]); !lit {
					indeterminate = true
					return
				}
				if script == "" {
					return
				}
				subMain, subOK, subErr := finalCommand(script, false, depth+1)
				if subErr != nil {
					err = subErr
					return
				}
				if !subOK {
					indeterminate = true
					return
				}
				main = subMain
				seenMain = true
				return
			}
			cmds, cErr := argvCommands(plainArgv, depth, nil)
			if cErr != nil {
				err = cErr
				return
			}
			if len(cmds) == 1 {
				main = cmds[0]
				seenMain = true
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
	if stmt == nil || stmt.Cmd == nil {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		return cmd.Op == syntax.AndStmt && isSafePreResumeStmt(cmd.X) && isSafePreResumeStmt(cmd.Y)
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 {
			return len(cmd.Assigns) > 0
		}
		switch filepath.Base(literalWord(cmd.Args[0])) {
		case "cd", "pushd", "export", "unset":
			return true
		}
	}
	return false
}

func RawCommands(source string) ([][]string, error) { return rawCommands(source, 0) }

func rawCommands(source string, depth int) ([][]string, error) {
	if depth > 8 {
		return nil, fmt.Errorf("shell command nesting exceeds 8")
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, err
	}
	var result [][]string
	var walkStmt func(stmt *syntax.Stmt, stopped *bool)
	var walkCmd func(cmd syntax.Command, stopped *bool)
	walkStmt = func(stmt *syntax.Stmt, stopped *bool) {
		if err != nil || *stopped || stmt == nil || stmt.Cmd == nil {
			return
		}
		walkCmd(stmt.Cmd, stopped)
	}
	walkCmd = func(cmd syntax.Command, stopped *bool) {
		if err != nil || *stopped || cmd == nil {
			return
		}
		switch node := cmd.(type) {
		case *syntax.BinaryCmd:
			if node.Op == syntax.AndStmt && isSafeLaunchSetupStmt(node.X) {
				walkStmt(node.X, stopped)
				walkStmt(node.Y, stopped)
				return
			}
			walkStmt(node.X, stopped)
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
			argv := make([]string, 0, len(node.Assigns)+len(node.Args))
			for _, as := range node.Assigns {
				if as.Name != nil {
					val := ""
					if as.Value != nil {
						val = literalWord(as.Value)
					}
					argv = append(argv, as.Name.Value+"="+val)
				}
			}
			for _, word := range node.Args {
				argv = append(argv, literalWord(word))
			}
			if callEnablesNoexec(argv) {
				*stopped = true
				return
			}
			result, err = rawArgvCommands(argv, depth, result)
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	return result, err
}

func rawArgvCommands(argv []string, depth int, result [][]string) ([][]string, error) {
	for len(argv) > 0 {
		switch filepath.Base(argv[0]) {
		case "exec":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if argv[0] == "-a" && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if argv[0] == "-c" || argv[0] == "-l" {
					argv = argv[1:]
					continue
				}
				break
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			script, hasDashC, noexec := shellDashCScript(argv)
			if hasDashC && !noexec && script != "" {
				nested, err := rawCommands(script, depth+1)
				return append(result, nested...), err
			}
			if noexec {
				return result, nil
			}
			return append(result, argv), nil
		default:
			return append(result, argv), nil
		}
	}
	return result, nil
}

func ArgvCommands(argv []string) ([][]string, error) { return argvCommands(argv, 0, nil) }

func commands(source string, depth int) ([][]string, error) {
	if depth > 8 {
		return nil, fmt.Errorf("shell command nesting exceeds 8")
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, err
	}
	var result [][]string
	var walkStmt func(stmt *syntax.Stmt, stopped *bool)
	var walkCmd func(cmd syntax.Command, stopped *bool)
	walkStmt = func(stmt *syntax.Stmt, stopped *bool) {
		if err != nil || *stopped || stmt == nil || stmt.Cmd == nil {
			return
		}
		walkCmd(stmt.Cmd, stopped)
	}
	walkCmd = func(cmd syntax.Command, stopped *bool) {
		if err != nil || *stopped || cmd == nil {
			return
		}
		switch node := cmd.(type) {
		case *syntax.BinaryCmd:
			if node.Op == syntax.AndStmt && isSafeLaunchSetupStmt(node.X) {
				walkStmt(node.X, stopped)
				walkStmt(node.Y, stopped)
				return
			}
			walkStmt(node.X, stopped)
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
			argv := make([]string, len(node.Args))
			for i, word := range node.Args {
				argv[i] = literalWord(word)
			}
			if callEnablesNoexec(argv) {
				*stopped = true
				return
			}
			result, err = argvCommandsWithState(argv, depth, result, envStateFromAssigns(node.Assigns))
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	return result, err
}

func argvCommands(argv []string, depth int, result [][]string) ([][]string, error) {
	return argvCommandsWithState(argv, depth, result, shellEnvState{})
}

func argvCommandsWithState(argv []string, depth int, result [][]string, envSt shellEnvState) ([][]string, error) {
	for len(argv) > 0 {
		switch filepath.Base(argv[0]) {
		case "exec":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if argv[0] == "-a" && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if argv[0] == "-c" || argv[0] == "-l" {
					argv = argv[1:]
					continue
				}
				break
			}
		case "env", "genv":
			rest, ok, _ := unwrapEnvPrefixArgvWithState(argv, &envSt)
			if !ok {
				return result, nil
			}
			argv = rest
		case "command", "nohup":
			argv = argv[1:]
			for len(argv) > 0 && (argv[0] == "--" || strings.Contains(argv[0], "=")) {
				argv = argv[1:]
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			script, hasDashC, noexec := shellDashCScript(argv)
			if hasDashC && !noexec && script != "" {
				nested, err := commands(script, depth+1)
				return append(result, nested...), err
			}
			return result, nil
		default:
			return append(result, argv), nil
		}
	}
	return result, nil
}

type shellEnvState struct {
	envMap      map[string]string
	altPath     string
	curWD       string
	unknownPath bool
	unknownWD   bool
}

func cloneProcessEnvMap() map[string]string {
	raw := os.Environ()
	m := make(map[string]string, len(raw))
	for _, kv := range raw {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func cloneShellEnvState(st shellEnvState) shellEnvState {
	out := shellEnvState{altPath: st.altPath, curWD: st.curWD, unknownPath: st.unknownPath, unknownWD: st.unknownWD}
	if st.envMap != nil {
		out.envMap = make(map[string]string, len(st.envMap))
		for k, v := range st.envMap {
			out.envMap[k] = v
		}
	}
	return out
}

func applyShellChdir(st *shellEnvState, dir string) {
	d := strings.TrimSpace(dir)
	if st == nil || d == "" {
		return
	}
	if filepath.IsAbs(d) {
		st.curWD = filepath.Clean(d)
		st.unknownWD = false
		return
	}
	if st.unknownWD {
		return
	}
	base := st.curWD
	if base == "" {
		st.unknownWD = true
		return
	}
	st.curWD = filepath.Clean(filepath.Join(base, d))
}

func envStateFromAssigns(assigns []*syntax.Assign) shellEnvState {
	return mergeEnvAssigns(shellEnvState{}, assigns)
}

func mergeEnvAssigns(base shellEnvState, assigns []*syntax.Assign) shellEnvState {
	st := cloneShellEnvState(base)
	for _, as := range assigns {
		if as == nil || as.Name == nil {
			continue
		}
		val := ""
		if as.Value != nil {
			lit, ok := staticWord(as.Value)
			if !ok {
				if as.Name.Value == "PATH" {
					st.unknownPath = true
				}
				continue
			}
			val = lit
		}
		if st.envMap == nil {
			st.envMap = cloneProcessEnvMap()
		}
		st.envMap[as.Name.Value] = val
		if as.Name.Value == "PATH" {
			st.unknownPath = false
		}
	}
	return st
}

func searchShellEnvPathList(tok, pathList, curWD string, unknownWD bool) (string, bool) {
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
		if info, err := os.Stat(cand); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return filepath.Clean(cand), false
		}
	}
	return "", false
}

func envRejectsDashP(envToken string, st *shellEnvState) (bool, bool) {
	tok := strings.TrimSpace(envToken)
	if tok == "" {
		return false, false
	}
	base := strings.TrimSuffix(strings.ToLower(filepath.Base(tok)), ".exe")
	if base == "genv" {
		return true, false
	}
	if runtime.GOOS == "linux" {
		return true, false
	}
	isGNUPath := func(p string) bool {
		if p == "" {
			return false
		}
		cleaned := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
		return strings.Contains(cleaned, "/gnubin/") || strings.Contains(cleaned, "/coreutils/") || strings.HasSuffix(cleaned, "/genv")
	}
	if isGNUPath(tok) {
		return true, false
	}
	resolved := ""
	indeterminate := false
	curWD := ""
	altPath := ""
	unknownPath := false
	unknownWD := false
	var envMap map[string]string
	if st != nil {
		curWD = st.curWD
		altPath = st.altPath
		unknownPath = st.unknownPath
		unknownWD = st.unknownWD
		envMap = st.envMap
	}
	if strings.ContainsAny(tok, `/\`) {
		if !filepath.IsAbs(tok) {
			if unknownWD || curWD == "" {
				return true, true
			}
			resolved = filepath.Clean(filepath.Join(curWD, tok))
		} else {
			resolved = filepath.Clean(tok)
		}
	} else if altPath != "" {
		resolved, indeterminate = searchShellEnvPathList(tok, altPath, curWD, unknownWD)
	} else if unknownPath {
		return true, true
	} else if envMap != nil {
		if pathVal, ok := envMap["PATH"]; ok {
			resolved, indeterminate = searchShellEnvPathList(tok, pathVal, curWD, unknownWD)
		} else if runtime.GOOS != "windows" {
			resolved, indeterminate = searchShellEnvPathList(tok, "/usr/bin:/bin:/usr/sbin:/sbin", curWD, unknownWD)
		}
	} else if curWD != "" || unknownWD {
		resolved, indeterminate = searchShellEnvPathList(tok, os.Getenv("PATH"), curWD, unknownWD)
	} else if found, err := exec.LookPath(tok); err == nil {
		resolved = filepath.Clean(found)
	}
	if indeterminate {
		return true, true
	}
	if resolved == "" && runtime.GOOS != "windows" {
		return true, false
	}
	if isGNUPath(resolved) {
		return true, false
	}
	if resolved != "" {
		if target, err := filepath.EvalSymlinks(resolved); err == nil && isGNUPath(target) {
			return true, false
		}
	}
	return false, false
}

func unwrapEnvPrefixArgv(argv []string) ([]string, bool) {
	var st shellEnvState
	rest, ok, _ := unwrapEnvPrefixArgvWithState(argv, &st)
	return rest, ok
}

func unwrapEnvPrefixArgvWithState(argv []string, st *shellEnvState) ([]string, bool, bool) {
	if len(argv) == 0 {
		return nil, false, false
	}
	rejectsDashP, indeterminateDashP := envRejectsDashP(argv[0], st)
	if st != nil {
		st.altPath = ""
	}
	rest := argv[1:]
	inAssigns := false
	pendingIgnore := false
	pendingAltPath := ""
	pendingChdir := ""
	var pendingUnset []string
	var pendingAssigns [][2]string
	for len(rest) > 0 {
		arg := rest[0]
		if inAssigns {
			if k, v, ok := strings.Cut(arg, "="); ok && !strings.HasPrefix(arg, "-") {
				pendingAssigns = append(pendingAssigns, [2]string{k, v})
				rest = rest[1:]
				continue
			}
			break
		}
		if arg == "--" {
			rest = rest[1:]
			break
		}
		switch arg {
		case "-i", "-", "--ignore-environment":
			pendingIgnore = true
			rest = rest[1:]
			continue
		case "-v", "--debug", "--list-signal-handling",
			"--block-signal", "--default-signal", "--ignore-signal":
			rest = rest[1:]
			continue
		case "-S", "--split-string":
			if len(rest) < 2 {
				return nil, false, false
			}
			return nil, false, true
		case "-P":
			if rejectsDashP {
				return nil, false, indeterminateDashP
			}
			if len(rest) < 2 {
				return nil, false, false
			}
			pendingAltPath = rest[1]
			rest = rest[2:]
			continue
		case "-u", "--unset":
			if len(rest) < 2 {
				return nil, false, false
			}
			pendingUnset = append(pendingUnset, rest[1])
			rest = rest[2:]
			continue
		case "-C", "--chdir":
			if len(rest) < 2 {
				return nil, false, false
			}
			pendingChdir = rest[1]
			rest = rest[2:]
			continue
		case "-a", "--argv0":
			if len(rest) < 2 {
				return nil, false, false
			}
			rest = rest[2:]
			continue
		}
		if strings.HasPrefix(arg, "--split-string=") {
			return nil, false, true
		}
		if v, ok := strings.CutPrefix(arg, "--unset="); ok {
			pendingUnset = append(pendingUnset, v)
			rest = rest[1:]
			continue
		}
		if v, ok := strings.CutPrefix(arg, "--chdir="); ok {
			pendingChdir = v
			rest = rest[1:]
			continue
		}
		if strings.HasPrefix(arg, "--argv0=") ||
			strings.HasPrefix(arg, "--block-signal=") ||
			strings.HasPrefix(arg, "--default-signal=") ||
			strings.HasPrefix(arg, "--ignore-signal=") {
			rest = rest[1:]
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(arg) > 1 {
			takesNext := false
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'i':
					pendingIgnore = true
				case 'v':
				case 'S':
					if j+1 < len(arg) || len(rest) >= 2 {
						return nil, false, true
					}
					return nil, false, false
				case 'P':
					if rejectsDashP {
						return nil, false, indeterminateDashP
					}
					if j+1 < len(arg) {
						pendingAltPath = arg[j+1:]
					} else if len(rest) >= 2 {
						takesNext = true
						pendingAltPath = rest[1]
					} else {
						return nil, false, false
					}
					j = len(arg)
				case 'u':
					if j+1 < len(arg) {
						pendingUnset = append(pendingUnset, arg[j+1:])
					} else if len(rest) >= 2 {
						takesNext = true
						pendingUnset = append(pendingUnset, rest[1])
					} else {
						return nil, false, false
					}
					j = len(arg)
				case 'C':
					if j+1 < len(arg) {
						pendingChdir = arg[j+1:]
					} else if len(rest) >= 2 {
						takesNext = true
						pendingChdir = rest[1]
					} else {
						return nil, false, false
					}
					j = len(arg)
				case 'a':
					if j+1 == len(arg) {
						takesNext = true
					}
					j = len(arg)
				default:
					return nil, false, false
				}
			}
			if takesNext {
				if len(rest) < 2 {
					return nil, false, false
				}
				rest = rest[2:]
			} else {
				rest = rest[1:]
			}
			continue
		}
		if strings.HasPrefix(arg, "-") {
			return nil, false, false
		}
		if k, v, ok := strings.Cut(arg, "="); ok {
			inAssigns = true
			pendingAssigns = append(pendingAssigns, [2]string{k, v})
			rest = rest[1:]
			continue
		}
		break
	}
	if st != nil {
		if pendingIgnore || len(pendingUnset) > 0 || len(pendingAssigns) > 0 {
			if st.envMap == nil {
				st.envMap = cloneProcessEnvMap()
			}
			if pendingIgnore {
				clear(st.envMap)
				st.unknownPath = false
			}
			for _, u := range pendingUnset {
				delete(st.envMap, u)
				if u == "PATH" {
					st.unknownPath = false
				}
			}
			for _, kv := range pendingAssigns {
				st.envMap[kv[0]] = kv[1]
				if kv[0] == "PATH" {
					st.unknownPath = false
				}
			}
		}
		if pendingChdir != "" {
			applyShellChdir(st, pendingChdir)
		}
		st.altPath = pendingAltPath
	}
	return rest, len(rest) > 0, false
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
