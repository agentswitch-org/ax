package backup

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// The index identifies the store owner, not the conversation a client is
// currently editing. Share discovery for planning, never for publication.
type overwriteGuard struct {
	cfg     *config.Config
	indexed []session.Session
	probed  bool
	located map[string]string
	err     error
}

// Platforms without a write-denying pin need their own publication protocol.
type journalPin struct {
	*os.File
	publish func(*os.Root, fileChange, *os.File, os.FileInfo, SessionRecord, *ImportResult) error
}

// The caller must close the returned journal, if any. Keep the publication
// pin through replacement; a planning probe must not lock out a later writer.
func (g *overwriteGuard) check(h config.Harness, s *session.Session, publish bool) (*journalPin, error) {
	if s.Managed {
		return nil, fmt.Errorf("cannot overwrite active Session %s", s.ID)
	}
	if publish {
		if _, managed := broker.Lookup(s.ID); managed {
			return nil, fmt.Errorf("cannot overwrite active Session %s", s.ID)
		}
	}
	if publish || !g.probed {
		m := mux.ProbeForInventory(mux.NewForConfig(*g.cfg), *g.cfg)
		_, g.located, _, g.err = adopt.Discover(m, g.indexed, g.cfg.HarnessNames())
		g.probed = true
	}
	if s.LivePane != "" || g.located[s.ID] != "" || live.LaunchPendingOrRunning(s.ID) || live.PermissionRestartPending(s.ID) || nativeOpen(h, s) {
		return nil, fmt.Errorf("cannot overwrite active Session %s", s.ID)
	}
	if g.err != nil {
		return nil, fmt.Errorf("cannot verify live ownership of Session %s: %w", s.ID, g.err)
	}
	if h.Format == "omp" {
		return guardOMPJournal(h, s)
	}
	return nil, nil
}

func nativeOpen(h config.Harness, s *session.Session) bool {
	switch h.Format {
	case "pi":
		return live.PiSessionOpen(s.ID)
	case "claude":
		return live.ClaudeSessionOpen(h, s.ID)
	case "opencode":
		return live.OpenCodeSessions()[s.ID]
	case "omp":
		_, reported := live.OMPOwners()[s.ID] // duplicates also veto writes
		return reported
	}
	return harness.CheckAttachBusy(h, *s) != nil
}

var errJournalBusy = errors.New("journal open for writing")

// A route or native lease can veto an overwrite, never authorize it. A
// bundled OMP may have neither. Unlike display attribution, any writable
// descriptor on this inode matters, even during a switch between journals.
func guardOMPJournal(h config.Harness, s *session.Session) (*journalPin, error) {
	before, err := os.Lstat(s.File)
	if err != nil || !before.Mode().IsRegular() {
		return nil, fmt.Errorf("cannot verify OMP journal for Session %s", s.ID)
	}
	if _, err := exec.LookPath("omp"); errors.Is(err, exec.ErrNotFound) {
		// Offline restore still requires the indexed Session's own header.
		if id, _ := session.OMPHeader(s.File); id != s.ID {
			return nil, fmt.Errorf("OMP journal no longer identifies Session %s", s.ID)
		}
	} else if err := harness.CheckAttachBusy(h, *s); err != nil {
		return nil, err
	}

	f, err := pinJournal(s.File)
	if errors.Is(err, errJournalBusy) {
		return nil, fmt.Errorf("cannot overwrite active Session %s: %w", s.ID, err)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot verify OMP journal writer for Session %s; use --on-conflict fork: %w", s.ID, err)
	}
	pinned, err := f.Stat()
	now, statErr := os.Lstat(s.File)
	if err != nil || statErr != nil || !os.SameFile(before, pinned) || !sameJournal(before, now) {
		f.Close()
		return nil, fmt.Errorf("OMP journal changed while checking Session %s", s.ID)
	}
	return f, nil
}

func sameJournal(before, now os.FileInfo) bool {
	return os.SameFile(before, now) && before.Size() == now.Size() && before.ModTime().Equal(now.ModTime())
}
