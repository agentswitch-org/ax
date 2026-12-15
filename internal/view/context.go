package view

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/models"
	"github.com/agentswitch-org/ax/internal/session"
)

type contextReading struct {
	used, limit int
	pressure    float64 // negative if unknown; never sort by the rounded label
}

func readContext(s session.Session, db models.DB, m RowMeta) contextReading {
	var screenLimit int
	if m.ScreenContext != "" {
		p, window, _ := strings.Cut(m.ScreenContext, "/")
		screenLimit = parseContextWindow(window)
		if value, ok := strings.CutSuffix(p, "%"); ok {
			if n, err := strconv.ParseFloat(value, 64); err == nil && n >= 0 && !math.IsInf(n, 0) {
				// Pi reports a rounded percentage and window together. Don't mix
				// its live reading with the token count from an earlier turn.
				return contextReading{limit: screenLimit, pressure: n / 100}
			}
		}
	}
	modelLimit := 0
	if info, ok := db.Lookup(s.Model); ok {
		modelLimit = info.Context
	}
	limit := cmp.Or(s.CtxWindow, screenLimit, modelLimit)
	if s.CtxTok <= 0 || limit <= 0 {
		return contextReading{pressure: -1}
	}
	return contextReading{used: s.CtxTok, limit: limit, pressure: float64(s.CtxTok) / float64(limit)}
}

// ContextUsage returns the rounded context-window percentage (0..100) and
// resolved token window for s, matching the TUI ctx and ctx_ratio columns.
func ContextUsage(s session.Session, db models.DB, m RowMeta) (pct, limit int, ok bool) {
	r := readContext(s, db, m)
	if r.pressure < 0 {
		return 0, 0, false
	}
	p := int(math.Round(100 * r.pressure))
	if p < 0 {
		p = 0
	} else if p > 100 {
		p = 100
	}
	return p, r.limit, true
}

func parseContextWindow(text string) int {
	scale := 1.0
	if len(text) > 0 {
		switch text[len(text)-1] {
		case 'k', 'K':
			text, scale = text[:len(text)-1], 1e3
		case 'm', 'M':
			text, scale = text[:len(text)-1], 1e6
		}
	}
	n, err := strconv.ParseFloat(text, 64)
	if err != nil || !(n > 0 && n*scale < math.MaxInt) {
		return 0
	}
	return int(math.Round(n * scale))
}

func (r contextReading) fraction(key string) float64 {
	if key == "ctx_ratio" && r.limit <= 0 {
		return -1
	}
	return r.pressure
}

func contextMetric(key string, s session.Session, db models.DB, m RowMeta) (string, float64) {
	r := readContext(s, db, m)
	f := r.fraction(key)
	if f < 0 {
		return "", f
	}
	if key == "ctx" {
		return fmt.Sprintf("%.0f%%", 100*f), f
	}
	used := compactContextCount(r.used)
	if r.used == 0 {
		// Keep estimates in thousands; a rounded footer isn't an exact count.
		used = contextThousands(float64(r.limit) * f)
	}
	return used + "/" + compactContextCount(r.limit), f
}

func compactContextCount(n int) string {
	if n < 1000 {
		return strconv.Itoa(n)
	}
	return contextThousands(float64(n))
}

func contextThousands(n float64) string {
	k := int(math.Round(n / 1000))
	if k > 0 && k%1000 == 0 {
		return strconv.Itoa(k/1000) + "M"
	}
	return strconv.Itoa(k) + "K"
}
