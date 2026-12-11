package app

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"runtime"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"golang.org/x/term"
)

// A new SSH pty is outside the host mux. Selecting a pane alone would
// change the server's focus and immediately close the SSH connection.
func sshAttachTmux(name string) string {
	if runtime.GOOS == "windows" || os.Getenv("SSH_TTY") == "" || os.Getenv("TMUX") != "" || mux.EffectiveName(name) != "tmux" {
		return ""
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return ""
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		return ""
	}
	return path
}

func sshPane(panes []mux.Pane, s session.Session, pid int) (string, error) {
	var target string
	unknown := false
	for _, p := range panes {
		if p.SessionID != s.ID && (pid == 0 || pid != p.PID) {
			if p.SessionID == "" && s.Dir != "" && p.Cwd == s.Dir && p.Cmd == s.Harness {
				unknown = true
			}
			continue
		}
		if pid != 0 && p.PID != pid || p.SessionID != "" && p.SessionID != s.ID {
			return "", fmt.Errorf("live process and pane identities disagree; refusing to reconnect")
		}
		if target != "" && target != p.ID {
			return "", fmt.Errorf("multiple tmux panes match; refusing to choose one")
		}
		target = p.ID
	}
	if target == "" && (pid != 0 || unknown) {
		return "", fmt.Errorf("cannot identify the running harness's tmux pane; refusing to start another process")
	}
	return target, nil
}

func (a App) attachSSHTmux(path string, h config.Harness, s session.Session, override *string) error {
	pid := 0
	if e, ok := live.Snapshot()[s.ID]; ok && live.Running(e) {
		pid = e.PID
	}
	target, err := sshPane(a.mux.Panes(), s, pid)
	if err != nil {
		return err
	}
	argv := []string{path, "attach-session", "-t", target}
	if target == "" {
		if _, err := resumePlan(h, s, override); err != nil {
			return err
		}
		cmd, err := nativeWindowCommand(attachArgs(s.ID, override, self()), s.ID)
		if err != nil {
			return err
		}
		// tmux rejects duplicate session names atomically. Never use -A here:
		// a coincidentally named session is not proof of a matching conversation.
		digest := sha256.Sum256([]byte(s.ID))
		argv = []string{path, "new-session", "-s", fmt.Sprintf("ax-ssh-%x", digest[:8])}
		// The inner AX changes to the transcript's directory. Don't pass the
		// directory to tmux as a format string. Use sh regardless of default-shell.
		argv = append(argv, "--", "sh", "-c", `tmux set-option -p -t "$TMUX_PANE" @ax_session `+shell.QuotePosix(s.ID)+" || exit 1; "+cmd)
	}
	return execReplaceFn(path, argv, os.Environ())
}
