package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/service"
	"golang.org/x/term"
)

const maxAllQueryPages = 1000

type queryCLIOptions struct {
	queryArg   string
	hasArg     bool
	filePath   string
	hasFile    bool
	savedName  string
	hasSaved   bool
	listSaved  bool
	editName   string
	hasEdit    bool
	format     string
	formatSet  bool
	jsonFlag   bool
	pageSize   int
	pageSet    bool
	cursor     string
	allPages   bool
	host       string
	hostSet    bool
	localOnly  bool
	confirm    string
	confirmSet bool
}

func runQueryCommand(cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return runQueryCommandWithService(nil, cfg, args, stdin, stdout, stderr)
}

func runQueryCommandWithService(svc *service.Service, cfg config.Config, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	opts, code, done := parseQueryArgs(args, stdout, stderr)
	if done {
		return code
	}

	if opts.listSaved {
		return runQueryList(opts.format, stdout, stderr)
	}
	if opts.hasEdit {
		return runQueryEdit(opts.editName, stdin, stdout, stderr)
	}

	queryText, code, ok := loadQueryInput(opts, stdin, stderr)
	if !ok {
		return code
	}

	if svc == nil {
		svc = service.New(service.Options{
			LoadConfig: func() (config.Config, error) { return cfg, nil },
		})
	}

	ctx, cancel := cliContext(60 * time.Second)
	defer cancel()

	if opts.allPages {
		return runQueryAllPages(ctx, svc, queryText, opts, stdout, stderr)
	}

	resp, err := svc.AXQL(ctx, service.AXQLRequest{
		Query:          queryText,
		Host:           opts.host,
		PageSize:       opts.pageSize,
		Cursor:         opts.cursor,
		Confirm:        opts.confirm,
		LocalOnly:      opts.localOnly,
		OwnerHistory:   true,
		AllowCallerMux: true,
	}, true)
	if err != nil {
		return failQueryErr(opts.format, stdout, stderr, err)
	}
	if err := writeQueryResponse(stdout, stderr, opts.format, resp); err != nil {
		fmt.Fprintf(stderr, "ax query: write output: %v\n", err)
		return 1
	}
	return 0
}

