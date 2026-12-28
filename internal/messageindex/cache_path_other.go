//go:build !unix

package messageindex

import (
	"errors"
	"fmt"
	"os"
)

func validateDirNoSymlink(path string, create bool) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("messageindex: stat cache dir %q: %w", path, err)
		}
		if !create {
			return os.ErrNotExist
		}
		if mkErr := os.Mkdir(path, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
			return fmt.Errorf("messageindex: create cache dir %q: %w", path, mkErr)
		}
		fi, err = os.Lstat(path)
		if err != nil {
			return fmt.Errorf("messageindex: stat cache dir %q: %w", path, err)
		}
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("messageindex: refusing unsafe symlink at cache dir %q", path)
	}
	if !fi.IsDir() {
		return fmt.Errorf("messageindex: cache path %q is not a directory", path)
	}
	return nil
}

func validateOrCreateCacheDirs(base, axRoot, idxDir string, create bool) error {
	if fi, err := os.Lstat(base); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("messageindex: refusing unsafe symlink at cache base %q", base)
		}
		if !fi.IsDir() {
			return fmt.Errorf("messageindex: cache base %q is not a directory", base)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		if !create {
			return os.ErrNotExist
		}
		if mkErr := os.MkdirAll(base, 0o700); mkErr != nil {
			return fmt.Errorf("messageindex: create cache base %q: %w", base, mkErr)
		}
	} else {
		return fmt.Errorf("messageindex: stat cache base %q: %w", base, err)
	}
	if err := validateDirNoSymlink(axRoot, create); err != nil {
		return err
	}
	return validateDirNoSymlink(idxDir, create)
}

func checkSafeFile(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("messageindex: stat cache file %q: %w", path, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("messageindex: refusing unsafe symlink at cache file %q", path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("messageindex: cache file %q is not a regular file", path)
	}
	return nil
}

func checkSafeDBFiles(dbPath string) error {
	for _, p := range dbSidecarPaths(dbPath) {
		if err := checkSafeFile(p); err != nil {
			return err
		}
	}
	return nil
}

func ensurePrivateRegularFile(path string) error {
	if err := checkSafeFile(path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("messageindex: open cache file %q: %w", path, err)
	}
	return f.Close()
}

func hardenDBFilePermissions(dbPath string) error {
	return checkSafeDBFiles(dbPath)
}
