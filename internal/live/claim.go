package live

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func Claim(id string) (func(), error) { return claim(id, false) }

// ClaimOMP marks the existing claim file so a launch UUID cannot become an
// alias for a replacement process after /new, even after the original exits.
// This is only a veto: the marker never authorizes access to a Session.
func ClaimOMP(id string) (func(), error) { return claim(id, true) }

func IsOMPLaunch(id string) bool {
	if axdir.ValidateSessionID(id) != nil {
		return false
	}
	data, err := os.ReadFile(axdir.StatePath("claims", id))
	return string(data) == "omp" || err != nil && !errors.Is(err, os.ErrNotExist)
}

func ClaimPermissionRestart(id string) (func(), error) {
	return ClaimPermissionRestartMode(id, "")
}

// ClaimSupervisorUpgrade acquires a non-blocking per-Session lock so two
// concurrent supervisor upgrades cannot race against each other.
func ClaimSupervisorUpgrade(id string) (func(), error) {
	f, err := lockSessionFile("supervisor-upgrades", id)
	if err != nil {
		return nil, fmt.Errorf("supervisor upgrade already in progress for session %s: %w", id, err)
	}
	return func() { f.Close() }, nil
}

// SupervisorUpgradePending reports whether a local supervisor upgrade currently
// holds the per-Session upgrade lock without creating a lock file.
func SupervisorUpgradePending(id string) bool {
	if axdir.ValidateSessionID(id) != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(axdir.StatePath("supervisor-upgrades"), id), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(axdir.Lock(f, false), axdir.ErrLocked)
}

func lockSessionFile(subdir, id string) (*os.File, error) {
	if err := axdir.ValidateSessionID(id); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(axdir.State(subdir), id), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := axdir.Lock(f, false); err != nil {
		f.Close()
		return nil, fmt.Errorf("session %s is already in use: %w", id, err)
	}
	return f, nil
}

func scanStateFiles(subdir string, read func(string) string) map[string]string {
	entries, err := os.ReadDir(axdir.StatePath(subdir))
	if err != nil || len(entries) == 0 {
		return nil
	}
	var out map[string]string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if val := read(e.Name()); val != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[e.Name()] = val
		}
	}
	return out
}

func ClaimPermissionRestartMode(id, mode string) (func(), error) {
	f, err := lockSessionFile("permission-restarts", id)
	if err != nil {
		return nil, err
	}
	_ = f.Truncate(0)
	if mode == "on" || mode == "off" {
		_, _ = f.WriteAt([]byte(" "+mode), 0)
	}
	return func() {
		_, _ = f.WriteAt([]byte("    "), 0)
		_ = f.Truncate(0)
		f.Close()
	}, nil
}

// Check an existing helper without creating a lock file during discovery.
func PermissionRestartPending(id string) bool {
	return PermissionRestartMode(id) != ""
}

func PermissionRestartMode(id string) string {
	if axdir.ValidateSessionID(id) != nil {
		return ""
	}
	f, err := os.OpenFile(filepath.Join(axdir.StatePath("permission-restarts"), id), os.O_RDWR, 0)
	if err != nil {
		return ""
	}
	defer f.Close()
	if !errors.Is(axdir.Lock(f, false), axdir.ErrLocked) {
		return ""
	}
	buf := make([]byte, 16)
	n, _ := f.ReadAt(buf, 1)
	switch strings.TrimSpace(string(buf[:n])) {
	case "on":
		return "on"
	case "off":
		return "off"
	default:
		return "pending"
	}
}

func PermissionRestartModes() map[string]string {
	return scanStateFiles("permission-restarts", PermissionRestartMode)
}

func RecentPermissionErrors(since time.Time) map[string]string {
	return scanStateFiles("permission-errors", func(id string) string {
		return ReadPermissionError(id, since)
	})
}

func permissionErrorPath(id string, create bool) string {
	if create {
		return filepath.Join(axdir.State("permission-errors"), id)
	}
	return filepath.Join(axdir.StatePath("permission-errors"), id)
}

// WritePermissionError records a detached permission relaunch error so the
// picker can surface it inline instead of failing silently in a background pane.
func WritePermissionError(id string, err error) {
	if err == nil || axdir.ValidateSessionID(id) != nil {
		return
	}
	msg := strings.ReplaceAll(strings.TrimSpace(err.Error()), "\n", "; ")
	if msg == "" {
		return
	}
	_ = axdir.WriteFileAtomic(permissionErrorPath(id, true), []byte(msg), 0o600)
}

func ClearPermissionError(id string) {
	if axdir.ValidateSessionID(id) != nil {
		return
	}
	_ = os.Remove(permissionErrorPath(id, false))
}

func ReadPermissionError(id string, since time.Time) string {
	if axdir.ValidateSessionID(id) != nil {
		return ""
	}
	path := permissionErrorPath(id, false)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8192 {
		return ""
	}
	if !since.IsZero() && info.ModTime().Before(since.Add(-time.Second)) {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func claim(id string, omp bool) (func(), error) {
	f, err := lockSessionFile("claims", id)
	if err != nil {
		return nil, err
	}
	if omp {
		if _, err := f.WriteAt([]byte("omp"), 0); err != nil {
			f.Close()
			return nil, err
		}
	}
	return func() { f.Close() }, nil
}
