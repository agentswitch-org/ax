package live

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
)

type grokOwner struct {
	ID    string `json:"session_id"`
	PID   int    `json:"pid"`
	Start int64  `json:"pid_start"`
}

type GrokOwners []grokOwner

// ReadGrokOwners only consults registries in configured Grok stores, never
// logs or credentials. A record isn't proof of liveness without its start token.
func ReadGrokOwners(harnesses []config.Harness) GrokOwners {
	var owners GrokOwners
	seen := map[string]bool{}
	for _, h := range harnesses {
		if h.Format != "grok" {
			continue
		}
		for _, st := range h.EffectiveStores() {
			root, ok := strings.CutSuffix(filepath.ToSlash(st.Glob), "/sessions/*/*/summary.json")
			if !ok || seen[root] {
				continue
			}
			seen[root] = true
			b, err := os.ReadFile(filepath.Join(filepath.FromSlash(root), "active_sessions.json"))
			var entries GrokOwners
			if err == nil && json.Unmarshal(b, &entries) == nil {
				owners = append(owners, entries...)
			}
		}
	}
	return owners
}

// SessionFor returns only a single verified conversation for this process.
func (owners GrokOwners) SessionFor(pid int, start int64) string {
	if start <= 0 || pid <= 0 {
		return ""
	}
	id := ""
	for _, o := range owners {
		if o.PID != pid || o.Start != start {
			continue
		}
		if len(o.ID) != 36 || uuid.Validate(o.ID) != nil || (id != "" && id != o.ID) {
			return ""
		}
		id = o.ID
	}
	return id
}

func (owners GrokOwners) Running(id string) bool {
	for _, o := range owners {
		if o.ID == id && o.PID > 0 && o.Start > 0 && ProcessStartedAt(o.PID).UnixMicro() == o.Start {
			return true
		}
	}
	return false
}
