package service

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/live"
	"golang.org/x/sys/unix"
)

func ompForegroundBinary(pid int, source journalSource) os.FileInfo {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || kp == nil || int(kp.Proc.P_pid) != pid || int(kp.Eproc.Pgid) != pid || int(kp.Eproc.Tpgid) != pid || !source.matchesTTY(uint64(kp.Eproc.Tdev)) {
		return nil
	}
	return installedOMPExecutable(source.managedDir, live.ProcessExePath(pid), unix.ByteSliceToString(kp.Proc.P_comm[:]))
}

// Query only this PID. Never pass an OSC-supplied path to an OS tool.
func ompJournalWriter(ctx context.Context, pid int, source journalSource) (journalFD, bool) {
	binary := ompForegroundBinary(pid, source)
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
	return parseJournalFD(string(data), pid, source.reported, binary)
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
			if writer.fd != "" || access != "w" || reported != "" && name != reported || err != nil || n <= 2 || fd.dev == 0 || fd.ino == 0 {
				return writer, false
			}
			fd.path = name
			writer = fd
		}
	}
	return writer, mapped && writer.fd != ""
}
