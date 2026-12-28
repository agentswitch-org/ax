package service

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

func ompForegroundBinary(pid int, source journalSource) os.FileInfo {
	id := strconv.Itoa(pid)
	root := "/proc/" + id + "/"
	stat, err := os.ReadFile(root + "stat")
	if err != nil {
		return nil
	}
	// The command in field 2 may itself contain spaces and parentheses.
	end := strings.LastIndexByte(string(stat), ')')
	fields := strings.Fields(string(stat[end+1:]))
	if end < 0 || len(fields) < 6 || fields[2] != id || fields[5] != id {
		return nil
	}
	dev, err := strconv.ParseInt(fields[4], 10, 32)
	if err != nil || !source.matchesTTY(uint64(uint32(dev))) {
		return nil
	}
	exe, err := os.Readlink(root + "exe")
	if err != nil {
		return nil
	}
	binary := installedOMPExecutable("", exe, filepath.Base(exe))
	if mapped, err := os.Stat(root + "exe"); err != nil || binary == nil || !os.SameFile(mapped, binary) {
		return nil
	}
	return binary
}

func ompJournalWriter(ctx context.Context, pid int, source journalSource) (journalFD, bool) {
	if ompForegroundBinary(pid, source) == nil {
		return journalFD{}, false
	}
	return linuxJournalFD(ctx, "/proc/"+strconv.Itoa(pid)+"/")
}

func linuxJournalFD(ctx context.Context, root string) (journalFD, bool) {
	dir, err := os.Open(root + "fd")
	if err != nil {
		return journalFD{}, false
	}
	const maxFDs = 4096
	fds, err := dir.Readdirnames(maxFDs + 1)
	dir.Close()
	if err != nil || len(fds) > maxFDs {
		return journalFD{}, false
	}
	var writer journalFD
	for _, fd := range fds {
		link := root + "fd/" + fd
		path, err := os.Readlink(link)
		if err != nil || ctx.Err() != nil {
			return journalFD{}, false
		}
		if !strings.HasSuffix(strings.TrimSuffix(path, " (deleted)"), ".jsonl") {
			continue
		}
		data, err := os.ReadFile(root + "fdinfo/" + fd)
		if err != nil {
			return journalFD{}, false
		}
		_, tail, ok := strings.Cut(string(data), "\nflags:\t")
		flags, _, _ := strings.Cut(tail, "\n")
		mode, err := strconv.ParseUint(flags, 8, 32)
		if !ok || err != nil {
			return journalFD{}, false
		}
		if mode&syscall.O_ACCMODE == syscall.O_RDONLY {
			continue
		}
		n, err := strconv.Atoi(fd)
		if writer.fd != "" || mode&syscall.O_ACCMODE != syscall.O_WRONLY || err != nil || n <= 2 || !strings.HasSuffix(path, ".jsonl") {
			return journalFD{}, false
		}
		info, err := os.Stat(link)
		if err != nil || !info.Mode().IsRegular() {
			return journalFD{}, false
		}
		st := info.Sys().(*syscall.Stat_t)
		writer = journalFD{fd: fd, path: path, dev: st.Dev, ino: st.Ino}
	}
	return writer, writer.fd != ""
}
