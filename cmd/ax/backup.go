package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
)

func runBackupCommand(cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		printBackupUsage(stdout)
		return 0
	}
	sub := args[0]
	rest := args[1:]
	if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h" || rest[0] == "help") {
		printBackupUsage(stdout)
		return 0
	}

	ctx := context.Background()
	switch sub {
	case "create":
		return runBackupCreate(ctx, cfg, rest, stdout, stderr)
	case "list", "ls":
		return runBackupList(ctx, cfg, rest, stdout, stderr)
	case "inspect", "show":
		return runBackupInspect(ctx, cfg, rest, stdin, stdout, stderr)
	case "restore":
		return runBackupRestore(ctx, cfg, rest, stdin, stdout, stderr)
	case "verify":
		return runBackupVerify(ctx, cfg, rest, stdin, stdout, stderr)
	case "browse", "explore":
		target := ""
		if len(rest) > 0 {
			target = rest[0]
		}
		if err := finder.BrowseBackups(cfg, target); err != nil {
			fmt.Fprintln(stderr, "ax backup browse:", err)
			return 1
		}
		return 0
	default:
		fmt.Fprintf(stderr, "ax backup: unknown subcommand %q\n", sub)
		printBackupUsage(stderr)
		return 2
	}
}

func runBackupCreate(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var (
		opts    backup.CreateOptions
		sinceS  string
		jsonOut bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		needVal := func(flag string) (string, bool) {
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "ax backup create: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case arg == "--to" || arg == "-o":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Target = v
		case strings.HasPrefix(arg, "--to="):
			opts.Target = strings.TrimPrefix(arg, "--to=")
		case arg == "--changed" || arg == "--incremental":
			opts.ChangedOnly = true
		case arg == "--since":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			sinceS = v
		case strings.HasPrefix(arg, "--since="):
			sinceS = strings.TrimPrefix(arg, "--since=")
		case arg == "--session":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Sessions = append(opts.Sessions, v)
		case strings.HasPrefix(arg, "--session="):
			opts.Sessions = append(opts.Sessions, strings.TrimPrefix(arg, "--session="))
		case arg == "--harness":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Harnesses = append(opts.Harnesses, v)
		case strings.HasPrefix(arg, "--harness="):
			opts.Harnesses = append(opts.Harnesses, strings.TrimPrefix(arg, "--harness="))
		case arg == "--dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.DirGlob = v
		case strings.HasPrefix(arg, "--dir="):
			opts.DirGlob = strings.TrimPrefix(arg, "--dir=")
		case arg == "--exclude-archived":
			opts.ExcludeArchived = true
		case arg == "--include-archived":
			opts.IncludeArchived = true
			opts.ExcludeArchived = false
		case arg == "--no-native" || arg == "--canonical":
			opts.NoNative = true
		case arg == "--include-media":
			opts.IncludeMedia = true
		case arg == "--max-media-bytes":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				fmt.Fprintf(stderr, "ax backup create: invalid --max-media-bytes %q\n", v)
				return 2
			}
			opts.MaxMediaBytes = n
		case strings.HasPrefix(arg, "--max-media-bytes="):
			v := strings.TrimPrefix(arg, "--max-media-bytes=")
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 {
				fmt.Fprintf(stderr, "ax backup create: invalid --max-media-bytes %q\n", v)
				return 2
			}
			opts.MaxMediaBytes = n
		case arg == "--json":
			jsonOut = true
		default:
			fmt.Fprintf(stderr, "ax backup create: unknown flag %q\n", arg)
			return 2
		}
	}

	if sinceS != "" {
		t, err := parseBackupSince(sinceS)
		if err != nil {
			fmt.Fprintln(stderr, "ax backup create:", err)
			return 2
		}
		opts.Since = t
	}
	if strings.TrimSpace(opts.Target) == "-" {
		opts.Output = stdout
	}

	res, err := backup.Create(ctx, cfg, opts)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup create:", err)
		return 1
	}

	// When streaming archive bytes to stdout ("-"), write summary/warnings to stderr.
	summaryOut := stdout
	if strings.TrimSpace(opts.Target) == "-" {
		summaryOut = stderr
	}
	if jsonOut {
		_ = encodeJSON(summaryOut, res)
		if res.Partial {
			return 1
		}
		return 0
	}
	fmt.Fprintf(summaryOut, "backup created: %s (%d sessions, %s, %s)\n",
		res.Filename, res.SessionCount, formatByteSize(res.Bytes), res.Kind)
	fmt.Fprintf(summaryOut, "  location: %s\n", res.Location)
	if res.Skipped > 0 {
		fmt.Fprintf(summaryOut, "  unchanged skipped: %d\n", res.Skipped)
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "  warning: %s\n", w)
	}
	if res.Partial {
		return 1
	}
	return 0
}

