package harness

import (
	"cmp"
	"regexp"
	"slices"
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
	if p, ok := Lookup(harnessName).(LiveStatusParser); ok {
		return p.ParseScreenStatus(screen)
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
		out.Summary, out.Source = screen.Summary, cmp.Or(out.Source, screen.Source)
	}
	if out.Phase == "" && screen.Phase != "" {
		out.Phase, out.Source = screen.Phase, cmp.Or(out.Source, screen.Source)
	}
	switch {
	case waiting == "auth":
		out.Phase, out.Summary = "waiting_auth", cmp.Or(out.Summary, "Waiting for authentication")
	case waiting == "input":
		out.Phase, out.Summary = "waiting_input", cmp.Or(out.Summary, "Waiting for your input")
	case activity == "working":
		out.Phase = cmp.Or(out.Phase, "working")
		out.Summary = cmp.Or(out.Summary, "Working…")
		out.Source = cmp.Or(out.Source, "runtime")
	case screen.Phase == "":
		if len(out.Queued) == 0 {
			return session.LiveStatus{}
		}
		return session.LiveStatus{Queued: out.Queued, Source: "screen"}
	}
	if out.Source == "" && !out.Empty() {
		out.Source = "screen"
	}
	return out
}

func isBorderOrBlank(line string) bool {
	t := strings.TrimSpace(line)
	return t == "" || strings.Trim(t, " \t─━═┄┅┈┉┌┐└┘╭╮╰╯├┤┬┴┼│┃-_=") == ""
}

func isPromptLine(t string) bool {
	return t == ">" || slices.ContainsFunc([]string{"›", "❯", "> ", "┃ >", "│ >"}, func(p string) bool { return strings.HasPrefix(t, p) })
}

func isFooterChromeLine(t string) bool {
	low := strings.ToLower(t)
	return slices.ContainsFunc([]string{"context left", "for shortcuts", "shift+tab", "press up to edit queued", "tab to queue"}, func(s string) bool { return strings.Contains(low, s) })
}

func trimSpinnerPrefix(t string) (string, bool) {
	runes := []rune(strings.TrimSpace(t))
	if len(runes) < 2 {
		return t, false
	}
	r0 := runes[0]
	if !((r0 >= '⠋' && r0 <= '⣿') || strings.ContainsRune("•●✳✢✶✻✽◐◓◑◒⟳", r0)) {
		return t, false
	}
	rest := strings.TrimSpace(string(runes[1:]))
	return rest, rest != ""
}

func clipRunes(s string, maxLen int) string {
	if r := []rune(s); len(r) > maxLen {
		return strings.TrimSpace(string(r[:maxLen-1])) + "…"
	}
	return s
}

func cleanStatusLine(raw string) string {
	s := statusTimeRe.ReplaceAllString(statusSuffixRe.ReplaceAllString(strings.TrimSpace(raw), ""), "")
	return clipRunes(strings.TrimSpace(strings.TrimRight(s, "·• ")), 96)
}

func extractQueuedText(t string) (string, bool) {
	for _, pref := range []string{"↳ ", "↳", "Queued:", "Queued message:", "Follow-up:", "Steering:", "Pending:"} {
		rest, ok := strings.CutPrefix(t, pref)
		if !ok {
			continue
		}
		rest = strings.TrimSpace(rest)
		// Some harnesses prefix the queue's keyboard hint just like a message.
		switch strings.ToLower(rest) {
		case "option+up to edit all queued messages", "alt+up to edit all queued messages":
			return "", false
		}
		if rest != "" && !isFooterChromeLine(rest) {
			return clipRunes(rest, 140), true
		}
	}
	return "", false
}

func parseGenericScreenStatus(screen string) session.LiveStatus {
	clean := ansiEscapeRe.ReplaceAllString(strings.ReplaceAll(screen, "\r\n", "\n"), "")
	rawLines := strings.Split(clean, "\n")
	end := len(rawLines)
	for end > 0 && isBorderOrBlank(rawLines[end-1]) {
		end--
	}
	if end == 0 {
		return session.LiveStatus{}
	}
	window := rawLines[max(0, end-20):end]

	promptIdx := len(window)
	for i := len(window) - 1; i >= 0; i-- {
		if isPromptLine(strings.TrimSpace(window[i])) {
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
	var statusText, phase string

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
				if cleaned := cleanStatusLine(rest); cleaned != "" {
					statusText, phase = cleaned, "working"
					if strings.HasPrefix(strings.ToLower(cleaned), "think") {
						phase = "thinking"
					}
				}
			}
			continue
		}
		if hasInterruptHint {
			if cleaned := cleanStatusLine(t); cleaned != "" {
				statusText, phase = cleaned, "working"
			}
		}
	}

	if statusText == "" && len(queued) == 0 {
		return session.LiveStatus{}
	}
	return session.LiveStatus{Phase: phase, Summary: statusText, Queued: queued, Source: "screen"}
}

func looksLikeLiveActivity(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" {
		return false
	}
	first := low
	if idx := strings.IndexFunc(low, func(r rune) bool { return !unicode.IsLetter(r) }); idx >= 0 {
		first = low[:idx]
	}
	switch first {
	case "working", "thinking", "reasoning", "exploring", "reading", "editing", "writing", "running",
		"searching", "checking", "building", "testing", "compacting", "planning", "analyzing", "reviewing",
		"fetching", "applying", "waiting", "generating", "updating", "installing", "cloning", "inspecting", "verifying":
		return true
	}
	return strings.HasSuffix(low, "...") || strings.HasSuffix(low, "…")
}
