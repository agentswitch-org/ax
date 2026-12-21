package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
)

// ObjectInfo describes one discovered .axbak file in a backup location.
type ObjectInfo struct {
	Name    string    `json:"name"`
	URI     string    `json:"uri"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time,omitzero"`
}

// ReaderAtCloser combines io.ReaderAt with io.Closer for random-access ZIP reads.
type ReaderAtCloser interface {
	io.ReaderAt
	io.Closer
}

// Store is the minimal dumb storage contract implemented by file://, s3://,
// sftp://, and stdio backends.
type Store interface {
	Location() string
	List(ctx context.Context) ([]ObjectInfo, error)
	Stat(ctx context.Context, name string) (ObjectInfo, error)
	OpenReaderAt(ctx context.Context, name string) (ReaderAtCloser, int64, error)
	Put(ctx context.Context, name string, r io.Reader) (int64, error)
}

// ResolveLocation maps a configured [[backup]] name or raw URI/path to a
// BackupLocation config struct.
func ResolveLocation(cfg config.Config, target string) (config.BackupLocation, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		if len(cfg.Backups) == 1 {
			return cfg.Backups[0], nil
		}
		if len(cfg.Backups) == 0 {
			return config.BackupLocation{}, fmt.Errorf("no backup location specified and no [[backup]] entries configured in config.toml")
		}
		names := make([]string, len(cfg.Backups))
		for i, b := range cfg.Backups {
			names[i] = b.Name
		}
		return config.BackupLocation{}, fmt.Errorf("multiple [[backup]] locations configured (%s); specify one explicitly", strings.Join(names, ", "))
	}
	if b, ok := cfg.BackupByName(target); ok {
		return b, nil
	}
	return config.BackupLocation{Name: target, URI: target}, nil
}

// OpenStore opens a Store for a configured [[backup]] name, file:// URI,
// local directory path, s3:// URI, or sftp:// URI.
func OpenStore(cfg config.Config, target string) (Store, error) {
	loc, err := ResolveLocation(cfg, target)
	if err != nil {
		return nil, err
	}
	return OpenLocation(loc)
}

// OpenLocation opens a Store from an already-resolved BackupLocation.
func OpenLocation(loc config.BackupLocation) (Store, error) {
	raw := strings.TrimSpace(loc.URI)
	if raw == "" {
		return nil, fmt.Errorf("backup location URI is empty")
	}
	if raw == "-" {
		return nil, fmt.Errorf("stdio '-' cannot be opened as a directory store")
	}
	if !strings.Contains(raw, "://") {
		return newFileStore(config.ExpandHome(raw)), nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid backup URI %q: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "file":
		p := u.Path
		if u.Host != "" && u.Host != "localhost" {
			// Handle file://~/path or UNC-style paths gracefully.
			if u.Host == "~" {
				p = "~" + p
			} else {
				p = "//" + u.Host + p
			}
		}
		if len(p) >= 3 && p[0] == '/' && p[2] == ':' {
			// file:///C:/path on Windows.
			p = p[1:]
		}
		return newFileStore(config.ExpandHome(filepath.FromSlash(p))), nil
	case "s3":
		return newS3Store(loc, u)
	case "sftp":
		return newSFTPStore(u)
	default:
		return nil, fmt.Errorf("unsupported backup storage scheme %q (supported: file://, s3://, sftp://, local path, or '-')", u.Scheme)
	}
}

