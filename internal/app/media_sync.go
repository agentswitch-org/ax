package app

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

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
	ID          string
	Sessions    []session.Session
	LiveIDs     map[string]bool
	IsProtected func(string) bool
	Now         time.Time
}

func (a App) Media(args []string) {
	if len(args) == 0 {
		exitf(2, "usage: ax media sync [id] [--json]")
		return
	}
	if args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Println("usage: ax media sync [id] [--json]")
		return
	}
	if args[0] != "sync" {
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
	sessions := session.Index(cfg)
	liveIDs := map[string]bool{}
	for id, entry := range live.Snapshot() {
		if live.Running(entry) {
			liveIDs[id] = true
		}
	}

	summary, err := syncLocalSessionMedia(mediaSyncOptions{
		ID:       targetID,
		Sessions: sessions,
		LiveIDs:  liveIDs,
		Now:      time.Now(),
	})
	exitOnError(err, 1, "ax media sync:")

	if jsonOut {
		exitOnError(json.NewEncoder(os.Stdout).Encode(summary), 1, "ax media sync:")
		return
	}
	fileWord := "files"
	if summary.Staged == 1 {
		fileWord = "file"
	}
	sessWord := "sessions"
	if summary.Sessions == 1 {
		sessWord = "session"
	}
	fmt.Printf("staged %d media %s (%d unchanged) across %d %s\n", summary.Staged, fileWord, summary.Skipped, summary.Sessions, sessWord)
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
			if !opts.LiveIDs[s.ID] && (s.Last.IsZero() || s.Last.Before(cutoff)) {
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
		turns := service.RecentNormTurns(sess, turnLimit)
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
	var matched session.Session
	count := 0
	for _, s := range sessions {
		if s.Host != "" {
			continue
		}
		if s.ID == id {
			return s, nil
		}
		if strings.HasPrefix(s.ID, id) {
			matched = s
			count++
		}
	}
	if count == 1 {
		return matched, nil
	}
	if count > 1 {
		return session.Session{}, fmt.Errorf("session id %q is ambiguous (%d sessions match); use more characters", id, count)
	}
	return session.Session{}, fmt.Errorf("session %q not found", id)
}
