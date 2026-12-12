package live

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
)

// An embedded Codex client owns the rollout and its native writer lock. A
// shared-daemon TUI does not: never substitute the daemon's PID for the TUI.
func CodexOwnedSession(h config.Harness, pid int) string {
	if h.Format != "codex" || pid <= 0 {
		return ""
	}
	files, _ := ownerFiles(pid, "codex", func(path string) bool {
		return strings.HasSuffix(path, ".lock") && filepath.Base(filepath.Dir(path)) == "thread-writer-locks" || strings.HasPrefix(filepath.Base(path), "rollout-") && strings.HasSuffix(path, ".jsonl")
	})
	return codexFileOwner(h, files)
}
func CodexWriterBusy(h config.Harness, file, id string) bool {
	st, ok := h.TranscriptStore(file)
	if !ok || h.Format != "codex" || uuid.Validate(id) != nil {
		return false
	}
	root, ok := strings.CutSuffix(filepath.ToSlash(st.Glob), "/sessions/*/*/*/rollout-*.jsonl")
	if !ok {
		return false
	}
	f, err := os.OpenFile(filepath.Join(filepath.FromSlash(root), "thread-writer-locks", id+".lock"), os.O_RDWR, 0)
	if err != nil {
		f, err = os.Open(filepath.Join(filepath.FromSlash(root), "thread-writer-locks", id+".lock"))
		if err != nil {
			return false
		}
	}
	defer f.Close()
	return errors.Is(axdir.Lock(f, false), axdir.ErrLocked)
}

func codexFileOwner(h config.Harness, files []string) string {
	var lock, rollout string
	for _, f := range files {
		if filepath.Base(filepath.Dir(f)) == "thread-writer-locks" && strings.HasSuffix(f, ".lock") {
			if lock != "" && lock != f {
				return ""
			}
			lock = f
			continue
		}
		st, ok := h.TranscriptStore(f)
		if !ok || st.Xlate != "" {
			continue
		}
		root, ok := strings.CutSuffix(filepath.ToSlash(st.Glob), "/sessions/*/*/*/rollout-*.jsonl")
		if !ok {
			continue
		}
		name := strings.TrimSuffix(filepath.Base(f), ".jsonl")
		if len(name) < 37 || name[len(name)-37] != '-' {
			continue
		}
		id := name[len(name)-36:]
		if uuid.Validate(id) != nil {
			continue
		}
		expected := filepath.Join(filepath.FromSlash(root), "thread-writer-locks", id+".lock")
		if rollout != "" && rollout != expected {
			return ""
		}
		rollout = expected
	}
	if rollout == "" || rollout != lock {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(lock), ".lock")
}
