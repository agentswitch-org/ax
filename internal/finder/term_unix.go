//go:build unix

package finder

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

const escSeqTimeout = 20 * time.Millisecond

func openTTYOut() (*os.File, error) {
	return os.OpenFile("/dev/tty", os.O_WRONLY, 0)
}

func prepareTTYOut(*os.File) {}

func restoreTTYOut(*os.File) {}

func setConsoleMouse(*os.File, bool) {}

func measureTTYSize(out *os.File) (int, int, error) {
	return term.GetSize(int(out.Fd()))
}

func (s *screen) watchResize() func() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	return forwardResize(ch, s.events, func() { signal.Stop(ch) })
}

var terminalExitSignals = []os.Signal{syscall.SIGTERM, syscall.SIGHUP}

func runTerminalEditor(cmd *exec.Cmd, tty *os.File) error {
	fd := int(tty.Fd())
	owner, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || owner != unix.Getpgrp() {
		return errEditorTerminalLost
	}
	// Foreground gives the editor its own process group before
	// exec. Its wrapper and synchronous children share the terminal, not
	// AX's group. Never signal the picker's group or a borrowed foreground.
	cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true, Ctty: fd}
	cmd.Cancel = func() error {
		pid := cmd.Process.Pid
		if pid <= 1 || pid == owner || cmd.Process.Signal(syscall.Signal(0)) != nil {
			return os.ErrProcessDone
		}
		if group, err := unix.Getpgid(pid); err != nil || group != pid {
			return os.ErrProcessDone
		}
		return unix.Kill(-pid, unix.SIGKILL)
	}
	runErr := cmd.Run()

	// A background process would normally be stopped by tcsetpgrp. Ignore
	// SIGTTOU only for the reclaim, preserving an inherited ignored signal.
	if !signal.Ignored(syscall.SIGTTOU) {
		signal.Ignore(syscall.SIGTTOU)
		defer signal.Reset(syscall.SIGTTOU)
	}
	current, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil {
		return errEditorTerminalLost
	}
	if current == owner {
		return runErr
	}
	// Some kernels clear the foreground group when its last member exits.
	// Never take the terminal back from a different live job.
	if int32(current) > 0 && (cmd.Process == nil || current != cmd.Process.Pid) {
		// Failed exec can leave a dead foreground group with no Process.
		// Signal zero probes existence without sending a signal.
		if cmd.Process != nil || current <= 1 || unix.Kill(-current, 0) != unix.ESRCH {
			return errEditorTerminalLost
		}
	}
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, owner); err != nil {
		return errEditorTerminalLost
	}
	return runErr
}
