package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/shell"
)

const (
	MaxAttachmentBytes = 20 << 20
	MaxMediaBytes      = 50 << 20
	uploadRetainAge    = 7 * 24 * time.Hour
)

type AttachmentResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
	Kind string `json:"kind"`
}

type MediaFile struct {
	Name        string
	ContentType string
	Kind        string
	ModTime     time.Time
	Data        []byte
	File        *os.File
	Size        int64
}

func (m *MediaFile) Close() error {
	if m != nil && m.File != nil {
		return m.File.Close()
	}
	return nil
}

type mediaSpec struct {
	mime string
	kind string
}

var mediaByExt = map[string]mediaSpec{
	".png":  {mime: "image/png", kind: "image"},
	".jpg":  {mime: "image/jpeg", kind: "image"},
	".jpeg": {mime: "image/jpeg", kind: "image"},
	".gif":  {mime: "image/gif", kind: "image"},
	".webp": {mime: "image/webp", kind: "image"},
	".avif": {mime: "image/avif", kind: "image"},
	".bmp":  {mime: "image/bmp", kind: "image"},
	".ico":  {mime: "image/x-icon", kind: "image"},
	".svg":  {mime: "image/svg+xml", kind: "image"},
	".mp4":  {mime: "video/mp4", kind: "video"},
	".m4v":  {mime: "video/mp4", kind: "video"},
	".webm": {mime: "video/webm", kind: "video"},
	".mov":  {mime: "video/quicktime", kind: "video"},
	".mp3":  {mime: "audio/mpeg", kind: "audio"},
	".wav":  {mime: "audio/wav", kind: "audio"},
	".ogg":  {mime: "audio/ogg", kind: "audio"},
	".m4a":  {mime: "audio/mp4", kind: "audio"},
	".flac": {mime: "audio/flac", kind: "audio"},
	".pdf":  {mime: "application/pdf", kind: "pdf"},
}

var extByMIME = map[string]string{
	"image/png":       ".png",
	"image/jpeg":      ".jpg",
	"image/gif":       ".gif",
	"image/webp":      ".webp",
	"image/avif":      ".avif",
	"image/svg+xml":   ".svg",
	"video/mp4":       ".mp4",
	"video/webm":      ".webm",
	"audio/mpeg":      ".mp3",
	"audio/wav":       ".wav",
	"application/pdf": ".pdf",
	"text/plain":      ".txt",
}

func MediaInfoForPath(raw string) (string, string, bool) {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(raw)))
	spec, ok := mediaByExt[ext]
	if !ok {
		return "", "", false
	}
	return spec.mime, spec.kind, true
}

func validateMediaHeader(ext string, head []byte) bool {
	if len(head) == 0 {
		return false
	}
	switch strings.ToLower(ext) {
	case ".png":
		return bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n"))
	case ".jpg", ".jpeg":
		return len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff
	case ".gif":
		return bytes.HasPrefix(head, []byte("GIF87a")) || bytes.HasPrefix(head, []byte("GIF89a"))
	case ".webp":
		return len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WEBP"
	case ".avif", ".mp4", ".m4v", ".m4a":
		return len(head) >= 12 && string(head[4:8]) == "ftyp"
	case ".mov":
		if len(head) < 8 {
			return false
		}
		box := string(head[4:8])
		return box == "ftyp" || box == "moov" || box == "mdat" || box == "wide" || box == "free"
	case ".bmp":
		return bytes.HasPrefix(head, []byte("BM"))
	case ".ico":
		return len(head) >= 4 && head[0] == 0 && head[1] == 0 && (head[2] == 1 || head[2] == 2) && head[3] == 0
	case ".svg":
		if bytes.IndexByte(head, 0) >= 0 || !utf8.Valid(head) {
			return false
		}
		low := strings.ToLower(strings.TrimSpace(string(head)))
		return strings.Contains(low, "<svg")
	case ".webm":
		return len(head) >= 4 && head[0] == 0x1a && head[1] == 0x45 && head[2] == 0xdf && head[3] == 0xa3
	case ".mp3":
		return bytes.HasPrefix(head, []byte("ID3")) || (len(head) >= 2 && head[0] == 0xff && (head[1]&0xe0) == 0xe0)
	case ".wav":
		return len(head) >= 12 && string(head[0:4]) == "RIFF" && string(head[8:12]) == "WAVE"
	case ".ogg":
		return bytes.HasPrefix(head, []byte("OggS"))
	case ".flac":
		return bytes.HasPrefix(head, []byte("fLaC"))
	case ".pdf":
		return bytes.HasPrefix(head, []byte("%PDF-"))
	default:
		return false
	}
}

