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
	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

// A newly tagged Target is not ready for input until Pi or omp reports its UUID.
// Check the cheap process record before scanning the entire mux inventory.
func waitForRoutedLaunch(ctx context.Context, m mux.Multiplexer, id, paneID string) (mux.Pane, error) {
	p, _, err := waitForRoutedLaunchOwner(ctx, m, id, paneID, "", false)
	return p, err
}

func waitForRoutedLaunchOwner(ctx context.Context, m mux.Multiplexer, id, paneID, launchKey string, requireInitial bool) (mux.Pane, broker.Info, error) {
	inspector, ok := m.(mux.Inspector)
	if !ok {
		return mux.Pane{}, broker.Info{}, fmt.Errorf("cannot verify Session %s without a Location inventory", id)
	}
	var (
		found     mux.Pane
		foundInfo broker.Info
	)
	timedOut, err := pollUntil(ctx, 8*time.Second, 60*time.Millisecond, func(context.Context) (bool, error) {
		info, managed := broker.Lookup(id)
		var entry live.Entry
		if launchKey != "" {
			if !managed {
				return false, nil
			}
			if info.ID != id || info.LaunchID != id || info.RunID == "" || info.PID <= 1 || info.LaunchKey != launchKey || (requireInitial && !info.InitialLaunch) {
				return false, ErrRunChanged
			}
			if !managedRouteReady(info) || len(info.Clients) == 0 {
				return false, nil
			}
		} else {
			entry, _ = live.Lookup(id)
			if entry.PID == 0 && !managed {
				return false, nil
			}
			if managed && (!managedRouteReady(info) || len(info.Clients) == 0) {
				return false, nil
			}
		}
		inv, invErr := inspector.Inventory()
		if invErr != nil {
			return false, nil
		}
		for _, p := range inv.Panes {
			if !p.Location.IsTarget() || (paneID != "" && stripCompositePrefix(p.ID) != stripCompositePrefix(paneID)) {
				continue
			}
			if managed {
				if !p.Managed || !p.SessionVerified || p.Dead || p.SessionID != id || !slices.Contains(info.Clients, p.PID) {
					continue
				}
				current, ok := broker.Lookup(id)
				if !ok {
					return false, nil
				}
				if current.ID != id || current.RunID != info.RunID || current.PID != info.PID ||
					(launchKey != "" && (current.LaunchID != id || current.LaunchKey != launchKey || (requireInitial && !current.InitialLaunch))) {
					return false, ErrRunChanged
				}
				if !managedRouteReady(current) || !slices.Contains(current.Clients, p.PID) {
					return false, nil
				}
				found, foundInfo = p, current
				return true, nil
			}
			if !p.Managed && p.PID == entry.PID && verifiedRoutedSession(p, id) {
				found = p
				return true, nil
			}
		}
		return false, nil
	})
	if timedOut {
		if ctx.Err() != nil {
			return mux.Pane{}, broker.Info{}, ctx.Err()
		}
		return mux.Pane{}, broker.Info{}, fmt.Errorf("harness did not confirm Session %s; check the opened Location before starting another Session", id)
	}
	return found, foundInfo, err
}

// WaitForDetachedRoute confirms the native Session ID on the new supervisor.
func WaitForDetachedRoute(ctx context.Context, info broker.Info) error {
	timedOut, err := pollUntil(ctx, 8*time.Second, 60*time.Millisecond, func(context.Context) (bool, error) {
		if !managedRouteReady(info) {
			return false, nil
		}
		if current, ok := broker.Lookup(info.ID); ok && current.RunID == info.RunID {
			return true, nil
		}
		return false, fmt.Errorf("managed Session %q changed before confirming its route", info.ID)
	})
	if timedOut {
		return fmt.Errorf("harness did not confirm Session %q; check it before retrying: %w", info.ID, err)
	}
	return err
}

func managedRouteReady(info broker.Info) bool {
	if cmp.Or(info.Format, info.Harness) == "omp" {
		return live.OMPOwners()[info.ID].PID == info.PID
	}
	launch, active := live.PiRoute(info.PID)
	return active == info.ID && (info.LaunchID == "" || launch == info.LaunchID)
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