func runBackupList(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var (
		fromTarget string
		hostFilter string
		sinceS     string
		query      string
		harnessF   string
		dirF       string
		merged     bool
		fast       bool
		jsonOut    bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		needVal := func(flag string) (string, bool) {
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "ax backup list: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case arg == "--from":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			fromTarget = v
		case strings.HasPrefix(arg, "--from="):
			fromTarget = strings.TrimPrefix(arg, "--from=")
		case arg == "--host":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			hostFilter = v
		case strings.HasPrefix(arg, "--host="):
			hostFilter = strings.TrimPrefix(arg, "--host=")
		case arg == "--since":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			sinceS = v
		case strings.HasPrefix(arg, "--since="):
			sinceS = strings.TrimPrefix(arg, "--since=")
		case arg == "--query":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			query = v
		case strings.HasPrefix(arg, "--query="):
			query = strings.TrimPrefix(arg, "--query=")
		case arg == "--harness":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			harnessF = v
		case strings.HasPrefix(arg, "--harness="):
			harnessF = strings.TrimPrefix(arg, "--harness=")
		case arg == "--dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			dirF = v
		case strings.HasPrefix(arg, "--dir="):
			dirF = strings.TrimPrefix(arg, "--dir=")
		case arg == "--merged":
			merged = true
		case arg == "--fast":
			fast = true
		case arg == "--json":
			jsonOut = true
		case !strings.HasPrefix(arg, "-") && fromTarget == "":
			fromTarget = arg
		default:
			fmt.Fprintf(stderr, "ax backup list: unknown flag %q\n", arg)
			return 2
		}
	}

	var since time.Time
	if sinceS != "" {
		var err error
		since, err = parseBackupSince(sinceS)
		if err != nil {
			fmt.Fprintln(stderr, "ax backup list:", err)
			return 2
		}
	}

	if merged {
		rows, loc, err := backup.InspectMerged(ctx, cfg, fromTarget, backup.FilterOptions{
			Host:    hostFilter,
			Harness: harnessF,
			Dir:     dirF,
			Query:   query,
			Since:   since,
		})
		if err != nil {
			fmt.Fprintln(stderr, "ax backup list:", err)
			return 1
		}
		if jsonOut {
			_ = encodeJSON(stdout, map[string]any{"location": loc, "merged": true, "sessions": rows})
			return 0
		}
		if len(rows) == 0 {
			fmt.Fprintf(stdout, "no backed-up sessions found in %s\n", loc)
			return 0
		}
		for _, r := range rows {
			title := r.Summary.Name
			if title == "" {
				title = r.Summary.Title
			}
			fmt.Fprintf(stdout, "%s  %-10s %-10s %-12s %s  (%s)\n",
				r.BackupTime.UTC().Format("2006-01-02 15:04"),
				r.Hostname, r.Summary.Harness, shortID(r.Summary.SessionID), title, r.BackupName)
		}
		return 0
	}

	entries, loc, err := backup.List(ctx, cfg, fromTarget, hostFilter, since, !fast)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup list:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, map[string]any{"location": loc, "backups": entries})
		return 0
	}
	if len(entries) == 0 {
		fmt.Fprintf(stdout, "no backups found in %s\n", loc)
		return 0
	}
	for _, e := range entries {
		if e.Manifest != nil {
			fmt.Fprintf(stdout, "%s  %-12s %-11s %4d sessions  %8s  %s\n",
				e.Manifest.CreatedAt.UTC().Format("2006-01-02 15:04:05Z"),
				e.Manifest.Hostname, e.Manifest.Kind, e.Manifest.SessionCount,
				formatByteSize(e.Object.Size), e.Object.Name)
		} else {
			fmt.Fprintf(stdout, "%s  %8s  %s",
				e.Object.ModTime.UTC().Format("2006-01-02 15:04:05Z"),
				formatByteSize(e.Object.Size), e.Object.Name)
			if e.Error != "" {
				fmt.Fprintf(stdout, "  [error: %s]", e.Error)
			}
			fmt.Fprintln(stdout)
		}
	}
	return 0
}

