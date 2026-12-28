package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

func pinJournal(path string) (*journalPin, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if err := checkJournalDescriptors(f, path); err != nil {
		f.Close()
		return nil, err
	}
	return &journalPin{File: f, publish: publishOMPJournal}, nil
}

// Neither the native lease query nor lsof excludes a later open. Exchange
// names without a vacancy, then inspect the displaced inode: an existing
// writer is now either visible there or has finished and changed its stat.
// Keep both names even on rollback; a writer can also open the replacement.
func publishOMPJournal(r *os.Root, f fileChange, pin *os.File, planned os.FileInfo, rec SessionRecord, res *ImportResult) (err error) {
	dir, err := r.Open(filepath.Dir(f.dest))
	if err != nil {
		return err
	}
	defer dir.Close()
	before, err := pin.Stat()
	current, statErr := r.Lstat(f.dest)
	if err != nil || statErr != nil || !os.SameFile(before, current) || !sameJournal(planned, current) {
		return fmt.Errorf("OMP journal changed before overwrite; use --on-conflict fork")
	}
	staged, err := r.Lstat(f.src)
	if err != nil {
		return err
	}
	saved := f.dest + ".ax-old-" + NewBackupID()
	if err := r.Link(f.src, saved); err != nil {
		return fmt.Errorf("cannot prepare OMP recovery file; use --on-conflict fork: %w", err)
	}
	swap := func() error {
		fd := int(dir.Fd())
		return unix.RenameatxNp(fd, filepath.Base(saved), fd, filepath.Base(f.dest), unix.RENAME_SWAP)
	}
	if err := swap(); err != nil {
		return errors.Join(fmt.Errorf("cannot atomically exchange OMP journals; use --on-conflict fork: %w", err), r.Remove(saved))
	}
	res.RecoveryPath = filepath.Join(r.Name(), saved)
	defer func() {
		if err == nil {
			return
		}
		// Never replace a third party's newly published path on rollback.
		current, statErr := r.Lstat(f.dest)
		if statErr != nil || !os.SameFile(staged, current) {
			res.written = true
			err = fmt.Errorf("%w; destination changed, inspect %s and %s before retrying", err, res.Path, res.RecoveryPath)
		} else if rollback := swap(); rollback != nil {
			res.written = true
			err = errors.Join(err, fmt.Errorf("recover original from %s: %w", res.RecoveryPath, rollback))
		} else {
			err = fmt.Errorf("%w; rolled back, check attempted replacement at %s for late writes; use --on-conflict fork", err, res.RecoveryPath)
		}
	}()
	if err := checkJournalDescriptors(pin, res.RecoveryPath); err != nil {
		return fmt.Errorf("cannot rule out a late OMP writer: %w", err)
	}
	displaced, err := r.Lstat(saved)
	if err != nil || !sameJournal(planned, displaced) {
		return errors.New("OMP journal changed during overwrite")
	}
	current, err = r.Lstat(f.dest)
	if err != nil || !os.SameFile(staged, current) {
		return errors.New("OMP replacement changed during overwrite")
	}
	return saveRestoredMeta(res.RestoredID, rec)
}

// lsof selects by device and inode, including other names for the same file.
// Request no paths or command names. Our own pinned reader must appear: an
// empty, truncated or failed probe is never evidence that the store is idle.
func checkJournalDescriptors(f *os.File, path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-F0pfa", "--", path)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		return err
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(out, limit+1))
	out.Close()
	if err := errors.Join(err, cmd.Wait(), ctx.Err()); err != nil {
		return err
	}
	if len(data) > limit {
		return errors.New("journal descriptor limit exceeded")
	}
	return checkJournalReaders(string(data), os.Getpid(), int(f.Fd()))
}

func checkJournalReaders(data string, pid, fd int) error {
	invalid := errors.New("incomplete journal descriptor evidence")
	var process int
	var witnessed, haveFD bool
	for data != "" {
		record, rest, ok := strings.Cut(data, "\x00\n")
		if !ok || len(record) < 2 {
			return invalid
		}
		data = rest
		if record[0] == 'p' {
			if process != 0 && !haveFD {
				return invalid
			}
			n, err := strconv.Atoi(record[1:])
			if err != nil || n <= 0 {
				return invalid
			}
			process, haveFD = n, false
			continue
		}
		number, mode, ok := strings.Cut(record[1:], "\x00a")
		n, err := strconv.Atoi(number)
		if process == 0 || record[0] != 'f' || !ok || err != nil || n < 0 {
			return invalid
		}
		switch mode {
		case "w", "u":
			return errJournalBusy
		case "r":
			haveFD = true
			witnessed = witnessed || process == pid && n == fd
		default:
			return invalid
		}
	}
	if !witnessed || !haveFD {
		return invalid
	}
	return nil
}
