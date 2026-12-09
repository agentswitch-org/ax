package adopt

import (
	"path/filepath"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

const slack = 10 * time.Second

func Match(panes []mux.Pane, sessions []session.Session, located map[string]string, harnesses map[string]bool, procStart func(pid int) time.Time) map[string]mux.Pane {
	resolvedKey := map[string]bool{}
	resolvedLoc := map[string]bool{}
	for k, loc := range located {
		resolvedKey[k] = true
		resolvedLoc[loc] = true
	}

	byDir := map[string][]session.Session{}
	for _, s := range slices.Backward(sessions) {
		key := session.Key(s)
		if s.Host != "" || resolvedKey[key] {
			continue
		}
		resolvedKey[key] = true
		if s.Dir == "" || s.Created.IsZero() {
			continue
		}
		byDir[s.Dir] = append(byDir[s.Dir], s)
	}

	claims := map[string]int{}
	pane := map[string]mux.Pane{}
	for _, p := range panes {
		if p.Tag != "" || p.Cwd == "" || resolvedLoc[p.Locator] || !runsHarness(p, harnesses) {
			continue
		}
		t0 := procStart(p.PID)
		if t0.IsZero() {
			continue
		}
		var only session.Session
		n := 0
		for _, s := range byDir[p.Cwd] {
			if s.Created.After(t0.Add(-slack)) {
				only = s
				n++
			}
		}
		if n != 1 {
			continue
		}
		k := session.Key(only)
		claims[k]++
		pane[k] = p
	}

	out := map[string]mux.Pane{}
	for k, n := range claims {
		if n == 1 {
			out[k] = pane[k]
		}
	}
	return out
}

func Locators(mx mux.Multiplexer, sessions []session.Session, harnesses map[string]bool) map[string]string {
	if mx == nil || !mx.Active() {
		return nil
	}
	panes := mx.Panes()
	loc := mux.Live(panes)
	for k, p := range Match(panes, sessions, loc, harnesses, live.ProcessStartedAt) {
		loc[k] = p.Locator
	}
	return loc
}

func runsHarness(p mux.Pane, harnesses map[string]bool) bool {
	if harnesses[p.Cmd] {
		return true
	}
	commands, _ := shell.Commands(p.Start)
	for _, argv := range commands {
		if harnesses[filepath.Base(argv[0])] {
			return true
		}
	}
	return false
}