func sanitizeUploadName(rawName, mimeType string) (stored, display string) {
	cleaned := strings.ReplaceAll(strings.TrimSpace(rawName), "\\", "/")
	base := path.Base(cleaned)
	if base == "" || base == "." || base == "/" {
		base = "attachment"
	}
	rawExt := filepath.Ext(base)
	rawStem := strings.TrimSuffix(base, rawExt)

	var stemBuf strings.Builder
	lastDash := false
	for _, r := range rawStem {
		ok := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if ok {
			stemBuf.WriteRune(r)
			lastDash = false
		} else if !lastDash && stemBuf.Len() > 0 {
			stemBuf.WriteByte('-')
			lastDash = true
		}
		if stemBuf.Len() >= 64 {
			break
		}
	}
	stem := strings.Trim(stemBuf.String(), ".-_")
	if stem == "" {
		stem = "attachment"
	}

	var extBuf strings.Builder
	for _, r := range strings.ToLower(strings.TrimPrefix(rawExt, ".")) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			extBuf.WriteRune(r)
			if extBuf.Len() >= 10 {
				break
			}
		}
	}
	ext := ""
	if extBuf.Len() > 0 {
		ext = "." + extBuf.String()
	} else {
		baseMIME := strings.ToLower(strings.TrimSpace(strings.Split(mimeType, ";")[0]))
		ext = extByMIME[baseMIME]
	}

	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	prefix := hex.EncodeToString(rnd[:])
	display = stem + ext
	stored = prefix + "-" + display
	return stored, display
}

var (
	remoteHostExecStdin func(context.Context, []string, []byte) ([]byte, error)
	pruneMu             sync.Mutex
	pruneCursor         int
)

func execRemoteHostWithStdin(ctx context.Context, cmd remoteCmd, stdin []byte) ([]byte, error) {
	remoteHostExecMu.RLock()
	fn := remoteHostExecStdin
	remoteHostExecMu.RUnlock()
	if fn != nil {
		return fn(ctx, cmd.argv(), stdin)
	}
	if cmd.bin == "" {
		return nil, errors.New("empty remote command")
	}
	c := exec.CommandContext(ctx, cmd.bin, cmd.args...)
	c.Stdin = bytes.NewReader(stdin)
	return c.Output()
}

func execRemoteHostLimited(ctx context.Context, cmd remoteCmd, limit int64) ([]byte, error) {
	remoteHostExecMu.RLock()
	fn := remoteHostExec
	remoteHostExecMu.RUnlock()
	if fn != nil {
		out, err := fn(ctx, cmd.argv())
		if err != nil {
			return nil, err
		}
		if int64(len(out)) > limit {
			return nil, fmt.Errorf("%w: remote media exceeds size limit", ErrInvalidInput)
		}
		return out, nil
	}
	if cmd.bin == "" {
		return nil, errors.New("empty remote command")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := exec.CommandContext(runCtx, cmd.bin, cmd.args...)
	stdout, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	data, readErr := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(data)) > limit {
		cancel()
		_ = c.Wait()
		return nil, fmt.Errorf("%w: remote media exceeds size limit", ErrInvalidInput)
	}
	waitErr := c.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		return nil, waitErr
	}
	return data, nil
}

func pruneOldUploads(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	cutoff := time.Now().Add(-uploadRetainAge)
	const batch = 64
	pruneMu.Lock()
	start := pruneCursor % len(entries)
	pruneCursor = (start + batch) % len(entries)
	pruneMu.Unlock()
	limit := min(batch, len(entries))
	for i := range limit {
		e := entries[(start+i)%len(entries)]
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = root.Remove(e.Name())
	}
}

