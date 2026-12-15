//go:build unix

package shell

import "os/exec"

func splitQuoted(source string) ([]string, error) { return SplitPosix(source) }

func Command(cmd string) *exec.Cmd { return exec.Command("sh", "-c", cmd) }

func CommandArgv(cmd string) []string { return []string{"sh", "-c", cmd} }

func Prefix() []string { return []string{"sh", "-c"} }

func ExecReplaceArgs(cmd string) (string, []string) {
	return "/bin/sh", []string{"sh", "-c", cmd}
}

func Quote(s string) string { return QuotePosix(s) }

func Invoke(path string) string { return QuotePosix(path) }

func Background(cmd string) *exec.Cmd { return exec.Command("sh", "-c", cmd+" &") }

func InheritEnv(ops []Op, cmd string) string { return inheritEnv(ops, cmd, Op.posixStmt) }
