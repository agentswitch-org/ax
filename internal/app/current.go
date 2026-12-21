package app

import (
	"errors"
	"fmt"
	"os"

	"github.com/agentswitch-org/ax/internal/clipboard"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
)

type currentReport struct {
	ID      string `json:"id"`
	Source  string `json:"source"`
	Harness string `json:"harness"`
	Title   string `json:"title"`
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Live    bool   `json:"live"`
}

func resolveCurrent(v finder.View, last bool) (currentReport, error) {
	report := func(s session.Session, source string) currentReport {
		return currentReport{ID: v.SessionID(s), Source: source, Harness: s.Harness, Title: s.Title,
			Name: s.Name, Dir: s.Dir, Live: source == "origin" || v.Meta[session.Key(s)].State == state.Live}
	}
	if key := v.OriginKey(); key != "" {
		// Discovery may also associate a transcript by directory or launch
		// arguments. Only a confirmed pane identity can answer `current`.
		p := v.Inventory.LiveSessions[key]
		if p.SessionVerified && p.SessionID != "" && !p.Shell() {
			for _, s := range v.Sessions {
				if session.Key(s) == key && v.SessionID(s) == p.SessionID {
					return report(s, "origin"), nil
				}
			}
		}
	}
	if last {
		if s, ok := v.LastOpenedSession(); ok {
			return report(s, "last_opened"), nil
		}
		return currentReport{}, errors.New("no origin or recent session")
	}
	if v.InventoryErr != nil {
		return currentReport{}, v.InventoryErr
	}
	return currentReport{}, errors.New("no verified Session in the current pane")
}

func (a App) Current(args []string) {
	var last, yank, jsonOut bool
	rest, err := parseFlags(args, map[string]any{"--last": &last, "--yank": &yank, "--json": &jsonOut}, true)
	exitOnError(err, 2, "ax current:")
	if len(rest) != 0 {
		exitf(2, "usage: ax current [--last] [--yank] [--json]")
		return
	}
	r, err := resolveCurrent(a.listView("", retention.All, false), last)
	exitOnError(err, 1, "ax current:")
	if yank {
		exitOnError(clipboard.Copy(r.ID, os.Stderr), 1, "ax current: copy:")
	}
	if jsonOut {
		encodeReport(r)
	} else {
		fmt.Println(r.ID)
	}
}
