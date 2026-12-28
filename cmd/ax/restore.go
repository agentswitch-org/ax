package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

func runRestoreCommand(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	return runRestoreCommandWithService(nil, cfg, m, args, stdout, stderr)
}

func runRestoreCommandWithService(svc *service.Service, cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		dryRun, jsonOut, snapshotOnly, dismissOnly       bool
		noYolo, noCreate, noInfer, noRemote, incSubagent bool
		scope, sessionName, targetFilter                 string
		staggerMS                                        int
		staggerSet                                       bool
		sessionIDList                                    []string
	)
	if code, done := parseCLI(cliSpec{
		name: "ax restore",
		values: []valueFlag{
			strFlag("--session", &sessionName),
			strFlag("--target", &targetFilter),
			checkFlag("--stagger", func(raw string) error {
				ms, err := strconv.Atoi(raw)
				if err != nil {
					return fmt.Errorf("invalid --stagger %q: %v", raw, err)
				}
				staggerMS, staggerSet = ms, true
				return nil
			}),
		},
		bools: map[string]func(){
			"-n":                  setBool(&dryRun),
			"--dry-run":           setBool(&dryRun),
			"-y":                  func() {}, // Non-interactive full restore is the default; accept -y/--yes for scripts.
			"--yes":               func() {},
			"--json":              setBool(&jsonOut),
			"--snapshot":          setBool(&snapshotOnly),
			"--save":              setBool(&snapshotOnly),
			"--dismiss":           setBool(&dismissOnly),
			"--clear":             setBool(&dismissOnly),
			"--all":               func() { scope = "all" },
			"--here":              func() { scope = "here" },
			"--no-yolo":           setBool(&noYolo),
			"--no-create-missing": setBool(&noCreate),
			"--no-infer":          setBool(&noInfer),
			"--no-remote":         setBool(&noRemote),
			"--subagents":         setBool(&incSubagent),
			"--include-subagents": setBool(&incSubagent),
		},
		help:     printRestoreUsage,
		helpWord: true,
		pos:      &sessionIDList,
	}, args, stdout, stderr); done {
		return code
	}
	if snapshotOnly && dismissOnly {
		fmt.Fprintln(stderr, "ax restore: cannot combine --snapshot and --dismiss")
		return 2
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "ax restore: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	emitJSON := func(what string, v any) int {
		if err := json.NewEncoder(stdout).Encode(v); err != nil {
			fmt.Fprintf(stderr, "ax restore: encode %s: %v\n", what, err)
			return 1
		}
		return 0
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if svc == nil {
		svc = newLaunchService(cfg, m, !snapshotOnly && !dismissOnly && !noCreate)
	}

	if snapshotOnly {
		res, err := svc.SnapshotOccupancy(ctx)
		if err != nil {
			return fail(err)
		}
		if jsonOut {
			return emitJSON("snapshot", res)
		}
		fmt.Fprintf(stdout, "ax restore: snapshotted %d live session pane(s) across %d location(s)\n", res.Panes, res.Targets)
		return 0
	}
	if dismissOnly {
		if err := svc.DismissRestore(ctx); err != nil {
			return fail(err)
		}
		if jsonOut {
			_ = json.NewEncoder(stdout).Encode(map[string]any{"dismissed": true})
			return 0
		}
		fmt.Fprintln(stdout, "ax restore: cleared pending restore bindings from prior server instances")
		return 0
	}

	opts := service.RestoreOptions{
		Scope:            scope,
		SessionName:      sessionName,
		Target:           targetFilter,
		IncludeInfer:     service.BoolPtr(!noInfer),
		CreateMissing:    service.BoolPtr(!noCreate),
		PreserveYolo:     service.BoolPtr(!noYolo),
		IncludeRemote:    service.BoolPtr(!noRemote),
		IncludeSubagents: service.BoolPtr(incSubagent),
		SessionIDs:       sessionIDList,
	}
	if staggerSet {
		opts.StaggerMS = staggerMS
		if staggerMS == 0 {
			opts.StaggerMS = -1
		}
	}

	if dryRun {
		plan, err := svc.PlanRestore(ctx, opts)
		if err != nil {
			return fail(err)
		}
		if jsonOut {
			return emitJSON("plan", plan)
		}
		renderRestorePlanText(stdout, plan)
		return 0
	}

	res, err := svc.Restore(caller.CLI(ctx), opts)
	if err != nil {
		return fail(err)
	}
	if jsonOut {
		if c := emitJSON("result", res); c != 0 {
			return c
		}
	} else if len(res.Plan.Restorable) == 0 {
		fmt.Fprintln(stdout, "ax restore: nothing to restore")
		renderRestoreSkippedText(stdout, res.Plan.Skipped)
		return 0
	} else {
		for _, o := range res.Outcomes {
			tag := formatRestoreEntryLabel(o.Entry)
			switch o.Status {
			case "restored":
				fmt.Fprintf(stdout, "  restored  %s\n", tag)
			case "skipped":
				fmt.Fprintf(stdout, "  skipped   %s\n", tag)
			case "error":
				fmt.Fprintf(stderr, "  failed    %s: %s\n", tag, o.Error)
			}
		}
		renderRestoreSkippedText(stdout, res.Plan.Skipped)
		fmt.Fprintf(stdout, "ax restore: %d restored, %d skipped, %d failed\n", res.Restored, res.Skipped+len(res.Plan.Skipped), res.Failed)
	}
	if res.Failed > 0 {
		return 1
	}
	return 0
}