func parseQueryArgs(args []string, stdout, stderr io.Writer) (queryCLIOptions, int, bool) {
	var opts queryCLIOptions
	if len(args) > 0 && isHelpArg(args[0]) {
		printQueryUsage(stdout)
		return opts, 0, true
	}

	fail := func(format string, a ...any) (queryCLIOptions, int, bool) {
		fmt.Fprintf(stderr, "ax query: "+format+"\n", a...)
		return opts, 2, true
	}

	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-h" || arg == "--help" {
			printQueryUsage(stdout)
			return opts, 0, true
		}
		if arg == "--" {
			rest := args[i+1:]
			if len(rest) == 0 {
				break
			}
			if opts.hasArg || len(rest) > 1 {
				return fail("unexpected argument %q", rest[len(rest)-1])
			}
			opts.queryArg = rest[0]
			opts.hasArg = true
			break
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--file", "-f"); matched {
			if missing {
				return fail("%s requires a value", arg)
			}
			if opts.hasFile {
				return fail("duplicate -f/--file flag")
			}
			opts.filePath = v
			opts.hasFile = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--saved"); matched {
			if missing {
				return fail("--saved requires a value")
			}
			if opts.hasSaved {
				return fail("duplicate --saved flag")
			}
			opts.savedName = v
			opts.hasSaved = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--edit"); matched {
			if missing {
				return fail("--edit requires a value")
			}
			if opts.hasEdit {
				return fail("duplicate --edit flag")
			}
			opts.editName = v
			opts.hasEdit = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--format"); matched {
			if missing {
				return fail("--format requires a value")
			}
			opts.format = strings.ToLower(strings.TrimSpace(v))
			opts.formatSet = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--page-size"); matched {
			if missing {
				return fail("--page-size requires a value")
			}
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n <= 0 {
				return fail("invalid --page-size %q (must be a positive integer)", v)
			}
			opts.pageSize = n
			opts.pageSet = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--cursor"); matched {
			if missing {
				return fail("--cursor requires a value")
			}
			if strings.TrimSpace(v) == "" {
				return fail("--cursor requires a non-empty cursor token")
			}
			opts.cursor = v
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--host"); matched {
			if missing {
				return fail("--host requires a value")
			}
			if opts.hostSet {
				return fail("duplicate --host flag")
			}
			v = strings.TrimSpace(v)
			if v == "" {
				return fail("--host requires a non-empty host name")
			}
			opts.host = v
			opts.hostSet = true
			continue
		}
		if v, matched, missing := takeRequiredFlagValue(args, &i, "--confirm"); matched {
			if missing {
				return fail("--confirm requires a confirmation fingerprint")
			}
			opts.confirm = strings.TrimSpace(v)
			opts.confirmSet = true
			continue
		}
		switch arg {
		case "--list":
			opts.listSaved = true
		case "--json":
			opts.jsonFlag = true
		case "--all-pages":
			opts.allPages = true
		case "--local":
			if opts.localOnly {
				return fail("duplicate --local flag")
			}
			opts.localOnly = true
		default:
			if strings.HasPrefix(arg, "-") {
				return fail("unknown flag %q", arg)
			}
			if opts.hasArg {
				return fail("unexpected argument %q", arg)
			}
			opts.queryArg = arg
			opts.hasArg = true
		}
	}

	// Validate format flags.
	if opts.jsonFlag {
		if opts.formatSet && opts.format != "json" {
			return fail("cannot combine --json with --format %s", opts.format)
		}
		opts.format = "json"
		opts.formatSet = true
	}
	if !opts.formatSet {
		opts.format = "table"
	}
	switch opts.format {
	case "table", "json", "csv":
	default:
		return fail("invalid --format %q (expected table, json, or csv)", opts.format)
	}

	// Ensure mutually exclusive modes.
	modes := 0
	for _, active := range []bool{opts.hasArg, opts.hasFile, opts.hasSaved, opts.listSaved, opts.hasEdit} {
		if active {
			modes++
		}
	}
	if modes > 1 {
		return fail("specify only one of query argument, -f/--file, --saved, --list, or --edit")
	}

	if opts.localOnly && (opts.listSaved || opts.hasEdit) {
		return fail("--local is only valid when running a query")
	}
	if opts.hostSet && (opts.listSaved || opts.hasEdit) {
		return fail("--host is only valid when running a query")
	}
	if opts.hostSet && opts.localOnly && !strings.EqualFold(opts.host, "local") {
		return fail("cannot combine --local with --host %s", opts.host)
	}
	if opts.listSaved {
		if opts.pageSet || opts.cursor != "" || opts.allPages || opts.confirmSet {
			return fail("--list cannot be combined with paging or --confirm flags")
		}
		return opts, 0, false
	}
	if opts.hasEdit {
		if opts.pageSet || opts.cursor != "" || opts.allPages || opts.confirmSet || opts.formatSet || opts.jsonFlag {
			return fail("--edit cannot be combined with execution or format flags")
		}
		return opts, 0, false
	}

	if opts.confirmSet && opts.confirm == "" {
		return fail("--confirm requires a non-empty confirmation fingerprint from a preview")
	}
	if opts.allPages && opts.cursor != "" {
		return fail("cannot combine --all-pages with --cursor")
	}
	if opts.confirmSet && (opts.allPages || opts.cursor != "" || opts.pageSet) {
		return fail("--confirm cannot be combined with paging flags (--page-size, --cursor, --all-pages)")
	}

	return opts, 0, false
}

