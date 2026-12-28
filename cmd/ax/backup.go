package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/service"
)

func runBackupCommand(cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpArg(args[0]) {
		printBackupUsage(stdout)
		return 0
	}
	sub, rest := args[0], args[1:]
	if len(rest) > 0 && isHelpArg(rest[0]) {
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
	if code, done := parseCLI(cliSpec{
		name: "ax backup create",
		values: []valueFlag{
			strFlagAliases(&opts.Target, "--to", "-o"),
			strFlag("--since", &sinceS),
			appendFlag("--session", &opts.Sessions),
			appendFlag("--harness", &opts.Harnesses),
			strFlag("--dir", &opts.DirGlob),
			checkFlag("--max-media-bytes", func(v string) error {
				n, err := strconv.Atoi(v)
				if err != nil || n < 0 {
					return fmt.Errorf("invalid --max-media-bytes %q", v)
				}
				opts.MaxMediaBytes = n
				return nil
			}),
		},
		bools: map[string]func(){
			"--changed":          setBool(&opts.ChangedOnly),
			"--incremental":      setBool(&opts.ChangedOnly),
			"--exclude-archived": setBool(&opts.ExcludeArchived),
			"--include-archived": func() { opts.IncludeArchived, opts.ExcludeArchived = true, false },
			"--no-native":        setBool(&opts.NoNative),
			"--canonical":        setBool(&opts.NoNative),
			"--include-media":    setBool(&opts.IncludeMedia),
			"--json":             setBool(&jsonOut),
		},
		requiredValues: true,
	}, args, stdout, stderr); done {
		return code
	}
	if sinceS != "" {
		t, err := parseBackupSince(sinceS)
		if err != nil {
			fmt.Fprintln(stderr, "ax backup create:", err)
			return 2
		}
		opts.Since = t
	}
	toStdio := strings.TrimSpace(opts.Target) == "-"
	if toStdio {
		opts.Output = stdout
	}

	res, err := (&service.Backups{Config: cfg}).Create(ctx, opts)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup create:", err)
		return 1
	}

	// When streaming archive bytes to stdout ("-"), write summary/warnings to stderr.
	summaryOut := stdout
	if toStdio {
		summaryOut = stderr
	}
	if jsonOut {
		_ = encodeJSON(summaryOut, res)
	} else {
		fmt.Fprintf(summaryOut, "backup created: %s (%d sessions, %s, %s)\n  location: %s\n",
			res.Filename, res.SessionCount, formatByteSize(res.Bytes), res.Kind, res.Location)
		if res.Skipped > 0 {
			fmt.Fprintf(summaryOut, "  unchanged skipped: %d\n", res.Skipped)
		}
		for _, w := range res.Warnings {
			fmt.Fprintf(stderr, "  warning: %s\n", w)
		}
	}
	if res.Partial {
		return 1
	}
	return 0
}

