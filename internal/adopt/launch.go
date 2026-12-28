package adopt

import (
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

// RecordLaunchHandle distinguishes a temporary AX handle (e.g. Codex chooses
// its own ID) from a real Session ID. The mux tag alone cannot make that
// distinction, especially when a different reader shares the same mux server.
func RecordLaunchHandle(id string, h config.Harness) error {
	_, err := TrackLaunch(id, h, "")
	return err
}

// TrackLaunch records the invocation as well as the harness for a managed
// handle. A reused pane tag must never downgrade it to a legacy launch.
func TrackLaunch(id string, h config.Harness, key string) (cancel func(), err error) {
	if h.Format == "omp" || h.Format == "pi" || strings.Contains(h.Launch+strings.Join(h.LaunchArgv, " "), "{newid}") {
		return nil, nil
	}
	if err := uuid.Validate(id); err != nil {
		return nil, err
	}
	data := h.Name
	if key != "" {
		data += "\n" + key
	}
	if err := axdir.WriteFileExclusive(axdir.StatePath("launch-handles", id), []byte(data), 0600); err != nil || key == "" {
		return nil, err
	}
	return broker.ExpectLaunch(id, key)
}

func LaunchHandle(id string) (name, key string) {
	if uuid.Validate(id) != nil {
		return "", ""
	}
	data, err := os.ReadFile(axdir.StatePath("launch-handles", id))
	if err != nil {
		return "", ""
	}
	name, key, _ = strings.Cut(string(data), "\n")
	return name, key
}

// LaunchHarness is for legacy pane-tag matching only.
func LaunchHarness(id string) string {
	name, key := LaunchHandle(id)
	if key != "" {
		return ""
	}
	return name
}

// ManagedLaunchID is a read-only workspace hint. The original ID and
// invocation key alone outlive conversation switches and mux replays.
func ManagedLaunchID(s session.Session) string {
	run := s.ManagedRun
	if s.Host != "" || !s.Managed || s.ObservedOnly || s.Subagent || run == nil || !run.InitialLaunch ||
		run.ID != s.ID || run.RunID == "" || run.RunID != s.ManagedRunID || run.Harness != s.Harness ||
		run.LaunchKey == "" {
		return ""
	}
	if name, key := LaunchHandle(run.LaunchID); name != s.Harness || key != run.LaunchKey {
		return ""
	}
	return run.LaunchID
}

// LaunchedSession resolves a synthetic handle from its supervisor or from
// the tagged pane itself. A shared Target or reused locator isn't a match.
func LaunchedSession(inv *mux.Inventory, sessions []session.Session, id, harness string) (session.Session, bool) {
	var found session.Session
	if harness == "" {
		return found, false
	}
	if _, key := LaunchHandle(id); key != "" {
		inv = nil
	}
	for _, s := range sessions {
		if s.Host != "" || s.LivePane != "" || s.Subagent || s.Harness != harness || s.ID == id || s.Format == "omp" || s.Format == "pi" {
			continue
		}
		if s.Managed || s.ManagedRun != nil {
			if ManagedLaunchID(s) != id {
				continue
			}
		} else {
			if inv == nil {
				continue
			}
			p, ok := inv.LiveSessions[s.ID]
			if !ok || p.Managed || p.Dead || p.Shell() || p.Tag != id || p.SessionID != s.ID || p.Target() == "" {
				continue
			}
		}
		if found.ID != "" || s.AmbiguousHistory {
			return session.Session{}, false
		}
		found = s
	}
	return found, found.ID != ""
}
