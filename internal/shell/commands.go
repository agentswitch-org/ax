package shell

import (
	"fmt"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func Commands(source string) ([][]string, error) { return commands(source, 0) }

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
		case "env":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if (argv[0] == "-u" || argv[0] == "-C" || argv[0] == "--unset" || argv[0] == "--chdir") && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if strings.HasPrefix(argv[0], "-") || strings.Contains(argv[0], "=") {
					argv = argv[1:]
					continue
				}
				break
			}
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
	noexec := false
	hasDashC := false
	script := ""
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" || arg == "-" || (!strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "+")) {
			break
		}
		if arg == "--noexec" {
			noexec = true
			continue
		}
		if arg == "-o" {
			if i+1 < len(argv) {
				if argv[i+1] == "noexec" {
					noexec = true
				}
				i++
			}
			continue
		}
		if arg == "+o" {
			if i+1 < len(argv) {
				if argv[i+1] == "noexec" {
					noexec = false
				}
				i++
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
		if strings.HasPrefix(arg, "+") && !strings.HasPrefix(arg, "++") {
			for j := 1; j < len(arg); j++ {
				if arg[j] == 'n' {
					noexec = false
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") {
			for j := 1; j < len(arg); j++ {
				switch arg[j] {
				case 'n':
					noexec = true
				case 'c':
					hasDashC = true
				}
			}
			if hasDashC {
				if i+1 < len(argv) {
					script = argv[i+1]
				}
				break
			}
		}
	}
	return script, hasDashC, noexec
}

func unwrapBuiltinOrCommand(argv []string) ([]string, bool) {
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
					return nil, false
				}
				i++
			}
			continue
		}
		break
	}
	if i >= len(argv) {
		return nil, false
	}
	return argv[i:], true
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

func ScrollbackResumeCommands(source string) ([][]string, bool, error) {
	return scrollbackResumeCommands(source, 0)
}

func scrollbackResumeCommands(source string, depth int) ([][]string, bool, error) {
	if depth > 8 {
		return nil, false, fmt.Errorf("shell command nesting exceeds 8")
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return nil, false, err
	}
	var result [][]string
	safe := true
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
			switch node.Op {
			case syntax.OrStmt, syntax.Pipe, syntax.PipeAll:
				safe = false
			case syntax.AndStmt:
				if !isSafePreResumeStmt(node.X) {
					safe = false
				}
			}
			walkStmt(node.X, stopped)
			walkStmt(node.Y, stopped)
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
		case *syntax.IfClause:
			safe = false
			for cur := node; cur != nil; cur = cur.Else {
				condStopped := false
				for _, s := range cur.Cond {
					walkStmt(s, &condStopped)
				}
				thenStopped := false
				for _, s := range cur.Then {
					walkStmt(s, &thenStopped)
				}
			}
		case *syntax.WhileClause:
			safe = false
			condStopped := false
			for _, s := range node.Cond {
				walkStmt(s, &condStopped)
			}
			doStopped := false
			for _, s := range node.Do {
				walkStmt(s, &doStopped)
			}
		case *syntax.ForClause:
			safe = false
			doStopped := false
			for _, s := range node.Do {
				walkStmt(s, &doStopped)
			}
		case *syntax.CaseClause:
			safe = false
			for _, item := range node.Items {
				itemStopped := false
				for _, s := range item.Stmts {
					walkStmt(s, &itemStopped)
				}
			}
		case *syntax.CallExpr:
			argv := make([]string, len(node.Args))
			for i, word := range node.Args {
				argv[i] = literalWord(word)
			}
			if callEnablesNoexec(argv) {
				*stopped = true
				return
			}
			if unwrapped, ok := unwrapBuiltinOrCommand(argv); ok {
				switch filepath.Base(unwrapped[0]) {
				case "eval":
					safe = false
					evalArgs := unwrapped[1:]
					if len(evalArgs) > 0 && evalArgs[0] == "--" {
						evalArgs = evalArgs[1:]
					}
					if joined := strings.TrimSpace(strings.Join(evalArgs, " ")); joined != "" {
						if nested, _, nErr := scrollbackResumeCommands(joined, depth+1); nErr == nil {
							result = append(result, nested...)
						}
					}
					return
				case "exit", "return", "source", ".":
					safe = false
					return
				}
			}
			if nested, ok := nestedShellScriptArg(argv); ok {
				nestedCmds, nestedSafe, nErr := scrollbackResumeCommands(nested, depth+1)
				if nErr != nil {
					err = nErr
					return
				}
				if !nestedSafe {
					safe = false
				}
				result = append(result, nestedCmds...)
				return
			}
			result, err = argvCommands(argv, depth, result)
		default:
			safe = false
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	return result, safe, err
}

func IsSafeScrollbackResumeSyntax(source string) bool {
	_, safe, err := scrollbackResumeCommands(source, 0)
	return err == nil && safe
}

func nestedShellScriptArg(argv []string) (string, bool) {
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
		case "env":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if (argv[0] == "-u" || argv[0] == "-C" || argv[0] == "--unset" || argv[0] == "--chdir") && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if strings.HasPrefix(argv[0], "-") || strings.Contains(argv[0], "=") {
					argv = argv[1:]
					continue
				}
				break
			}
		case "command", "nohup":
			argv = argv[1:]
			for len(argv) > 0 && (argv[0] == "--" || strings.Contains(argv[0], "=")) {
				argv = argv[1:]
			}
		case "sh", "bash", "zsh", "dash", "ksh":
			script, hasDashC, noexec := shellDashCScript(argv)
			if hasDashC && !noexec && script != "" {
				return script, true
			}
			return "", false
		default:
			return "", false
		}
	}
	return "", false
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
			walkStmt(node.X, stopped)
			walkStmt(node.Y, stopped)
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
			walkStmt(node.X, stopped)
			walkStmt(node.Y, stopped)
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
			result, err = argvCommands(argv, depth, result)
		}
	}
	stopped := false
	for _, s := range file.Stmts {
		walkStmt(s, &stopped)
	}
	return result, err
}

func argvCommands(argv []string, depth int, result [][]string) ([][]string, error) {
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
		case "env":
			argv = argv[1:]
			for len(argv) > 0 {
				if argv[0] == "--" {
					argv = argv[1:]
					break
				}
				if (argv[0] == "-u" || argv[0] == "-C" || argv[0] == "--unset" || argv[0] == "--chdir") && len(argv) >= 2 {
					argv = argv[2:]
					continue
				}
				if strings.HasPrefix(argv[0], "-") || strings.Contains(argv[0], "=") {
					argv = argv[1:]
					continue
				}
				break
			}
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

func literalWord(word *syntax.Word) string {
	value, _ := staticWord(word)
	return value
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
