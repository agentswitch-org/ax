package mux

import (
	"os"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
)

type popupVisit struct {
	argv     []string
	owner    broker.Info
	host     config.Host
	id, run  string
	endpoint string
	peer     PopupPeer
	source   string
	sources  map[string]bool
	seen     map[int]string // local transport PID -> connection observed at discovery
}

// Both SSH shells quote each opaque argument individually. Compare the
// transport, AX executable and verb, but not the original Session or run.
func (v *popupVisit) sshSource(root int) (string, bool) {
	argv := processArgvFn(root)
	prefix := v.argv[:len(v.argv)-3]
	if len(argv) < len(prefix) || !slices.Equal(argv[:len(prefix)], prefix) {
		return "", false
	}
	if len(argv) != len(v.argv) {
		return "", true // legacy or malformed; it could be viewing any run
	}
	arg := argv[len(argv)-1]
	if len(arg) != 66 || arg[0] != '\'' || arg[65] != '\'' || !broker.ValidPopupSource(arg[1:65]) {
		return "", true
	}
	source := arg[1:65]
	return source, source[:32] == v.source[:32]
}

// The adapter supplies a live terminal root in the invoking native session.
// Return the connection PID, zero for an unrelated terminal, or -1 if the
// binding is unsafe. A launch command isn't local Session identity: a client
// can switch conversations without changing its PID or command line.
func (v *popupVisit) match(root int) int {
	if root <= 1 {
		return 0
	}
	if v.peer != nil {
		source, candidate := v.sshSource(root)
		pid := root
		if !candidate {
			fg := viewerProcess(root).tpgid
			if fg > 1 && fg != root {
				if _, _, ok := verifyOriginShellProcess(root, fg); ok {
					source, candidate = v.sshSource(fg)
					pid = fg
				}
			}
		}
		if !candidate {
			return 0
		}
		selected, known := v.sources[source]
		if p := viewerProcess(pid); !known || source == "" || p.tty == 0 || !p.foreground {
			return -1
		}
		v.seen[pid] = source
		if !selected {
			return 0
		}
		return pid
	}
	owner := v.owner
	if len(owner.Clients) == 0 {
		return 0
	}
	terminal := viewerProcess(root)
	match := 0
	for _, pid := range owner.Clients {
		if pid <= 1 || pid == owner.PID {
			continue
		}
		p := viewerProcess(pid)
		if pid != root && (terminal.tty == 0 || p.tty != terminal.tty) {
			continue
		}
		if p.tty == 0 || !p.foreground || match != 0 {
			return -1
		}
		// A shell wrapper is valid; another job or a nested mux is not.
		for child, depth := pid, 0; child != root; depth++ {
			if depth >= 16 || p.parent <= 1 || p.tty != terminal.tty {
				return -1
			}
			child = p.parent
			if child != root {
				p = viewerProcess(child)
			}
		}
		match = pid
	}
	return match
}

// Revalidate the very same connection on both sides of native focus.
func (v *popupVisit) confirm(root, pid int) error {
	if v.peer != nil {
		sources, err := v.peer()
		if err != nil {
			return err
		}
		if pid != root {
			if _, _, ok := verifyOriginShellProcess(root, pid); !ok {
				return errViewerChanged
			}
		}
		source, ok := v.sshSource(pid)
		if !ok || source != v.seen[pid] || !sources[source] {
			return errViewerChanged
		}
		if p := viewerProcess(pid); p.tty == 0 || !p.foreground {
			return errViewerChanged
		}
		return nil
	}
	now, ok := broker.Lookup(v.owner.ID)
	if !ok || !sameViewerRun(v.owner, now) || pid <= 1 || (&popupVisit{owner: now}).match(root) != pid {
		return errViewerChanged
	}
	return nil
}

// A new connection or a switch during discovery wasn't considered for
// reuse. Don't create another terminal on the strength of a stale snapshot.
func (v *popupVisit) checkCreation() error {
	if v.peer != nil {
		now, err := v.peer()
		if err != nil {
			return err
		}
		for source, selected := range now {
			if selected && !v.sources[source] {
				return errViewerChanged
			}
		}
		for root, source := range v.seen {
			if _, known := now[source]; !known {
				return errViewerChanged
			}
			if current, ok := v.sshSource(root); !ok || current != source {
				return errViewerChanged
			}
		}
		return nil
	}
	owner := v.owner
	now, ok := broker.Lookup(owner.ID)
	if !ok || !sameViewerRun(owner, now) {
		return errViewerChanged
	}
	for _, pid := range now.Clients {
		if !slices.Contains(owner.Clients, pid) {
			return errViewerChanged
		}
	}
	return nil
}

// A mux may publish its child before exec (notably Tern's /usr/bin/env).
// Poll only that native block. Never follow a replacement, even at the same
// numeric PID, or repeat creation on an inconclusive launch.
func waitPopupExec(argv []string, process func() (root, foreground int)) int {
	deadline := time.Now().Add(600 * time.Millisecond)
	var pid int
	var birth time.Time
	var initial []string
	for time.Now().Before(deadline) {
		root, fg := process()
		if root <= 1 || root == os.Getpid() || pid != 0 && root != pid || fg > 1 && fg != root {
			break
		}
		started := live.ProcessStartedAt(root)
		if started.IsZero() || pid != 0 && !started.Equal(birth) {
			break
		}
		pid, birth = root, started
		args := processArgvFn(pid)
		if slices.Equal(args, argv) {
			if p := viewerProcess(pid); fg == pid && p.foreground && p.tty != 0 && live.ProcessStartedAt(pid).Equal(birth) {
				return pid
			}
		} else if len(args) != 0 {
			if initial != nil && !slices.Equal(args, initial) {
				break
			}
			initial = args
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0
}

// A newly created SSH process may still be negotiating its connection.
func (v *popupVisit) waitClient(pid int) error {
	if v.peer == nil {
		return waitManagedClient(v.owner, pid)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		now, err := v.peer()
		if err != nil {
			return err
		}
		selected, known := now[v.source]
		if p := viewerProcess(pid); !p.foreground || p.tty == 0 || !slices.Equal(processArgvFn(pid), v.argv) {
			return errViewerChanged
		}
		if selected {
			v.seen[pid] = v.source
			return nil
		}
		if known || time.Now().After(deadline) {
			return errViewerChanged
		}
		time.Sleep(50 * time.Millisecond)
	}
}
