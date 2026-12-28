package convert

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/agentswitch-org/ax/internal/session"
)

// LoadForBackup extracts canonical messages from any built-in harness without
// dropping in-flight tool calls, rejecting empty sessions, or sanitizing data.
// Callers backing up sessions pair this with optional native passthrough so
// backups never fail on active or metadata-only sessions.
func LoadForBackup(format string, source session.Session) (Conversation, error) {
	norm := normFormat(format)
	c := newConversation(source)
	switch norm {
	case "antigravity":
		err := c.readAntigravitySteps()
		if err == nil {
			return c, nil
		}
		if _, statErr := os.Stat(filepath.Join(filepath.Dir(source.Database), "conversations", source.ID+".db")); !os.IsNotExist(statErr) || source.File == "" {
			return c, err
		}
		// Fall back to transcript_full.jsonl turns when conversations/<id>.db is absent.
		if _, statErr := os.Stat(source.File); statErr != nil {
			return c, statErr
		}
		turns, _ := session.Turns("antigravity", source.File, 0)
		for _, t := range turns {
			if (t.Role != "user" && t.Role != "assistant") || t.Text == "" {
				continue
			}
			at, _ := time.Parse(time.RFC3339Nano, t.Ts)
			c.Messages = append(c.Messages, Message{Role: t.Role, Model: t.Model, Time: at, Parts: []Part{{Kind: "text", Text: t.Text}}})
		}
		return c, nil
	case "opencode":
		return c, c.readOpenCode()
	case "grok":
		return c, c.readGrok()
	case "codex", "claude", "pi", "omp":
		return loadJSONLWithRetry(norm, source, "")
	default:
		return c, fmt.Errorf("backup export from format %q is not supported", format)
	}
}
