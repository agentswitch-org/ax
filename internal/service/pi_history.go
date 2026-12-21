package service

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/adopt"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// A newly tagged Target is not ready for input until Pi or omp reports its UUID.
// Check the cheap process record before scanning the entire mux inventory.
func waitForRoutedLaunch(ctx context.Context, m mux.Multiplexer, id, paneID string) (mux.Pane, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return mux.Pane{}, fmt.Errorf("cannot verify Session %s without a Target inventory", id)
	}
	wait, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	for {
		entry, _ := live.Lookup(id)
		if entry.PID > 0 {
			if inv, err := inspector.Inventory(); err == nil {
				for _, p := range inv.Panes {
					if p.PID != entry.PID || !p.Location.IsTarget() || (paneID != "" && stripCompositePrefix(p.ID) != stripCompositePrefix(paneID)) {
						continue
					}
					if verifiedRoutedSession(p, id) {
						return p, nil
					}
				}
			}
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return mux.Pane{}, ctx.Err()
			}
			return mux.Pane{}, fmt.Errorf("harness did not confirm Session %s; check the opened Target before starting another Session", id)
		case <-time.After(60 * time.Millisecond):
		}
	}
}

// Only the foreground process with a fresh route can identify a Session
// before its transcript exists. A tmux tag or launch command alone cannot.
func verifiedRoutedSession(p mux.Pane, id string) bool {
	if id == "" || p.ID == "" || p.Dead || p.Shell() || !p.SessionVerified || p.SessionID != id {
		return false
	}
	if mux.IsOMPPane(p) {
		return mux.VerifiedOMP(p, id)
	}
	_, active := live.PiRoute(p.PID)
	return active == id
}

func piHistoryCandidate(pane session.Session, sessions []session.Session, verifiedID string) (session.Session, bool) {
	var only session.Session
	for _, s := range sessions {
		if s.Host != pane.Host || s.ID == "" || adopt.IsNativeID(s.ID) || s.LivePane != "" || cmp.Or(s.Format, s.Harness) != "pi" {
			continue
		}
		if verifiedID != "" {
			if s.ID == verifiedID {
				return s, true
			}
			continue
		}
		if pane.Dir == "" || s.Dir != pane.Dir || s.Subagent {
			continue
		}
		if only.ID != "" {
			return session.Session{}, false
		}
		only = s
	}
	return only, only.ID != "" && !only.Archived && (pane.Model == "" || pane.Model == only.Model)
}

func piVisibleText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '*' || r == '_' || r == '`' || r == '#' || r == '~' {
			return -1
		}
		return r
	}, s)
}

func piHistoryMatches(screen string, turns []session.Turn) bool {
	var recent strings.Builder
	for _, t := range turns[max(0, len(turns)-6):] {
		if t.Role == "user" || t.Role == "assistant" {
			recent.WriteString(piVisibleText(t.Text))
			recent.WriteByte('\n')
		}
		for _, item := range t.Trace {
			if item.Output != "" {
				recent.WriteString(piVisibleText(item.Output))
				recent.WriteByte('\n')
			}
		}
	}
	history := recent.String()
	seen := make(map[string]bool)
	matched := 0
	for line := range strings.SplitSeq(screen, "\n") {
		line = piVisibleText(line)
		if len(line) < 32 || seen[line] || strings.IndexFunc(line, unicode.IsLetter) < 0 {
			continue
		}
		if _, rest, found := strings.Cut(history, line); found {
			seen[line] = true
			matched += len(line)
			history = rest
			if len(seen) >= 2 && matched >= 128 {
				return true
			}
		}
	}
	return false
}

func (s *Service) piPaneHistory(cfg config.Config, p mux.Pane, screen string, limit int, tools bool) ([]session.Turn, bool) {
	var verified string
	if launch, active := live.PiRoute(p.PID); launch != "" {
		if active == "" || (p.SessionVerified && p.SessionID != active) {
			return nil, false
		}
		verified = active
	} else if p.SessionVerified {
		verified = p.SessionID
	}
	if verified == "" && screen == "" {
		return nil, false
	}
	pane := session.Session{Details: session.Details{Dir: p.Cwd, Model: p.ScreenModel}}
	saved, ok := piHistoryCandidate(pane, s.indexFn(cfg), verified)
	if !ok || (verified == "" && p.SessionID != "" && p.SessionID != saved.ID) {
		return nil, false
	}
	if verified != "" && !tools {
		return session.RecentTextForSession("pi", saved.ID, saved.File, limit, false), true
	}
	history := session.RecentTurnsWithTrace("pi", saved.ID, saved.File, saved.Database, saved.Isolated, max(limit, 6))
	if verified == "" && !piHistoryMatches(screen, history) {
		return nil, false
	}
	if !tools {
		return piTextOnly(history, limit), true
	}
	return history[max(0, len(history)-limit):], true
}

func piTextOnly(turns []session.Turn, limit int) []session.Turn {
	text := make([]session.Turn, 0, min(limit, len(turns)))
	for _, turn := range slices.Backward(turns) {
		if (turn.Role == "user" || turn.Role == "assistant" || turn.Role == "error") && turn.Text != "" {
			turn.Trace = nil
			text = append(text, turn)
			if len(text) == limit {
				break
			}
		}
	}
	slices.Reverse(text)
	return text
}
