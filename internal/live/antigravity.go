package live

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

func isFileLocked(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		f, err = os.Open(path)
		if err != nil {
			return false
		}
	}
	defer f.Close()
	return errors.Is(axdir.Lock(f, false), axdir.ErrLocked)
}

func isUUID(s string) bool { return len(s) == 36 && uuid.Validate(s) == nil }

// agy leaves presence files behind on exit. Only a held lock is evidence
// that another client has this conversation open. Never create a missing file.
func AntigravityOpen(database, id string) bool {
	if database == "" || !isUUID(id) {
		return false
	}
	path := filepath.Join(filepath.Dir(database), "presence", id+".lock")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	return isFileLocked(path)
}

// ProcOpenFiles holds the command name and open file paths for a single PID,
// populated via native OS inspection without spawning per-PID subprocesses.
type ProcOpenFiles struct {
	Comm  string
	Files []string
}

// BatchOpenFiles inspects open file descriptors for all given PIDs using
// native proc_info calls on Darwin or direct /proc reads on Linux.
func BatchOpenFiles(pids []int) map[int]ProcOpenFiles {
	if len(pids) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(pids))
	uniq := make([]int, 0, len(pids))
	for _, pid := range pids {
		if pid > 0 {
			if _, dup := seen[pid]; !dup {
				seen[pid] = struct{}{}
				uniq = append(uniq, pid)
			}
		}
	}
	if len(uniq) == 0 {
		return nil
	}
	return batchOpenFiles(uniq)
}

// AntigravitySession binds a foreground agy process to the one presence
// file it has open in a configured store. /new and /resume can both change
// this without changing the PID, startup arguments or mux tag.
func AntigravitySession(harnesses []config.Harness, pid int) string {
	if pid <= 0 {
		return ""
	}
	files, _ := agyPresenceFiles(pid)
	return antigravityOwner(harnesses, files)
}

// AntigravitySessionFromBatch resolves an agy PID using pre-fetched open files.
func AntigravitySessionFromBatch(harnesses []config.Harness, pid int, batch map[int]ProcOpenFiles) string {
	if pid <= 0 {
		return ""
	}
	if batch == nil {
		return AntigravitySession(harnesses, pid)
	}
	proc, ok := batch[pid]
	if !ok || proc.Comm != "agy" {
		return ""
	}
	var files []string
	for _, p := range proc.Files {
		if strings.HasSuffix(p, ".lock") {
			files = append(files, p)
		}
	}
	return antigravityOwner(harnesses, files)
}

// A direct resume record describes the process at exec time. Never let a
// stale record keep the old Session live or signal the new conversation.
func staleAntigravityLaunch(id string, e Entry) bool {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" || !strings.Contains(e.Cmd, "agy") {
		return false
	}
	argv, err := shell.Split(e.Cmd)
	if err != nil || len(argv) == 0 || filepath.Base(argv[0]) != "agy" {
		return false
	}
	if !Running(e) {
		return true
	}
	cfg, err := config.Load()
	if err != nil {
		return true
	}
	files, ok := agyPresenceFiles(e.PID)
	if !ok {
		return false
	}
	return antigravityOwner(cfg.Harnesses, files) != id
}

func antigravityOwner(harnesses []config.Harness, files []string) string {
	var found string
	for _, path := range files {
		id, ok := strings.CutSuffix(filepath.Base(path), ".lock")
		if !ok || !isUUID(id) || filepath.Base(filepath.Dir(path)) != "presence" {
			continue
		}
		if !AntigravityOpen(antigravityDatabase(harnesses, filepath.Dir(path)), id) {
			continue
		}
		if found != "" && found != id {
			return ""
		}
		found = id
	}
	return found
}

func antigravityDatabase(harnesses []config.Harness, presence string) string {
	info, err := os.Stat(presence)
	if err != nil {
		return ""
	}
	for _, h := range harnesses {
		if h.Format != "antigravity" {
			continue
		}
		for _, st := range h.EffectiveStores() {
			dir, err := os.Stat(filepath.Join(filepath.Dir(st.DB), "presence"))
			if st.DB != "" && err == nil && os.SameFile(info, dir) {
				return st.DB
			}
		}
	}
	return ""
}

func agyPresenceFiles(pid int) ([]string, bool) {
	return ownerFiles(pid, "agy", func(path string) bool { return strings.HasSuffix(path, ".lock") })
}