// OpenSingleArchive opens a specific .axbak archive specified either as:
//   - "-" (reads from stdin),
//   - a direct local path or URI ending in .axbak (file://, s3://, sftp://), or
//   - an object name inside the backup location `fromTarget`.
func OpenSingleArchive(ctx context.Context, cfg config.Config, ref, fromTarget string, stdin io.Reader) (*ArchiveReader, io.Closer, ObjectInfo, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, nil, ObjectInfo{}, fmt.Errorf("backup archive path or ID is required")
	}
	if ref == "-" {
		if stdin == nil {
			stdin = os.Stdin
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, nil, ObjectInfo{}, fmt.Errorf("read backup from stdin: %w", err)
		}
		ar, err := OpenArchive(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			return nil, nil, ObjectInfo{}, err
		}
		return ar, io.NopCloser(nil), ObjectInfo{Name: "-", URI: "-", Size: int64(len(data))}, nil
	}

	// Direct URI to an .axbak object (e.g. s3://bucket/prefix/foo.axbak or sftp://host/dir/foo.axbak or file:///dir/foo.axbak).
	if strings.Contains(ref, "://") {
		u, err := url.Parse(ref)
		if err != nil {
			return nil, nil, ObjectInfo{}, err
		}
		dirURI, name := splitObjectURI(u)
		loc := config.BackupLocation{Name: dirURI, URI: dirURI}
		// Inherit endpoint/region/profile if a configured location matches the same bucket/host prefix.
		if fromTarget != "" {
			if cfgLoc, ok := cfg.BackupByName(fromTarget); ok {
				loc.Region = cfgLoc.Region
				loc.Endpoint = cfgLoc.Endpoint
				loc.PathStyle = cfgLoc.PathStyle
				loc.Profile = cfgLoc.Profile
			}
		}
		st, err := OpenLocation(loc)
		if err != nil {
			return nil, nil, ObjectInfo{}, err
		}
		return openFromStore(ctx, st, name)
	}

	// Direct local .axbak file path that exists on disk.
	expanded := config.ExpandHome(ref)
	if fromTarget == "" || filepath.IsAbs(expanded) {
		if info, err := os.Stat(expanded); err == nil && !info.IsDir() {
			f, err := os.Open(expanded)
			if err != nil {
				return nil, nil, ObjectInfo{}, err
			}
			ar, err := OpenArchive(f, info.Size())
			if err != nil {
				_ = f.Close()
				return nil, nil, ObjectInfo{}, err
			}
			abs, _ := filepath.Abs(expanded)
			return ar, f, ObjectInfo{
				Name:    filepath.Base(expanded),
				URI:     abs,
				Size:    info.Size(),
				ModTime: info.ModTime().UTC(),
			}, nil
		}

	}
	// Otherwise resolve ref as an object name or backup ID prefix inside fromTarget.
	st, err := OpenStore(cfg, fromTarget)
	if err != nil {
		return nil, nil, ObjectInfo{}, err
	}
	if strings.HasSuffix(strings.ToLower(ref), ArchiveExt) {
		return openFromStore(ctx, st, ref)
	}
	objs, err := st.List(ctx)
	if err != nil {
		return nil, nil, ObjectInfo{}, err
	}
	var matched []ObjectInfo
	for _, o := range objs {
		if o.Name == ref || strings.TrimSuffix(o.Name, ArchiveExt) == ref || strings.Contains(o.Name, ref) {
			matched = append(matched, o)
		}
	}
	if len(matched) == 0 {
		return nil, nil, ObjectInfo{}, fmt.Errorf("backup %q not found in %s", ref, st.Location())
	}
	if len(matched) > 1 {
		names := make([]string, 0, min(5, len(matched)))
		for _, m := range matched[:min(5, len(matched))] {
			names = append(names, m.Name)
		}
		return nil, nil, ObjectInfo{}, fmt.Errorf("backup %q is ambiguous (%s)", ref, strings.Join(names, ", "))
	}
	return openFromStore(ctx, st, matched[0].Name)
}

func openFromStore(ctx context.Context, st Store, name string) (*ArchiveReader, io.Closer, ObjectInfo, error) {
	info, err := st.Stat(ctx, name)
	if err != nil {
		return nil, nil, ObjectInfo{}, err
	}
	ra, size, err := st.OpenReaderAt(ctx, name)
	if err != nil {
		return nil, nil, ObjectInfo{}, err
	}
	ar, err := OpenArchive(ra, size)
	if err != nil {
		_ = ra.Close()
		return nil, nil, ObjectInfo{}, err
	}
	return ar, ra, info, nil
}

