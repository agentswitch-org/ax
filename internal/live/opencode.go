package live

import (
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/shell"
)

var openCodeID = regexp.MustCompile(`^ses_[A-Za-z0-9_-]{1,128}$`)

// OpenCodeRoute consults the foreground TUI, never the shared server. An
// observed home screen, expired heartbeat or invalid route must suppress the
// launch tag, not silently redirect a send to the previously selected tab.
func OpenCodeRoute(pid int) (id string, observed bool) {
	if pid <= 0 {
		return "", false
	}
	f, err := os.Open(axdir.StatePath("opencode-tui", strconv.Itoa(pid)))
	if err != nil {
		return "", !os.IsNotExist(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 132 {
		return "", true
	}
	if age := time.Since(st.ModTime()); age < 0 || age > 6*time.Second {
		return "", true
	}
	if start := ProcessStartedAt(pid); start.IsZero() || st.ModTime().Before(start.Add(-2*time.Second)) {
		return "", true
	}
	data, err := io.ReadAll(io.LimitReader(f, 133))
	if err != nil || !openCodeID.Match(data) {
		return "", true
	}
	return string(data), true
}

func OpenCodeRoutesObserved() (sessions map[string]bool, observed bool) {
	entries, err := os.ReadDir(axdir.StatePath("opencode-tui"))
	if err != nil {
		return nil, false
	}
	active := map[string]bool{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		path := axdir.StatePath("opencode-tui", entry.Name())
		st, err := os.Stat(path)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		start := ProcessStartedAt(pid)
		if start.IsZero() || st.ModTime().Before(start.Add(-2*time.Second)) {
			continue
		}
		observed = true
		if id, _ := OpenCodeRoute(pid); id != "" {
			active[id] = true
		}
	}
	return active, observed
}

// OpenCodeSessions is presence only. Never use a PID from a route file to
// signal a process or target input; those require an independent owner check.
func OpenCodeSessions() map[string]bool {
	active := map[string]bool{}
	entries, _ := os.ReadDir(axdir.StatePath("opencode-tui"))
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			if id, _ := OpenCodeRoute(pid); id != "" {
				active[id] = true
			}
		}
	}
	return active
}

func staleOpenCodeLaunch(id string, e Entry) bool {
	if !strings.HasPrefix(id, "ses_") || !strings.Contains(e.Cmd, "opencode") {
		return false
	}
	cmds, err := shell.Commands(strings.TrimPrefix(e.Cmd, "& "))
	if err != nil || len(cmds) == 0 || len(cmds[0]) == 0 || !strings.EqualFold(strings.TrimSuffix(filepath.Base(cmds[0][0]), ".exe"), "opencode") {
		return false
	}
	if !Running(e) {
		return true
	}
	active, observed := OpenCodeRoute(e.PID)
	return observed && active != id
}
