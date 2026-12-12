package metrics

import (
	"fmt"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
)

type SessionMetric struct {
	ID              string        `json:"id"`
	Harness         string        `json:"harness"`
	Model           string        `json:"model"`
	Cost            float64       `json:"cost"`
	HasCost         bool          `json:"has_cost"`
	UsageIncomplete bool          `json:"usage_incomplete,omitempty"`
	InTok           int           `json:"in_tokens"`
	OutTok          int           `json:"out_tokens"`
	CacheRead       int           `json:"cache_read_tokens"`
	CacheWrite      int           `json:"cache_write_tokens"`
	Duration        time.Duration `json:"duration_ns"`
}

type Snapshot struct {
	Sessions []SessionMetric `json:"sessions"`
}

func Build(cfg config.Config, db models.DB) Snapshot {
	var snap Snapshot
	for _, s := range session.Index(cfg) {
		cost := view.Cost(s, db)
		hasCost := cost >= 0
		if !hasCost {
			cost = 0
		}
		snap.Sessions = append(snap.Sessions, SessionMetric{
			ID: s.ID, Harness: s.Harness, Model: s.Model,
			Cost:            cost,
			HasCost:         hasCost,
			UsageIncomplete: s.UsageIncomplete,
			InTok:           s.InTok,
			OutTok:          s.OutTok,
			CacheRead:       s.CacheReadT,
			CacheWrite:      s.CacheWriteT,
			Duration:        duration(s.Created, s.Last),
		})
	}
	return snap
}

func duration(start, end time.Time) time.Duration {
	if start.IsZero() || end.Before(start) {
		return 0
	}
	return end.Sub(start)
}

func RenderTable(snap Snapshot) string {
	var b strings.Builder
	fmt.Fprintf(&b, "SESSIONS  %d\n", len(snap.Sessions))
	fmt.Fprintf(&b, "%s %s %s %8s %8s %8s %8s %8s\n",
		view.Pad("ID", 38), view.Pad("HARNESS", 9), view.Pad("MODEL", 20), "COST", "IN", "OUT", "CACHE", "DUR")
	for _, s := range snap.Sessions {
		fmt.Fprintf(&b, "%s %s %s %8s %8s %8s %8s %8s\n",
			view.Pad(s.ID, 38), view.Pad(s.Harness, 9), view.Pad(view.Clip(s.Model, 20), 20), costCell(s.Cost, s.HasCost),
			view.HumanTok(s.InTok), view.HumanTok(s.OutTok),
			view.HumanTok(s.CacheRead+s.CacheWrite), view.HumanDuration(s.Duration))
	}

	return b.String()
}

func costCell(cost float64, hasCost bool) string {
	if !hasCost {
		return "-"
	}
	return view.CostShort(cost)
}

func RenderProm(snap Snapshot) string {
	var b strings.Builder

	var sessCost float64
	var sessIn, sessOut, sessCR, sessCW int
	for _, s := range snap.Sessions {
		if s.HasCost {
			sessCost += s.Cost
		}
		sessIn += s.InTok
		sessOut += s.OutTok
		sessCR += s.CacheRead
		sessCW += s.CacheWrite
	}
	fmt.Fprintln(&b, "# HELP ax_sessions_indexed Sessions ax has indexed across every configured harness.")
	fmt.Fprintln(&b, "# TYPE ax_sessions_indexed gauge")
	fmt.Fprintf(&b, "ax_sessions_indexed %d\n", len(snap.Sessions))
	fmt.Fprintln(&b, "# HELP ax_session_cost_dollars Summed cost of every indexed session.")
	fmt.Fprintln(&b, "# TYPE ax_session_cost_dollars gauge")
	fmt.Fprintf(&b, "ax_session_cost_dollars %g\n", sessCost)
	fmt.Fprintln(&b, "# HELP ax_session_tokens Summed session token usage by kind.")
	fmt.Fprintln(&b, "# TYPE ax_session_tokens gauge")
	tokens := [...]int{sessIn, sessOut, sessCR, sessCW}
	for i, kind := range [...]string{"in", "out", "cache_read", "cache_write"} {
		fmt.Fprintf(&b, "ax_session_tokens{kind=%q} %d\n", kind, tokens[i])
	}

	return b.String()
}
