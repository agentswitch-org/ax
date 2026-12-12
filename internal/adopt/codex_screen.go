package adopt

import (
	"github.com/google/uuid"
	"regexp"
	"strings"
)

// Match the TUI's own controls at the bottom of the *visible* screen. Neither
// prose mentioning a model nor an empty composer is a request for feedback.
var codexFooter = regexp.MustCompile(`(?i)^(gpt-[a-z0-9][a-z0-9._-]*|o[1-9][a-z0-9._-]*) (default|none|minimal|low|medium|high|xhigh) · (?:~|/|[A-Z]:\\)`)

var codexWorkingLine = regexp.MustCompile(`^[•◦] .+ \((?:[0-9]+h )?(?:[0-9]+m )?[0-9]+s [•·] esc to interrupt\)(?: [•·] .+)?$`)

func codexScreen(screen string) modelSample {
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	last := strings.TrimSpace(lines[len(lines)-1])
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
	for _, part := range strings.Split(footer, " · ") {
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
		footer = strings.TrimPrefix(footer, sample.threadID+" · ")
	}
	if m := codexFooter.FindStringSubmatch(footer); m != nil {
		sample.model = strings.ToLower(m[1])
	}
	return sample
}
