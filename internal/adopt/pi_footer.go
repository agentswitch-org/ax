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

type modelSample struct {
	model string
	at    time.Time
}

var piModels = struct {
	sync.Mutex
	byPane map[string]modelSample
}{byPane: make(map[string]modelSample)}

// The picker refreshes inventory about once a second. Cache only the extracted
// model (including misses), never the screen. A new process gets a new key.
func livePiModel(mx mux.Multiplexer, key string, p mux.Pane) string {
	reader, ok := mx.(mux.ScreenReader)
	if !ok || p.Cwd == "" || p.Shell() {
		return ""
	}
	const ttl = 5 * time.Second
	piModels.Lock()
	sample := piModels.byPane[key]
	piModels.Unlock()
	if time.Since(sample.at) < ttl {
		return sample.model
	}
	text, err := reader.ReadScreen(p.Target())
	model := ""
	if err == nil {
		model = piFooterModel(text, p.Cwd)
	}
	piModels.Lock()
	if len(piModels.byPane) >= 256 {
		clear(piModels.byPane)
	}
	piModels.byPane[key] = modelSample{model, time.Now()}
	piModels.Unlock()
	return model
}
