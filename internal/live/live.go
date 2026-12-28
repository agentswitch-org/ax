package live

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const Active = 5 * time.Second

func dir() string { return axdir.State("live") }

func readDir() string { return axdir.StatePath("live") }

func Remove(id string) {
	if axdir.ValidateSessionID(id) != nil {
		return
	}
	os.Remove(filepath.Join(readDir(), id))
}

func Kill(id string) error {
	e, ok := Snapshot()[id]
	if !ok {
		return nil
	}
	if !Running(e) {
		Remove(id)
		return nil
	}
	if err := terminate(e.PID); err != nil {
		return err
	}
	if hardKill {
		Remove(id)
	}
	return nil
}

// StopOwner never looks up a replacement PID to signal. A stale confirmation
// must not stop a subsequent incarnation of the same conversation.
func StopOwner(id string, expected Entry) error {
	if current := Snapshot()[id]; current != expected || !Running(expected) {
		return errors.New("Session owner changed; nothing stopped")
	}
	return terminate(expected.PID)
}

type Entry struct {
	Cmd         string
	PID         int
	StartToken  string
	RouteFormat string `json:"-"` // extension source, never inferred from the executable name
}

func Snapshot() map[string]Entry {
	out := map[string]Entry{}
	d := readDir()
	for id, e := range OMPOwners() {
		if e.PID > 0 {
			out[id] = e
		}
	}
	es, err := os.ReadDir(d)
	if err != nil {
		return out
	}
	now := time.Now()
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".") || axdir.ValidateSessionID(e.Name()) != nil {
			continue
		}
		if entry := launchRecord(e.Name()); entry.PID > 0 && !staleAntigravityLaunch(e.Name(), entry) && !staleOpenCodeLaunch(e.Name(), entry) && !stalePiLaunch(e.Name(), entry) {
			if !Running(entry) {
				if info, err := e.Info(); err == nil && now.Sub(info.ModTime()) > time.Hour {
					_ = os.Remove(filepath.Join(d, e.Name()))
					continue
				}
			}
			out[e.Name()] = entry
		}
	}
	return out
}

func launchRecord(id string) Entry {
	if axdir.ValidateSessionID(id) != nil {
		return Entry{}
	}
	data, err := os.ReadFile(filepath.Join(readDir(), id))
	if err != nil {
		return Entry{}
	}
	parts := strings.SplitN(strings.TrimRight(string(data), "\n"), "\t", 4)
	if len(parts) != 4 || !strings.HasPrefix(parts[2], directPrefix) || len(parts[2]) == len(directPrefix) {
		return Entry{}
	}
	pid, err := strconv.Atoi(parts[1])
	if err != nil || pid <= 0 {
		return Entry{}
	}
	entry := Entry{Cmd: parts[3], PID: pid, StartToken: parts[2]}
	if strings.Contains(entry.Cmd, piRouteMarker) {
		entry.RouteFormat = "pi"
	}
	return entry
}

func Lookup(id string) (Entry, bool) {
	if axdir.ValidateSessionID(id) != nil {
		return Entry{}, false
	}
	entry := launchRecord(id)
	if entry.PID <= 0 && len(id) == 36 {
		entry = OMPOwners()[id]
	}
	if entry.PID <= 0 || staleAntigravityLaunch(id, entry) || staleOpenCodeLaunch(id, entry) || stalePiLaunch(id, entry) {
		return Entry{}, false
	}
	return entry, true
}

// LaunchPendingOrRunning is a veto only. A process still in onboarding may
// not own the conversation yet; the launch record must not authorize a kill.
func LaunchPendingOrRunning(id string) bool { return Running(launchRecord(id)) }

func LiveIDs() map[string]bool {
	out := map[string]bool{}
	for id, e := range Snapshot() {
		if Running(e) {
			out[id] = true
		}
	}
	return out
}

func Running(e Entry) bool {
	token, native := strings.CutPrefix(e.StartToken, directPrefix)
	return native && token != "" && e.PID > 0 && processStartToken(e.PID) == token
}
