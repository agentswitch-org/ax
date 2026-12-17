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

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

func runRestoreCommand(cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	return runRestoreCommandWithService(nil, cfg, m, args, stdout, stderr)
}

func runRestoreCommandWithService(svc *service.Service, cfg config.Config, m mux.Multiplexer, args []string, stdout, stderr io.Writer) int {
	var (
		dryRun           bool
		jsonOut          bool
		snapshotOnly     bool
		dismissOnly      bool
		scope            string
		sessionName      string
		targetFilter     string
		noYolo           bool
		noCreate         bool
		noInfer          bool
		noRemote         bool
		includeSubagents bool
		staggerMS        int
		staggerSet       bool
		sessionIDList    []string
	)

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			printRestoreUsage(stdout)
			return 0
		case arg == "-n" || arg == "--dry-run":
			dryRun = true
		case arg == "-y" || arg == "--yes":
			// Non-interactive full restore is the default; accept -y/--yes for scripts.
		case arg == "--json":
			jsonOut = true
		case arg == "--snapshot" || arg == "--save":
			snapshotOnly = true
		case arg == "--dismiss" || arg == "--clear":
			dismissOnly = true
		case arg == "--all":
			scope = "all"
		case arg == "--here":
			scope = "here"
		case arg == "--no-yolo":
			noYolo = true
		case arg == "--no-create-missing":
			noCreate = true
		case arg == "--no-infer":
			noInfer = true
		case arg == "--no-remote":
			noRemote = true
		case arg == "--subagents" || arg == "--include-subagents":
			includeSubagents = true
		case arg == "--session" && i+1 < len(args):
			sessionName = args[i+1]
			i++
		case strings.HasPrefix(arg, "--session="):
			sessionName = strings.TrimPrefix(arg, "--session=")
		case arg == "--target" && i+1 < len(args):
			targetFilter = args[i+1]
			i++
		case strings.HasPrefix(arg, "--target="):
			targetFilter = strings.TrimPrefix(arg, "--target=")
		case arg == "--stagger" && i+1 < len(args):
			ms, err := strconv.Atoi(args[i+1])
			if err != nil {
				fmt.Fprintf(stderr, "ax restore: invalid --stagger %q: %v\n", args[i+1], err)
				return 2
			}
			staggerMS, staggerSet = ms, true
			i++
		case strings.HasPrefix(arg, "--stagger="):
			val := strings.TrimPrefix(arg, "--stagger=")
			ms, err := strconv.Atoi(val)
			if err != nil {
				fmt.Fprintf(stderr, "ax restore: invalid --stagger %q: %v\n", val, err)
				return 2
			}
			staggerMS, staggerSet = ms, true
		case strings.HasPrefix(arg, "-"):
			fmt.Fprintf(stderr, "ax restore: unknown flag %q\n", arg)
			return 2
		default:
			sessionIDList = append(sessionIDList, arg)
		}
	}

	if snapshotOnly && dismissOnly {
		fmt.Fprintln(stderr, "ax restore: cannot combine --snapshot and --dismiss")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if svc == nil {
		svc = newLaunchService(cfg, m, !snapshotOnly && !dismissOnly && !noCreate)
	}

	if snapshotOnly {
		res, err := svc.SnapshotOccupancy(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "ax restore: %v\n", err)
			return exitCodeForServiceErr(err)
		}
		if jsonOut {
			if err := json.NewEncoder(stdout).Encode(res); err != nil {
				fmt.Fprintf(stderr, "ax restore: encode snapshot: %v\n", err)
				return 1
			}
			return 0
		}
		fmt.Fprintf(stdout, "ax restore: snapshotted %d live session pane(s) across %d target(s)\n", res.Panes, res.Targets)
		return 0
	}

	if dismissOnly {
		if err := svc.DismissRestore(ctx); err != nil {
			fmt.Fprintf(stderr, "ax restore: %v\n", err)
			return exitCodeForServiceErr(err)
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
		IncludeSubagents: service.BoolPtr(includeSubagents),
		SessionIDs:       sessionIDList,
	}
	if staggerSet {
		if staggerMS == 0 {
			opts.StaggerMS = -1
		} else {
			opts.StaggerMS = staggerMS
		}
	}

	if dryRun {
		plan, err := svc.PlanRestore(ctx, opts)
		if err != nil {
			fmt.Fprintf(stderr, "ax restore: %v\n", err)
			return exitCodeForServiceErr(err)
		}
		if jsonOut {
			if err := json.NewEncoder(stdout).Encode(plan); err != nil {
				fmt.Fprintf(stderr, "ax restore: encode plan: %v\n", err)
				return 1
			}
			return 0
		}
		renderRestorePlanText(stdout, plan)
		return 0
	}

	res, err := svc.Restore(ctx, opts)
	if err != nil {
		fmt.Fprintf(stderr, "ax restore: %v\n", err)
		return exitCodeForServiceErr(err)
	}
	if jsonOut {
		if err := json.NewEncoder(stdout).Encode(res); err != nil {
			fmt.Fprintf(stderr, "ax restore: encode result: %v\n", err)
			return 1
		}
		if res.Failed > 0 {
			return 1
		}
		return 0
	}

	if len(res.Plan.Restorable) == 0 {
		fmt.Fprintln(stdout, "ax restore: nothing to restore")
		renderRestoreSkippedText(stdout, res.Plan.Skipped)
		return 0
	}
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
		} else if id != "" {
			fmt.Fprintf(w, "  skip      %s (%s)\n", id, sk.Reason)
		} else {
			fmt.Fprintf(w, "  skip      %s (%s)\n", loc, sk.Reason)
		}
	}
}

func formatRestoreEntryLabel(e service.RestoreEntry) string {
	loc := cmp.Or(e.Target.DisplayPath, e.Target.Session+" / "+e.Target.Window)
	if e.Action == service.RestoreInPlace {
		loc = fmt.Sprintf("%s [pane %d]", loc, e.PaneIndex)
	} else {
		loc += " [new target]"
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
	fmt.Fprint(w, `ax restore: restore dead harness sessions back into their mux targets

Usage:
  ax restore [flags] [session-id...]

Default behavior performs a full restore across all matched Targets:
  - replaces resurrected idle shell panes in place (preserving split layout)
  - recreates missing Targets that were live before the mux server died
  - preserves each Session's last-observed YOLO mode and SSH remote panes
  - falls back to resurrected scrollback / Target history when no pane snapshot exists

Flags:
  -n, --dry-run            show the restore plan without touching any panes
  --all                    restore across all mux Targets (default)
  --here                   restore only the current Target
  --session <name>         restore only Targets in the named mux session
  --target <sess:win>      restore only the named Target ("session:window" or "session / window")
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
