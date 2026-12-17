package live

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

func codexCommMatches(h config.Harness, comm string) bool {
	got := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(comm)), ".exe")
	if got == "" {
		return false
	}
	if got == "codex" {
		return true
	}
	matchName := func(raw string) bool {
		cand := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(raw))), ".exe")
		if cand == "" {
			return false
		}
		switch cand {
		case "node", "bun", "deno", "python", "python3", "ruby", "sh", "bash", "zsh", "fish", "env":
			return false
		}
		return got == cand || (len(cand) > 15 && got == cand[:15])
	}
	if matchName(h.Name) {
		return true
	}
	for _, spec := range []struct {
		argv []string
		text string
	}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
		cmds, err := shell.ArgvCommands(spec.argv)
		if len(spec.argv) == 0 {
			cmds, err = shell.Commands(spec.text)
		}
		if err != nil || len(cmds) == 0 || len(cmds[len(cmds)-1]) == 0 {
			continue
		}
		argv := cmds[len(cmds)-1]
		for len(argv) > 0 && (strings.EqualFold(filepath.Base(argv[0]), "env") || (strings.Contains(argv[0], "=") && !strings.HasPrefix(argv[0], "-"))) {
			argv = argv[1:]
		}
		if len(argv) > 0 && matchName(argv[0]) {
			return true
		}
	}
	return false
}

// An embedded Codex client owns the rollout and its native writer lock. A
// shared-daemon TUI does not: never substitute the daemon's PID for the TUI.
func CodexOwnedSession(h config.Harness, pid int) string {
	if h.Format != "codex" || pid <= 0 {
		return ""
	}
	return codexOwnedSessionFromMap(h, pid, BatchOpenFiles([]int{pid}))
}

// CodexOwnedSessionFromBatch resolves an embedded Codex PID from pre-fetched FDs.
func CodexOwnedSessionFromBatch(h config.Harness, pid int, batch map[int]ProcOpenFiles) string {
	if h.Format != "codex" || pid <= 0 {
		return ""
	}
	if batch == nil {
		batch = BatchOpenFiles([]int{pid})
	}
	return codexOwnedSessionFromMap(h, pid, batch)
}

func codexOwnedSessionFromMap(h config.Harness, pid int, batch map[int]ProcOpenFiles) string {
	if len(batch) == 0 {
		return ""
	}
	proc, ok := batch[pid]
	if !ok || !codexCommMatches(h, proc.Comm) {
		return ""
	}
	var files []string
	for _, p := range proc.Files {
		if isCodexOwnerFile(p) {
			files = append(files, p)
		}
	}
	return codexFileOwner(h, files)
}

func isCodexOwnerFile(path string) bool {
	return strings.HasSuffix(path, ".lock") && filepath.Base(filepath.Dir(path)) == "thread-writer-locks" ||
		strings.HasPrefix(filepath.Base(path), "rollout-") && strings.HasSuffix(path, ".jsonl")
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