func runBackupInspect(ctx context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var (
		archiveRef string
		fromTarget string
		sessionID  string
		filter     backup.FilterOptions
		jsonOut    bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		needVal := func(flag string) (string, bool) {
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "ax backup inspect: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case arg == "--from":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			fromTarget = v
		case strings.HasPrefix(arg, "--from="):
			fromTarget = strings.TrimPrefix(arg, "--from=")
		case arg == "--session":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			sessionID = v
		case strings.HasPrefix(arg, "--session="):
			sessionID = strings.TrimPrefix(arg, "--session=")
		case arg == "--harness":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			filter.Harness = v
		case strings.HasPrefix(arg, "--harness="):
			filter.Harness = strings.TrimPrefix(arg, "--harness=")
		case arg == "--dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			filter.Dir = v
		case strings.HasPrefix(arg, "--dir="):
			filter.Dir = strings.TrimPrefix(arg, "--dir=")
		case arg == "--query":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			filter.Query = v
		case strings.HasPrefix(arg, "--query="):
			filter.Query = strings.TrimPrefix(arg, "--query=")
		case arg == "--json":
			jsonOut = true
		case archiveRef == "":
			archiveRef = arg
		default:
			fmt.Fprintf(stderr, "ax backup inspect: unexpected argument %q\n", arg)
			return 2
		}
	}
	if archiveRef == "" {
		fmt.Fprintln(stderr, "usage: ax backup inspect <backup-id|path|uri|-> [--from LOC] [--session ID] [--harness H] [--dir D] [--query Q] [--json]")
		return 2
	}

	if sessionID != "" {
		rec, m, err := backup.ReadSessionRecord(ctx, cfg, archiveRef, fromTarget, sessionID, stdin)
		if err != nil {
			fmt.Fprintln(stderr, "ax backup inspect:", err)
			return 1
		}
		if jsonOut {
			_ = encodeJSON(stdout, map[string]any{"backup_id": m.BackupID, "session": rec})
			return 0
		}
		fmt.Fprintf(stdout, "Session %s (%s · %s · %d messages · native=%v)\n",
			rec.Origin.SessionID, rec.Origin.Harness, rec.Origin.Hostname, len(rec.Messages), rec.Native != nil)
		fmt.Fprintf(stdout, "  dir:   %s\n", rec.Origin.Dir)
		fmt.Fprintf(stdout, "  title: %s\n", rec.Summary.Title)
		if rec.Meta.Name != "" {
			fmt.Fprintf(stdout, "  name:  %s\n", rec.Meta.Name)
		}
		for _, msg := range rec.Messages {
			var parts []string
			for _, p := range msg.Parts {
				switch p.Kind {
				case "text":
					parts = append(parts, p.Text)
				case "call":
					parts = append(parts, fmt.Sprintf("[call %s]", p.Name))
				case "image":
					parts = append(parts, fmt.Sprintf("[image %s]", p.MIME))
				}
			}
			fmt.Fprintf(stdout, "\n[%s] %s\n", msg.Role, strings.Join(parts, " "))
		}
		return 0
	}

	m, info, err := backup.Inspect(ctx, cfg, archiveRef, fromTarget, filter, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup inspect:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, map[string]any{"object": info, "manifest": m})
		return 0
	}
	fmt.Fprintf(stdout, "Backup %s  (%s · %s · %s · %d sessions)\n",
		m.BackupID, m.Hostname, m.Kind, m.CreatedAt.UTC().Format(time.RFC3339), len(m.Sessions))
	for _, s := range m.Sessions {
		title := s.Name
		if title == "" {
			title = s.Title
		}
		nativeTag := "canon"
		if s.HasNative {
			nativeTag = "native"
		}
		fmt.Fprintf(stdout, "  %-10s %-12s %-6s %4d msgs  %-24s  %s\n",
			s.Harness, shortID(s.SessionID), nativeTag, s.MessageCount, s.Dir, title)
	}
	return 0
}

