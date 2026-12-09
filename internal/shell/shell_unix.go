//go:build unix

package shell

import (
	"fmt"
	"os/exec"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

func splitQuoted(source string) ([]string, error) {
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

func Command(cmd string) *exec.Cmd { return exec.Command("sh", "-c", cmd) }

func Prefix() []string { return []string{"sh", "-c"} }

func ExecReplaceArgs(cmd string) (string, []string) {
	return "/bin/sh", []string{"sh", "-c", cmd}
}

func Quote(s string) string { return QuotePosix(s) }

func Invoke(path string) string { return QuotePosix(path) }

func Background(cmd string) *exec.Cmd { return exec.Command("sh", "-c", cmd+" &") }

func InheritEnv(ops []Op, cmd string) string { return inheritEnv(ops, cmd, Op.posixStmt) }
