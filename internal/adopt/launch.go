package adopt

import (
	"os"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
)

// RecordLaunchHandle distinguishes a temporary AX handle (e.g. Codex chooses
// its own ID) from a real Session ID. The mux tag alone cannot make that
// distinction, especially when a different reader shares the same mux server.
func RecordLaunchHandle(id string, h config.Harness) error {
	if h.Format == "omp" || h.Format == "pi" || strings.Contains(h.Launch+strings.Join(h.LaunchArgv, " "), "{newid}") {
		return nil
	}
	if err := uuid.Validate(id); err != nil {
		return err
	}
	return axdir.WriteFileExclusive(axdir.StatePath("launch-handles", id), []byte(h.Name), 0600)
}

func LaunchHarness(id string) string {
	if uuid.Validate(id) != nil {
		return ""
	}
	data, err := os.ReadFile(axdir.StatePath("launch-handles", id))
	if err != nil {
		return ""
	}
	return string(data)
}

// LaunchedSession only resolves handles to an indexed Session identified in
// the tagged pane itself. A shared Target or reused locator isn't a match.
func LaunchedSession(inv *mux.Inventory, sessions []session.Session, id, harness string) (session.Session, bool) {
	var found session.Session
	if inv == nil || harness == "" {
		return found, false
	}
	for _, s := range sessions {
		if s.Host != "" || s.LivePane != "" || s.Subagent || s.Harness != harness || s.ID == id || s.Format == "omp" || s.Format == "pi" {
			continue
		}
		p, ok := inv.LiveSessions[s.ID]
		if !ok || p.Dead || p.Shell() || p.Tag != id || p.SessionID != s.ID || p.Target() == "" {
			continue
		}
		if found.ID != "" {
			return session.Session{}, false
		}
		found = s
	}
	return found, found.ID != ""
}
