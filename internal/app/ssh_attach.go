package app

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"golang.org/x/term"
)

// A new SSH pty is outside the host mux. Selecting a pane alone would
// change the server's focus and immediately close the SSH connection.
// A nil command leaves the SSH terminal to the normal direct resume path.
func (a App) sshTmuxCommand(name string, harnesses []config.Harness, h config.Harness, s session.Session, override *string) ([]string, error) {
	if runtime.GOOS == "windows" || os.Getenv("SSH_TTY") == "" || os.Getenv("TMUX") != "" || mux.EffectiveName(name) != "tmux" {
		return nil, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return nil, nil
	}
	persist := name == "tmux" // Explicit remote configuration, not the Unix fallback.
	path, err := exec.LookPath("tmux")
	if !persist && errors.Is(err, exec.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	inspector, ok := a.mux.(mux.Inspector)
	if !ok {
		return nil, fmt.Errorf("cannot inspect remote tmux panes")
	}
	inv, err := inspector.Inventory()
	if err != nil && !noTmuxServer(err) {
		return nil, fmt.Errorf("read remote tmux panes: %w", err)
	}
	pid := 0
	if e, ok := live.Snapshot()[s.ID]; ok && live.Running(e) {
		pid = e.PID
	}
	if err == nil {
		argv, err := sshTmuxRouteWithInventory(path, persist, inv, pid, harnesses, h, s, override)
		if err != nil || len(argv) < 4 || argv[1] != "attach-session" {
			return argv, err
		}
		if pids := findSessionSignalPIDs(s.ID, pid); len(pids) > 0 {
			var parts []string
			for _, p := range pids {
				parts = append(parts, strconv.Itoa(p))
			}
			winch := "kill -WINCH " + strings.Join(parts, " ") + " 2>/dev/null || true"
			_ = exec.Command(path, "run-shell", "-b", "sleep 0.15; "+winch).Run()
		}
		return argv, nil
	}
	argv, err := sshTmuxRoute(path, persist, inv.Panes, pid, h, s, override)
	if err != nil || len(argv) < 4 || argv[1] != "attach-session" {
		return argv, err
	}
	// Harnesses wrapped in isolated PTY runners (e.g. systemd-run --pty with
	// PrivatePIDs=yes) have no controlling tty in the host namespace, so kernel
	// TIOCSWINSZ updates the PTY size without delivering SIGWINCH. Forward
	// SIGWINCH on attach and future client resizes so the TUI always fills the
	// attached viewport.
	if pids := findSessionSignalPIDs(s.ID, pid); len(pids) > 0 {
		var parts []string
		for _, p := range pids {
			parts = append(parts, strconv.Itoa(p))
		}
		winch := "kill -WINCH " + strings.Join(parts, " ") + " 2>/dev/null || true"
		_ = exec.Command(path, "run-shell", "-b", "sleep 0.15; "+winch).Run()
	}
	return argv, nil
}

// findSessionSignalPIDs locates running processes owned by the current user
// that belong to session id (including harnesses running inside PrivatePIDs
// systemd-run transient units where the live-state PID is the root sudo wrapper).
func findSessionSignalPIDs(sessionID string, fallbackPID int) []int {
	var out []int
	seen := map[int]bool{}
	add := func(p int) {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	if runtime.GOOS == "linux" && sessionID != "" {
		selfPID := os.Getpid()
		entries, err := os.ReadDir("/proc")
		if err == nil {
			for _, ent := range entries {
				if !ent.IsDir() {
					continue
				}
				p, err := strconv.Atoi(ent.Name())
				if err != nil || p <= 1 || p == selfPID {
					continue
				}
				raw, err := os.ReadFile(filepath.Join("/proc", ent.Name(), "cmdline"))
				if err != nil || len(raw) == 0 {
					continue
				}
				cmdline := strings.ReplaceAll(string(raw), "\x00", " ")
				if !strings.Contains(cmdline, sessionID) {
					continue
				}
				base := filepath.Base(strings.SplitN(string(raw), "\x00", 2)[0])
				switch base {
				case "ax", "tmux", "ssh", "sshd", "sh", "bash", "zsh", "sudo", "systemd-run":
					continue
				}
				add(p)
			}
		}
	}
	add(fallbackPID)
	return out
}

// tmux list-panes exits 1 both for an absent server and for real failures
// (e.g. socket permissions). Only the former is an empty inventory.
func noTmuxServer(err error) bool {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	msg := strings.TrimSpace(string(exit.Stderr))
	return strings.HasPrefix(msg, "no server running on ") ||
		strings.HasPrefix(msg, "error connecting to ") && strings.HasSuffix(msg, " (No such file or directory)")
}

func sshPane(panes []mux.Pane, s session.Session, pid int) (string, error) {
	var target string
	unknown := false
	for _, p := range panes {
		if (s.Harness == "omp" || mux.IsOMPPane(p)) && !mux.VerifiedOMP(p, s.ID) {
			continue
		}
		if p.SessionID != s.ID && (pid == 0 || pid != p.PID) {
			if p.SessionID == "" && sameWorkDir(p.Cwd, s.Dir) && (p.Cmd == s.Harness || p.Agent == s.Harness) {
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

func sameWorkDir(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

func sshTmuxRouteWithInventory(path string, persist bool, inv mux.Inventory, pid int, harnesses []config.Harness, h config.Harness, s session.Session, override *string) ([]string, error) {
	hasExact := false
	for _, p := range inv.Panes {
		if p.SessionID == s.ID {
			hasExact = true
			break
		}
	}
	if !hasExact {
		if uErr := inv.UnverifiedSessionError(session.Key(s), s.Harness, harnesses); uErr != nil {
			return nil, uErr
		}
	}
	return sshTmuxRoute(path, persist, inv.Panes, pid, h, s, override)
}

func sshTmuxRoute(path string, persist bool, panes []mux.Pane, pid int, h config.Harness, s session.Session, override *string) ([]string, error) {
	target, err := sshPane(panes, s, pid)
	if err != nil {
		return nil, err
	}
	if target != "" {
		return []string{path, "attach-session", "-t", target}, nil
	}
	if !persist {
		return nil, nil
	}
	if _, err := resumePlan(h, s, override); err != nil {
		return nil, err
	}
	cmd, err := resumeWindowCommand(h, s, override)
	if err != nil {
		return nil, err
	}
	// tmux rejects duplicate session names atomically. Never use -A here:
	// a coincidentally named session is not proof of a matching conversation.
	digest := sha256.Sum256([]byte(s.ID))
	argv := []string{path, "new-session", "-s", fmt.Sprintf("ax-ssh-%x", digest[:8])}
	// The inner AX changes to the transcript's directory. Don't pass the
	// directory to tmux as a format string. Use sh regardless of default-shell.
	return append(argv, "--", "sh", "-c", `tmux set-option -p -t "$TMUX_PANE" @ax_session `+shell.QuotePosix(s.ID)+" || exit 1; "+cmd), nil
}

func tmuxAttachPaneArgv(path, socket, sessionID, windowID, paneID string) []string {
	argv := []string{path}
	if socket != "" {
		argv = append(argv, "-S", socket)
	}
	if sessionID != "" && windowID != "" && strings.HasPrefix(paneID, "%") {
		return append(argv, "select-window", "-t", sessionID+":"+windowID, ";", "select-pane", "-t", paneID, ";", "attach-session", "-t", sessionID)
	}
	return append(argv, "attach-session", "-t", paneID)
}

func (a App) sshAttachNativePane(cfg config.Config, id string) ([]string, error) {
	if runtime.GOOS == "windows" || os.Getenv("SSH_TTY") == "" || os.Getenv("TMUX") != "" || strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		return nil, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return nil, nil
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		return nil, nil
	}
	inspector, ok := mux.ProbeForInventory(a.mux, cfg).(mux.Inspector)
	if !ok {
		return nil, nil
	}
	inv, err := inspector.Inventory()
	if err != nil {
		if noTmuxServer(err) {
			return nil, nil
		}
		return nil, err
	}
	p, err := adopt.NativePane(&inv, id, cfg.HarnessNames())
	if err != nil {
		return nil, err
	}
	pid := p.ID
	if owner, raw, ok := strings.Cut(pid, "::"); ok {
		if owner != "tmux" {
			return nil, nil
		}
		pid = raw
	}
	if !strings.HasPrefix(pid, "%") {
		return nil, nil
	}
	sock, _ := inv.TmuxSocket(p.Location)
	if p.PID > 0 {
		var hookArgs []string
		if sock != "" {
			hookArgs = append(hookArgs, "-S", sock)
		}
		nudge := "cur=$(" + shell.QuotePosix(path)
		if sock != "" {
			nudge += " -S " + shell.QuotePosix(sock)
		}
		nudge += " display-message -p -t " + shell.QuotePosix(pid) + " '#{pane_pid}' 2>/dev/null); [ \"$cur\" = " + strconv.Itoa(p.PID) + " ] && kill -WINCH " + strconv.Itoa(p.PID) + " 2>/dev/null || true"
		_ = exec.Command(path, append(append([]string(nil), hookArgs...), "run-shell", "-b", "sleep 0.15; "+nudge)...).Run()
	}
	return tmuxAttachPaneArgv(path, sock, p.Location.SessionID, p.Location.WindowID, pid), nil
}

// sshAttachLivePane attaches over SSH to a newly launched or untitled tmux pane
// tagged with @ax_session == id before its harness has written a transcript file.
func (a App) sshAttachLivePane(cfg config.Config, id string) ([]string, error) {
	if runtime.GOOS == "windows" || os.Getenv("SSH_TTY") == "" || os.Getenv("TMUX") != "" || strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		return nil, nil
	}
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return nil, nil
	}
	path, err := exec.LookPath("tmux")
	if err != nil {
		return nil, nil
	}
	inspector, ok := mux.ProbeForInventory(a.mux, cfg).(mux.Inspector)
	if !ok {
		return nil, nil
	}
	inv, err := inspector.Inventory()
	if err != nil {
		if noTmuxServer(err) {
			return nil, nil
		}
		return nil, err
	}
	var (
		target     string
		targetPane mux.Pane
	)
	omp := live.IsOMPLaunch(id)
	name := adopt.LaunchHarness(id)
	for _, p := range inv.Panes {
		if (omp || mux.IsOMPPane(p)) && !mux.VerifiedOMP(p, id) {
			continue
		}
		if p.SessionID != id && (p.SessionID != "" || p.Tag != id || name == "" || p.Harness(cfg.HarnessNames()) != name) {
			continue
		}
		pid := p.ID
		if owner, raw, ok := strings.Cut(pid, "::"); ok {
			if owner != "tmux" {
				continue
			}
			pid = raw
		}
		if !strings.HasPrefix(pid, "%") {
			continue
		}
		if target != "" && target != pid {
			return nil, fmt.Errorf("multiple tmux panes match %q; refusing to choose one", id)
		}
		target = pid
		targetPane = p
	}
	if target == "" {
		return nil, nil
	}
	sock, _ := inv.TmuxSocket(targetPane.Location)
	return tmuxAttachPaneArgv(path, sock, targetPane.Location.SessionID, targetPane.Location.WindowID, target), nil
}
