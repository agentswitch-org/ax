package app

import (
	"cmp"
	"errors"
	"fmt"
	"os"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

var errArchiveLive = errors.New("live session requires --force")

func (a App) Archive(args []string)   { a.setArchived(args, "archive", true) }
func (a App) Unarchive(args []string) { a.setArchived(args, "unarchive", false) }

func (a App) setArchived(args []string, verb string, archived bool) {
	host, rest, err := dehostErr(args, true)
	exitOnError(err, 2, "ax "+verb+":")
	if host != "" {
		a.remoteVerb(verb, host, rest, false)
		return
	}
	force := false
	flags := map[string]any{}
	if archived {
		flags["--force"] = &force
	}
	ids, err := parseFlags(rest, flags, true)
	exitOnError(err, 2, "ax "+verb+":")
	if len(ids) == 0 {
		exitf(2, "ax %s: need one or more session ids", verb)
		return
	}
	cfg := loadConfig()
	sessions := session.Index(cfg)
	var discoveredLocs map[string]string
	if m := mux.ProbeForInventory(a.mux, cfg); m != nil && m.Active() {
		if discovered, locs, _, dErr := adopt.Discover(m, sessions, cfg.HarnessNames()); dErr == nil {
			sessions = discovered
			discoveredLocs = locs
		}
	}
	known := make(map[string]session.Session, len(sessions))
	for _, s := range sessions {
		known[s.ID] = s
	}
	var liveIDs map[string]bool
	if archived {
		liveIDs = live.LiveIDs()
		if discoveredLocs != nil {
			for id := range discoveredLocs {
				liveIDs[id] = true
			}
		} else {
			for id := range adopt.Locators(a.mux, sessions, cfg.HarnessNames()) {
				liveIDs[id] = true
			}
		}
		var openCode map[string]bool
		var grokOwners live.GrokOwners
		grokRead := false
		for _, s := range sessions {
			if s.Managed {
				liveIDs[s.ID] = true
			}
			if liveIDs[s.ID] {
				continue
			}
			format := cmp.Or(s.Format, s.Harness)
			switch {
			case format == "opencode" && s.Isolated:
				if openCode == nil {
					openCode = live.OpenCodeSessions()
				}
				if openCode[s.ID] {
					liveIDs[s.ID] = true
				}
			case format == "antigravity" && live.AntigravityOpen(s.Database, s.ID):
				liveIDs[s.ID] = true
			case format == "grok":
				if !grokRead {
					grokOwners = live.ReadGrokOwners(cfg.Harnesses)
					grokRead = true
				}
				if grokOwners.Running(s.ID) {
					liveIDs[s.ID] = true
				}
			}
		}
	}
	var failed int
	for _, raw := range ids {
		id := resolveIDFromSessions(raw, sessions)
		s, exists := known[id]
		if !exists && (archived || !meta.Load(id).Archived) {
			fmt.Fprintf(os.Stderr, "ax %s: no session %q\n", verb, raw)
			failed++
			continue
		}
		var err error
		if archived {
			err = archiveSession(s, force, liveIDs)
		} else {
			err = meta.SetArchived(id, false, s.ArchiveOwner)
		}
		if errors.Is(err, errArchiveLive) {
			fmt.Fprintf(os.Stderr, "ax archive: %s is live (use --force to archive anyway)\n", id)
			failed++
			continue
		} else if err != nil {
			fmt.Fprintf(os.Stderr, "ax %s: %s: %v\n", verb, id, err)
			failed++
			continue
		}
		if archived && s.Archived {
			fmt.Printf("already archived %s\n", id)
		} else {
			fmt.Printf("%sd %s\n", verb, id)
		}
	}
	if failed > 0 {
		exitFn(1)
	}
}

func archiveSession(s session.Session, force bool, liveIDs map[string]bool) error {
	if liveIDs[s.ID] && !force {
		return errArchiveLive
	}
	return meta.SetArchived(s.ID, true, s.ArchiveOwner)
}
