// Package queryfile manages saved AXQL (.axql) query files stored privately
// under the AgentSwitch configuration directory for CLI and picker callers.
package queryfile

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/config"
)

const (
	// Ext is the sole file extension used for saved AXQL queries.
	Ext = ".axql"
	// DirName is the subdirectory under the AX config directory holding saved queries.
	DirName = "queries"
	// MaxBytes bounds the size of a single saved query file (matches the 8 KiB AXQL engine limit).
	MaxBytes = 8 << 10
	// MaxNameLen bounds saved query names (without extension).
	MaxNameLen = 64
)

var (
	// ErrInvalidName indicates an unsafe or malformed saved query name.
	ErrInvalidName = errors.New("invalid query name")
	// ErrInvalidQuery indicates empty, binary, or invalid UTF-8 query text.
	ErrInvalidQuery = errors.New("invalid query content")
	// ErrUnsafePath indicates a symlink or non-regular path hazard.
	ErrUnsafePath = errors.New("unsafe query path")
	// ErrTooLarge indicates a query file exceeding MaxBytes.
	ErrTooLarge = errors.New("query exceeds maximum size")

	validNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

	reservedDeviceNames = map[string]bool{
		"CON": true, "PRN": true, "AUX": true, "NUL": true,
		"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
		"COM6": true, "COM7": true, "COM8": true, "COM9": true,
		"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
		"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
	}
)

// Dir returns the AX saved-queries directory (<config dir>/queries).
func Dir() string {
	return filepath.Clean(filepath.Join(filepath.Dir(config.Path()), DirName))
}

// ValidateName validates a saved query name without extension.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: name must not be empty", ErrInvalidName)
	}
	if strings.HasSuffix(strings.ToLower(name), Ext) {
		return fmt.Errorf("%w: omit %s extension from %q", ErrInvalidName, Ext, name)
	}
	if len(name) > MaxNameLen || !validNameRe.MatchString(name) {
		return fmt.Errorf("%w: %q (use 1-%d ASCII letters, digits, '-' or '_', starting with a letter or digit, without extension)", ErrInvalidName, name, MaxNameLen)
	}
	if reservedDeviceNames[strings.ToUpper(name)] {
		return fmt.Errorf("%w: %q is a reserved name", ErrInvalidName, name)
	}
	return nil
}

// Path returns the expected file path for a validated saved query name.
func Path(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	return filepath.Join(Dir(), name+Ext), nil
}

// List returns sorted saved query names (without .axql extension).
// Missing queries directories return an empty slice without creating anything.
// Symlinks, subdirectories, non-regular entries, and non-.axql files are skipped.
func List() ([]string, error) {
	root, err := openQueriesRoot(false)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []string{}, nil
		}
		return nil, err
	}
	defer root.Close()

	dirFile, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dirFile.Close()

	entries, err := dirFile.ReadDir(-1)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		fname := entry.Name()
		if !strings.HasSuffix(fname, Ext) {
			continue
		}
		name := strings.TrimSuffix(fname, Ext)
		if ValidateName(name) != nil {
			continue
		}
		info, err := root.Lstat(fname)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			continue
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, nil
}

// Load reads a saved query by name (without .axql extension), refusing symlinks,
// non-regular files, and oversized or binary contents.
func Load(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	root, err := openQueriesRoot(false)
	if err != nil {
		return "", err
	}
	defer root.Close()

	return loadAt(root, name+Ext)
}

