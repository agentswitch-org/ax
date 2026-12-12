package live

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

// agy leaves presence files behind on exit. Only a held lock is evidence
// that another client has this conversation open. Never create a missing file.
func AntigravityOpen(database, id string) bool {
	if database == "" || len(id) != 36 || uuid.Validate(id) != nil {
		return false
	}
	path := filepath.Join(filepath.Dir(database), "presence", id+".lock")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(axdir.Lock(f, false), syscall.EWOULDBLOCK)
}

// AntigravitySession binds a foreground agy process to the one presence
// file it has open in a configured store. /new and /resume can both change
// this without changing the PID, startup arguments or mux tag.
func AntigravitySession(harnesses []config.Harness, pid int) string {
	if pid <= 0 {
		return ""
	}
	return antigravityOwner(harnesses, agyPresenceFiles(pid))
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
	return err != nil || AntigravitySession(cfg.Harnesses, e.PID) != id
}

func antigravityOwner(harnesses []config.Harness, files []string) string {
	var found string
	for _, path := range files {
		id, ok := strings.CutSuffix(filepath.Base(path), ".lock")
		if !ok || len(id) != 36 || uuid.Validate(id) != nil || filepath.Base(filepath.Dir(path)) != "presence" {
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

func agyPresenceFiles(pid int) []string {
	return ownerFiles(pid, "agy", func(path string) bool { return strings.HasSuffix(path, ".lock") })
}

func ownerFiles(pid int, binary string, relevant func(string) bool) []string {
	var files []string
	switch runtime.GOOS {
	case "linux":
		root := filepath.Join("/proc", strconv.Itoa(pid))
		if name, err := os.ReadFile(filepath.Join(root, "comm")); err != nil || string(name) != binary+"\n" {
			return nil
		}
		dir := filepath.Join(root, "fd")
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		for _, entry := range entries {
			path, err := os.Readlink(filepath.Join(dir, entry.Name()))
			if err == nil && relevant(path) {
				files = append(files, path)
			}
		}
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-w", "-a", "-p", strconv.Itoa(pid), "-c", "/^"+binary+"$/", "-Fn").Output()
		if err != nil {
			return nil
		}
		for line := range strings.SplitSeq(string(out), "\n") {
			if path, ok := strings.CutPrefix(line, "n"); ok && relevant(path) {
				files = append(files, path)
			}
		}
	}
	return files
}
