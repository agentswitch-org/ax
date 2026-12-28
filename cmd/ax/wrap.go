package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"golang.org/x/term"
)

// Native utilities must work even with a broken AX config. Exec the binary
// directly, never a shell alias, function, configured template or extension.
func shellCommand(argv []string) (harness.ShellRoute, error) {
	route, err := harness.ClassifyShell(argv, term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())))
	if err != nil || !route.Native {
		return route, err
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return route, err
	}
	return route, execReplace(path, argv, os.Environ())
}

func wrappedArgs(cfg config.Config, name string, route harness.ShellRoute) ([]string, error) {
	h, ok := harness.LookupConfig(cfg.Harnesses, name)
	if !ok || h.Format != route.Format {
		return nil, fmt.Errorf("expected the built-in %s harness; check your ax configuration", name)
	}
	if !route.Continue && route.Selector == "" {
		// LaunchNative consumes one AX delimiter. Keep the harness's own --.
		if len(route.Args) != 0 && route.Args[0] == "--" {
			return append([]string{name, "--"}, route.Args...), nil
		}
		return append([]string{name}, route.Args...), nil
	}
	for _, arg := range route.Args {
		flag, _, _ := strings.Cut(arg, "=")
		if flag == "--" {
			break
		}
		switch flag {
		case "--profile", "--agent-dir", "--session-dir", "--cwd", "--cd", "-C", "--project", "--server", "--remote", "--all", "--last":
			return nil, fmt.Errorf("cannot verify saved history with %s; use ax attach ID", flag)
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	id, err := shellSession(name, route, cwd, session.Index(cfg))
	if err != nil {
		return nil, fmt.Errorf("%s: %w; check ax list --all --json and use ax attach ID", name, err)
	}
	// An explicit empty override also avoids adding configured resume flags
	// (including permission changes) the bare command didn't request.
	words := make([]string, len(route.Args))
	for i, arg := range route.Args {
		words[i] = shell.QuotePosix(arg)
	}
	return []string{"attach", id, "--args", strings.Join(words, " ")}, nil
}

func shellSession(name string, route harness.ShellRoute, cwd string, rows []session.Session) (string, error) {
	key := route.Selector
	file := (name == "omp" || name == "pi" || name == "claude") && (strings.Contains(key, "/") || strings.HasSuffix(key, ".jsonl"))
	if file {
		if !filepath.IsAbs(key) {
			key = filepath.Join(cwd, key)
		}
		key = filepath.Clean(key)
	}
	var id string
	for i := range rows {
		s := &rows[i]
		if s.Host != "" || s.Harness != name || s.Subagent || s.NonAgent || s.ObservedOnly || s.LivePane != "" {
			continue
		}
		switch {
		case route.Continue:
			if s.Archived || s.Dir != cwd {
				continue
			}
		case file:
			if s.File != key {
				continue
			}
		case s.ID != key && !(route.Prefix && strings.HasPrefix(s.ID, key)):
			continue
		}
		if id != "" {
			return "", errors.New("ambiguous local Session")
		}
		id = s.ID
	}
	if id == "" || strings.HasPrefix(id, "-") || adopt.IsNativeID(id) || adopt.IsNonAgentID(id) {
		return "", errors.New("no matching local Session")
	}
	// Attach takes an unqualified ID. A second harness can index the same
	// UUID (especially Pi and OMP); never let index order choose the owner.
	for i := range rows {
		if rows[i].Host == "" && rows[i].ID == id && rows[i].Harness != name {
			return "", errors.New("Session ID shared by multiple harnesses")
		}
	}
	return id, nil
}
