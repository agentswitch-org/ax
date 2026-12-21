package backup

import (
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

func newFileStore(dir string) *fileStore {
	return &fileStore{dir: filepath.Clean(dir)}
}

func (s *fileStore) Location() string {
	return s.dir
}

func (s *fileStore) resolveSafe(name string) (string, error) {
	if strings.TrimSpace(name) == "" || strings.ContainsRune(name, '\x00') {
		return "", fmt.Errorf("invalid backup object name %q", name)
	}
	rel := filepath.FromSlash(strings.TrimPrefix(name, "/"))
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("backup object path %q escapes backup directory", name)
	}
	return filepath.Join(s.dir, rel), nil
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
	addFile := func(rel string, info os.FileInfo) {
		if info == nil || info.IsDir() || !strings.HasSuffix(strings.ToLower(rel), ArchiveExt) {
			return
		}
		out = append(out, ObjectInfo{
			Name:    filepath.ToSlash(rel),
			URI:     filepath.Join(s.dir, rel),
			Size:    info.Size(),
			ModTime: info.ModTime().UTC(),
		})
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if e.IsDir() {
			// Also discover 1-level per-host/node subdirectories (e.g. <root>/cx-001/*.axbak).
			sub, err := os.ReadDir(filepath.Join(s.dir, e.Name()))
			if err != nil {
				continue
			}
			for _, se := range sub {
				if se.IsDir() || !strings.HasSuffix(strings.ToLower(se.Name()), ArchiveExt) {
					continue
				}
				if info, err := se.Info(); err == nil {
					addFile(filepath.Join(e.Name(), se.Name()), info)
				}
			}
			continue
		}
		if info, err := e.Info(); err == nil {
			addFile(e.Name(), info)
		}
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
	info, err := os.Stat(p)
	if err != nil {
		return ObjectInfo{}, err
	}
	return ObjectInfo{
		Name:    filepath.ToSlash(name),
		URI:     p,
		Size:    info.Size(),
		ModTime: info.ModTime().UTC(),
	}, nil
}

func (s *fileStore) OpenReaderAt(ctx context.Context, name string) (ReaderAtCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	p, err := s.resolveSafe(name)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(p)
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
	dir := filepath.Dir(p)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, err
	}
	tmp, err := os.CreateTemp(dir, ".axbak-tmp-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, err
	}
	n, copyErr := io.Copy(tmp, r)
	syncErr := tmp.Sync()
	closeErr := tmp.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if syncErr != nil {
		return n, syncErr
	}
	if closeErr != nil {
		return n, closeErr
	}
	if err := os.Rename(tmpPath, p); err != nil {
		return n, err
	}
	cleanup = false
	return n, nil
}