func renderRestorePlanText(w io.Writer, plan service.RestorePlan) {
	if len(plan.Restorable) == 0 {
		fmt.Fprintln(w, "ax restore (dry-run): nothing to restore")
		renderRestoreSkippedText(w, plan.Skipped)
		return
	}
	fmt.Fprintf(w, "ax restore (dry-run): %d session(s) ready to restore\n", len(plan.Restorable))
	for _, e := range plan.Restorable {
		fmt.Fprintf(w, "  plan      %s\n", formatRestoreEntryLabel(e))
	}
	renderRestoreSkippedText(w, plan.Skipped)
}

func renderRestoreSkippedText(w io.Writer, skipped []service.RestoreSkipped) {
	for _, sk := range skipped {
		loc := cmp.Or(sk.Target.DisplayPath, sk.Target.Session)
		id := cmp.Or(sk.Title, sk.SessionID, sk.PaneID)
		if loc != "" && id != "" {
			fmt.Fprintf(w, "  skip      %s · %s (%s)\n", loc, id, sk.Reason)
		} else {
			fmt.Fprintf(w, "  skip      %s (%s)\n", cmp.Or(id, loc), sk.Reason)
		}
	}
}

func formatRestoreEntryLabel(e service.RestoreEntry) string {
	loc := cmp.Or(e.Target.DisplayPath, e.Target.Session+" / "+e.Target.Window)
	if e.Action == service.RestoreInPlace {
		loc = fmt.Sprintf("%s [pane %d]", loc, e.PaneIndex)
	} else {
		loc += " [new location]"
	}
	var badges []string
	if e.Harness != "" {
		badges = append(badges, e.Harness)
	}
	if e.Yolo {
		badges = append(badges, "YOLO")
	}
	if e.Subagent {
		badges = append(badges, "subagent")
	}
	if e.Confidence == service.RestoreInferred {
		badges = append(badges, "inferred")
	}
	label := cmp.Or(e.Title, e.SessionID)
	if len(label) > 60 {
		label = label[:59] + "…"
	}
	if len(badges) > 0 {
		return fmt.Sprintf("%s -> %s (%s)", loc, label, strings.Join(badges, ", "))
	}
	return fmt.Sprintf("%s -> %s", loc, label)
}

func printRestoreUsage(w io.Writer) {
	fmt.Fprint(w, `ax restore: restore stopped Sessions in their original Locations

Usage:
  ax restore [flags] [session-id...]

Default behavior performs a full restore across all matched Locations:
  - replaces resurrected idle shell panes in place (preserving split layout)
  - recreates missing Locations that were live before the Client server stopped
  - preserves each Session's last-observed YOLO mode and SSH remote panes
  - falls back to resurrected scrollback / Location history when no pane snapshot exists

Flags:
  -n, --dry-run            show the restore plan without touching any panes
  --all                    restore across all Locations (default)
  --here                   restore only the current Location
  --session <name>         restore only Locations in the named native session
  --target <sess:win>      restore only the named concrete Location ("session:window" or "session / window")
  --no-yolo                restore without YOLO permission flags
  --no-create-missing      only restore into existing resurrected idle shell panes
  --no-infer               only use exact pane occupancy snapshots (no scrollback/history fallback)
  --no-remote              skip remote SSH-attached panes
  --subagents              also include dead subagent sessions (excluded by default)
  --stagger <ms>           delay between pane launches in milliseconds (default 150)
  --snapshot               persist current live pane -> Session bindings (for tmux-resurrect save hooks)
  --dismiss                clear pending restore bindings from prior server instances
  --json                   output machine-readable JSON
  -y, --yes                accepted for script compatibility
  -h, --help               show this help

tmux-resurrect integration (optional):
  set -g @resurrect-hook-post-save-all 'ax restore --snapshot'
`)
}
