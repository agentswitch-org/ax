package harness

import (
	"errors"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/session"
)

type opencodeAdapter struct{}

func (opencodeAdapter) Name() string   { return "opencode" }
func (opencodeAdapter) Format() string { return "opencode" }
func (opencodeAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch,
		adapter.CapResume, adapter.CapPermissionMode,
		adapter.CapExport, adapter.CapImport,
	}
}

func (opencodeAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "opencode")
}

func (opencodeAdapter) ResumeSupported(session.Session) error { return nil }

func (opencodeAdapter) CheckAttachBusy(_ config.Harness, s session.Session) error {
	if s.Isolated && live.OpenCodeSessions()[s.ID] {
		return errors.New("OpenCode has this Session open but no Target was verified; refusing to launch a duplicate")
	}
	return nil
}

func (opencodeAdapter) StripPermissionPrefix([]string) int { return 0 }

func (opencodeAdapter) StripPermissionArg(args []string, i int) (int, bool) {
	if _, next, ok := matchFlagValue(args, i, "--session", "-s"); ok {
		return next, true
	}
	switch args[i] {
	case "--continue", "-c", "--standalone", "--auto", "--auto=true", "--auto=false":
		return i + 1, true
	}
	return i, false
}

func (opencodeAdapter) PreserveExtraArg([]string, int) (int, bool) { return 0, false }