func runBackupRestore(ctx context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts := backup.RestoreOptions{
		Stdin:     stdin,
		RemapDirs: map[string]string{},
		Conflict:  backup.ConflictSkip,
	}
	var jsonOut bool

	for i := 0; i < len(args); i++ {
		arg := args[i]
		needVal := func(flag string) (string, bool) {
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "ax backup restore: %s requires a value\n", flag)
				return "", false
			}
			i++
			return args[i], true
		}
		switch {
		case arg == "--from":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.From = v
		case strings.HasPrefix(arg, "--from="):
			opts.From = strings.TrimPrefix(arg, "--from=")
		case arg == "--all":
			opts.All = true
		case arg == "--session":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Filter.Sessions = append(opts.Filter.Sessions, v)
		case strings.HasPrefix(arg, "--session="):
			opts.Filter.Sessions = append(opts.Filter.Sessions, strings.TrimPrefix(arg, "--session="))
		case arg == "--harness":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Filter.Harness = v
		case strings.HasPrefix(arg, "--harness="):
			opts.Filter.Harness = strings.TrimPrefix(arg, "--harness=")
		case arg == "--filter-dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Filter.Dir = v
		case strings.HasPrefix(arg, "--filter-dir="):
			opts.Filter.Dir = strings.TrimPrefix(arg, "--filter-dir=")
		case arg == "--query":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.Filter.Query = v
		case strings.HasPrefix(arg, "--query="):
			opts.Filter.Query = strings.TrimPrefix(arg, "--query=")
		case arg == "--to-harness":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.TargetHarness = v
		case strings.HasPrefix(arg, "--to-harness="):
			opts.TargetHarness = strings.TrimPrefix(arg, "--to-harness=")
		case arg == "--dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			opts.DirOverride = v
		case strings.HasPrefix(arg, "--dir="):
			opts.DirOverride = strings.TrimPrefix(arg, "--dir=")
		case arg == "--remap-dir":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			oldP, newP, ok := strings.Cut(v, "=")
			if !ok || strings.TrimSpace(oldP) == "" || strings.TrimSpace(newP) == "" {
				fmt.Fprintf(stderr, "ax backup restore: --remap-dir must be OLD=NEW, got %q\n", v)
				return 2
			}
			opts.RemapDirs[oldP] = newP
		case strings.HasPrefix(arg, "--remap-dir="):
			v := strings.TrimPrefix(arg, "--remap-dir=")
			oldP, newP, ok := strings.Cut(v, "=")
			if !ok || strings.TrimSpace(oldP) == "" || strings.TrimSpace(newP) == "" {
				fmt.Fprintf(stderr, "ax backup restore: --remap-dir must be OLD=NEW, got %q\n", v)
				return 2
			}
			opts.RemapDirs[oldP] = newP
		case arg == "--on-conflict":
			v, ok := needVal(arg)
			if !ok {
				return 2
			}
			p, err := backup.ParseConflictPolicy(v)
			if err != nil {
				fmt.Fprintln(stderr, "ax backup restore:", err)
				return 2
			}
			opts.Conflict = p
		case strings.HasPrefix(arg, "--on-conflict="):
			v := strings.TrimPrefix(arg, "--on-conflict=")
			p, err := backup.ParseConflictPolicy(v)
			if err != nil {
				fmt.Fprintln(stderr, "ax backup restore:", err)
				return 2
			}
			opts.Conflict = p
		case arg == "--no-native" || arg == "--canonical":
			opts.ForceCanon = true
		case arg == "--allow-loss":
			opts.AllowLoss = true
		case arg == "--dry-run":
			opts.DryRun = true
		case arg == "--json":
			jsonOut = true
		case opts.ArchiveRef == "":
			opts.ArchiveRef = arg
		default:
			fmt.Fprintf(stderr, "ax backup restore: unexpected argument %q\n", arg)
			return 2
		}
	}

	if opts.ArchiveRef == "" {
		fmt.Fprintln(stderr, "usage: ax backup restore <backup-id|path|uri|-> [--from LOC] (--all | --session ID... | --harness H | --query Q) [--to-harness H] [--dir PATH] [--remap-dir OLD=NEW] [--on-conflict skip|fork|overwrite] [--dry-run] [--json]")
		return 2
	}
	if !opts.All && len(opts.Filter.Sessions) == 0 && opts.Filter.Harness == "" && opts.Filter.Dir == "" && opts.Filter.Query == "" {
		fmt.Fprintln(stderr, "ax backup restore: specify --all or at least one selector (--session, --harness, --filter-dir, or --query)")
		return 2
	}

	res, err := backup.Restore(ctx, cfg, opts)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup restore:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, res)
		if res.Errors > 0 {
			return 1
		}
		return 0
	}
	prefix := "restore"
	if res.DryRun {
		prefix = "restore dry-run"
	}
	fmt.Fprintf(stdout, "%s (%s): total=%d restored=%d forked=%d overwritten=%d skipped=%d errors=%d\n",
		prefix, res.Archive, res.Total, res.Restored, res.Forked, res.Overwritten, res.Skipped, res.Errors)
	for _, it := range res.Items {
		line := fmt.Sprintf("  %-15s %-10s %s -> %s", it.Status, it.Harness, shortID(it.OriginID), shortID(it.RestoredID))
		if it.Dir != "" {
			line += "  (" + it.Dir + ")"
		}
		if it.Error != "" {
			line += "  error: " + it.Error
		}
		if len(it.Losses) > 0 {
			line += fmt.Sprintf("  losses: %v", it.Losses)
		}
		fmt.Fprintln(stdout, line)
	}
	if res.Errors > 0 {
		return 1
	}
	return 0
}

