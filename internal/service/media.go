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
	"time"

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

var remoteHostExecStdin func(context.Context, []string, []byte) ([]byte, error)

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

func pruneOldUploads(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	cutoff := time.Now().Add(-uploadRetainAge)
	checked := 0
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		checked++
		if checked > 64 {
			break
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		_ = root.Remove(e.Name())
	}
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
			h, ok := findConfiguredHost(cfg, host)
			if !ok {
				return AttachmentResult{}, fmt.Errorf("%w: unknown host %q", ErrNotFound, host)
			}
			remotePath := "/tmp/ax-uploads/" + storedName
			script := "mkdir -p /tmp/ax-uploads && chmod 700 /tmp/ax-uploads && cat > " + shell.Quote(remotePath) + " && chmod 600 " + shell.Quote(remotePath)
			cmd, err := remoteShellCommand(h, false, script)
			if err != nil {
				return AttachmentResult{}, err
			}
			pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
			defer cancel()
			if _, err := execRemoteHostWithStdin(pctx, cmd, data); err != nil {
				return AttachmentResult{}, peerExecErr("stage attachment", host, err)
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
	if tmp := os.TempDir(); tmp != "" {
		candidates = append(candidates, tmp)
	}
	if filepath.Separator == '/' {
		candidates = append(candidates, "/tmp")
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
		return readRemoteSessionMedia(ctx, h, sess.Dir, sess.File, cleanReq, mediaMIME, kind)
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
		f, fErr := root.Open(rel)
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

func readRemoteSessionMedia(ctx context.Context, h config.Host, sessDir, sessFile, reqPath, mediaMIME, kind string) (*MediaFile, error) {
	targetPath := reqPath
	if !strings.HasPrefix(targetPath, "/") && !strings.HasPrefix(targetPath, "~/") {
		if strings.TrimSpace(sessDir) == "" {
			return nil, fmt.Errorf("%w: relative media path without session directory", ErrInvalidInput)
		}
		targetPath = path.Clean(strings.TrimRight(sessDir, "/") + "/" + targetPath)
	}
	var allowed []string
	if strings.TrimSpace(sessDir) != "" {
		allowed = append(allowed, sessDir)
	}
	allowed = append(allowed, "/tmp/ax-uploads", "/tmp")
	if strings.TrimSpace(sessFile) != "" {
		dir := path.Dir(sessFile)
		if idx := strings.Index(dir, "/.system_generated"); idx > 0 {
			dir = dir[:idx]
		}
		if dir != "" && dir != "." && dir != "/" {
			allowed = append(allowed, dir)
		}
	}
	var rootChecks strings.Builder
	for _, r := range allowed {
		rootChecks.WriteString("rr=$(realpath -e " + shell.Quote(r) + " 2>/dev/null || true); ")
		rootChecks.WriteString("if [ -n \"$rr\" ]; then case \"$rp\" in \"$rr\"/*) ok=1 ;; esac; fi; ")
	}
	script := "p=" + shell.Quote(targetPath) + `; case "$p" in "~/"*) p="$HOME/${p#~/}" ;; esac; ` +
		`rp=$(realpath -e "$p" 2>/dev/null) || exit 44; ` +
		`[ -f "$rp" ] || exit 43; ` +
		`ok=0; ` + rootChecks.String() +
		`[ "$ok" = "1" ] || exit 43; ` +
		fmt.Sprintf(`sz=$(wc -c < "$rp" | tr -d ' '); [ "$sz" -le %d ] || exit 41; cat "$rp"`, MaxMediaBytes)

	cmd, err := remoteShellCommand(h, false, script)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	out, err := execRemoteHost(pctx, cmd)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 44:
				return nil, fmt.Errorf("%w: remote media not found", ErrNotFound)
			case 43:
				return nil, fmt.Errorf("%w: remote media outside allowed session roots", ErrInvalidInput)
			case 41:
				return nil, fmt.Errorf("%w: remote media exceeds size limit", ErrInvalidInput)
			}
		}
		return nil, peerExecErr("read media", h.Name, err)
	}
	if int64(len(out)) > MaxMediaBytes {
		return nil, fmt.Errorf("%w: remote media exceeds size limit", ErrInvalidInput)
	}
	name := path.Base(targetPath)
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
