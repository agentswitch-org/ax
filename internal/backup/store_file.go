package backup

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type fileStore struct {
	dir string
}

func newFileStore(dir string) *fileStore { return &fileStore{dir: filepath.Clean(dir)} }

func (s *fileStore) Location() string { return s.dir }

func (s *fileStore) resolveSafe(name string) (string, error) {
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("invalid backup object name %q", name)
	}
	rel := filepath.FromSlash(name)
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("backup object path %q escapes backup directory", name)
	}
	return rel, nil
}

func (s *fileStore) List(ctx context.Context) ([]ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []ObjectInfo
	addEntry := func(rel string, e os.DirEntry) {
		if e.IsDir() || !strings.HasSuffix(strings.ToLower(rel), ArchiveExt) {
			return
		}
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			out = append(out, ObjectInfo{
				Name: filepath.ToSlash(rel), URI: filepath.Join(s.dir, rel),
				Size: info.Size(), ModTime: info.ModTime().UTC(),
			})
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.IsDir() {
			// Also discover 1-level per-host/node subdirectories (e.g. <root>/srv-01/*.axbak).
			if sub, err := os.ReadDir(filepath.Join(s.dir, e.Name())); err == nil {
				for _, se := range sub {
					addEntry(filepath.Join(e.Name(), se.Name()), se)
				}
			}
			continue
		}
		addEntry(e.Name(), e)
	}
	sortObjectsNewestFirst(out)
	return out, nil
}

func (s *fileStore) Stat(ctx context.Context, name string) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	p, err := s.resolveSafe(name)
	if err != nil {
		return ObjectInfo{}, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer root.Close()
	info, err := root.Stat(p)
	if err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{Name: filepath.ToSlash(name), URI: filepath.Join(s.dir, p), Size: info.Size(), ModTime: info.ModTime().UTC()}, nil
}

func (s *fileStore) OpenReaderAt(ctx context.Context, name string) (ReaderAtCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	p, err := s.resolveSafe(name)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.OpenInRoot(s.dir, p)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

func (s *fileStore) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	p, err := s.resolveSafe(name)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(s.dir)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	dir := filepath.Dir(p)
	if err := root.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	tmpPath := filepath.Join(dir, ".axbak-tmp-"+NewBackupID())
	tmp, err := root.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = root.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	n, copyErr := io.Copy(tmp, r)
	if err := cmp.Or(copyErr, tmp.Sync(), tmp.Close()); err != nil {
		return n, err
	}
	if err := root.Rename(tmpPath, p); err != nil {
		return n, err
	}
	cleanup = false
	return n, nil
}
