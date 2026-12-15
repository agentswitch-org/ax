//go:build windows

package shell

import (
	"os/exec"
	"sync"

	"golang.org/x/sys/windows"
)

func splitQuoted(source string) ([]string, error) { return windows.DecomposeCommandLine(source) }

var pwsh = sync.OnceValue(func() string {
	if p, err := exec.LookPath("pwsh"); err == nil {
		return p
	}
	return "powershell.exe"
})

func Command(cmd string) *exec.Cmd {
	return exec.Command(pwsh(), "-NoProfile", "-EncodedCommand", encodePwshCommand(cmd))
}

func CommandArgv(cmd string) []string {
	return []string{pwsh(), "-NoProfile", "-EncodedCommand", encodePwshCommand(cmd)}
}

func Prefix() []string { return []string{pwsh(), "-NoProfile", "-Command"} }

func ExecReplaceArgs(cmd string) (string, []string) {
	p := pwsh()
	return p, []string{p, "-NoProfile", "-EncodedCommand", encodePwshCommand(cmd)}
}

func Quote(s string) string { return QuotePwsh(s) }

func Invoke(path string) string { return pwshInvoke(path) }

func Background(cmd string) *exec.Cmd {
	p := pwsh()
	return exec.Command(p, "-NoProfile", "-EncodedCommand", encodePwshCommand(pwshBackgroundScript(p, cmd)))
}

func InheritEnv(ops []Op, cmd string) string { return inheritEnv(ops, cmd, Op.pwshStmt) }
