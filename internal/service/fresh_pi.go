package service

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

// FreshPiRun reports whether the current Pi extension attests that its
// original managed Session has not yet saved a journal. A missing index row,
// a resume, and a lost, inaccessible or already-created file are not proof.
func FreshPiRun(row session.Session) bool {
	run := row.ManagedRun
	if !row.Managed || row.Host != "" || row.ObservedOnly || row.NonAgent || row.Format != "pi" ||
		row.File != "" || row.Database != "" || !row.Last.IsZero() || run == nil || run.Format != "pi" ||
		run.ID != row.ID || run.LaunchID != row.ID || run.RunID == "" || run.RunID != row.ManagedRunID {
		return false
	}
	launch, active := live.PiRoute(run.PID)
	if launch != row.ID || active != row.ID {
		return false
	}
	marker := axdir.StatePath("pi-tui", strconv.Itoa(run.PID)+".fresh")
	data, err := os.ReadFile(marker)
	if err != nil {
		return false
	}
	path, ok := strings.CutPrefix(string(data), row.ID+"\t"+run.RunID+"\t")
	if !ok || !filepath.IsAbs(path) {
		return false
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		return false
	}
	info, managed, err := managedOwner(row.ID, row)
	return err == nil && managed && info.PID == run.PID && info.LaunchID == row.ID
}
