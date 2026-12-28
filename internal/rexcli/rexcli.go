// Package rexcli locates the stock Rex command without starting a server.
package rexcli

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// LookPath also works outside Rex.app, where the server bundle's command
// directory is normally missing from PATH. Never run a relative PATH hit.
func LookPath() (string, error) {
	if path, err := exec.LookPath("rex"); err == nil && filepath.IsAbs(path) {
		return path, nil
	}
	if runtime.GOOS == "darwin" {
		if home, err := os.UserHomeDir(); err == nil && filepath.IsAbs(home) {
			path := filepath.Join(home, "Library", "Application Support", "com.superlogical.rex", "RexServer", "Versions", "Current", "Rex Server.app", "Contents", "MacOS", "rex")
			if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0 {
				return path, nil
			}
		}
	}
	return "", exec.ErrNotFound
}
