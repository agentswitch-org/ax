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

func Claim(id string) (func(), error) { return claim("claims", id) }

func ClaimPermissionRestart(id string) (func(), error) { return claim("permission-restarts", id) }

// Check an existing helper without creating a lock file during discovery.
func PermissionRestartPending(id string) bool {
	if axdir.ValidateSessionID(id) != nil {
		return false
	}
	f, err := os.OpenFile(filepath.Join(axdir.StatePath("permission-restarts"), id), os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return errors.Is(axdir.Lock(f, false), axdir.ErrLocked)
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

func claim(dir, id string) (func(), error) {
	if err := axdir.ValidateSessionID(id); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(axdir.State(dir), id), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := axdir.Lock(f, false); err != nil {
		f.Close()
		return nil, fmt.Errorf("session %s is already in use: %w", id, err)
	}
	return func() { f.Close() }, nil
}
