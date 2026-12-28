package axdir

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ErrLocked is returned by non-blocking Lock calls when another process holds the lock.
var ErrLocked = errors.New("file is locked")

// WithLock acquires an exclusive advisory lock on path, runs fn, and closes the
// lock file before returning.
func WithLock(path string, fn func() error) error {
	lock, err := AcquireLock(path, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	return fn()
}

// AcquireLock returns an exclusive lock for callers holding multiple files.
// Close the returned file to release it.
func AcquireLock(path string, wait bool) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := Lock(lock, wait); err != nil {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

func ValidateSessionID(id string) error {
	if id == "." || !filepath.IsLocal(id) || strings.ContainsAny(id, "/\\\x00") {
		return fmt.Errorf("invalid session ID %q", id)
	}
	return nil
}

func StatePath(sub ...string) string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(append([]string{base, "ax"}, sub...)...)
}

func State(sub ...string) string {
	root := StatePath()
	d := filepath.Join(append([]string{root}, sub...)...)
	if os.MkdirAll(d, 0o700) == nil {
		os.Chmod(root, 0o700)
	}
	return d
}

func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeFile(path, data, perm, os.Rename, false)
}

func WriteFileExclusive(path string, data []byte, perm os.FileMode) error {
	return writeFile(path, data, perm, os.Link, true)
}

func writeFile(path string, data []byte, perm os.FileMode, publish func(string, string) error, createParents bool) error {
	if path == "" || strings.ContainsRune(path, '\x00') {
		return errors.New("invalid file path")
	}
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	tmp, err := os.CreateTemp(dir, ".ax-*")
	if createParents && os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		tmp, err = os.CreateTemp(dir, ".ax-*")
	}
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	_, writeErr := tmp.Write(data)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return publish(name, cleanPath)
}

func WriteJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(path, data, 0o600, os.Rename, true)
}

func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
