package live

import (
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

type Entry struct {
	Cmd        string
	PID        int
	StartToken string
}

func Snapshot() map[string]Entry {
	out := map[string]Entry{}
	d := readDir()
	es, err := os.ReadDir(d)
	if err != nil {
		return out
	}
	for _, e := range es {
		if strings.HasPrefix(e.Name(), ".") || axdir.ValidateSessionID(e.Name()) != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(d, e.Name()))
		if err != nil {
			continue
		}
		parts := strings.SplitN(strings.TrimRight(string(data), "\n"), "\t", 4)
		if len(parts) != 4 || !strings.HasPrefix(parts[2], directPrefix) || len(parts[2]) == len(directPrefix) {
			continue
		}
		pid, err := strconv.Atoi(parts[1])
		if err == nil && pid > 0 {
			entry := Entry{Cmd: parts[3], PID: pid, StartToken: parts[2]}
			if !staleAntigravityLaunch(e.Name(), entry) && !staleOpenCodeLaunch(e.Name(), entry) {
				out[e.Name()] = entry
			}
		}
	}
	return out
}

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