func RemoveLocalUpload(storedPath string) {
	uploadDir := axdir.State("uploads")
	if uploadDir == "" || storedPath == "" {
		return
	}
	rel, err := filepath.Rel(uploadDir, filepath.Clean(storedPath))
	if err != nil || rel == "" || rel == "." || !filepath.IsLocal(rel) || strings.Contains(rel, string(filepath.Separator)) {
		return
	}
	root, err := os.OpenRoot(uploadDir)
	if err != nil {
		return
	}
	defer root.Close()
	_ = root.Remove(rel)
}

func (s *Service) SaveSessionAttachment(ctx context.Context, id, filename, mimeType string, data []byte) (AttachmentResult, error) {
	if err := ctx.Err(); err != nil {
		return AttachmentResult{}, err
	}
	if len(data) == 0 {
		return AttachmentResult{}, fmt.Errorf("%w: empty attachment", ErrInvalidInput)
	}
	if len(data) > MaxAttachmentBytes {
		return AttachmentResult{}, fmt.Errorf("%w: attachment exceeds %d MiB limit", ErrInvalidInput, MaxAttachmentBytes>>20)
	}
	cfg, _, err := s.configAndMux()
	if err != nil {
		return AttachmentResult{}, err
	}

	storedName, displayName := sanitizeUploadName(filename, mimeType)
	detectedMIME := strings.TrimSpace(strings.Split(mimeType, ";")[0])
	if m, _, ok := MediaInfoForPath(storedName); ok {
		detectedMIME = m
	} else if detectedMIME == "" {
		detectedMIME = http.DetectContentType(data)
	}
	_, kind, isMedia := MediaInfoForPath(storedName)
	if !isMedia {
		kind = "file"
	}

	trimmedID := strings.TrimSpace(id)
	if trimmedID != "" {
		if host, _, isPeer, pErr := s.resolvePeerKey(cfg, trimmedID); isPeer {
			if pErr != nil {
				return AttachmentResult{}, pErr
			}
			if _, _, err := s.resolveSession(cfg, trimmedID); err != nil {
				return AttachmentResult{}, err
			}
			h, ok := findConfiguredHost(cfg, host)
			if !ok {
				return AttachmentResult{}, fmt.Errorf("%w: unknown host %q", ErrNotFound, host)
			}
			if strings.EqualFold(strings.TrimSpace(h.Shell), "powershell") {
				return AttachmentResult{}, fmt.Errorf("%w: remote uploads are not supported on PowerShell hosts", ErrInvalidInput)
			}
			script := `umask 077; d="${XDG_STATE_HOME:-$HOME/.local/state}/ax/uploads"; ` +
				`[ ! -L "$d" ] || exit 43; mkdir -p "$d" && chmod 700 "$d" && [ ! -L "$d" ] || exit 43; ` +
				`out="$d/"` + shell.Quote(storedName) + `; set -C; cat > "$out" || exit 45; ` +
				`find "$d" -maxdepth 1 -type f -mtime +7 -delete 2>/dev/null || true; ` +
				`printf '%s\n' "$out"`
			cmd, err := remoteShellCommand(h, false, script)
			if err != nil {
				return AttachmentResult{}, err
			}
			pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
			defer cancel()
			out, err := execRemoteHostWithStdin(pctx, cmd, data)
			if err != nil {
				return AttachmentResult{}, peerExecErr("stage attachment", host, err)
			}
			remotePath := strings.TrimSpace(string(out))
			if remotePath == "" || !strings.HasSuffix(remotePath, "/"+storedName) {
				return AttachmentResult{}, fmt.Errorf("remote host %q returned invalid staged path", host)
			}
			return AttachmentResult{
				Path: remotePath,
				Name: displayName,
				MIME: detectedMIME,
				Size: int64(len(data)),
				Kind: kind,
			}, nil
		}
		if _, _, err := s.resolveLocalSession(cfg, trimmedID); err != nil {
			return AttachmentResult{}, err
		}
	}

	uploadDir := axdir.State("uploads")
	if err := os.MkdirAll(uploadDir, 0o700); err != nil {
		return AttachmentResult{}, err
	}
	root, err := os.OpenRoot(uploadDir)
	if err != nil {
		return AttachmentResult{}, err
	}
	defer root.Close()

	f, err := root.OpenFile(storedName, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return AttachmentResult{}, err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = root.Remove(storedName)
		return AttachmentResult{}, err
	}
	if err := f.Close(); err != nil {
		_ = root.Remove(storedName)
		return AttachmentResult{}, err
	}
	pruneOldUploads(uploadDir)

	return AttachmentResult{
		Path: filepath.Join(uploadDir, storedName),
		Name: displayName,
		MIME: detectedMIME,
		Size: int64(len(data)),
		Kind: kind,
	}, nil
}

func normalizeMediaRequestPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return "", fmt.Errorf("%w: invalid media path", ErrInvalidInput)
	}
	if strings.HasPrefix(strings.ToLower(p), "file://") {
		rest := p[len("file://"):]
		if idx := strings.IndexByte(rest, '#'); idx >= 0 {
			rest = rest[:idx]
		}
		if u, err := url.PathUnescape(rest); err == nil {
			rest = u
		}
		p = rest
	}
	if p == "" || strings.ContainsAny(p, "\x00\r\n") {
		return "", fmt.Errorf("%w: invalid media path", ErrInvalidInput)
	}
	return p, nil
}

func sessionMediaRoots(sessDir, sessFile string) []string {
	var candidates []string
	if d := strings.TrimSpace(sessDir); d != "" {
		candidates = append(candidates, d)
	}
	if u := axdir.State("uploads"); u != "" {
		candidates = append(candidates, u)
	}
	if f := strings.TrimSpace(sessFile); f != "" {
		dir := filepath.Dir(f)
		if idx := strings.Index(filepath.ToSlash(dir), "/.system_generated"); idx > 0 {
			dir = filepath.FromSlash(filepath.ToSlash(dir)[:idx])
		}
		if dir != "" && dir != "." {
			candidates = append(candidates, dir)
		}
	}

	seen := map[string]bool{}
	var roots []string
	add := func(d string) {
		c := filepath.Clean(d)
		if c == "" || c == "." || c == string(filepath.Separator) || seen[c] {
			return
		}
		seen[c] = true
		roots = append(roots, c)
	}
	for _, d := range candidates {
		add(d)
		if real, err := filepath.EvalSymlinks(d); err == nil && real != "" {
			add(real)
		}
	}
	return roots
}

func (s *Service) OpenSessionMedia(ctx context.Context, id, rawPath string) (*MediaFile, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cleanReq, err := normalizeMediaRequestPath(rawPath)
	if err != nil {
		return nil, err
	}
	mediaMIME, kind, ok := MediaInfoForPath(cleanReq)
	if !ok {
		return nil, fmt.Errorf("%w: unsupported media extension", ErrInvalidInput)
	}
	ext := strings.ToLower(filepath.Ext(cleanReq))
	cfg, _, err := s.configAndMux()
	if err != nil {
		return nil, err
	}

	if host, _, isPeer, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return nil, pErr
		}
		sess, _, err := s.resolveSession(cfg, id)
		if err != nil {
			return nil, err
		}
		h, ok := findConfiguredHost(cfg, host)
		if !ok {
			return nil, fmt.Errorf("%w: unknown host %q", ErrNotFound, host)
		}
		return readRemoteSessionMedia(ctx, h, sess.Dir, sess.File, cleanReq, ext, mediaMIME, kind)
	}

	sess, _, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return nil, err
	}

	expanded := config.ExpandHome(cleanReq)
	if !filepath.IsAbs(expanded) {
		if strings.TrimSpace(sess.Dir) == "" {
			return nil, fmt.Errorf("%w: relative media path without session directory", ErrInvalidInput)
		}
		expanded = filepath.Join(sess.Dir, expanded)
	}
	expanded = filepath.Clean(expanded)

	roots := sessionMediaRoots(sess.Dir, sess.File)
	for _, rootDir := range roots {
		rel, rErr := filepath.Rel(rootDir, expanded)
		if rErr != nil || rel == "" || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		root, oErr := os.OpenRoot(rootDir)
		if oErr != nil {
			continue
		}
		f, fErr := openConfinedFile(root, rel)
		_ = root.Close()
		if fErr != nil {
			continue
		}
		info, sErr := f.Stat()
		if sErr != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, fmt.Errorf("%w: media target is not a regular file", ErrInvalidInput)
		}
		if info.Size() > MaxMediaBytes {
			_ = f.Close()
			return nil, fmt.Errorf("%w: media file exceeds %d MiB limit", ErrInvalidInput, MaxMediaBytes>>20)
		}
		headBuf := make([]byte, min(int64(4096), info.Size()))
		n, readErr := io.ReadFull(f, headBuf)
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			_ = f.Close()
			return nil, readErr
		}
		if !validateMediaHeader(ext, headBuf[:n]) {
			_ = f.Close()
			return nil, fmt.Errorf("%w: file contents do not match media type %s", ErrInvalidInput, ext)
		}
		if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
			_ = f.Close()
			return nil, seekErr
		}
		return &MediaFile{
			Name:        info.Name(),
			ContentType: mediaMIME,
			Kind:        kind,
			ModTime:     info.ModTime(),
			File:        f,
			Size:        info.Size(),
		}, nil
	}
	return nil, fmt.Errorf("%w: media file not found within allowed session roots", ErrNotFound)
}

