package service

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"golang.org/x/sys/unix"
)

var ternOMPVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// An upgrade retargets bin/omp while an older executable is still mapped.
// Require the kernel's executable name and launch path, a secure installation
// under this daemon, and a matching text vnode in the same lsof observation.
func ternOMPExecutable(root, exe, name string) os.FileInfo {
	if !ternOMPVersion.MatchString(name) || !filepath.IsAbs(root) || !filepath.IsAbs(exe) {
		return nil
	}
	versions := filepath.Join(root, "versions")
	binary := filepath.Join(versions, name)
	if exe != binary && exe != filepath.Join(root, "bin", "omp") {
		return nil
	}
	for _, path := range []string{root, versions, binary} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return nil
		}
		if path == binary {
			if info.Mode().IsRegular() && info.Mode().Perm()&0100 != 0 {
				return info
			}
			return nil
		}
		if !info.IsDir() {
			return nil
		}
	}
	return nil
}

// Query only this PID. Never pass an OSC-supplied path to an OS tool.
func ompJournalWriter(ctx context.Context, pid int, report mux.TernJournalReport) (journalFD, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil || int(kp.Proc.P_pid) != pid || int(kp.Eproc.Pgid) != pid || int(kp.Eproc.Tpgid) != pid {
		return journalFD{}, false
	}
	binary := ternOMPExecutable(report.ManagedDir, live.ProcessExePath(pid), unix.ByteSliceToString(kp.Proc.P_comm[:]))
	if binary == nil {
		return journalFD{}, false
	}
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-w", "-a", "-p", strconv.Itoa(pid), "-F0pfaDin")
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return journalFD{}, false
	}
	const maxBytes = 1 << 20
	data, err := io.ReadAll(io.LimitReader(out, maxBytes+1))
	out.Close()
	if cmd.Wait() != nil || err != nil || len(data) > maxBytes || ctx.Err() != nil {
		return journalFD{}, false
	}
	return parseJournalFD(string(data), pid, report.Path, binary)
}

type journalFD struct {
	fd       string
	dev, ino uint64
}

func (fd journalFD) matches(info os.FileInfo) bool {
	stat := info.Sys().(*syscall.Stat_t)
	return uint64(stat.Dev) == fd.dev && stat.Ino == fd.ino
}

// NUL fields keep newlines in names from injecting a descriptor or access
// mode. A second writable JSONL during a switch makes the report ambiguous.
func parseJournalFD(data string, pid int, reported string, binary os.FileInfo) (journalFD, bool) {
	var writer journalFD
	data, ok := strings.CutPrefix(data, "p"+strconv.Itoa(pid)+"\x00\n")
	if !ok || !strings.HasSuffix(data, "\x00\n") {
		return writer, false
	}
	mapped := false
	for record := range strings.SplitSeq(data, "\x00\n") {
		if record == "" {
			continue
		}
		if record[0] != 'f' {
			return writer, false
		}
		var fd journalFD
		var access, name string
		for field := range strings.SplitSeq(record, "\x00") {
			if len(field) < 2 {
				continue
			}
			switch field[0] {
			case 'f':
				fd.fd = field[1:]
			case 'a':
				access = field[1:]
			case 'D':
				fd.dev, _ = strconv.ParseUint(field[1:], 0, 64)
			case 'i':
				fd.ino, _ = strconv.ParseUint(field[1:], 10, 64)
			case 'n':
				name = field[1:]
			}
		}
		if fd.fd == "txt" && fd.matches(binary) {
			mapped = true
		}
		if (access == "w" || access == "u") && strings.HasSuffix(name, ".jsonl") {
			n, err := strconv.Atoi(fd.fd)
			if writer.fd != "" || access != "w" || name != reported || err != nil || n <= 2 || fd.dev == 0 || fd.ino == 0 {
				return writer, false
			}
			writer = fd
		}
	}
	return writer, mapped && writer.fd != ""
}
