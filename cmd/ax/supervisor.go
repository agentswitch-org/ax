package main

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
)

func printSupervisorUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  ax supervisor status [ID] [--json]
  ax supervisor upgrade <ID> --run-id <RUN_ID> [--dry-run] [--confirm TOKEN] [--json]

Inspect and safely upgrade local AX-managed supervisors on macOS and Linux.

Subcommands:
  status      Strictly read-only inspection of running local supervisors, build
              version evidence (including legacy unknowns without guessing),
              eligibility, pending preview checks, blockers, and recovery
              guidance. Never writes probe files or stops processes.
  upgrade     Run full live preflight for one local Session pinned by --run-id.
              Previews preserved modes and emits a confirmation token bound to
              the exact run, input sequence, and saved source without stopping
              anything. Passing --confirm TOKEN performs a SIGTERM-only guarded
              stop (no SIGKILL escalation) and cold-resumes the same Session
              onto the installed ax supervisor.

Limits:
  - Local AX-managed supervisors only (no remote hosts or unmanaged panes).
  - Never auto-kills or SIGKILLs any harness; refuses active, waiting, draft,
    unverifiable, non-resumable, ambiguous, self-hosted, stale-run, ahead, or
    unsupported legacy supervisors.
  - Verified legacy OMP supervisors with guarded stop_omp_ready support can be
    upgraded only after every identity, readiness, lease, editor/queue, and
    argv check passes and the user explicitly confirms (version remains unknown).
  - Existing viewers disconnect during upgrade and must reattach with ax attach ID.
