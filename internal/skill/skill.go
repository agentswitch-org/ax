// Package skill makes the guide shipped in the ax executable discoverable to agents.
package skill

import (
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// Keep this loader stable. If it must change, recognize the exact previous
// release's bytes too; never treat a marker or filename alone as ownership.
//
//go:embed SKILL.md
var stub string

//go:embed guide.md
var guide string

const previousStub = "---\n" +
	"name: ax\n" +
	"description: Use the AX CLI to find and check coding-agent sessions, switch to a session, organize or move sessions, or hand a task to another running agent.\n" +
	"---\n" +
	"<!-- Installed by ax skill setup. Remove with ax skill remove. -->\n" +
	"\n" +
	"Read the operating guide from the installed `ax` executable. Check `ax help` for\n" +
	"`ax skill show`, then run `ax skill show`. If it isn't listed, use the commands\n" +
	"in `ax help` instead. Don't open the interactive picker to inspect sessions.\n"

// Both spellings shipped before the AXQL discovery pointer. Match their
// exact contents so setup can upgrade them without adopting edited skills.
const preQueryStub = "---\n" +
	"name: ax\n" +
	"description: Use ax when starting, resuming, managing, or checking coding-agent sessions, including requests to delegate work to Grok, Codex, Claude Code, Pi, OpenCode, or another harness, even when ax is not named.\n" +
	"---\n" +
	"<!-- Installed by ax skill setup. Remove with ax skill remove. -->\n\n" +
	"Before launching or delegating, check for `ax` and a live supported mux. When\n" +
	"both are available, manage the Session through ax in a visible mux Target.\n" +
	"Use a verified live Session or launch `ax <harness>` interactively there.\n" +
	"Never silently substitute a direct or headless run. Delegate only when asked.\n\n" +
	"Read the operating guide from the installed `ax` executable. Check `ax help` for\n" +
	"`ax skill show`, then run `ax skill show`. If it isn't listed, use the commands\n" +
	"in `ax help` instead. Don't open the interactive picker to inspect sessions.\n"

func preQueryUpperStub() string {
	return strings.NewReplacer("Use ax when", "Use AX when", "even when ax", "even when AX", "through ax in", "through AX in").Replace(preQueryStub)
}

// Shipped before user-facing Target nomenclature changed to Location.
const preLocationStub = "---\n" +
	"name: ax\n" +
	"description: Use ax when starting, resuming, managing, or checking coding-agent sessions, querying Sessions, Locations or hosts with AXQL, or delegating work to Grok, Codex, Claude Code, Pi, OpenCode, or another harness, even when ax is not named.\n" +
	"---\n" +
	"<!-- Installed by ax skill setup. Remove with ax skill remove. -->\n\n" +
	"Before launching or delegating, check for `ax` and a live supported mux. When\n" +
	"both are available, manage the Session through ax in a visible mux Target.\n" +
	"Use a verified live Session or launch `ax <harness>` interactively there.\n" +
	"Never silently substitute a direct or headless run. Delegate only when asked.\n\n" +
	"Read the operating guide from the installed `ax` executable. Check `ax help` for\n" +
	"`ax skill show`, then run `ax skill show`. If it isn't listed, use the commands\n" +
	"in `ax help` instead. Don't open the interactive picker to inspect sessions.\n" +
	"For AXQL discovery, scoped reads, paging and archive approval, see “Query with\n" +
	"AXQL” in `ax skill show`. Start with SELECT. Never auto-confirm or retry a write.\n"

// The last loader before Client terminology used Location instead of Target.
var preClientStub = strings.Replace(preLocationStub, "visible mux Target", "visible mux Location", 1)

const usage = `Usage:
  ax skill show                         Print the embedded operating guide
  ax skill setup [--dry-run] [--json]   Install discovery stubs for this user
  ax skill status [--json]              Inspect discovery paths without writing
  ax skill remove [--dry-run] [--json]  Remove only unmodified ax stubs
`

type result struct {
	Reader string `json:"reader"`
	Path   string `json:"path"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// Run is independent of AgentSwitch runtime state so even a broken config, missing
// harness, or unavailable remote host cannot hide the embedded guide.
func Run(args []string, out, stderr io.Writer) int {
	if len(args) == 0 || (len(args) == 1 && (args[0] == "help" || args[0] == "-h" || args[0] == "--help")) {
		fmt.Fprint(out, usage)
		return 0
	}
	cmd := args[0]
	flags := flag.NewFlagSet("ax skill "+cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { fmt.Fprint(stderr, usage) }
	var dry, asJSON bool
	switch cmd {
	case "setup", "remove":
		flags.BoolVar(&dry, "dry-run", false, "preview without writing")
		fallthrough
	case "status":
		flags.BoolVar(&asJSON, "json", false, "emit JSON")
	case "show":
	default:
		fmt.Fprintf(stderr, "ax skill: unknown subcommand %q\n%s", cmd, usage)
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "ax skill: unexpected argument %q\n%s", flags.Arg(0), usage)
		return 2
	}
	if cmd == "show" {
		_, err := io.WriteString(out, guide)
		return reportErr(stderr, err)
	}
	targets, err := discoveryPaths()
	if err != nil {
		return reportErr(stderr, err)
	}
	code := 0
	rows := make([]result, 0, len(targets))
	for _, t := range targets {
		r := result{Reader: t.reader, Path: filepath.Join(t.dir, "SKILL.md")}
		r.Status, err = manage(t, cmd, dry)
		if err != nil {
			r.Status, r.Detail, code = "error", err.Error(), 1
		} else if r.Status == "conflict" {
			r.Detail = "not an unmodified ax stub; left untouched"
			if cmd != "status" {
				code = 1
			}
		}
		rows = append(rows, r)
	}
	if asJSON {
		err = json.NewEncoder(out).Encode(rows)
	} else {
		for _, r := range rows {
			detail := r.Detail
			if detail != "" {
				detail = " (" + detail + ")"
			}
			if _, err = fmt.Fprintf(out, "%s: %s  %s%s\n", r.Reader, r.Status, r.Path, detail); err != nil {
				break
			}
		}
	}
	if err != nil {
		return reportErr(stderr, err)
	}
	return code
}

func reportErr(stderr io.Writer, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(stderr, "ax skill:", err)
	return 1
}

type target struct {
	reader, dir string
	detected    bool
}

func discoveryPaths() ([]target, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	if !filepath.IsAbs(home) {
		return nil, fmt.Errorf("user home must be an absolute path: %q", home)
	}
	claude := os.Getenv("CLAUDE_CONFIG_DIR")
	custom := claude != ""
	if !custom {
		claude = filepath.Join(home, ".claude")
	} else {
		if claude == "~" {
			claude = home
		} else if len(claude) > 1 && claude[0] == '~' && (claude[1] == '/' || claude[1] == '\\') {
			claude = filepath.Join(home, claude[2:])
		}
		if !filepath.IsAbs(claude) {
			return nil, fmt.Errorf("CLAUDE_CONFIG_DIR must be an absolute path: %q", claude)
		}
	}
	agy := filepath.Join(home, ".gemini", "antigravity-cli")
	return []target{
		{"shared (Codex, OpenCode, Pi)", filepath.Join(home, ".agents", "skills", "ax"), true},
		{"Claude Code", filepath.Join(claude, "skills", "ax"), custom || detected(claude, "claude")},
		{"Antigravity CLI", filepath.Join(agy, "skills", "ax"), detected(agy, "agy")},
	}, nil
}

func detected(dir, exe string) bool {
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return true
	}
	_, err := exec.LookPath(exe)
	return err == nil
}

func manage(t target, cmd string, dry bool) (string, error) {
	path := filepath.Join(t.dir, "SKILL.md")
	st, err := os.Lstat(t.dir)
	if errors.Is(err, os.ErrNotExist) {
		if !t.detected {
			return "not-detected", nil
		}
		if cmd != "setup" {
			return "missing", nil
		}
		if dry {
			return "would-install", nil
		}
		return "installed", install(t.dir, path)
	}
	if err != nil {
		return "", err
	}
	if !st.IsDir() { // Includes symlinks at the skill directory itself.
		return "conflict", nil
	}
	st, err = os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "conflict", nil // Don't adopt someone else's directory.
	}
	if err != nil {
		return "", err
	}
	if !st.Mode().IsRegular() || (st.Size() != int64(len(stub)) && st.Size() != int64(len(previousStub)) && st.Size() != int64(len(preQueryStub)) && st.Size() != int64(len(preLocationStub)) && st.Size() != int64(len(preClientStub))) {
		return "conflict", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	switch string(b) {
	case stub:
	case previousStub, preQueryStub, preQueryUpperStub(), preLocationStub, preClientStub:
		if cmd == "status" {
			return "outdated", nil
		}
		if cmd == "setup" {
			if dry {
				return "would-update", nil
			}
			return "updated", axdir.WriteFileAtomic(path, []byte(stub), 0600)
		}
	default:
		return "conflict", nil
	}
	if cmd != "remove" {
		return "current", nil
	}
	if dry {
		return "would-remove", nil
	}
	if err := os.Remove(path); err != nil {
		return "", err
	}
	// Preserve any sibling files the user added; never recursively remove.
	// SKILL.md is already removed; treat directory cleanup as best-effort.
	if entries, err := os.ReadDir(t.dir); err == nil && len(entries) == 0 {
		_ = os.Remove(t.dir)
	}
	return "removed", nil
}

func install(dir, path string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		_ = os.Remove(dir) // Only if still empty.
		return err
	}
	_, writeErr := f.WriteString(stub)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(path)
		_ = os.Remove(dir)
		return err
	}
	return nil
}
