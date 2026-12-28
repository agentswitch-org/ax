package app

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/agentswitch-org/ax/internal/clipboard"
	"github.com/agentswitch-org/ax/internal/finder"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/retention"
	"github.com/agentswitch-org/ax/internal/service"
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
	copyMode := os.Getenv("AX_TERN_COPY")
	if copyMode != "" {
		if v.InventoryErr != nil {
			return currentReport{}, v.InventoryErr
		}
		p, err := mux.TernCopySource(v.Inventory)
		if err != nil {
			return currentReport{}, err
		}
		key := v.OriginKey()
		if key != "" {
			owner := v.Inventory.LiveSessions[key]
			if owner.PID != p.PID || owner.ID != p.ID || owner.Location.Key() != p.Location.Key() {
				return currentReport{}, errors.New("Tern Session owner changed")
			}
		}
		last = copyMode == "prompt" && p.Shell() && !p.Managed && p.Agent == "" && p.SessionID == "" && p.Tag == "" && key == ""
	}
	report := func(s session.Session, source string) currentReport {
		return currentReport{ID: v.SessionID(s), Source: source, Harness: s.Harness, Title: s.Title,
			Name: s.Name, Dir: s.Dir, Live: source == "origin" || v.Meta[session.Key(s)].State == state.Live}
	}
	// A tool belongs to the supervised child, not its viewers. The launch
	// environment may be absent or refer to the Session before /new.
	var ancestors []int
	owns := func(pid int) bool {
		if ancestors == nil {
			ancestors = live.CallerAncestors()
		}
		return slices.Contains(ancestors, pid)
	}
	var managed *session.Session
	for i := range v.Sessions {
		s := &v.Sessions[i]
		if copyMode != "" || s.Host != "" || s.ManagedRun == nil || s.ManagedRun.PID <= 1 || !owns(s.ManagedRun.PID) {
			continue
		}
		if managed != nil {
			return currentReport{}, errors.New("ambiguous managed Session origin")
		}
		managed = s
	}
	if managed != nil {
		info, ok, err := localManaged(*managed)
		if err != nil || !ok || info.PID != managed.ManagedRun.PID || !currentID(info.ID) {
			return currentReport{}, errManagedChanged
		}
		return report(*managed, "origin"), nil
	}
	if key := v.OriginKey(); key != "" {
		p := v.Inventory.LiveSessions[key]
		id := p.SessionID
		verified := p.SessionVerified && !p.Shell()
		if native := v.OMPViews[key].NativeID; native != "" {
			// The inventory deliberately keeps the pane handle. Only report
			// the observed UUID to a descendant of the actual writer.
			p = v.Inventory.LiveSessions[native]
			id = service.ObservedOMP(v.Inventory, v.InventoryErr, v.OMPViews, native)
			pid := p.PID
			if mux.ZellijOMPViewCandidate(p) {
				pid = live.OMPOwners()[id].PID
			}
			verified = id == key && owns(pid)
		} else if verified && mux.IsOMPPane(p) {
			verified = mux.VerifiedOMP(p, id)
		}
		if verified && currentID(id) {
			for _, s := range v.Sessions {
				if session.Key(s) != key || v.SessionID(s) != id || s.Managed != p.Managed {
					continue
				}
				if p.Managed {
					info, ok, err := localManaged(s)
					if err != nil || !ok || !slices.Contains(info.Clients, p.PID) {
						return currentReport{}, errManagedChanged
					}
				}
				return report(s, "origin"), nil
			}
		}
	}
	if last {
		if s, ok := v.LastOpenedSession(); ok && currentID(v.SessionID(s)) {
			return report(s, "last_opened"), nil
		}
		return currentReport{}, errors.New("no origin or recent session")
	}
	if v.InventoryErr != nil {
		return currentReport{}, v.InventoryErr
	}
	return currentReport{}, errors.New("no verified Session in the current pane")
}

func currentID(id string) bool {
	return id != "" && !strings.HasPrefix(id, "pane-") && !strings.HasPrefix(id, "proc-")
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
