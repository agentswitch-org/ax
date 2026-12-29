//go:build darwin || linux

package broker

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// Hints contain only the random socket name, never owner evidence. Hash the
// exact ID so case-folding filesystems and long native IDs work identically.
func hintPath(dir, id string) string {
	return filepath.Join(dir, fmt.Sprintf("%x.route", sha256.Sum256([]byte(id))))
}

func readHint(path string) (string, os.FileInfo) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || int(st.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return "", nil
	}
	var buf [32]byte
	if st.Mode().Perm() != 0600 || st.Size() != int64(len(buf)) {
		return "", st
	}
	if _, err := io.ReadFull(f, buf[:]); err != nil || !validRun(string(buf[:])) {
		return "", st
	}
	return string(buf[:]), st
}

// Serialize only publication and compare-and-remove, never probes or PTY
// traffic. Lock the private directory itself so there's no lock file to reap.
func changeHint(dir string, change func()) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	defer d.Close()
	if axdir.Lock(d, true) == nil {
		change()
	}
}

// A sender's process tree survives /new and temporary gaps in native
// identity. Its hint selects a socket, never the Session to attribute.
func senderPath(dir string, pid int) string {
	return filepath.Join(dir, fmt.Sprintf("%d.sender", pid))
}

// Publish before starting the harness: its first command can itself be
// ax send. The listening socket can queue that probe until startup finishes.
func registerSender(dir, run string) func() {
	path := senderPath(dir, os.Getpid())
	changeHint(dir, func() {
		_ = axdir.WriteFileAtomic(path, []byte(run), 0600)
	})
	return func() {
		changeHint(dir, func() {
			if current, _ := readHint(path); current == run {
				_ = os.Remove(path)
			}
		})
	}
}

// AncestorRuns probes only generations hinted by the caller's ancestors.
// A missing route cannot establish provenance; never fall back to a census.
func AncestorRuns(ancestors []int) []Info {
	dir, err := runtimeDir(false)
	if err != nil {
		return nil
	}
	var runs []string
	for _, pid := range ancestors {
		if run, _ := readHint(senderPath(dir, pid)); run != "" {
			runs = append(runs, run)
		}
	}
	// A stale or replaced hint must not turn an unrelated socket into
	// sender evidence. connect verifies SupervisorPID against the peer.
	return slices.DeleteFunc(listRuns(dir, runs, true), func(info Info) bool {
		return !slices.Contains(ancestors, info.SupervisorPID) || !slices.Contains(ancestors, info.PID) ||
			parentOf(info.PID) != info.SupervisorPID
	})
}

// Only a supervisor holding the Session claim may replace an existing hint.
func (s *supervisor) route(id string) {
	if id == s.routed {
		return
	}
	changeHint(s.dir, func() {
		if s.routed != "" {
			path := hintPath(s.dir, s.routed)
			if run, _ := readHint(path); run == s.info.RunID {
				_ = os.Remove(path)
			}
		}
		if id != "" {
			_ = axdir.WriteFileAtomic(hintPath(s.dir, id), []byte(s.info.RunID), 0600)
		}
	})
	s.routed = id
}

// A failed probe can race a switch or a replacement. Only discard the exact
// file we probed, and never evict a live owner on a transient timeout.
func discardHint(dir, path, run string, stale os.FileInfo) {
	changeHint(dir, func() {
		if got, current := readHint(path); got == run && current != nil && os.SameFile(current, stale) {
			_ = os.Remove(path)
		}
	})
}

// LookupRouted probes one known supervisor. A miss is not proof of absence:
// callers must still use normal discovery for legacy owners and /new.
func LookupRouted(id string) (Info, bool) {
	if axdir.ValidateSessionID(id) != nil {
		return Info{}, false
	}
	dir, err := runtimeDir(false)
	if err != nil {
		return Info{}, false
	}
	return lookupRoutedIn(dir, id)
}

func lookupRoutedIn(dir, id string) (Info, bool) {
	path := hintPath(dir, id)
	run, st := readHint(path)
	if run == "" {
		if st != nil {
			discardHint(dir, path, run, st)
		}
		return Info{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 750*time.Millisecond)
	defer cancel()
	c, info, err := connect(ctx, dir, request{Op: "info", RunID: run})
	if err == nil {
		c.Close()
		if info.ID == id {
			return info, true
		}
	}
	if err == nil || errors.Is(err, errStale) || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		discardHint(dir, path, run, st)
	}
	return Info{}, false
}

func Lookup(id string) (Info, bool) {
	if axdir.ValidateSessionID(id) != nil {
		return Info{}, false
	}
	dir, err := runtimeDir(false)
	if err != nil {
		return Info{}, false
	}
	if info, ok := lookupRoutedIn(dir, id); ok {
		return info, true
	}
	runs := socketRuns(dir)
	if len(runs) == 0 {
		return Info{}, false
	}
	for _, info := range listRuns(dir, runs, false) {
		if info.ID == id {
			// Warm missing hints even for pre-routing supervisors. A late
			// discovery must never replace a newer registration.
			_ = axdir.WriteFileExclusive(hintPath(dir, id), []byte(info.RunID), 0600)
			return info, true
		}
	}
	return Info{}, false
}