func loadQueryInput(opts queryCLIOptions, stdin io.Reader, stderr io.Writer) (string, int, bool) {
	var (
		raw string
		err error
	)
	switch {
	case opts.hasArg:
		if len(opts.queryArg) > queryfile.MaxBytes {
			fmt.Fprintf(stderr, "ax query: query exceeds maximum size of %d bytes\n", queryfile.MaxBytes)
			return "", 2, false
		}
		if !utf8.ValidString(opts.queryArg) || strings.ContainsRune(opts.queryArg, '\x00') {
			fmt.Fprintln(stderr, "ax query: query must be valid UTF-8 without NUL bytes")
			return "", 2, false
		}
		raw = opts.queryArg
	case opts.hasFile:
		if opts.filePath == "-" {
			raw, err = readBoundedQuery(stdin, "stdin")
		} else {
			raw, err = readQueryFilePath(opts.filePath)
		}
		if err != nil {
			fmt.Fprintf(stderr, "ax query: %v\n", err)
			if errors.Is(err, queryfile.ErrInvalidQuery) || errors.Is(err, queryfile.ErrTooLarge) {
				return "", 2, false
			}
			return "", 1, false
		}
	case opts.hasSaved:
		raw, err = queryfile.Load(opts.savedName)
		if err != nil {
			fmt.Fprintf(stderr, "ax query: saved query %q: %v\n", opts.savedName, err)
			if errors.Is(err, queryfile.ErrInvalidName) {
				return "", 2, false
			}
			return "", 1, false
		}
	default:
		if stdin == nil || isTerminalReader(stdin) {
			fmt.Fprintln(stderr, "ax query: provide a query string, -f FILE, --saved NAME, or pipe a query on stdin (see ax query --help)")
			return "", 2, false
		}
		raw, err = readBoundedQuery(stdin, "stdin")
		if err != nil {
			fmt.Fprintf(stderr, "ax query: %v\n", err)
			if errors.Is(err, queryfile.ErrInvalidQuery) || errors.Is(err, queryfile.ErrTooLarge) {
				return "", 2, false
			}
			return "", 1, false
		}
	}

	if strings.TrimSpace(raw) == "" {
		fmt.Fprintln(stderr, "ax query: query must not be empty")
		return "", 2, false
	}
	stored := opts.hasSaved || (opts.hasFile && opts.filePath != "-")
	if f, ok := stdin.(*os.File); !opts.hasArg && !stored && ok {
		info, err := f.Stat()
		stored = err == nil && info.Mode().IsRegular()
	}
	if stored {
		if err := config.CheckStoredAXQL(raw); err != nil {
			fmt.Fprintf(stderr, "ax query: %v\n", err)
			return "", 2, false
		}
	}
	return raw, 0, true
}

func readQueryFilePath(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsRune(path, '\x00') {
		return "", fmt.Errorf("%w: invalid file path", queryfile.ErrInvalidQuery)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%w: %s is a directory", queryfile.ErrInvalidQuery, path)
	}
	return readBoundedQuery(f, path)
}

func readBoundedQuery(r io.Reader, label string) (string, error) {
	data, err := io.ReadAll(io.LimitReader(r, queryfile.MaxBytes+1))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", label, err)
	}
	if len(data) > queryfile.MaxBytes {
		return "", fmt.Errorf("%w: %s exceeds %d bytes", queryfile.ErrTooLarge, label, queryfile.MaxBytes)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: %s must be valid UTF-8 without NUL bytes", queryfile.ErrInvalidQuery, label)
	}
	return string(data), nil
}