func readRemoteSessionMedia(ctx context.Context, h config.Host, sessDir, sessFile, reqPath, ext, mediaMIME, kind string) (*MediaFile, error) {
	if strings.EqualFold(strings.TrimSpace(h.Shell), "powershell") {
		return nil, fmt.Errorf("%w: remote media preview is not supported on PowerShell hosts", ErrInvalidInput)
	}
	var pathAssign string
	if strings.HasPrefix(reqPath, "~/") {
		pathAssign = `p="$HOME/"` + shell.Quote(strings.TrimPrefix(reqPath, "~/"))
	} else if strings.HasPrefix(reqPath, "/") {
		pathAssign = "p=" + shell.Quote(reqPath)
	} else {
		if strings.TrimSpace(sessDir) == "" {
			return nil, fmt.Errorf("%w: relative media path without session directory", ErrInvalidInput)
		}
		pathAssign = "p=" + shell.Quote(path.Clean(strings.TrimRight(sessDir, "/")+"/"+reqPath))
	}

	var allowed []string
	if strings.TrimSpace(sessDir) != "" {
		allowed = append(allowed, shell.Quote(sessDir))
	}
	allowed = append(allowed, `"${XDG_STATE_HOME:-$HOME/.local/state}/ax/uploads"`)
	if strings.TrimSpace(sessFile) != "" {
		dir := path.Dir(sessFile)
		if idx := strings.Index(dir, "/.system_generated"); idx > 0 {
			dir = dir[:idx]
		}
		if dir != "" && dir != "." && dir != "/" {
			allowed = append(allowed, shell.Quote(dir))
		}
	}

	var rootChecks strings.Builder
	for _, rExpr := range allowed {
		rootChecks.WriteString(`rr=$(cd -P -- ` + rExpr + ` 2>/dev/null && pwd -P || true); `)
		rootChecks.WriteString(`if [ -n "$rr" ]; then case "$rp" in "$rr"/*) ok=1 ;; esac; fi; `)
	}

	script := pathAssign + `; ` +
		`[ -e "$p" ] || exit 44; [ ! -L "$p" ] || exit 43; [ -f "$p" ] || exit 43; ` +
		`pd=$(cd -P -- "$(dirname -- "$p")" 2>/dev/null && pwd -P) || exit 44; ` +
		`rp="$pd/$(basename -- "$p")"; ` +
		`ok=0; ` + rootChecks.String() +
		`[ "$ok" = "1" ] || exit 43; ` +
		`exec 3<"$rp" || exit 44; ` +
		fmt.Sprintf(`cat <&3`)

	cmd, err := remoteShellCommand(h, false, script)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	out, err := execRemoteHostLimited(pctx, cmd, MaxMediaBytes)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 44:
				return nil, fmt.Errorf("%w: remote media not found", ErrNotFound)
			case 43:
				return nil, fmt.Errorf("%w: remote media outside allowed session roots", ErrInvalidInput)
			}
		}
		return nil, peerExecErr("read media", h.Name, err)
	}
	if !validateMediaHeader(ext, out[:min(len(out), 4096)]) {
		return nil, fmt.Errorf("%w: remote file contents do not match media type %s", ErrInvalidInput, ext)
	}
	name := path.Base(reqPath)
	return &MediaFile{
		Name:        name,
		ContentType: mediaMIME,
		Kind:        kind,
		ModTime:     time.Now().UTC(),
		Data:        out,
		Size:        int64(len(out)),
	}, nil
}

var _ io.Closer = (*MediaFile)(nil)
