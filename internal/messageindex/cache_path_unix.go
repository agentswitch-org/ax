//go:build unix

package messageindex

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func checkOwnedByCurrentUser(path string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("messageindex: cache path %q is not owned by current user", path)
	}
	return nil
}

func validateDirNoSymlink(path string, create, enforcePrivate bool) error {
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
	if enforcePrivate {
		if err := checkOwnedByCurrentUser(path, fi); err != nil {
			return err
		}
		if fi.Mode().Perm() != 0o700 {
			if err := os.Chmod(path, 0o700); err != nil {
				return fmt.Errorf("messageindex: chmod cache dir %q: %w", path, err)
			}
		}
	}
	return nil
}

func validateOrCreateCacheDirs(base, axRoot, idxDir string, create bool) error {
	// Ensure base itself is not a symlink; create parents if needed when creating.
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
		if fi, sErr := os.Lstat(base); sErr != nil {
			return fmt.Errorf("messageindex: stat cache base %q: %w", base, sErr)
		} else if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("messageindex: invalid cache base %q", base)
		}
	} else {
		return fmt.Errorf("messageindex: stat cache base %q: %w", base, err)
	}

	if err := validateDirNoSymlink(axRoot, create, true); err != nil {
		return err
	}
	return validateDirNoSymlink(idxDir, create, true)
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
	if err := checkOwnedByCurrentUser(path, fi); err != nil {
		return err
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
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("messageindex: open cache file %q: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("messageindex: fstat cache file %q: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("messageindex: cache file %q is not a regular file", path)
	}
	if err := checkOwnedByCurrentUser(path, fi); err != nil {
		return err
	}
	if fi.Mode().Perm() != 0o600 {
		if err := f.Chmod(0o600); err != nil {
			return fmt.Errorf("messageindex: chmod cache file %q: %w", path, err)
		}
	}
	return nil
}

func hardenDBFilePermissions(dbPath string) error {
	for _, p := range dbSidecarPaths(dbPath) {
		fi, err := os.Lstat(p)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("messageindex: stat cache file %q: %w", p, err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("messageindex: refusing unsafe symlink at cache file %q", p)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("messageindex: cache file %q is not a regular file", p)
		}
		if err := checkOwnedByCurrentUser(p, fi); err != nil {
			return err
		}
		if fi.Mode().Perm() != 0o600 {
			if err := os.Chmod(p, 0o600); err != nil {
				return fmt.Errorf("messageindex: chmod cache file %q: %w", p, err)
			}
		}
	}
	return nil
}