func isTerminalReader(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func runQueryList(format string, stdout, stderr io.Writer) int {
	names, err := queryfile.List()
	if err != nil {
		fmt.Fprintf(stderr, "ax query: list saved queries: %v\n", err)
		return 1
	}
	if names == nil {
		names = []string{}
	}
	switch format {
	case "json":
		if err := writeExactJSON(stdout, map[string]any{"queries": names}); err != nil {
			fmt.Fprintf(stderr, "ax query: encode output: %v\n", err)
			return 1
		}
	case "csv":
		cw := csv.NewWriter(stdout)
		if err := cw.Write([]string{"name"}); err != nil {
			fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
			return 1
		}
		for _, name := range names {
			if err := cw.Write([]string{name}); err != nil {
				fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
				return 1
			}
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
			return 1
		}
	default:
		for _, name := range names {
			fmt.Fprintln(stdout, name)
		}
	}
	return 0
}

func runQueryEdit(name string, stdin io.Reader, stdout, stderr io.Writer) int {
	if err := queryfile.ValidateName(name); err != nil {
		fmt.Fprintf(stderr, "ax query: %v\n", err)
		return 2
	}

	existing, loadErr := queryfile.Load(name)
	existed := true
	if loadErr != nil {
		if !errors.Is(loadErr, os.ErrNotExist) {
			fmt.Fprintf(stderr, "ax query: cannot edit saved query %q: %v\n", name, loadErr)
			return 1
		}
		existed = false
		existing = ""
	}

	if err := config.CheckStoredAXQL(existing); err != nil {
		fmt.Fprintf(stderr, "ax query: %v\n", err)
	}
	edited, err := queryfile.Edit(context.Background(), name, existing, func(cmd *exec.Cmd) error {
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
		return cmd.Run()
	})
	if err != nil {
		fmt.Fprintf(stderr, "ax query: %v\n", err)
		return 1
	}

	if !existed && strings.TrimSpace(edited) == "" {
		fmt.Fprintln(stderr, "ax query: empty query; not saved")
		return 0
	}
	if existed && edited == existing {
		fmt.Fprintln(stderr, "ax query: no changes")
		return 0
	}
	if strings.TrimSpace(edited) == "" {
		fmt.Fprintln(stderr, "ax query: edited query is empty; saved query unchanged")
		return 1
	}
	if err := queryfile.Save(name, edited, true); err != nil {
		fmt.Fprintf(stderr, "ax query: save query %q: %v\n", name, err)
		return 1
	}
	fmt.Fprintf(stdout, "saved query %s\n", name)
	if err := config.CheckStoredAXQL(edited); err != nil {
		fmt.Fprintf(stderr, "ax query: saved but not runnable: %v\n", err)
	}
	return 0
}

func runQueryAllPages(ctx context.Context, svc *service.Service, queryText string, opts queryCLIOptions, stdout, stderr io.Writer) int {
	return runQueryAllPagesWith(ctx, queryText, opts, stdout, stderr, func(ctx context.Context, req service.AXQLRequest) (service.AXQLResponse, error) {
		return svc.AXQL(ctx, req, true)
	})
}

func validCLIKey(k string) bool {
	return k != "" && strings.TrimSpace(k) == k
}

func runQueryAllPagesWith(
	ctx context.Context,
	queryText string,
	opts queryCLIOptions,
	stdout, stderr io.Writer,
	execPage func(context.Context, service.AXQLRequest) (service.AXQLResponse, error),
) int {
	var (
		cursor   string
		seen     = map[string]bool{}
		seenKeys = map[string]bool{}
		combined service.AXQLResponse
		received int
		csvBuf   bytes.Buffer
		cw       *csv.Writer
	)
	if opts.format == "csv" {
		cw = csv.NewWriter(&csvBuf)
	}

	for page := 1; page <= maxAllQueryPages; page++ {
		resp, err := execPage(ctx, service.AXQLRequest{
			Query:          queryText,
			Host:           opts.host,
			PageSize:       opts.pageSize,
			Cursor:         cursor,
			LocalOnly:      opts.localOnly,
			OwnerHistory:   true,
			AllowCallerMux: true,
		})
		if err != nil {
			return failQueryErr(opts.format, stdout, stderr, err)
		}

		if page == 1 {
			// UPDATE/CREATE previews or non-paged responses return immediately without looping.
			if resp.Preview != "" || resp.Applied > 0 || resp.Kind == string(axql.StmtUpdate) || resp.Kind == string(axql.StmtCreate) {
				if err := writeQueryResponse(stdout, stderr, opts.format, resp); err != nil {
					fmt.Fprintf(stderr, "ax query: write output: %v\n", err)
					return 1
				}
				return 0
			}
			combined = resp
			combined.Rows = make([][]any, 0, len(resp.Rows))
			combined.Keys = make([]string, 0, len(resp.Keys))
			combined.SessionKeys = nil
			if cw != nil {
				if err := cw.Write(resp.Columns); err != nil {
					fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
					return 1
				}
			}
		} else if !slices.Equal(resp.Columns, combined.Columns) || !slices.Equal(resp.ColumnTypes, combined.ColumnTypes) ||
			resp.Kind != combined.Kind || resp.Entity != combined.Entity || resp.Aggregated != combined.Aggregated ||
			resp.Host != combined.Host || resp.Total != combined.Total || !resp.SnapshotAt.Equal(combined.SnapshotAt) {
			fmt.Fprintln(stderr, "ax query: paging snapshot changed across pages; re-run query")
			return 1
		}
		received += len(resp.Rows)
		if resp.Total < 0 || resp.HasMore != (resp.NextCursor != "") || resp.HasMore != (received < resp.Total) ||
			received > resp.Total || (resp.HasMore && len(resp.Rows) == 0) || len(resp.Keys) != len(resp.Rows) {
			fmt.Fprintln(stderr, "ax query: incomplete or inconsistent result page; re-run query")
			return 1
		}
		if len(resp.Columns) > 0 {
			for _, row := range resp.Rows {
				if len(row) != len(resp.Columns) {
					fmt.Fprintln(stderr, "ax query: incomplete or inconsistent result page; re-run query")
					return 1
				}
			}
		}
		for _, k := range resp.Keys {
			if !validCLIKey(k) || seenKeys[k] {
				fmt.Fprintln(stderr, "ax query: incomplete or inconsistent result page; re-run query")
				return 1
			}
			seenKeys[k] = true
		}
		if !resp.Aggregated && axql.HasSessionOwner(resp.Entity) {
			if len(resp.SessionKeys) != len(resp.Rows) {
				fmt.Fprintln(stderr, "ax query: incomplete or inconsistent result page; re-run query")
				return 1
			}
			for _, sk := range resp.SessionKeys {
				if !validCLIKey(sk) {
					fmt.Fprintln(stderr, "ax query: incomplete or inconsistent result page; re-run query")
					return 1
				}
			}
		} else if len(resp.SessionKeys) != 0 {
			fmt.Fprintln(stderr, "ax query: unexpected session_keys on non-owning or grouped result page; re-run query")
			return 1
		}

		if cw != nil {
			if err := writeCSVRows(cw, resp.Rows); err != nil {
				fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
				return 1
			}
		} else {
			combined.Rows = append(combined.Rows, resp.Rows...)
			combined.Keys = append(combined.Keys, resp.Keys...)
			if len(resp.SessionKeys) > 0 {
				combined.SessionKeys = append(combined.SessionKeys, resp.SessionKeys...)
			}
		}

		if resp.NextCursor == "" {
			if cw != nil {
				cw.Flush()
				if err := cw.Error(); err != nil {
					fmt.Fprintf(stderr, "ax query: write csv: %v\n", err)
					return 1
				}
				if _, err := io.Copy(stdout, &csvBuf); err != nil {
					fmt.Fprintf(stderr, "ax query: write output: %v\n", err)
					return 1
				}
				combined.NextCursor = ""
				combined.HasMore = false
				combined.ExpiresAt = time.Time{}
				writeQuerySidecarNotes(stderr, combined)
				return 0
			}
			combined.NextCursor = ""
			combined.HasMore = false
			combined.ExpiresAt = time.Time{}
			if len(combined.Keys) == 0 {
				combined.Keys = nil
			}
			if len(combined.SessionKeys) == 0 {
				combined.SessionKeys = nil
			}
			if err := writeQueryResponse(stdout, stderr, opts.format, combined); err != nil {
				fmt.Fprintf(stderr, "ax query: write output: %v\n", err)
				return 1
			}
			return 0
		}

		if seen[resp.NextCursor] {
			fmt.Fprintln(stderr, "ax query: paging cursor repeated; aborting")
			return 1
		}
		seen[resp.NextCursor] = true
		cursor = resp.NextCursor
	}

	fmt.Fprintf(stderr, "ax query: exceeded maximum page limit (%d)\n", maxAllQueryPages)
	return 1
}

func writeQueryResponse(stdout, stderr io.Writer, format string, resp service.AXQLResponse) error {
	switch format {
	case "json":
		if resp.Columns == nil {
			resp.Columns = []string{}
		}
		if resp.Rows == nil {
			resp.Rows = [][]any{}
		}
		return writeExactJSON(stdout, resp)

	case "csv":
		cw := csv.NewWriter(stdout)
		if len(resp.Columns) > 0 {
			if err := cw.Write(resp.Columns); err != nil {
				return err
			}
			if err := writeCSVRows(cw, resp.Rows); err != nil {
				return err
			}
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			return err
		}
		writeQuerySidecarNotes(stderr, resp)
		return nil

	default: // "table"
		if len(resp.Columns) > 0 {
			if err := writeQueryTable(stdout, resp.Columns, resp.Rows); err != nil {
				return err
			}
		}
		if resp.Host != "" && resp.Preview == "" {
			if len(resp.Columns) > 0 {
				if _, err := fmt.Fprintln(stdout); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintf(stdout, "Host: %s\n", sanitizeTableText(resp.Host)); err != nil {
				return err
			}
		}
		if resp.Preview != "" {
			if len(resp.Columns) > 0 {
				if _, err := fmt.Fprintln(stdout); err != nil {
					return err
				}
			}
			if resp.Host != "" {
				if _, err := fmt.Fprintf(stdout, "Host: %s\n", sanitizeTableText(resp.Host)); err != nil {
					return err
				}
			}
			if _, err := fmt.Fprintln(stdout, sanitizeTableText(resp.Preview)); err != nil {
				return err
			}
			if resp.Applied == 0 && resp.Confirm != "" {
				if _, err := fmt.Fprintf(stdout, "Confirm: %s\nRe-run with --confirm %s to apply.\n", resp.Confirm, resp.Confirm); err != nil {
					return err
				}
			}
		}
		if resp.NextCursor != "" {
			fmt.Fprintf(stderr, "ax query: showing %d of %d rows; next page: --cursor %s\n", len(resp.Rows), resp.Total, resp.NextCursor)
		}
		return nil
	}
}

func writeQuerySidecarNotes(stderr io.Writer, resp service.AXQLResponse) {
	if resp.Host != "" {
		fmt.Fprintf(stderr, "ax query: host: %s\n", sanitizeTableText(resp.Host))
	}
	if resp.Preview != "" {
		fmt.Fprintf(stderr, "ax query: %s\n", sanitizeTableText(resp.Preview))
		if resp.Applied == 0 && resp.Confirm != "" {
			fmt.Fprintf(stderr, "ax query: confirm fingerprint: %s\n", resp.Confirm)
		}
	}
	if resp.NextCursor != "" {
		fmt.Fprintf(stderr, "ax query: showing %d of %d rows; next page: --cursor %s\n", len(resp.Rows), resp.Total, resp.NextCursor)
	}
}

func writeExactJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func writeCSVRows(cw *csv.Writer, rows [][]any) error {
	for _, row := range rows {
		rec := make([]string, len(row))
		for i, cell := range row {
			rec[i] = formatExactCSVValue(cell)
		}
		if err := cw.Write(rec); err != nil {
			return err
		}
	}
	return nil
}

func formatExactCSVValue(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return strconv.FormatFloat(f, 'g', -1, 32)
		}
		return strconv.FormatFloat(f, 'f', -1, 32)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case time.Time:
		if x.IsZero() {
			return ""
		}
		return x.UTC().Format(time.RFC3339Nano)
	default:
		return fmt.Sprint(x)
	}
}

