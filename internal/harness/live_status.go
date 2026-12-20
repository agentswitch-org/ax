package harness

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/agentswitch-org/ax/internal/session"
)

type LiveStatusParser interface {
	ParseScreenStatus(screen string) session.LiveStatus
}

var (
	ansiEscapeRe   = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	statusSuffixRe = regexp.MustCompile(`\s*\((?:\d+[smh](?:\s+\d+[smh])*\s*[•·]\s*)?(?:esc|ctrl\+c|ctrl-c)\s+to\s+(?:interrupt|cancel|stop)[^)]*\)\s*$`)
	statusTimeRe   = regexp.MustCompile(`\s*\(\d+[smh](?:\s+\d+[smh])*\)\s*$`)
)

func ParseLiveScreenStatus(harnessName, screen string) session.LiveStatus {
	if strings.TrimSpace(screen) == "" {
		return session.LiveStatus{}
	}
	if a := Lookup(harnessName); a != nil {
		if p, ok := a.(LiveStatusParser); ok {
			return p.ParseScreenStatus(screen)
		}
	}
	return parseGenericScreenStatus(screen)
}

func MergeLiveStatus(transcript, screen session.LiveStatus, liveState, activity, waiting string) session.LiveStatus {
	if liveState != "live" {
		return session.LiveStatus{}
	}
	out := transcript
	if len(screen.Queued) > 0 {
		out.Queued = append([]string(nil), screen.Queued...)
	}
	if out.Summary == "" && screen.Summary != "" {
		out.Summary = screen.Summary
		if out.Source == "" {
			out.Source = screen.Source
		}
	}
	if out.Phase == "" && screen.Phase != "" {
		out.Phase = screen.Phase
		if out.Source == "" {
			out.Source = screen.Source
		}
	}
	if waiting == "auth" {
		out.Phase = "waiting_auth"
		if out.Summary == "" {
			out.Summary = "Waiting for authentication"
		}
	} else if waiting == "input" {
		out.Phase = "waiting_input"
		if out.Summary == "" {
			out.Summary = "Waiting for your input"
		}
	} else if activity == "working" {
		if out.Phase == "" {
			out.Phase = "working"
		}
		if out.Summary == "" {
			out.Summary = "Working…"
		}
		if out.Source == "" {
			out.Source = "runtime"
		}
	} else if activity != "working" && screen.Phase == "" {
		if len(out.Queued) == 0 {
			return session.LiveStatus{}
		}
		return session.LiveStatus{
			Queued: out.Queued,
			Source: "screen",
		}
	}
	if out.Source == "" && !out.Empty() {
		out.Source = "screen"
	}
	return out
}

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

func isBorderOrBlank(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return true
	}
	for _, r := range t {
		switch r {
		case ' ', '\t', '─', '━', '═', '┄', '┅', '┈', '┉', '┌', '┐', '└', '┘', '╭', '╮', '╰', '╯', '├', '┤', '┬', '┴', '┼', '│', '┃', '-', '_', '=':
		default:
			return false
		}
	}
	return true
}

func isPromptLine(t string) bool {
	return strings.HasPrefix(t, "›") ||
		strings.HasPrefix(t, "❯") ||
		strings.HasPrefix(t, "> ") ||
		t == ">" ||
		strings.HasPrefix(t, "┃ >") ||
		strings.HasPrefix(t, "│ >")
}

func isFooterChromeLine(t string) bool {
	low := strings.ToLower(t)
	if strings.Contains(low, "context left") || strings.Contains(low, "for shortcuts") || strings.Contains(low, "shift+tab") {
		return true
	}
	if strings.Contains(low, "press up to edit queued") || strings.Contains(low, "tab to queue") {
		return true
	}
	return false
}

func trimSpinnerPrefix(t string) (string, bool) {
	runes := []rune(strings.TrimSpace(t))
	if len(runes) < 2 {
		return t, false
	}
	r0 := runes[0]
	isSpin := (r0 >= '⠋' && r0 <= '⣿') || r0 == '•' || r0 == '●' || r0 == '✳' || r0 == '✢' || r0 == '✶' || r0 == '✻' || r0 == '✽' || r0 == '◐' || r0 == '◓' || r0 == '◑' || r0 == '◒' || r0 == '⟳'
	if !isSpin {
		return t, false
	}
	rest := strings.TrimSpace(string(runes[1:]))
	if rest == "" {
		return "", false
	}
	return rest, true
}

