//go:build linux

package live

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func readLinuxFDs(pid int, relevant func(string) bool) ([]string, bool) {
	dir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	var files []string
	for _, entry := range entries {
		if p, err := os.Readlink(filepath.Join(dir, entry.Name())); err == nil && (relevant == nil || relevant(p)) {
			files = append(files, p)
		}
	}
	return files, true
}

func batchOpenFiles(uniq []int) map[int]ProcOpenFiles {
	out := make(map[int]ProcOpenFiles, len(uniq))
	for _, pid := range uniq {
		name, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm"))
		if err != nil {
			continue
		}
		if files, ok := readLinuxFDs(pid, nil); ok {
			out[pid] = ProcOpenFiles{Comm: strings.TrimSuffix(string(name), "\n"), Files: files}
		}
	}
	return out
}

func ownerFiles(pid int, binary string, relevant func(string) bool) ([]string, bool) {
	if name, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "comm")); err != nil || string(name) != binary+"\n" {
		return nil, true
	}
	return readLinuxFDs(pid, relevant)
}