func writeQueryTable(w io.Writer, columns []string, rows [][]any) error {
	colCount := len(columns)
	widths := make([]int, colCount)
	headers := make([]string, colCount)
	for i, c := range columns {
		headers[i] = sanitizeTableText(c)
		widths[i] = utf8.RuneCountInString(headers[i])
	}

	rendered := make([][]string, len(rows))
	for rIdx, row := range rows {
		line := make([]string, colCount)
		for cIdx := range colCount {
			if cIdx < len(row) {
				line[cIdx] = sanitizeTableText(formatExactCSVValue(row[cIdx]))
			}
			if wLen := utf8.RuneCountInString(line[cIdx]); wLen > widths[cIdx] {
				widths[cIdx] = wLen
			}
		}
		rendered[rIdx] = line
	}

	writeLine := func(cells []string) error {
		var b strings.Builder
		for i, cell := range cells {
			if i > 0 {
				b.WriteString("  ")
			}
			b.WriteString(cell)
			if i < colCount-1 {
				if pad := widths[i] - utf8.RuneCountInString(cell); pad > 0 {
					b.WriteString(strings.Repeat(" ", pad))
				}
			}
		}
		b.WriteByte('\n')
		_, err := io.WriteString(w, b.String())
		return err
	}

	if err := writeLine(headers); err != nil {
		return err
	}
	seps := make([]string, colCount)
	for i, width := range widths {
		seps[i] = strings.Repeat("-", max(width, 1))
	}
	if err := writeLine(seps); err != nil {
		return err
	}
	for _, line := range rendered {
		if err := writeLine(line); err != nil {
			return err
		}
	}
	return nil
}