func runBackupList(ctx context.Context, cfg config.Config, args []string, stdout, stderr io.Writer) int {
	var (
		fromTarget, hostFilter, sinceS, query, harnessF, dirF string
		merged, fast, jsonOut                                 bool
	)
	valueFlags := []valueFlag{
		strFlag("--from", &fromTarget),
		strFlag("--host", &hostFilter),
		strFlag("--since", &sinceS),
		strFlag("--query", &query),
		strFlag("--harness", &harnessF),
		strFlag("--dir", &dirF),
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if matched, missing := matchRequiredValueFlags(args, &i, valueFlags); matched {
			if missing {
				fmt.Fprintf(stderr, "ax backup list: %s requires a value\n", arg)
				return 2
			}
			continue
		}
		switch {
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
			Host: hostFilter, Harness: harnessF, Dir: dirF, Query: query, Since: since,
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
			fmt.Fprintf(stdout, "%s  %-10s %-10s %-12s %s  (%s)\n",
				r.BackupTime.UTC().Format("2006-01-02 15:04"),
				r.Hostname, r.Summary.Harness, shortID(r.Summary.SessionID),
				cmp.Or(r.Summary.Name, r.Summary.Title), r.BackupName)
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

func parseBackupArchiveArgs(name string, args []string, values []valueFlag, bools map[string]func(), stderr io.Writer) (archiveRef string, code int, ok bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if matched, missing, err := matchFlags(args, &i, values, true); matched {
			if missing {
				fmt.Fprintf(stderr, "%s: %s requires a value\n", name, arg)
				return "", 2, false
			}
			if err != nil {
				fmt.Fprintf(stderr, "%s: %v\n", name, err)
				return "", 2, false
			}
			continue
		}
		if fn := bools[arg]; fn != nil {
			fn()
			continue
		}
		if archiveRef == "" {
			archiveRef = arg
			continue
		}
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, arg)
		return "", 2, false
	}
	return archiveRef, 0, true
}

func runBackupInspect(ctx context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var (
		fromTarget, sessionID string
		filter                backup.FilterOptions
		jsonOut               bool
	)
	archiveRef, code, ok := parseBackupArchiveArgs("ax backup inspect", args,
		[]valueFlag{
			strFlag("--from", &fromTarget),
			strFlag("--session", &sessionID),
			strFlag("--harness", &filter.Harness),
			strFlag("--dir", &filter.Dir),
			strFlag("--query", &filter.Query),
		},
		map[string]func(){"--json": setBool(&jsonOut)}, stderr)
	if !ok {
		return code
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
		fmt.Fprintf(stdout, "Session %s (%s · %s · %d messages · native=%v)\n  dir:   %s\n  title: %s\n",
			rec.Origin.SessionID, rec.Origin.Harness, rec.Origin.Hostname, len(rec.Messages), rec.Native != nil, rec.Origin.Dir, rec.Summary.Title)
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
		nativeTag := "canon"
		if s.HasNative {
			nativeTag = "native"
		}
		fmt.Fprintf(stdout, "  %-10s %-12s %-6s %4d msgs  %-24s  %s\n",
			s.Harness, shortID(s.SessionID), nativeTag, s.MessageCount, s.Dir, cmp.Or(s.Name, s.Title))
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
	archiveRef, code, ok := parseBackupArchiveArgs("ax backup restore", args,
		[]valueFlag{
			strFlag("--from", &opts.From),
			appendFlag("--session", &opts.Filter.Sessions),
			strFlag("--harness", &opts.Filter.Harness),
			strFlag("--filter-dir", &opts.Filter.Dir),
			strFlag("--query", &opts.Filter.Query),
			strFlag("--to-harness", &opts.TargetHarness),
			strFlag("--dir", &opts.DirOverride),
			checkFlag("--remap-dir", func(v string) error {
				oldP, newP, ok := strings.Cut(v, "=")
				if !ok || strings.TrimSpace(oldP) == "" || strings.TrimSpace(newP) == "" {
					return fmt.Errorf("--remap-dir must be OLD=NEW, got %q", v)
				}
				opts.RemapDirs[oldP] = newP
				return nil
			}),
			checkFlag("--on-conflict", func(v string) error {
				p, err := backup.ParseConflictPolicy(v)
				if err != nil {
					return err
				}
				opts.Conflict = p
				return nil
			}),
		},
		map[string]func(){
			"--all":        setBool(&opts.All),
			"--no-native":  setBool(&opts.ForceCanon),
			"--canonical":  setBool(&opts.ForceCanon),
			"--allow-loss": setBool(&opts.AllowLoss),
			"--dry-run":    setBool(&opts.DryRun),
			"--json":       setBool(&jsonOut),
		}, stderr)
	if !ok {
		return code
	}
	opts.ArchiveRef = archiveRef
	if opts.ArchiveRef == "" {
		fmt.Fprintln(stderr, "usage: ax backup restore <backup-id|path|uri|-> [--from LOC] (--all | --session ID... | --harness H | --query Q) [--to-harness H] [--dir PATH] [--remap-dir OLD=NEW] [--on-conflict skip|fork|overwrite] [--dry-run] [--json]")
		return 2
	}
	if !opts.All && len(opts.Filter.Sessions) == 0 && opts.Filter.Harness == "" && opts.Filter.Dir == "" && opts.Filter.Query == "" {
		fmt.Fprintln(stderr, "ax backup restore: specify --all or at least one selector (--session, --harness, --filter-dir, or --query)")
		return 2
	}

	res, err := (&service.Backups{Config: cfg}).Restore(ctx, opts)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup restore:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, res)
	} else {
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
			if it.RecoveryPath != "" && it.Error == "" {
				line += fmt.Sprintf("  previous journal (check for late writes): %q", it.RecoveryPath)
			}
			if len(it.Losses) > 0 {
				line += fmt.Sprintf("  losses: %v", it.Losses)
			}
			fmt.Fprintln(stdout, line)
		}
	}
	if res.Errors > 0 {
		return 1
	}
	return 0
}

func runBackupVerify(ctx context.Context, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	var (
		fromTarget string
		jsonOut    bool
	)
	archiveRef, code, ok := parseBackupArchiveArgs("ax backup verify", args,
		[]valueFlag{strFlag("--from", &fromTarget)},
		map[string]func(){"--json": setBool(&jsonOut)}, stderr)
	if !ok {
		return code
	}
	if archiveRef == "" {
		fmt.Fprintln(stderr, "usage: ax backup verify <backup-id|path|uri|-> [--from LOC] [--json]")
		return 2
	}
	vr, info, err := (&service.Backups{Config: cfg}).Verify(ctx, archiveRef, fromTarget, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "ax backup verify:", err)
		return 1
	}
	if jsonOut {
		_ = encodeJSON(stdout, map[string]any{"object": info, "verify": vr})
	} else if vr.OK {
		fmt.Fprintf(stdout, "verify ok: %s (%d/%d sessions verified, host=%s, created=%s)\n",
			info.Name, vr.Verified, vr.SessionCount, vr.Hostname, vr.CreatedAt)
	} else {
		fmt.Fprintf(stderr, "verify FAILED: %s (%d/%d verified)\n", info.Name, vr.Verified, vr.SessionCount)
		for _, e := range vr.Errors {
			fmt.Fprintf(stderr, "  error: %s\n", e)
		}
	}
	if !vr.OK {
		return 1
	}
	return 0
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

func shortID(id string) string { return id[:min(12, len(id))] }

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

Restore skips existing IDs by default. Use fork to keep both copies.
Restore assigns a new ID if the destination requires a different format.
Use --json for the full restored_id. A dry run does not reserve new IDs.
Overwrite refuses incompatible IDs, active or claimed Sessions, and OMP
journals whose writers cannot be checked.

Targets:
  Configured [[backup]] name from config.toml, local directory path,
  file:///path, s3://bucket/prefix, sftp://[user@]host[:port]/path, or '-' (stdio).

Restore keeps successful writes even if other Sessions fail. Check results before retrying.
`)
}