func cleanStatusLine(raw string) string {
	s := strings.TrimSpace(raw)
	s = statusSuffixRe.ReplaceAllString(s, "")
	s = statusTimeRe.ReplaceAllString(s, "")
	s = strings.TrimSpace(strings.TrimRight(s, "·• "))
	if len([]rune(s)) > 96 {
		r := []rune(s)
		s = strings.TrimSpace(string(r[:95])) + "…"
	}
	return s
}

func extractQueuedText(t string) (string, bool) {
	for _, pref := range []string{"↳ ", "↳", "Queued:", "Queued message:", "Follow-up:", "Steering:", "Pending:"} {
		if strings.HasPrefix(t, pref) {
			rest := strings.TrimSpace(strings.TrimPrefix(t, pref))
			// Some harnesses prefix the queue's keyboard hint just like a message.
			switch strings.ToLower(rest) {
			case "option+up to edit all queued messages", "alt+up to edit all queued messages":
				return "", false
			}
			if rest != "" && !isFooterChromeLine(rest) {
				if len([]rune(rest)) > 140 {
					r := []rune(rest)
					rest = strings.TrimSpace(string(r[:139])) + "…"
				}
				return rest, true
			}
		}
	}
	return "", false
}

func parseGenericScreenStatus(screen string) session.LiveStatus {
	clean := stripANSI(strings.ReplaceAll(screen, "\r\n", "\n"))
	rawLines := strings.Split(clean, "\n")
	end := len(rawLines)
	for end > 0 && isBorderOrBlank(rawLines[end-1]) {
		end--
	}
	if end == 0 {
		return session.LiveStatus{}
	}
	start := max(0, end-20)
	window := rawLines[start:end]

	promptIdx := len(window)
	for i := len(window) - 1; i >= 0; i-- {
		t := strings.TrimSpace(window[i])
		if isPromptLine(t) {
			promptIdx = i
			break
		}
	}
	scan := window[:promptIdx]
	if len(scan) == 0 {
		scan = window
	}
	if len(scan) > 12 {
		scan = scan[len(scan)-12:]
	}

	var queued []string
	seenQueued := map[string]bool{}
	var statusText string
	phase := ""

	for _, ln := range scan {
		t := strings.TrimSpace(ln)
		if isBorderOrBlank(t) || isFooterChromeLine(t) {
			continue
		}
		if q, ok := extractQueuedText(t); ok {
			if !seenQueued[q] && len(queued) < 6 {
				seenQueued[q] = true
				queued = append(queued, q)
			}
			continue
		}
		low := strings.ToLower(t)
		hasInterruptHint := strings.Contains(low, "esc to interrupt") || strings.Contains(low, "ctrl+c to interrupt") || strings.Contains(low, "ctrl-c to cancel")
		if rest, spun := trimSpinnerPrefix(t); spun {
			if hasInterruptHint || looksLikeLiveActivity(rest) {
				cleaned := cleanStatusLine(rest)
				if cleaned != "" {
					statusText = cleaned
					if strings.HasPrefix(strings.ToLower(cleaned), "think") {
						phase = "thinking"
					} else {
						phase = "working"
					}
				}
			}
			continue
		}
		if hasInterruptHint {
			cleaned := cleanStatusLine(t)
			if cleaned != "" {
				statusText = cleaned
				phase = "working"
			}
		}
	}

	if statusText == "" && len(queued) == 0 {
		return session.LiveStatus{}
	}
	return session.LiveStatus{
		Phase:   phase,
		Summary: statusText,
		Queued:  queued,
		Source:  "screen",
	}
}

func looksLikeLiveActivity(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	first := ""
	for i, r := range low {
		if !unicode.IsLetter(r) {
			first = low[:i]
			break
		}
		if i == len(low)-1 {
			first = low
		}
	}
	switch first {
	case "working", "thinking", "reasoning", "exploring", "reading", "editing", "writing", "running", "searching", "checking", "building", "testing", "compacting", "planning", "analyzing", "reviewing", "fetching", "applying", "waiting", "generating", "updating", "installing", "cloning", "inspecting", "verifying":
		return true
	}
	return strings.HasSuffix(low, "...") || strings.HasSuffix(low, "…")
}