// sanitizeTableText prevents control characters, newlines, and terminal escape
// sequences in untrusted row data from altering terminal state during table rendering.
func sanitizeTableText(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == 0x1b:
			b.WriteString(`\x1b`)
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func failQueryErr(format string, stdout, stderr io.Writer, err error) int {
	if ae, ok := service.AsAXQLError(err); ok && (ae.Category == service.AXQLErrPartial || ae.Applied > 0 || len(ae.Failed) > 0) {
		if len(ae.Failed) > 0 {
			fmt.Fprintf(stderr, "ax query: %s (applied=%d, failed=%d: %s)\n", ae.Error(), ae.Applied, len(ae.Failed), strings.Join(ae.Failed, ", "))
		} else {
			fmt.Fprintf(stderr, "ax query: %s (applied=%d, failed=0)\n", ae.Error(), ae.Applied)
		}
		if format == "json" {
			_ = writeExactJSON(stdout, struct {
				Code    service.AXQLErrorCategory `json:"code"`
				Error   string                    `json:"error"`
				Applied int                       `json:"applied"`
				Failed  []string                  `json:"failed,omitempty"`
			}{
				Code:    ae.Category,
				Error:   ae.Error(),
				Applied: ae.Applied,
				Failed:  ae.Failed,
			})
		}
		return 1
	}
	fmt.Fprintf(stderr, "ax query: %v\n", err)
	if _, ok := axql.AsError(err); ok {
		return 2
	}
	if errors.Is(err, service.ErrInvalidInput) {
		return 2
	}
	return 1
}

func printQueryUsage(w io.Writer) {
	_, _ = io.WriteString(w, `ax query: run SQLite SELECTs and guarded AXQL actions on AgentSwitch snapshots

Usage:
  ax query [flags] 'SELECT ...'
  ax query [flags] -f FILE
  ax query [flags] --saved NAME
  cat query.axql | ax query [flags]
  ax query --list [--format table|json|csv]
  ax query --edit NAME

Tables and read-only views:
  Tables: hosts, locations (path, kind parent|concrete), sessions (location),
          messages, session_locations (one row per verified live attachment)
  Views:  session_activity (latest transcript turns), location_occupancy, host_summary
  Every source has one id. Session IDs are local IDs here, host/id for peer reads.
  Join messages.session_id or session_locations.session_id to sessions.id, and
  location_id or preferred_location_id to locations.id. Views share the base id.
  Replace old key and *_key columns in saved SQL; AX does not rewrite files.
  One read-only SQLite SELECT (including WITH, JOIN, GROUP BY, AVG, windows,
  subqueries, UNION, CASE and JSON). AXQL adds AGO, UTC durations, ILIKE, bare
  %term% and QUALIFY. No database files, PRAGMA, ATTACH or arbitrary writes.
  LIKE/ILIKE: '%term%' is a pattern. % matches any length; _ matches one character.
  Use = for literal text or LIKE '%100!%%' ESCAPE '!' to find a literal 100%.
  Bare %term% uses backslash escapes. Try LOWER(description) LIKE '%release%'.

Query sources (choose one; maximum size 8 KiB):
  QUERY                    inline AXQL statement (use -- before statements starting with --)
  -f, --file FILE          read AXQL query from FILE (- reads stdin)
  --saved NAME             run saved query from <config dir>/queries/NAME.axql
  stdin                    read query from piped/redirected stdin when no source flag is given

Conversation search (read-only; scoped callers need transcript:read):
  ax query --local 'SELECT id, last_user_message FROM session_activity ORDER BY last_user_timestamp DESC LIMIT 20'
  ax query --local "SELECT session_id, timestamp, content FROM messages WHERE role = 'assistant' AND content LIKE %release% ORDER BY timestamp DESC LIMIT 10"
  A user turn may be delegated. Filter origin = 'human' (or last_user_origin = 'human') to exclude unknown senders.
  Any query referencing messages or session_activity (including JOINs) requires transcript:read.

Saved queries:
  --list                   list saved query names (without .axql extension)
  --edit NAME              edit or create NAME.axql (up to 8 KiB) in your native editor
                           (VISUAL, then EDITOR, then nvim, vim, vi, nano; no shell interpolation)
  Review legacy LIKE before running files, saved queries, old drafts or presets.
  Use = or ESCAPE, or prefix reviewed SQL with /* ax:sqlite */ and save again.
  In ax pick, press ; (keys.query) or click AX | AXQL to switch modes.
  [axql] editor = "auto" tries nvim (0.10+), vim, vi, nano, then builtin.
  Choose one name to pin it. Check the header for the active editor.
  Neovim loads your config. :w saves the draft, :q closes, :q! discards edits.
  Vim/vi (:wq) and nano (Ctrl-O Enter Ctrl-X) return to AX for review on Unix.
  In Neovim or builtin, Shift-Enter/Ctrl-R runs the statement or selection.
  In builtin, Ctrl-X opens an external editor. Check PATH if startup fails.
  J/K moves down/up between visible editor, results and detail without wrapping.
  Use NORMAL in builtin and Neovim. This replaces join/lookup only in the AXQL
  Neovim buffer. Vim/vi/nano own keys until exit. Ctrl-D/U scrolls detail from results.
  Results: hjkl moves by cell, 0/$ to column edges, g/G to page edges, v selects
  a page rectangle, V selects columns across all active SELECT pages (extend
  with h/l; row limits and 4 MiB copy cap apply). y copies the cell or selection
  with tabs and newlines. On a pending write, y without selection opens review.
  Rendered detail: hjkl moves, 0/$ to line edges, g/G to ends, v selects characters and
  V selects lines. y copies. Esc clears a selection in either pane.
  In results, e hides/shows the editor; a applies eligible rows across all pages
  to AX. Esc or click the count to clear.

Host scope:
  Inventory defaults to this host and reachable authorized peers. Unavailable peers
  are omitted. Transcript queries stay local unless you select one peer.
  --host NAME              target a specific host ('local' or a configured peer host)
                           (for remote CREATE/UPDATE, equivalent to SQL ON '<host>')
  Remote UPDATE uses the same host/id as SELECT; check preview keys.
  Remote writes and transcript queries require matching AXQL schemas.
  --local                  query only this host without contacting peers
                           (repeat --local with --cursor or --confirm)
  Read-only hosts includes disconnected machines since AX began recording verified contacts.
  History never supplies addresses. --local returns only the local row.

Output and paging:
  --format FMT             output format: table (default), json, or csv
  --json                   shorthand for --format json
  --page-size N            maximum rows per page
  --cursor TOKEN           continue from the next_cursor of a previous page
  --all-pages              fetch and combine all pages atomically into a single output
  JSON entity "query" is inspection-only. A column type of "unknown" means
  dynamic values; inspect each cell, including null. Never infer owners from aliases.

Write safety:
  CREATE LOCATION and UPDATE (status, metadata name/group/labels/archived, or location)
  preview changes first. Placement can resume stopped Sessions; metadata and status
  updates never stop harnesses or modify transcripts. Review the destination and
  affected Sessions, and confirm each statement separately. Use 'tmux::axql_test' to
  specify a mux. Placement needs WHERE or ORDER BY ... LIMIT; status/metadata need WHERE.
  DELETE FROM sessions or locations removes local AX records only, never native
  transcripts or live work. Use exact id literals with = or IN in
  WHERE. Only stopped saved Sessions and unused closed concrete Locations qualify.
  --confirm TOKEN          apply the exact preview once, with the same query and host scope
                           (remote writes use node-ID-pinned axqlr1. confirmation tokens;
                           on partial apply failure, exits nonzero with applied count and failed keys)

Examples:
  ax query --local "WITH active AS (SELECT harness FROM sessions WHERE live) SELECT DISTINCT harness FROM active"
  ax query "SELECT DISTINCT harness FROM sessions"
  ax query "SELECT id, harness, location, status FROM sessions WHERE live = true ORDER BY updated_timestamp DESC"
  ax query --local "SELECT * FROM sessions WHERE updated_timestamp < CURRENT_DATE()-3 LIMIT 10;"
  ax query "SELECT s.id, l.path, sl.preferred FROM sessions s JOIN session_locations sl ON s.id = sl.session_id JOIN locations l ON sl.location_id = l.id"
  ax query "SELECT harness, COUNT(*) AS n, AVG(context_pct) AS avg_ctx FROM sessions GROUP BY harness ORDER BY n DESC"
  ax query "SELECT path, mux, session_count, shell_only FROM location_occupancy WHERE kind = 'concrete' AND live = true"
  ax query "SELECT name, status, session_count, live_session_count, location_count FROM host_summary"
  ax query "SELECT name,status,first_seen,last_seen FROM hosts ORDER BY last_seen DESC;"
  ax query -f stale.axql --format csv --all-pages
  ax query --saved active --format json --page-size 50
  ax query --local "DELETE FROM sessions WHERE id = 'FULL_ID' AND NOT live"
  ax query --local "DELETE FROM locations WHERE id = 'EXACT_ID'"
  ax query --local "CREATE LOCATION 'axql_test';"
  ax query --local "UPDATE sessions SET location = 'axql_test' ORDER BY created_timestamp ASC LIMIT 5;"
  ax query --local "UPDATE sessions SET group = 'backend', labels = 'env=prod' WHERE harness = 'codex'"
  ax query "UPDATE sessions SET group = 'release' ON 'devbox' WHERE harness = 'codex'"
  ax query "UPDATE sessions SET status = 'archived' WHERE live = false AND updated_timestamp < AGO('30d')"
  ax query --confirm TOKEN "UPDATE sessions SET status = 'archived' WHERE live = false AND updated_timestamp < AGO('30d')"
`)
}
