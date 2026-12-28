package live

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"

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
		case "node", "bun", "deno", "python", "python3", "ruby", "sh", "bash", "zsh", "fish", "env", "genv":
			return false
		}
		return got == cand || (len(cand) > 15 && got == cand[:15]) || (runtime.GOOS == "darwin" && len(cand) > 31 && got == cand[:31])
	}
	if matchName(h.Name) {
		return true
	}
	for _, spec := range []struct {
		argv []string
		text string
	}{{h.LaunchArgv, h.Launch}, {h.ResumeArgv, h.Resume}} {
		if argv, ok := shell.LastCommandArgv(spec.argv, spec.text); ok && matchName(argv[0]) {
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
	if h.Format != "codex" {
		return false
	}
	st, _, ok := codexTranscriptStore(h, file)
	return ok && CodexStoreWriterBusy(st, id)
}

// CodexStoreWriterBusy also works at supervisor startup, where the selected
// store is known but the native resume command carries only a thread ID.
func CodexStoreWriterBusy(st config.Store, id string) bool {
	root, ok := config.StoreRoot("codex", st)
	return ok && uuid.Validate(id) == nil && isFileLocked(filepath.Join(root, "thread-writer-locks", id+".lock"))
}

func evalExistingRegular(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real == "" {
		return "", false
	}
	return real, true
}

func codexTranscriptStore(h config.Harness, path string) (config.Store, string, bool) {
	if path == "" {
		return config.Store{}, "", false
	}
	if st, ok := h.TranscriptStore(path); ok {
		if root, trimmed := strings.CutSuffix(filepath.ToSlash(st.Glob), "/sessions/*/*/*/rollout-*.jsonl"); trimmed {
			return st, filepath.FromSlash(root), true
		}
		return st, "", true
	}
	realPath, ok := evalExistingRegular(filepath.Clean(path))
	if !ok {
		return config.Store{}, "", false
	}
	for _, st := range h.EffectiveStores() {
		if st.Xlate != "" {
			continue
		}
		rootSlash, ok := strings.CutSuffix(filepath.ToSlash(st.Glob), "/sessions/*/*/*/rollout-*.jsonl")
		if !ok {
			continue
		}
		root := filepath.FromSlash(rootSlash)
		if match, err := filepath.Match(st.Glob, realPath); err == nil && match {
			return st, root, true
		}
		if realRoot, err := filepath.EvalSymlinks(root); err == nil && realRoot != "" && realRoot != root {
			realGlob := filepath.Join(realRoot, "sessions", "*", "*", "*", "rollout-*.jsonl")
			if match, err := filepath.Match(realGlob, realPath); err == nil && match {
				return st, root, true
			}
		}
	}
	return config.Store{}, "", false
}

func sameCodexPath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if ca == cb {
		return true
	}
	if filepath.Base(ca) != filepath.Base(cb) {
		return false
	}
	ra, okA := evalExistingRegular(ca)
	rb, okB := evalExistingRegular(cb)
	return okA && okB && ra == rb
}

func codexFileOwner(h config.Harness, files []string) string {
	var lock, rollout string
	for _, f := range files {
		if filepath.Base(filepath.Dir(f)) == "thread-writer-locks" && strings.HasSuffix(f, ".lock") {
			if lock != "" && !sameCodexPath(lock, f) {
				return ""
			}
			lock = f
			continue
		}
		st, root, ok := codexTranscriptStore(h, f)
		if !ok || st.Xlate != "" || root == "" {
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
		expected := filepath.Join(root, "thread-writer-locks", id+".lock")
		if rollout != "" && !sameCodexPath(rollout, expected) {
			return ""
		}
		rollout = expected
	}
	if rollout == "" || lock == "" || !sameCodexPath(rollout, lock) {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(lock), ".lock")
}
