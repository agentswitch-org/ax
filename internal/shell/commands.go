package shell

import (
	"fmt"
	"path/filepath"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

func Commands(source string) ([][]string, error) { return commands(source, 0) }

func IsSafeScrollbackResumeSyntax(source string) bool {
	return isSafeScrollbackResumeSyntax(source, 0)
}

func isSafeScrollbackResumeSyntax(source string, depth int) bool {
	if depth > 8 {
		return false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(source), "")
	if err != nil {
		return false
	}
	safe := true
	syntax.Walk(file, func(node syntax.Node) bool {
		if !safe {
			return false
		}
		switch node := node.(type) {
		case *syntax.BinaryCmd:
			switch node.Op {
			case syntax.OrStmt, syntax.Pipe, syntax.PipeAll:
				safe = false
				return false
			case syntax.AndStmt:
				if !isSafePreResumeStmt(node.X) {
					safe = false
					return false
				}
			}
			return true
		case *syntax.CallExpr:
			argv := make([]string, len(node.Args))
			for i, word := range node.Args {
				argv[i] = literalWord(word)
			}
			if nested, ok := nestedShellScriptArg(argv); ok {
				if !isSafeScrollbackResumeSyntax(nested, depth+1) {
					safe = false
					return false
				}
			}
			return false
		}
		return true
	})
	return safe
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
			for i := 1; i+1 < len(argv); i++ {
				if !strings.HasPrefix(argv[i], "-") || argv[i] == "--" {
					break
				}
				if !strings.HasPrefix(argv[i], "--") && strings.Contains(argv[i], "c") {
					return argv[i+1], true
				}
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
	syntax.Walk(file, func(node syntax.Node) bool {
		if err != nil {
			return false
		}
		switch node := node.(type) {
		case *syntax.File, *syntax.Stmt, *syntax.BinaryCmd, *syntax.Block, *syntax.Subshell:
			return true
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
			result, err = rawArgvCommands(argv, depth, result)
		}
		return false
	})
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
			for i := 1; i+1 < len(argv); i++ {
				if !strings.HasPrefix(argv[i], "-") || argv[i] == "--" {
					break
				}
				if !strings.HasPrefix(argv[i], "--") && strings.Contains(argv[i], "c") {
					nested, err := rawCommands(argv[i+1], depth+1)
					return append(result, nested...), err
				}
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
	syntax.Walk(file, func(node syntax.Node) bool {
		if err != nil {
			return false
		}
		switch node := node.(type) {
		case *syntax.File, *syntax.Stmt, *syntax.BinaryCmd, *syntax.Block, *syntax.Subshell:
			return true
		case *syntax.CallExpr:
			argv := make([]string, len(node.Args))
			for i, word := range node.Args {
				argv[i] = literalWord(word)
			}
			result, err = argvCommands(argv, depth, result)
		}
		return false
	})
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
			for i := 1; i+1 < len(argv); i++ {
				if !strings.HasPrefix(argv[i], "-") || argv[i] == "--" {
					break
				}
				if !strings.HasPrefix(argv[i], "--") && strings.Contains(argv[i], "c") {
					nested, err := commands(argv[i+1], depth+1)
					return append(result, nested...), err
				}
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
