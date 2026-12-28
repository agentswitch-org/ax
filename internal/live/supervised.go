package live

import (
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
)

// SupervisedIdentity is only for the known child of a PTY supervisor. The
// second result indicates observed evidence: an empty ID with evidence is
// a veto, not permission to reuse the launch ID. Nothing here promotes a
// foreground viewer, shared daemon or process discovered by name to owner.
func SupervisedIdentity(h config.Harness, launch, dir string, pid int, screen func() string) (string, bool) {
	switch h.Format {
	case "omp", "pi":
		r, observed := readRoute(h.Format, pid)
		if !r.fresh || r.launch != launch || r.active == "" || r.owner.Cmd != h.Format {
			return "", observed
		}
		if h.Format == "omp" && OMPOwners()[r.active].PID != pid || h.Format == "pi" && piSessionOpenExcept(r.active, pid) {
			return "", true
		}
		if other := launchRecord(r.active); other.PID != pid && Running(other) {
			return "", true
		}
		return r.active, true
	case "opencode":
		return openCodeRoute(pid, !strings.HasPrefix(launch, "ses_"))
	case "claude":
		return claudeRegistration(h, pid, ProcessStartedAt(pid))
	case "grok":
		owners, complete := readGrokOwners([]config.Harness{h})
		if !complete {
			return "", true
		}
		id := owners.SessionFor(pid, ProcessStartedAt(pid).UnixMicro())
		if id == "" {
			for _, o := range owners {
				if o.PID == pid {
					return "", true
				}
			}
			return "", false
		}
		if owners.runningOther(id, pid) {
			return "", true
		}
		return id, true
	case "antigravity":
		files, ok := agyPresenceFiles(pid)
		if !ok {
			return "", true
		}
		for _, path := range files {
			if filepath.Base(filepath.Dir(path)) == "presence" {
				return antigravityOwner([]config.Harness{h}, files), true
			}
		}
		return "", false
	case "codex":
		return supervisedCodex(h, pid, dir, screen)
	}
	return "", false
}