`)
}

func runSupervisorCommand(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		printSupervisorUsage(stdout)
		return 0
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		return runSupervisorStatus(cfg, rest, stdout, stderr)
	case "upgrade":
		return runSupervisorUpgrade(cfg, rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "ax supervisor: unknown subcommand %q\n", sub)
		printSupervisorUsage(stderr)
		return 2
	}
}

func runSupervisorStatus(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var (
		targetID string
		jsonOut  bool
	)
	code, done := parseCLI(cliSpec{
		name:           "ax supervisor status",
		requiredValues: true,
		values: []valueFlag{
			checkFlag("--host", func(string) error {
				return fmt.Errorf("supervisor status supports local AX-managed supervisors only (run on the owning host)")
			}),
		},
		bools:     map[string]func(){"--json": setBool(&jsonOut)},
		help:      printSupervisorUsage,
		helpWord:  true,
		singlePos: &targetID,
	}, args, stdout, stderr)
	if done {
		return code
	}

	ctx, cancel := cliContext(20 * time.Second)
	defer cancel()
	report, err := app.InspectSupervisors(ctx, cfg, targetID)
	if err != nil {
		fmt.Fprintf(stderr, "ax supervisor status: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	if jsonOut {
		if err := encodeJSON(stdout, report); err != nil {
			fmt.Fprintf(stderr, "ax supervisor status: encode output: %v\n", err)
			return 1
		}
		return 0
	}
	writeSupervisorStatusText(stdout, report)
	return 0
}

func runSupervisorUpgrade(cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var (
		opts       app.SupervisorUpgradeOptions
		jsonOut    bool
		confirmSet bool
	)
	code, done := parseCLI(cliSpec{
		name:           "ax supervisor upgrade",
		requiredValues: true,
		values: []valueFlag{
			strFlag("--run-id", &opts.RunID),
			checkFlag("--confirm", func(v string) error {
				confirmSet = true
				opts.Confirm = strings.TrimSpace(v)
				if opts.Confirm == "" {
					return fmt.Errorf("--confirm requires a non-empty confirmation token from preview")
				}
				return nil
			}),
			checkFlag("--host", func(string) error {
				return fmt.Errorf("supervisor upgrade supports local AX-managed supervisors only (run on the owning host)")
			}),
		},
		bools: map[string]func(){
			"--dry-run": setBool(&opts.DryRun),
			"--json":    setBool(&jsonOut),
		},
		help:      printSupervisorUsage,
		helpWord:  true,
		singlePos: &opts.SessionID,
	}, args, stdout, stderr)
	if done {
		return code
	}
	if opts.SessionID == "" || opts.RunID == "" {
		fmt.Fprintln(stderr, "usage: ax supervisor upgrade <ID> --run-id <RUN_ID> [--dry-run] [--confirm TOKEN] [--json]")
		return 2
	}
	if opts.DryRun && confirmSet {
		fmt.Fprintln(stderr, "ax supervisor upgrade: --dry-run cannot be combined with --confirm")
		return 2
	}

	ctx, cancel := cliContext(30 * time.Second)
	defer cancel()
	res, err := app.UpgradeSupervisor(ctx, cfg, opts)
	if jsonOut {
		if encErr := encodeJSON(stdout, res); encErr != nil {
			fmt.Fprintf(stderr, "ax supervisor upgrade: encode output: %v\n", encErr)
			return 1
		}
		if err != nil {
			return exitCodeForServiceErr(err)
		}
		return 0
	}
	if err != nil {
		writeSupervisorUpgradeError(stderr, res, err)
		return exitCodeForServiceErr(err)
	}
	writeSupervisorUpgradeText(stdout, res)
	return 0
}

func formatSupervisorMetaCLI(m *broker.SupervisorMeta) string {
	if m == nil || m.Protocol < 1 || strings.TrimSpace(m.Version) == "" {
		return "unknown (legacy supervisor)"
	}
	var parts []string
	if m.Commit != "" {
		parts = append(parts, m.Commit)
	}
	if m.Distribution != "" {
		parts = append(parts, m.Distribution)
	}
	if m.Protocol > 0 {
		parts = append(parts, fmt.Sprintf("protocol %d", m.Protocol))
	}
	if len(m.BinarySHA256) >= 12 {
		parts = append(parts, "sha256:"+m.BinarySHA256[:12])
	}
	if len(parts) == 0 {
		return m.Version
	}
	return fmt.Sprintf("%s (%s)", m.Version, strings.Join(parts, ", "))
}

func writeSupervisorStatusText(w io.Writer, report app.SupervisorStatusReport) {
	fmt.Fprintf(w, "Installed ax supervisor: %s\n", formatSupervisorMetaCLI(&report.Installed))
	if !report.Supported {
		fmt.Fprintf(w, "%s\n", report.Message)
		return
	}
	if len(report.Supervisors) == 0 {
		fmt.Fprintln(w, "No local managed supervisors running.")
		return
	}
	for _, s := range report.Supervisors {
		label := s.SessionID
		if label == "" {
			label = "(unidentified)"
		}
		fmt.Fprintf(w, "\nSession: %s (%s)\n", label, s.Harness)
		fmt.Fprintf(w, "  Run ID:      %s (supervisor PID %d, child PID %d, viewers %d)\n", s.RunID, s.SupervisorPID, s.ChildPID, s.Viewers)
		fmt.Fprintf(w, "  Supervisor:  %s [evidence: %s]\n", formatSupervisorMetaCLI(s.Supervisor), s.Evidence)
		fmt.Fprintf(w, "  Status:      %s (%s) [%s]\n", s.VersionStatus, s.VersionDetail, s.Eligibility)
		if s.Dir != "" {
			fmt.Fprintf(w, "  Dir:         %s\n", s.Dir)
		}
		if len(s.PreservedModes) > 0 {
			fmt.Fprintf(w, "  Preserved:   %s\n", strings.Join(s.PreservedModes, "; "))
		}
		if len(s.PendingChecks) > 0 {
			fmt.Fprintf(w, "  Preview:     required (%s)\n", strings.Join(s.PendingChecks, "; "))
		}
		if len(s.Blockers) > 0 && s.Eligibility == "blocked" {
			fmt.Fprintf(w, "  Blockers:    %s\n", strings.Join(s.Blockers, "; "))
		}
		if s.Recovery != "" {
			fmt.Fprintf(w, "  Recovery:    %s\n", s.Recovery)
		}
		if s.Eligibility == "preview_required" {
			fmt.Fprintf(w, "  Next:        ax supervisor upgrade %s --run-id %s\n", s.SessionID, s.RunID)
		}
	}
}

func writeSupervisorUpgradeText(w io.Writer, res app.SupervisorUpgradeResult) {
	switch res.Status {
	case "preview":
		fmt.Fprintln(w, "Preflight OK (preview only; nothing stopped):")
		fmt.Fprintf(w, "  Session:    %s (%s)\n", res.SessionID, res.Harness)
		fmt.Fprintf(w, "  Run ID:     %s (supervisor PID %d, child PID %d, input_seq %d)\n", res.OldRunID, res.OldSupervisorPID, res.OldChildPID, res.InputSeq)
		fmt.Fprintf(w, "  Upgrade:    %s -> %s\n", formatSupervisorMetaCLI(res.From), formatSupervisorMetaCLI(&res.To))
		if res.LegacyOMPGuarded {
			fmt.Fprintln(w, "  Stop mode:  legacy guarded stop_omp_ready (version unknown; verify you want to replace with installed ax)")
		}
		if res.Dir != "" {
			fmt.Fprintf(w, "  Dir:        %s\n", res.Dir)
		}
		if len(res.PreservedModes) > 0 {
			fmt.Fprintf(w, "  Preserved:  %s\n", strings.Join(res.PreservedModes, "; "))
		}
		fmt.Fprintf(w, "  Viewers:    %d attached (existing viewers will disconnect; reattach with 'ax attach %s')\n", res.PreviousViewers, res.SessionID)
		fmt.Fprintf(w, "  Confirm:    %s\n", res.ConfirmToken)
		fmt.Fprintf(w, "Re-run with: ax supervisor upgrade %s --run-id %s --confirm %s\n", res.SessionID, res.OldRunID, res.ConfirmToken)
	case "upgraded":
		fmt.Fprintln(w, "Upgraded local supervisor:")
		fmt.Fprintf(w, "  Session:        %s (%s)\n", res.SessionID, res.Harness)
		fmt.Fprintf(w, "  Run ID:         %s -> %s\n", res.OldRunID, res.NewRunID)
		fmt.Fprintf(w, "  Supervisor PID: %d -> %d\n", res.OldSupervisorPID, res.NewSupervisorPID)
		fmt.Fprintf(w, "  Child PID:      %d -> %d\n", res.OldChildPID, res.NewChildPID)
		fmt.Fprintf(w, "  Build:          %s -> %s\n", formatSupervisorMetaCLI(res.From), formatSupervisorMetaCLI(&res.To))
		if len(res.PreservedModes) > 0 {
			fmt.Fprintf(w, "  Preserved:      %s\n", strings.Join(res.PreservedModes, "; "))
		}
		if res.PreviousViewers > 0 {
			fmt.Fprintf(w, "Previous viewers (%d) disconnected; reattach with 'ax attach %s'.\n", res.PreviousViewers, res.SessionID)
		} else {
			fmt.Fprintf(w, "Attach with 'ax attach %s'.\n", res.SessionID)
		}
	}
}

func writeSupervisorUpgradeError(w io.Writer, res app.SupervisorUpgradeResult, err error) {
	reason := res.Reason
	if reason == "" && err != nil {
		reason = err.Error()
	}
	fmt.Fprintf(w, "ax supervisor upgrade (%s): %s\n", res.Status, reason)
	if len(res.Blockers) > 1 {
		for _, b := range res.Blockers {
			fmt.Fprintf(w, "  - %s\n", b)
		}
	}
	if res.StoppedOld || res.StartedNew || res.StopUncertain {
		fmt.Fprintf(w, "  State: stopped_old=%t stop_uncertain=%t started_new=%t", res.StoppedOld, res.StopUncertain, res.StartedNew)
		if res.NewRunID != "" {
			fmt.Fprintf(w, " new_run_id=%s", res.NewRunID)
		}
		fmt.Fprintln(w)
	}
	if res.Recovery != "" {
		fmt.Fprintf(w, "  Recovery: %s\n", res.Recovery)
	}
}
