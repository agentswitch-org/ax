package live

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentswitch-org/ax/internal/config"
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
	owners, _ := readGrokOwners(harnesses)
	return owners
}

// CheckGrokWriter must distinguish an absent registry from an unreadable
// one. Neither a failed read nor a malformed update proves a clean exit.
func CheckGrokWriter(h config.Harness, id string) error {
	owners, complete := readGrokOwners([]config.Harness{h})
	if !complete {
		return fmt.Errorf("cannot verify Grok ownership; check active_sessions.json before resuming Session %s", id)
	}
	if owners.Running(id) {
		return fmt.Errorf("Grok has Session %s open; refusing to launch a duplicate", id)
	}
	return nil
}

func readGrokOwners(harnesses []config.Harness) (GrokOwners, bool) {
	var owners GrokOwners
	complete := true
	seen := map[string]bool{}
	for _, h := range harnesses {
		if h.Format != "grok" {
			continue
		}
		for _, st := range h.EffectiveStores() {
			root, ok := config.StoreRoot("grok", st)
			if !ok || st.Xlate != "" || seen[root] {
				continue
			}
			seen[root] = true
			b, err := os.ReadFile(filepath.Join(root, "active_sessions.json"))
			var entries GrokOwners
			if err == nil && json.Unmarshal(b, &entries) == nil {
				owners = append(owners, entries...)
			} else if !os.IsNotExist(err) {
				complete = false
			}
		}
	}
	return owners, complete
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
		if !isUUID(o.ID) || (id != "" && id != o.ID) {
			return ""
		}
		id = o.ID
	}
	return id
}

func (owners GrokOwners) runningOther(id string, exceptPID int) bool {
	for _, o := range owners {
		if o.ID == id && o.PID > 0 && o.PID != exceptPID && o.Start > 0 && ProcessStartedAt(o.PID).UnixMicro() == o.Start {
			return true
		}
	}
	return false
}

func (owners GrokOwners) Running(id string) bool { return owners.runningOther(id, 0) }
