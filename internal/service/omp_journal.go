//go:build darwin || linux

package service

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/harness"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/session"
)

var ompVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

type journalFD struct {
	fd, path string
	dev, ino uint64
}

func (fd journalFD) matches(info os.FileInfo) bool {
	stat := info.Sys().(*syscall.Stat_t)
	return uint64(stat.Dev) == fd.dev && stat.Ino == fd.ino
}

// Tern requires its own managed installation and OSC-reported path. Other
// muxes supply no path: only the kernel's single writer can select a journal.
type journalSource struct {
	managedDir, reported, tty string
}

func (s journalSource) matchesTTY(device uint64) bool {
	if device == 0 {
		return false
	}
	if s.tty == "" {
		return true
	}
	info, err := os.Stat(s.tty)
	return err == nil && info.Mode()&os.ModeCharDevice != 0 && uint64(info.Sys().(*syscall.Stat_t).Rdev) == device
}

// Match the kernel launch path to a stock installation, never PATH or argv.
// A managed upgrade may have retargeted bin/omp; the mapped inode must still
// match the specific kernel-reported version, not the new symlink target.
func installedOMPExecutable(managed, exe, name string) os.FileInfo {
	home, err := os.UserHomeDir()
	if name == "omp" {
		if err != nil || !filepath.IsAbs(home) || exe != filepath.Join(home, ".local", "bin", "omp") {
			return nil
		}
		return userOMPBinary(filepath.Join(home, ".local"), "bin", "omp")
	}
	if managed == "" {
		if err != nil || !filepath.IsAbs(home) {
			return nil
		}
		managed = filepath.Join(home, "Library", "Application Support", "Tern", "omp")
	}
	return ternOMPExecutable(managed, exe, name)
}

func ternOMPExecutable(root, exe, name string) os.FileInfo {
	if !ompVersion.MatchString(name) || !filepath.IsAbs(root) || !filepath.IsAbs(exe) {
		return nil
	}
	if exe != filepath.Join(root, "versions", name) && exe != filepath.Join(root, "bin", "omp") {
		return nil
	}
	return userOMPBinary(root, "versions", name)
}

func userOMPBinary(root, subdir, name string) os.FileInfo {
	dir := filepath.Join(root, subdir)
	bin := filepath.Join(dir, name)
	for _, path := range []string{root, dir, bin} {
		info, err := os.Lstat(path)
		if err != nil || info.Mode().Perm()&0022 != 0 || info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return nil
		}
		if path == bin {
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

// Herdr may only know a versioned executable. Give adoption a harness name
// for this snapshot, not a UUID or route. The view still requires the full
// Target and journal proof on both sides of the header read.
func classifyNativeOMP(ctx context.Context, backend string, panes []mux.Pane) {
	if backend != "composite" && backend != "herdr" && backend != "herdr-app" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for i := range panes {
		p := &panes[i]
		if p.Agent != "" || p.SessionID != "" || p.SessionVerified || p.Tag != "" || p.Dead || p.PID <= 1 || p.Shell() || !p.Location.IsTarget() || mux.IsOMPPane(*p) {
			continue
		}
		switch locationViewMux(backend, p.Location.Instance, nil) {
		case "herdr", "herdr-app":
			if ctx.Err() != nil {
				return
			}
			// Before the first save there is no journal. The installed image
			// and foreground group can identify the program, never a UUID.
			if ompForegroundBinary(p.PID, journalSource{}) != nil {
				argv := live.ProcessArgv(p.PID)
				if len(argv) != 0 && harness.InteractiveCommand(config.Harness{Format: "omp"}, argv) {
					p.Agent = "omp"
				}
			}
		}
	}
}

func nativeOMPSavedSession(ctx context.Context, m mux.Multiplexer, p mux.Pane, indexed []session.Session) (session.Session, bool, bool) {
	if p.SessionVerified || p.SessionID != "" || p.Tag != "" || p.Shell() || (p.Agent != "" && p.Agent != "omp") {
		return session.Session{}, false, false
	}
	fg, ok := mux.ObserveForeground(ctx, m, p)
	if !ok {
		return session.Session{}, false, false
	}
	saved, ok := checkedOMPJournal(ctx, p.PID, journalSource{tty: fg.TTY}, indexed, nil, func() bool {
		now, ok := mux.ObserveForeground(ctx, m, p)
		return ok && now == fg
	})
	return saved, false, ok
}

func checkedOMPJournal(ctx context.Context, pid int, source journalSource, indexed []session.Session, read func(session.Session), recheck func() bool) (session.Session, bool) {
	writer, ok := ompJournalWriter(ctx, pid, source)
	if !ok {
		return session.Session{}, false
	}
	saved, ok := indexedOMPJournal(indexed, writer.path)
	if !ok || ctx.Err() != nil {
		return session.Session{}, false
	}
	// Pin only an indexed inode; never open an OSC or descriptor path directly.
	f, err := os.OpenFile(saved.File, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return session.Session{}, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !writer.matches(info) {
		return session.Session{}, false
	}
	pinned := saved
	pinned.File = "/dev/fd/" + strconv.Itoa(int(f.Fd()))
	if id, title := session.OMPHeader(pinned.File); !title || id != saved.ID {
		return session.Session{}, false
	}
	if read != nil {
		// Darwin duplicates the fd with its current offset.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return session.Session{}, false
		}
		read(pinned)
	}
	if now, ok := ompJournalWriter(ctx, pid, source); !ok || writer != now || !recheck() || ctx.Err() != nil {
		return session.Session{}, false
	}
	if now, err := os.Lstat(saved.File); err != nil || !os.SameFile(info, now) {
		return session.Session{}, false
	} else if now.Size() != info.Size() || !now.ModTime().Equal(info.ModTime()) {
		// A truncate-and-rewrite may retain both the inode and descriptor.
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return session.Session{}, false
		}
		if id, title := session.OMPHeader(pinned.File); !title || id != saved.ID {
			return session.Session{}, false
		}
	}
	for id, owner := range live.OMPOwners() {
		if id == saved.ID || owner.PID == pid {
			return session.Session{}, false
		}
	}
	return saved, true
}
