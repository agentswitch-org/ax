package adopt

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
)

// Pi renders a cwd line, then usage + context, padding, and the active model.
// Read only the visible screen, never scrollback. Don't interpret arbitrary
// mentions of a model in prompts/output as metadata or as a Session identity.
var piStats = regexp.MustCompile(`^(?:(?:[↑↓RW][0-9.]+[kKmMbB]?|CH[0-9.]+%|\$[0-9.]+|\(sub\)) )*(?:[0-9.]+%|\?)/[0-9.]+[kKmMbB]?(?: \(auto\))?(?: • xp)?( {2,})(\([\w./:-]+\) )?([\w][\w./:+-]*)( • (?:thinking off|\w+))?$`)

func piFooterModel(screen, cwd string) string {
	if cwd == "" {
		return ""
	}
	short := cwd
	if home, err := os.UserHomeDir(); err == nil {
		if cwd == home {
			short = "~"
		} else if rest, ok := strings.CutPrefix(cwd, home+string(filepath.Separator)); ok {
			short = "~/" + filepath.ToSlash(rest)
		}
	}
	lines := strings.Split(strings.TrimSpace(screen), "\n")
	// At most one optional extension status line below the stats.
	for i := len(lines) - 1; i >= 1 && i >= len(lines)-2; i-- {
		dir := strings.TrimSpace(lines[i-1])
		dir, _, _ = strings.Cut(dir, " • ")
		if dir != cwd && dir != short && !strings.HasPrefix(dir, cwd+" (") && !strings.HasPrefix(dir, short+" (") {
			continue
		}
		m := piStats.FindStringSubmatch(strings.TrimSpace(lines[i]))
		if m == nil || m[3] == "no-model" || strings.HasSuffix(m[3], "...") {
			continue
		}
		// When space runs out Pi drops the provider, uses minimum padding
		// and silently clips the model. Don't turn a prefix into a model ID.
		if len(m[1]) == 2 && m[2] == "" && m[4] == "" {
			continue
		}
		return m[3]
	}
	return ""
}

// Match Pi's status widget at the top of its editor, not braille or the
// word Working in arbitrary output. Older releases put it just above the
// rule; newer ones can embed it inside that rule.
var piWorkingLine = regexp.MustCompile(`^[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] Working(?:\.{3}|…)?(?: \(esc to (?:cancel|interrupt)\))?$`)
var piWorkingBorder = regexp.MustCompile(`^── [⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏](?: Working(?:\.{3}|…)?)? ─+(?: ↑ [0-9]+ more ─+)?$`)
var piContext = regexp.MustCompile(`(?:^| )([0-9]+(?:\.[0-9]+)?%|\?)/([0-9]+(?:\.[0-9]+)?[kKmM]?)(?: |$)`)

func piIndicators(screen string) (working bool, ctx string) {
	lines := strings.Split(strings.TrimRight(screen, " \t\r\n"), "\n")
	for stats := len(lines) - 1; stats >= 3 && stats >= len(lines)-2; stats-- {
		footer := strings.TrimSpace(lines[stats])
		m := piContext.FindStringSubmatch(footer)
		if m == nil || !piStats.MatchString(footer) {
			continue
		}
		bottom := stats - 2
		border := strings.TrimSpace(lines[bottom])
		for _, mode := range []string{" INSERT", " NORMAL", " VISUAL", " REPLACE"} {
			border = strings.TrimSuffix(border, mode)
		}
		if !piRule(border) {
			continue
		}
		ctx = m[1] + "/" + m[2]
		for i := bottom - 1; i >= max(0, bottom-32); i-- {
			line := strings.TrimSpace(lines[i])
			if piWorkingBorder.MatchString(line) {
				return true, ctx
			}
			if piRule(line) {
				j := i - 1
				if j >= 0 && strings.TrimSpace(lines[j]) == "" {
					j--
				}
				return j >= 0 && piWorkingLine.MatchString(strings.TrimSpace(lines[j])), ctx
			}
		}
		return false, ctx
	}
	return false, ""
}
func piRule(s string) bool {
	s = strings.TrimSpace(s)
	return strings.HasPrefix(s, "────────") && strings.Trim(s, "─") == ""
}

type modelSample struct {
	lockedElsewhere bool
	threadID        string // Codex's native thread-id status item; never parsed from conversation text
	threadTitle     string // Codex's native footer thread title; matched only against unique loaded daemon thread
	threadTitles    []string
	working         bool
	context         string
	model           string
	input           bool
	screenHash      string
	hasScreen       bool
	at              time.Time
}

var screenSamples = struct {
	sync.Mutex
	byPane map[string]modelSample
}{byPane: make(map[string]modelSample)}

// Cache only the parsed indicators and visible-content hash, never terminal text.
func sampleScreen(mx mux.Multiplexer, key string, p mux.Pane, harness string, changed time.Time) modelSample {
	reader, ok := mx.(mux.ScreenReader)
	if !ok || (harness == "pi" && p.Shell() && p.Agent != "pi") {
		return modelSample{}
	}
	const ttl = 2 * time.Second
	screenSamples.Lock()
	sample := screenSamples.byPane[key]
	screenSamples.Unlock()
	if !sample.at.IsZero() && !sample.at.Before(changed) && time.Since(sample.at) < ttl {
		return sample
	}
	at := time.Now()
	sample = modelSample{}
	if text, err := reader.ReadScreen(p.Target()); err == nil {
		switch harness {
		case "pi":
			sample.model = piFooterModel(text, p.Cwd)
			sample.working, sample.context = piIndicators(text)
		case "codex", "ssh":
			sample = codexScreen(text)
			if harness == "ssh" && !sample.working {
				sample.working, sample.context = piIndicators(text)
			}
		}
		sample.screenHash = hashVisibleScreen(text)
		sample.hasScreen = true
	}
	sample.at = at
	screenSamples.Lock()
	if len(screenSamples.byPane) >= 256 {
		clear(screenSamples.byPane)
	}
	screenSamples.byPane[key] = sample
	screenSamples.Unlock()
	return sample
}