func splitObjectURI(u *url.URL) (dirURI, name string) {
	cleaned := strings.TrimRight(u.Path, "/")
	idx := strings.LastIndex(cleaned, "/")
	clone := *u
	if idx < 0 {
		clone.Path = ""
		return clone.String(), cleaned
	}
	clone.Path = cleaned[:idx]
	if idx == 0 {
		clone.Path = "/"
	}
	clone.RawPath = ""
	return clone.String(), cleaned[idx+1:]
}

func sortObjectsNewestFirst(objs []ObjectInfo) {
	slices.SortFunc(objs, func(a, b ObjectInfo) int {
		// Filenames begin with UTC YYYYMMDDTHHMMSSZ; descending name sorts newest first.
		if a.Name != b.Name {
			if a.Name > b.Name {
				return -1
			}
			return 1
		}
		if !a.ModTime.Equal(b.ModTime) {
			if a.ModTime.After(b.ModTime) {
				return -1
			}
			return 1
		}
		return 0
	})
}

// rangeBlockReader wraps a remote byte-range fetch function into an io.ReaderAt
// with a prefetched tail window and bounded LRU-ish block cache so Go's
// archive/zip reads the Central Directory + manifest.json in 1-2 range calls.
type rangeBlockReader struct {
	mu        sync.Mutex
	size      int64
	fetch     func(start, end int64) ([]byte, error) // inclusive [start, end]
	closeFn   func() error
	tailStart int64
	tailBuf   []byte
	blocks    map[int64][]byte
	blockSize int64
}

func newRangeBlockReader(size int64, blockSize int64, fetch func(start, end int64) ([]byte, error), closeFn func() error) *rangeBlockReader {
	if blockSize <= 0 {
		blockSize = 64 << 10
	}
	return &rangeBlockReader{
		size: size,
		fetch: func(start, end int64) ([]byte, error) {
			data, err := fetch(start, end)
			if err == nil && int64(len(data)) != end-start+1 {
				return nil, io.ErrUnexpectedEOF
			}
			return data, err
		},
		closeFn:   closeFn,
		tailStart: -1,
		blocks:    map[int64][]byte{},
		blockSize: blockSize,
	}
}

func (r *rangeBlockReader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if off < 0 {
		return 0, fmt.Errorf("negative read offset %d", off)
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := len(p)
	if int64(want) > r.size-off {
		want = int(r.size - off)
	}
	if want == 0 {
		return 0, nil
	}

	// Serve tail reads from the prefetched 64 KiB tail window (covers ZIP EOCD + Central Directory).
	tailWindow := min(r.size, int64(64<<10))
	if off >= r.size-tailWindow {
		if r.tailStart < 0 {
			start := r.size - tailWindow
			buf, err := r.fetch(start, r.size-1)
			if err != nil {
				return 0, err
			}
			r.tailStart = start
			r.tailBuf = buf
		}
		rel := off - r.tailStart
		if rel >= 0 && rel < int64(len(r.tailBuf)) {
			n := copy(p[:want], r.tailBuf[rel:])
			if n == want {
				if n < len(p) {
					return n, io.EOF
				}
				return n, nil
			}
		}
	}

	// Large single reads (e.g. fetching one selected session entry): fetch directly in one range call.
	if int64(want) >= r.blockSize {
		buf, err := r.fetch(off, off+int64(want)-1)
		if err != nil {
			return 0, err
		}
		n := copy(p[:want], buf)
		if n < len(p) {
			return n, io.EOF
		}
		return n, nil
	}

	// Small reads: cache aligned blocks.
	total := 0
	for total < want {
		cur := off + int64(total)
		blk := cur / r.blockSize
		buf, ok := r.blocks[blk]
		if !ok {
			start := blk * r.blockSize
			end := min(r.size-1, start+r.blockSize-1)
			var err error
			buf, err = r.fetch(start, end)
			if err != nil {
				return total, err
			}
			if len(r.blocks) >= 32 {
				clear(r.blocks)
			}
			r.blocks[blk] = buf
		}
		rel := cur - blk*r.blockSize
		if rel >= int64(len(buf)) {
			break
		}
		n := copy(p[total:want], buf[rel:])
		if n == 0 {
			break
		}
		total += n
	}
	if total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (r *rangeBlockReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closeFn != nil {
		return r.closeFn()
	}
	return nil
}
