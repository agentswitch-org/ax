package app

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
)

func (a App) Convert(args []string) {
	host, rest, _, routeErr := routeHostErr(args, func(s string) bool { return s == "--to" || s == "--dir" }, false)
	exitOnError(routeErr, 2, "ax convert:")
	if host != "" {
		a.remoteVerb("convert", host, rest, false)
		return
	}
	var target, dir string
	var allowLoss, jsonOut bool
	pos, err := parseFlags(rest, map[string]any{"--to": &target, "--dir": &dir, "--allow-loss": &allowLoss, "--json": &jsonOut}, true)
	exitOnError(err, 2, "ax convert:")
	if len(pos) != 1 || target == "" {
		exitOnError(fmt.Errorf("usage: ax convert <id> --to <harness> [--dir <path>] [--allow-loss] [--json]"), 2, "ax:")
	}
	id := pos[0]
	cfg := loadConfig()
	harnesses := harnessByName(cfg.Harnesses)
	h, ok := harnesses[target]
	if !ok {
		exitOnError(fmt.Errorf("unknown destination harness %q", target), 2, "ax convert:")
	}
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
	c, err := convert.Load(harnesses[source.Harness].Format, *source)
	exitOnError(err, 1, "ax convert:")
	if dir != "" {
		c.Source.Dir, err = filepath.Abs(config.ExpandHome(dir))
		exitOnError(err, 1, "ax convert:")
	}
	result, err := convert.Write(c, h, allowLoss)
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