func runBackupVerify(ctx context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var (
		archiveRef string
		fromTarget string
		jsonOut    bool
	)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--from":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ax backup verify: --from requires a value")
				return 2
			}
			i++
			fromTarget = args[i]
		case strings.HasPrefix(arg, "--from="):
			fromTarget = strings.TrimPrefix(arg, "--from=")
		case arg == "--json":
			jsonOut = true
		case archiveRef == "":
			archiveRef = arg
		default:
			fmt.Fprintf(stderr, "ax backup verify: unexpected argument %q\n", arg)
			return 2
		}
	}
	if archiveRef == "" {
		fmt.Fprintln(stderr, "usage: ax backup verify <backup-id|path|uri|-> [--from LOC] [--json]")
		return 2
	}
	vr, info, err := backup.Verify(ctx, cfg, archiveRef, fromTarget, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup verify:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, map[string]any{"object": info, "verify": vr})
		if !vr.OK {
			return 1
		}
		return 0
	}
	if vr.OK {
		fmt.Fprintf(stdout, "verify ok: %s (%d/%d sessions verified, host=%s, created=%s)\n",
			info.Name, vr.Verified, vr.SessionCount, vr.Hostname, vr.CreatedAt)
		return 0
	}
	fmt.Fprintf(stderr, "verify FAILED: %s (%d/%d verified)\n", info.Name, vr.Verified, vr.SessionCount)
	for _, e := range vr.Errors {
		fmt.Fprintf(stderr, "  error: %s\n", e)
	}
	return 1
}

func parseBackupSince(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasSuffix(raw, "d") {
		if days, err := strconv.Atoi(strings.TrimSuffix(raw, "d")); err == nil && days > 0 {
			return time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour), nil
		}
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return time.Now().UTC().Add(-d), nil
	}
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid --since value %q (use duration like 24h, 7d, or RFC3339 timestamp)", raw)
}

func shortID(id string) string {
	if len(id) <= 12 {
		return id
	}
	return id[:12]
}

func formatByteSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func encodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printBackupUsage(w io.Writer) {
	fmt.Fprint(w, `ax backup: create, discover, inspect, verify, browse, and restore session backups

Usage:
  ax backup create [--to LOC|URI|-] [--changed] [--since DUR|TS]
                   [--session ID...] [--harness H...] [--dir GLOB]
                   [--exclude-archived] [--no-native] [--include-media]
                   [--max-media-bytes N] [--json]
  ax backup list [--from LOC|URI] [--host NAME] [--since DUR|TS]
                 [--merged] [--query Q] [--harness H] [--dir D] [--fast] [--json]
  ax backup inspect <backup|URI|-> [--from LOC|URI] [--session ID]
                    [--harness H] [--dir D] [--query Q] [--json]
  ax backup restore <backup|URI|-> [--from LOC|URI]
                    (--all | --session ID... | --harness H | --filter-dir D | --query Q)
                    [--to-harness H] [--dir PATH] [--remap-dir OLD=NEW...]
                    [--on-conflict skip|fork|overwrite] [--no-native] [--allow-loss]
                    [--dry-run] [--json]
  ax backup verify <backup|URI|-> [--from LOC|URI] [--json]
  ax backup browse [LOC|URI]

Targets:
  Configured [[backup]] name from config.toml, local directory path,
  file:///path, s3://bucket/prefix, sftp://[user@]host[:port]/path, or '-' (stdio).
`)
}
