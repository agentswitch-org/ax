package live

import (
	"fmt"
	"os"
	"path/filepath"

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
	return axdir.Lock(f, false) != nil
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
