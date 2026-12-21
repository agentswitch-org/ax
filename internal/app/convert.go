package app

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
)

const maxConvertIRBytes = 64 << 20

func (a App) Convert(args []string) {
	host, rest, _, routeErr := routeHostErr(args, func(s string) bool { return s == "--to" || s == "--dir" || s == "--name" }, false)
	exitOnError(routeErr, 2, "ax convert:")
	if host != "" {
		a.remoteVerb("convert", host, rest, false)
		return
	}
	var target, dir, name string
	var allowLoss, jsonOut, exportIR, importIR bool
	pos, err := parseFlags(rest, map[string]any{
		"--to":         &target,
		"--dir":        &dir,
		"--name":       &name,
		"--allow-loss": &allowLoss,
		"--json":       &jsonOut,
		"--export-ir":  &exportIR,
		"--import-ir":  &importIR,
	}, true)
	exitOnError(err, 2, "ax convert:")
	if exportIR && importIR {
		exitOnError(fmt.Errorf("cannot combine --export-ir and --import-ir"), 2, "ax convert:")
	}
	cfg := loadConfig()
	harnesses := harnessByName(cfg.Harnesses)
	if exportIR {
		if len(pos) != 1 {
			exitOnError(fmt.Errorf("usage: ax convert <id> --export-ir"), 2, "ax:")
		}
		source := resolveConvertSource(cfg, pos[0])
		c, loadErr := convert.LoadForFork(harnesses[source.Harness].Format, *source)
		exitOnError(loadErr, 1, "ax convert:")
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		exitOnError(enc.Encode(c), 1, "ax convert:")
		return
	}
	if importIR {
		if len(pos) != 0 || target == "" {
			exitOnError(fmt.Errorf("usage: ax convert --import-ir --to <harness> --dir <path> [--name <name>] [--allow-loss] [--json]"), 2, "ax:")
		}
		h, ok := harnesses[target]
		if !ok {
			exitOnError(fmt.Errorf("unknown destination harness %q", target), 2, "ax convert:")
		}
		raw, readErr := io.ReadAll(io.LimitReader(os.Stdin, maxConvertIRBytes+1))
		exitOnError(readErr, 1, "ax convert:")
		if len(raw) > maxConvertIRBytes {
			exitOnError(fmt.Errorf("conversation payload exceeds 64 MiB limit"), 1, "ax convert:")
		}
		var c convert.Conversation
		exitOnError(json.Unmarshal(raw, &c), 1, "ax convert:")
		if dir != "" {
			c.Source.Dir, err = filepath.Abs(config.ExpandHome(dir))
			exitOnError(err, 1, "ax convert:")
			if !config.DirExists(c.Source.Dir) {
				exitOnError(fmt.Errorf("directory does not exist: %s", c.Source.Dir), 1, "ax convert:")
			}
		}
		if strings.TrimSpace(name) != "" {
			c.Source.Name = strings.TrimSpace(name)
		}
		result, writeErr := convert.Write(c, h, allowLoss)
		if writeErr == nil && strings.TrimSpace(name) != "" {
			_ = meta.Update(result.ID, func(m *meta.Meta) {
				m.Name = strings.TrimSpace(name)
			})
		}
		emitConvertResult(result, writeErr, jsonOut)
		return
	}
	if len(pos) != 1 || target == "" {
		exitOnError(fmt.Errorf("usage: ax convert <id> --to <harness> [--dir <path>] [--allow-loss] [--json]"), 2, "ax:")
	}
	h, ok := harnesses[target]
	if !ok {
		exitOnError(fmt.Errorf("unknown destination harness %q", target), 2, "ax convert:")
	}
	source := resolveConvertSource(cfg, pos[0])
	c, err := convert.Load(harnesses[source.Harness].Format, *source)
	exitOnError(err, 1, "ax convert:")
	if dir != "" {
		c.Source.Dir, err = filepath.Abs(config.ExpandHome(dir))
		exitOnError(err, 1, "ax convert:")
	}
	result, err := convert.Write(c, h, allowLoss)
	if err == nil && strings.TrimSpace(name) != "" {
		_ = meta.Update(result.ID, func(m *meta.Meta) {
			m.Name = strings.TrimSpace(name)
		})
	}
	emitConvertResult(result, err, jsonOut)
}

func resolveConvertSource(cfg config.Config, id string) *session.Session {
	sessions := session.Index(cfg)
	id = resolveIDFromSessions(id, sessions)
	var source *session.Session
	for i := range sessions {
		if sessions[i].ID == id {
			if source != nil {
				exitOnError(fmt.Errorf("session ID %q occurs in multiple harnesses", id), 1, "ax convert:")
			}
			source = &sessions[i]
		}
	}
	if source == nil {
		exitOnError(fmt.Errorf("no session %q", id), 1, "ax convert:")
	}
	return source
}

func emitConvertResult(result convert.Result, err error, jsonOut bool) {
	if jsonOut {
		report := struct {
			convert.Result
			Error string `json:"error,omitempty"`
		}{Result: result}
		if err != nil {
			report.Error = err.Error()
		}
		exitOnError(json.NewEncoder(os.Stdout).Encode(report), 1, "ax convert:")
	} else {
		for _, group := range []struct {
			name string
			data map[string]int
		}{{"loss", result.Losses}, {"note", result.Notes}} {
			for _, reason := range slices.Sorted(maps.Keys(group.data)) {
				fmt.Fprintf(os.Stderr, "ax convert: %s: %s (%d)\n", group.name, reason, group.data[reason])
			}
		}
		if err == nil {
			fmt.Println(result.ID)
		}
	}
	exitOnError(err, 1, "ax convert:")
}
