package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/adapter"
	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
)

type ompAdapter struct{}

func (ompAdapter) Name() string   { return "omp" }
func (ompAdapter) Format() string { return "omp" }
func (ompAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{
		adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch, adapter.CapResume,
		adapter.CapIdentifyPanes, adapter.CapExport, adapter.CapImport,
	}
}
func (ompAdapter) MatchBinary(argv0 string) bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(argv0), ".exe"), "omp")
}
func (ompAdapter) NeedsOpenFDs(mux.Pane) bool { return false }
func (ompAdapter) IdentifyPanes(panes []mux.Pane, harnesses []config.Harness, _ map[int]live.ProcOpenFiles) {
	var owners map[string]live.Entry
	loaded := false
	for i := range panes {
		p := &panes[i]
		if !mux.IsOMPPane(*p) {
			continue
		}
		p.SessionID, p.SessionVerified = "", false
		// Agent and PID must come from a foreground observation, not pane_start_command.
		if p.Agent != "omp" || p.Dead || p.Shell() || p.PID <= 0 || !p.Location.IsTarget() || strings.Contains(p.Tag, "/") {
			continue
		}
		if !loaded {
			owners = live.OMPOwners()
			loaded = true
		}
		for id, owner := range owners {
			if owner.PID == p.PID {
				p.SessionID, p.SessionVerified = id, true
				break
			}
		}
	}
}

func (ompAdapter) ResumeSupported(s session.Session) error {
	if s.OMPMoved {
		return fmt.Errorf("omp Session %s moved away; resuming this copy would fork it", s.ID)
	}
	if s.Subagent || s.File == "" || s.ID == "" {
		return fmt.Errorf("omp requires a saved main Session to resume")
	}
	return nil
}

// A lease is a duplicate-open veto only. It does not identify a Target.
func (ompAdapter) CheckAttachBusy(h config.Harness, s session.Session) error {
	if id, _ := session.OMPHeader(s.File); id == "" || id != s.ID {
		return fmt.Errorf("omp transcript no longer identifies Session %q", s.ID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "omp", "session", "lease", "--json", "--", s.ID)
	cmd.Dir = s.Dir
	plan := CommandPlan{}
	applyTranscriptEnv(&plan, h, s.File)
	cmd.Env = shell.MergeEnv(os.Environ(), plan.Env, plan.UnsetEnv...)
	data, err := cmd.Output()
	var leases struct{ Held, Unknown []string }
	if err != nil || json.Unmarshal(data, &leases) != nil || leases.Held == nil || leases.Unknown == nil || len(leases.Unknown) != 0 {
		return fmt.Errorf("cannot verify omp Session %s ownership with `omp session lease`", s.ID)
	}
	if len(leases.Held) != 0 {
		return fmt.Errorf("omp already holds Session %s; refusing to open a duplicate", s.ID)
	}
	return nil
}

func StockOMPLaunch(h config.Harness) bool {
	return h.Name == "omp" && h.Format == "omp" && slices.Equal(h.LaunchArgv, []string{"omp", "--session-id", "{newid}"})
}

// Explicit -e paths work under --no-extensions, but --no-tools disables
// extensions entirely. Headless invocations never authorize terminal input.
func OMPInteractive(args []string) bool {
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--":
			return true
		case "--no-tools", "--mode", "--print", "-p", "--export", "--help", "-h", "--version":
			return false
		}
	}
	return true
}

// WrapRoutedLaunch keeps the allocated ID but registers the process inside
// the Target rather than the picker or service that placed it.
func WrapRoutedLaunch(plan *CommandPlan) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	path, err := filepath.Abs(config.Path())
	if err != nil {
		return err
	}
	if plan.Argv[0] == "omp" {
		// A persistent mux may have a different profile from the caller.
		for _, key := range []string{"OMP_PROFILE", "PI_PROFILE", "PI_CODING_AGENT_DIR"} {
			if value, ok := os.LookupEnv(key); ok {
				plan.Env = append(plan.Env, key+"="+value)
			} else {
				plan.UnsetEnv = append(plan.UnsetEnv, key)
			}
		}
	}
	plan.Env = append(plan.Env, "AX_CONFIG="+path, "XDG_STATE_HOME="+filepath.Dir(axdir.StatePath()))
	plan.Argv = append([]string{exe, "__ax_" + plan.Argv[0] + "_launch"}, plan.Argv[2:]...)
	return nil
}

func validateOMPArgs(args []string) error {
	for _, arg := range args {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--" {
			break
		}
		switch flag {
		case "--session-id", "--resume", "-r", "--restore", "--continue", "-c", "--fork", "--no-session", "--from-claude", "--from-codex", "--from-agy":
			return fmt.Errorf("%s overrides the omp Session selected by ax; use ax attach for a saved Session", flag)
		}
	}
	return nil
}
