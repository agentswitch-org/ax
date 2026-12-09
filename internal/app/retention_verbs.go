package app

import (
	"errors"
	"fmt"
	"os"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
)

var errArchiveLive = errors.New("live session requires --force")

func (a App) Archive(args []string)   { a.setArchived(args, "archive", true) }
func (a App) Unarchive(args []string) { a.setArchived(args, "unarchive", false) }

func (a App) setArchived(args []string, verb string, archived bool) {
	if host, rest := dehost(args); host != "" {
		a.remoteVerb(verb, host, rest, false)
		return
	}
	force := false
	flags := map[string]any{}
	if archived {
		flags["--force"] = &force
	}
	ids, err := parseFlags(args, flags, true)
	exitOnError(err, 2, "ax "+verb+":")
	if len(ids) == 0 {
		exitf(2, "ax %s: need one or more session ids", verb)
	}
	sessions := session.Index(loadConfig())
	wasArchived := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		wasArchived[s.ID] = s.Archived
	}
	var liveIDs map[string]bool
	if archived {
		liveIDs = live.LiveIDs()
	}
	var failed int
	for _, raw := range ids {
		id := resolveIDFromSessions(raw, sessions)
		var err error
		if archived {
			err = archiveSession(id, force, liveIDs)
		} else {
			err = meta.SetArchived(id, false)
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
		if archived && wasArchived[id] {
			fmt.Printf("already archived %s\n", id)
		} else {
			fmt.Printf("%sd %s\n", verb, id)
		}
	}
	if failed > 0 {
		os.Exit(1)
	}
}

func archiveSession(id string, force bool, liveIDs map[string]bool) error {
	if liveIDs[id] && !force {
		return errArchiveLive
	}
	return meta.SetArchived(id, true)
}