func loadAt(root *os.Root, fname string) (string, error) {
	linfo, err := root.Lstat(fname)
	if err != nil {
		return "", err
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: query file %q must not be a symlink", ErrUnsafePath, fname)
	}
	if !linfo.Mode().IsRegular() {
		return "", fmt.Errorf("%w: query file %q is not a regular file", ErrUnsafePath, fname)
	}

	f, err := root.OpenFile(fname, os.O_RDONLY|openNoFollowFlag, 0)
	if err != nil {
		if isNoFollowErr(err) {
			return "", fmt.Errorf("%w: query file %q must not be a symlink", ErrUnsafePath, fname)
		}
		return "", err
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
		return "", fmt.Errorf("%w: query file %q changed or is not a regular file", ErrUnsafePath, fname)
	}
	if finfo.Size() > MaxBytes {
		return "", fmt.Errorf("%w: limit is %d bytes", ErrTooLarge, MaxBytes)
	}

	data, err := io.ReadAll(io.LimitReader(f, MaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > MaxBytes {
		return "", fmt.Errorf("%w: limit is %d bytes", ErrTooLarge, MaxBytes)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return "", fmt.Errorf("%w: query file %q must be valid UTF-8 without NUL bytes", ErrInvalidQuery, fname)
	}
	return string(data), nil
}

// Save writes a saved query atomically with private permissions (0700 dir, 0600 file).
// When overwrite is false, Save refuses to replace an existing query and wraps os.ErrExist.
// Existing symlinks and non-regular files are always refused even when overwrite is true.
func Save(name, query string, overwrite bool) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := validateQueryContent(query); err != nil {
		return err
	}
	root, err := openQueriesRoot(true)
	if err != nil {
		return err
	}
	defer root.Close()

	fname := name + Ext
	if err := checkDestination(root, fname, name, overwrite); err != nil {
		return err
	}

	tmpName, tmpFile, err := createPrivateTemp(root)
	if err != nil {
		return err
	}
	removeTmp := true
	defer func() {
		if removeTmp {
			_ = root.Remove(tmpName)
		}
	}()

	if runtime.GOOS != "windows" {
		if err := tmpFile.Chmod(0o600); err != nil {
			_ = tmpFile.Close()
			return err
		}
	}
	if _, err := io.WriteString(tmpFile, query); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := errors.Join(tmpFile.Sync(), tmpFile.Close()); err != nil {
		return err
	}

	if !overwrite {
		if err := root.Link(tmpName, fname); err != nil {
			if errors.Is(err, os.ErrExist) {
				// Distinguish symlink obstruction from ordinary existing query.
				if info, lerr := root.Lstat(fname); lerr == nil && (info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular()) {
					return fmt.Errorf("%w: refusing to replace non-regular target %q", ErrUnsafePath, fname)
				}
				return fmt.Errorf("query %q already exists: %w", name, os.ErrExist)
			}
			return err
		}
		_ = root.Remove(tmpName)
		removeTmp = false
		syncDir(root)
		return nil
	}

	// Re-check destination before atomic rename so symlinks/non-regular files are never clobbered.
	if err := checkDestination(root, fname, name, true); err != nil {
		return err
	}
	if err := root.Rename(tmpName, fname); err != nil {
		return err
	}
	removeTmp = false
	syncDir(root)
	return nil
}

func validateQueryContent(query string) error {
	if len(query) > MaxBytes {
		return fmt.Errorf("%w: limit is %d bytes", ErrTooLarge, MaxBytes)
	}
	if !utf8.ValidString(query) || strings.ContainsRune(query, '\x00') {
		return fmt.Errorf("%w: query must be valid UTF-8 without NUL bytes", ErrInvalidQuery)
	}
	if strings.TrimSpace(query) == "" {
		return fmt.Errorf("%w: query must not be empty", ErrInvalidQuery)
	}
	return nil
}

func checkDestination(root *os.Root, fname, name string, overwrite bool) error {
	info, err := root.Lstat(fname)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: refusing to overwrite symlink %q", ErrUnsafePath, fname)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %q is not a regular file", ErrUnsafePath, fname)
	}
	if !overwrite {
		return fmt.Errorf("query %q already exists: %w", name, os.ErrExist)
	}
	return nil
}

func openQueriesRoot(create bool) (*os.Root, error) {
	dir := Dir()
	info, err := os.Lstat(dir)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) || !create {
			return nil, err
		}
		parent := filepath.Dir(dir)
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return nil, err
		}
		if mkErr := os.Mkdir(dir, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return nil, mkErr
		} else if mkErr == nil && runtime.GOOS != "windows" {
			_ = os.Chmod(dir, 0o700)
		}
		info, err = os.Lstat(dir)
		if err != nil {
			return nil, err
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: queries directory %q must not be a symlink", ErrUnsafePath, dir)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: queries path %q is not a directory", ErrUnsafePath, dir)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	opened, err := root.Open(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	finfo, statErr := opened.Stat()
	_ = opened.Close()
	if statErr != nil {
		_ = root.Close()
		return nil, statErr
	}
	if !finfo.IsDir() || !os.SameFile(info, finfo) {
		_ = root.Close()
		return nil, fmt.Errorf("%w: queries directory %q changed during open", ErrUnsafePath, dir)
	}
	return root, nil
}

func createPrivateTemp(root *os.Root) (string, *os.File, error) {
	var buf [8]byte
	for range 32 {
		if _, err := rand.Read(buf[:]); err != nil {
			return "", nil, err
		}
		name := ".ax-query-" + hex.EncodeToString(buf[:]) + ".tmp"
		f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			return name, f, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", nil, err
		}
	}
	return "", nil, errors.New("could not allocate temporary query file")
}
