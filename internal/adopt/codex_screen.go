package adopt

import (
	"regexp"
	"strings"

	"github.com/google/uuid"
)

// Match the TUI's own controls at the bottom of the *visible* screen. Neither
// prose mentioning a model nor an empty composer is a request for feedback.
var codexFooter = regexp.MustCompile(`(?i)^(gpt-[a-z0-9][a-z0-9._-]*|codex-[a-z0-9][a-z0-9._-]*|o[1-9][a-z0-9._-]*) (default|none|minimal|low|medium|high|xhigh) · (?:~|/|[A-Z]:\\)`)

var codexWorkingLine = regexp.MustCompile(`^[•◦] .+ \((?:[0-9]+h )?(?:[0-9]+m )?[0-9]+s [•·] esc to interrupt\)(?: [•·] .+)?$`)

var codexFooterBadgeRe = regexp.MustCompile(`(?i)^(?:⚠\s*[0-9]+\s+warnings?(?:\s+·\s+.*)?|[0-9]{1,3}%\s+(?:left|used))$`)

// StripCodexFooterBadgeCandidates returns progressive trimmed variants of a
// Codex footer line as trailing right-aligned warning or context badges are
// removed.
func StripCodexFooterBadgeCandidates(line string) []string {
	cur := strings.TrimSpace(line)
	if cur == "" {
		return nil
	}
	out := []string{cur}
	for {
		gapIdx := strings.LastIndex(cur, "  ")
		if gapIdx < 0 {
			return out
		}
		r := strings.TrimSpace(cur[gapIdx+2:])
		if r != "" && !codexFooterBadgeRe.MatchString(r) {
			return out
		}
		cur = strings.TrimSpace(cur[:gapIdx])
		if cur == "" {
			return out
		}
		out = append(out, cur)
	}
}

// StripCodexFooterBadge returns line with all trailing Codex footer badges removed.
func StripCodexFooterBadge(line string) string {
	cands := StripCodexFooterBadgeCandidates(line)
	if len(cands) == 0 {
		return line
	}
	return cands[len(cands)-1]
}

func codexScreen(screen string) modelSample {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
	bottom := strings.Join(strings.Fields(strings.Join(lines[max(0, len(lines)-14):], " ")), " ")
	if _, controls, found := strings.Cut(bottom, "Close it there and press R to continue here. r retry f fork "); found &&
		strings.Contains(bottom, "This conversation is open in another app") &&
		strings.HasPrefix(controls, "←/esc command center") &&
		(controls == "←/esc command center" || strings.HasSuffix(controls, "⌃c/q exit") || strings.HasSuffix(controls, "⌃t transcript")) {
		return modelSample{lockedElsewhere: true}
	}
	if strings.EqualFold(last, "Press enter to confirm or esc to cancel") {
		yes, no := false, false
		for _, l := range lines[max(0, len(lines)-10) : len(lines)-1] {
			option := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "›"))
			number, text, ok := strings.Cut(option, ". ")
			if !ok || len(number) != 1 || number[0] < '1' || number[0] > '9' {
				continue
			}
			yes = yes || text == "Yes, proceed (y)"
			no = no || text == "No, and tell Codex what to do differently (esc)"
		}
		return modelSample{input: yes && no}
	}
	// Detect Codex startup update / interactive choice modals (e.g. "Update available!"
	// with numbered options and "Press enter to continue") so AX flags the pane as
	// awaiting input instead of stalling or appearing idle.
	if strings.EqualFold(last, "Press enter to continue") || strings.Contains(strings.ToLower(last), "press enter to confirm") {
		hasUpdate, numbered := false, 0
		for _, l := range lines[max(0, len(lines)-14) : len(lines)-1] {
			tl := strings.TrimSpace(l)
			if strings.Contains(strings.ToLower(tl), "update available") || strings.Contains(strings.ToLower(tl), "do you want to update") {
				hasUpdate = true
			}
			option := strings.TrimSpace(strings.TrimPrefix(tl, "›"))
			if number, _, ok := strings.Cut(option, ". "); ok && len(number) == 1 && number[0] >= '1' && number[0] <= '9' {
				numbered++
			}
		}
		if hasUpdate && numbered >= 2 {
			return modelSample{input: true}
		}
	}
	composer := len(lines) - 1
	for ; composer >= max(0, len(lines)-7); composer-- {
		if strings.HasPrefix(strings.TrimSpace(lines[composer]), "›") {
			break
		}
	}
	if composer < max(0, len(lines)-7) {
		return modelSample{}
	}
	var sample modelSample
	for i := composer - 1; i >= max(0, composer-6); i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "└ ") {
			continue
		}
		sample.working = codexWorkingLine.MatchString(line)
		break
	}
	// Wide terminals right-align an optional warnings badge on this row.
	controls, _, _ := strings.Cut(last, "  ")
	footer := ""
	if end := len(lines) - 2; end > composer {
		rule := strings.TrimSpace(lines[end])
		if len(rule) >= 9 && strings.Trim(rule, "─") == "" && strings.TrimSpace(strings.Join(lines[composer+1:end], "")) == "" {
			footer = last
		}
	}
	if composer < len(lines)-2 && (controls == "? for shortcuts" || controls == "← for agents · ? for shortcuts") {
		footer = strings.TrimSpace(lines[len(lines)-2])
	}
	footerCandidates := StripCodexFooterBadgeCandidates(footer)
	footerLeft := StripCodexFooterBadge(footer)
	for _, part := range strings.Split(footerLeft, " · ") {
		id := strings.TrimSpace(part)
		if len(id) == 36 && uuid.Validate(id) == nil {
			if sample.threadID != "" {
				sample.threadID = ""
				break
			}
			sample.threadID = id
		}
	}
	if sample.threadID != "" {
		footerLeft = strings.TrimPrefix(footerLeft, sample.threadID+" · ")
	}
	if m := codexFooter.FindStringSubmatch(footerLeft); m != nil {
		sample.model = strings.ToLower(m[1])
		parts := strings.Split(footerLeft, " · ")
		if len(parts) >= 3 {
			if title := strings.TrimSpace(strings.Join(parts[2:], " · ")); title != "" {
				sample.threadTitle = title
			}
		}
	}
	seenTitles := map[string]bool{}
	for _, cand := range footerCandidates {
		c := cand
		if sample.threadID != "" {
			c = strings.TrimPrefix(c, sample.threadID+" · ")
		}
		if codexFooter.MatchString(c) {
			parts := strings.Split(c, " · ")
			if len(parts) >= 3 {
				if title := strings.TrimSpace(strings.Join(parts[2:], " · ")); title != "" && !seenTitles[title] {
					seenTitles[title] = true
					sample.threadTitles = append(sample.threadTitles, title)
				}
			}
		}
	}
	return sample
}
