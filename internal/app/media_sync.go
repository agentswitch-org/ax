package app

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	mediaSyncRecentAge   = 30 * 24 * time.Hour
	mediaSyncMaxSessions = 50
	mediaSyncTurnsSingle = 200
	mediaSyncTurnsBatch  = 100
)

type MediaSyncSummary struct {
	Staged   int `json:"staged"`
	Skipped  int `json:"skipped"`
	Sessions int `json:"sessions"`
}

type mediaSyncOptions struct {
	Config      config.Config
	ID          string
	Sessions    []session.Session
	LiveIDs     map[string]bool
	IsProtected func(string) bool
	Now         time.Time
}

func (a App) Media(args []string) {
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Println("usage: ax media sync [id] [--json]")
		return
	}
	if len(args) == 0 || args[0] != "sync" {
		exitf(2, "usage: ax media sync [id] [--json]")
		return
	}
	rest := args[1:]
	if len(rest) > 0 && (rest[0] == "--help" || rest[0] == "-h") {
		fmt.Println("usage: ax media sync [id] [--json]")
		return
	}
	jsonOut := false
	pos, err := parseFlags(rest, map[string]any{"--json": &jsonOut}, true)
	exitOnError(err, 2, "ax media sync:")
	if len(pos) > 1 {
		exitf(2, "ax media sync: unexpected argument %q", pos[1])
		return
	}
	targetID := ""
	if len(pos) == 1 {
		targetID = strings.TrimSpace(pos[0])
	}

	cfg := loadConfig()
	liveIDs := map[string]bool{}
	for id, entry := range live.Snapshot() {
		if live.Running(entry) {
			liveIDs[id] = true
		}
	}
	summary, err := syncLocalSessionMedia(mediaSyncOptions{
		Config: cfg, ID: targetID, Sessions: session.Index(cfg), LiveIDs: liveIDs, Now: time.Now(),
	})
	exitOnError(err, 1, "ax media sync:")

	if jsonOut {
		exitOnError(json.NewEncoder(os.Stdout).Encode(summary), 1, "ax media sync:")
		return
	}
	pluralSuffix := func(n int) string {
		if n == 1 {
			return ""
		}
		return "s"
	}
	fmt.Printf("staged %d media file%s (%d unchanged) across %d session%s\n",
		summary.Staged, pluralSuffix(summary.Staged), summary.Skipped, summary.Sessions, pluralSuffix(summary.Sessions))
}

func syncLocalSessionMedia(opts mediaSyncOptions) (MediaSyncSummary, error) {
	var summary MediaSyncSummary
	isProtected := opts.IsProtected
	if isProtected == nil {
		isProtected = service.IsProtectedMediaPath
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	var targets []session.Session
	turnLimit := mediaSyncTurnsBatch
	maxFiles := 32
	timeout := 3 * time.Second

	if opts.ID != "" {
		sess, err := resolveLocalMediaSyncSession(opts.ID, opts.Sessions)
		if err != nil {
			return summary, err
		}
		targets = []session.Session{sess}
		turnLimit = mediaSyncTurnsSingle
		maxFiles = 64
		timeout = 10 * time.Second
	} else {
		cutoff := now.Add(-mediaSyncRecentAge)
		for _, s := range opts.Sessions {
			if s.Host != "" || s.Archived || s.Dir == "" {
				continue
			}
			if !isProtected(s.Dir) {
				continue
			}
			if !s.Managed && !opts.LiveIDs[s.ID] && (s.Last.IsZero() || s.Last.Before(cutoff)) {
				continue
			}
			targets = append(targets, s)
		}
		slices.SortFunc(targets, func(a, b session.Session) int {
			return b.Last.Compare(a.Last)
		})
		if len(targets) > mediaSyncMaxSessions {
			targets = targets[:mediaSyncMaxSessions]
		}
	}

	for i, sess := range targets {
		summary.Sessions++
		turns := service.RecentNormTurns(opts.Config, sess, turnLimit)
		if len(turns) == 0 {
			continue
		}
		res, err := service.StageSessionMediaWithOptions(sess, turns, service.MediaStageOptions{
			IsProtected: isProtected,
			MaxFiles:    maxFiles,
			Timeout:     timeout,
			SkipPrune:   i > 0,
		})
		if err != nil {
			return summary, err
		}
		summary.Staged += res.Staged
		summary.Skipped += res.Skipped
	}
	return summary, nil
}

func resolveLocalMediaSyncSession(id string, sessions []session.Session) (session.Session, error) {
	matched, count := resolveLocalSession(id, sessions)
	switch {
	case count == 1:
		return matched, nil
	case count > 1:
		return session.Session{}, fmt.Errorf("session id %q is ambiguous (%d sessions match); use more characters", id, count)
	default:
		return session.Session{}, fmt.Errorf("session %q not found", id)
	}
}
