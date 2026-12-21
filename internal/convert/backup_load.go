package convert

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

// LoadForBackup extracts canonical messages from any built-in harness without
// dropping in-flight tool calls, rejecting empty sessions, or sanitizing data.
// Callers backing up sessions pair this with optional native passthrough so
// backups never fail on active or metadata-only sessions.
func LoadForBackup(format string, source session.Session) (Conversation, error) {
	norm := strings.ToLower(strings.TrimSpace(format))
	if norm == "agy" {
		norm = "antigravity"
	}
	c := Conversation{Source: source, Losses: map[string]int{}, Notes: map[string]int{}}
	switch norm {
	case "antigravity":
		if err := c.readAntigravitySteps(); err != nil {
			if _, statErr := os.Stat(filepath.Join(filepath.Dir(source.Database), "conversations", source.ID+".db")); !os.IsNotExist(statErr) {
				return c, err
			}
			// Fall back to transcript_full.jsonl turns when conversations/<id>.db is absent.
			if source.File != "" {
				if _, err := os.Stat(source.File); err != nil {
					return c, err
				}
				turns, _ := session.Turns("antigravity", source.File, 0)
				for _, t := range turns {
					if t.Role != "user" && t.Role != "assistant" {
						continue
					}
					if t.Text == "" {
						continue
					}
					at, _ := time.Parse(time.RFC3339Nano, t.Ts)
					c.Messages = append(c.Messages, Message{
						Role:  t.Role,
						Model: t.Model,
						Time:  at,
						Parts: []Part{{Kind: "text", Text: t.Text}},
					})
				}
				return c, nil
			}
			return c, err
		}
		return c, nil
	case "opencode":
		if err := c.readOpenCode(); err != nil {
			return c, err
		}
		return c, nil
	case "grok":
		if err := c.readGrok(); err != nil {
			return c, err
		}
		return c, nil
	case "codex", "claude", "pi", "omp":
		var lastErr error
		for attempt := range 3 {
			loaded, changed, err := loadJSONL(norm, source, "")
			if err == nil {
				return loaded, nil
			}
			lastErr = err
			if !changed || attempt == 2 {
				break
			}
			time.Sleep(120 * time.Millisecond)
		}
		return c, lastErr
	default:
		return c, fmt.Errorf("backup export from format %q is not supported", format)
	}
}
