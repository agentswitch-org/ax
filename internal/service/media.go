package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/shell"
	"github.com/google/uuid"
)

const (
	MaxAttachmentBytes    = 50 << 20
	MaxMediaBytes         = 50 << 20
	remoteInlineMediaCap  = 2 << 20
	remoteSliceChunkSize  = 2 << 20
	remoteStageOutCap     = 8192
	uploadRetainAge       = 30 * 24 * time.Hour
	uploadPruneInterval   = 10 * time.Minute
	uploadPruneScanBudget = 250 * time.Millisecond
)

type AttachmentUpload struct {
	Name string
	MIME string
	Data []byte
}

type AttachmentResult struct {
	Path string `json:"path"`
	Name string `json:"name"`
	MIME string `json:"mime"`
	Size int64  `json:"size"`
	Kind string `json:"kind"`
}

type MediaOpenOptions struct {
	MetaOnly   bool
	Thumbnail  bool
	RangeStart int64
	RangeEnd   int64
	HasRange   bool
	codexID    string // verified on the gateway for SSH reads only
}

type MediaFile struct {
	Name        string
	ContentType string
	Kind        string
	ModTime     time.Time
	Data        []byte
	File        *os.File
	Reader      io.ReadSeeker
	Size        int64
}

func (m *MediaFile) Close() error {
	if m == nil {
		return nil
	}
	if m.File != nil {
		return m.File.Close()
	}
	if c, ok := m.Reader.(io.Closer); ok {
		return c.Close()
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

func isValidSVGRoot(head []byte) bool {
	if bytes.IndexByte(head, 0) >= 0 || !utf8.Valid(head) {
		return false
	}
	trimmed := bytes.TrimPrefix(head, []byte{0xef, 0xbb, 0xbf})
	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	for {
		tok, err := dec.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return strings.EqualFold(t.Name.Local, "svg")
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return false
			}
		case xml.ProcInst, xml.Comment, xml.Directive:
			continue
		default:
			return false
		}
	}
}

// Some agents and iOS uploads save a JPEG with a .png suffix. Only accept
// a mismatch between recognized raster formats, never active content or text.
func mediaHeaderMIME(ext string, head []byte) string {
	if validateMediaHeader(ext, head) {
		return mediaByExt[ext].mime
	}
	if rasterMIME(mediaByExt[ext].mime) {
		for _, suffix := range []string{".jpg", ".png", ".gif", ".webp"} {
			if validateMediaHeader(suffix, head) {
				return mediaByExt[suffix].mime
			}
		}
	}
	return ""
}

func rasterMIME(mime string) bool {
	switch mime {
	case "image/png", "image/jpeg", "image/webp", "image/gif":
		return true
	}
	return false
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
		return isValidSVGRoot(head)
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

func randomHexToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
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

	prefix := randomHexToken(6)
	display = stem + ext
	stored = prefix + "-" + display
	return stored, display
}

var (
	remoteHostExecStdin func(context.Context, []string, []byte) ([]byte, error)
	pruneMu             sync.Mutex
	pruneLastLocal      time.Time
	pruneLastRemote     = map[string]time.Time{}
)

func isPowerShellHost(h config.Host) bool {
	sh := strings.ToLower(strings.TrimSpace(h.Shell))
	return sh == "pwsh" || sh == "powershell"
}

func remotePosixCommand(h config.Host, script string, args ...string) (remoteCmd, error) {
	bin, baseArgs, isSSH, err := remoteTransport(h, false)
	if err != nil {
		return remoteCmd{}, err
	}
	if isSSH {
		parts := make([]string, 0, len(args)+4)
		parts = append(parts, "sh", "-c", shell.QuotePosix(script), "_")
		for _, a := range args {
			parts = append(parts, shell.QuotePosix(a))
		}
		return remoteCmd{bin: bin, args: append(baseArgs, strings.Join(parts, " "))}, nil
	}
	argv := append(baseArgs, "sh", "-c", script, "_")
	argv = append(argv, args...)
	return remoteCmd{bin: bin, args: argv}, nil
}

func execRemoteHostWithStdinLimited(ctx context.Context, cmd remoteCmd, stdin []byte, limit int64) ([]byte, error) {
	remoteHostExecMu.RLock()
	fn := remoteHostExecStdin
	remoteHostExecMu.RUnlock()
	if fn != nil {
		out, err := fn(ctx, cmd.argv(), stdin)
		if err != nil {
			return nil, err
		}
		if int64(len(out)) > limit {
			return nil, fmt.Errorf("%w: remote output exceeds limit", ErrInvalidInput)
		}
		return out, nil
	}
	if cmd.bin == "" {
		return nil, errors.New("empty remote command")
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	c := exec.CommandContext(runCtx, cmd.bin, cmd.args...)
	c.Stdin = bytes.NewReader(stdin)
	var stderrBuf cappedBuffer
	c.Stderr = &stderrBuf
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
		return nil, fmt.Errorf("%w: remote output exceeds limit", ErrInvalidInput)
	}
	waitErr := c.Wait()
	if readErr != nil {
		return nil, readErr
	}
	if waitErr != nil {
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) && len(ee.Stderr) == 0 {
			ee.Stderr = stderrBuf.Bytes()
		}
		return nil, waitErr
	}
	return data, nil
}

type cappedBuffer struct {
	buf bytes.Buffer
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	const capBytes = 8192
	rem := capBytes - b.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *cappedBuffer) Bytes() []byte {
	return b.buf.Bytes()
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
	var stderrBuf cappedBuffer
	c.Stderr = &stderrBuf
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
		var ee *exec.ExitError
		if errors.As(waitErr, &ee) && len(ee.Stderr) == 0 {
			ee.Stderr = stderrBuf.Bytes()
		}
		return nil, waitErr
	}
	return data, nil
}

func shouldPruneLocal() bool {
	pruneMu.Lock()
	defer pruneMu.Unlock()
	if time.Since(pruneLastLocal) < uploadPruneInterval {
		return false
	}
	pruneLastLocal = time.Now()
	return true
}

func shouldPruneRemote(host string) bool {
	pruneMu.Lock()
	defer pruneMu.Unlock()
	if time.Since(pruneLastRemote[host]) < uploadPruneInterval {
		return false
	}
	pruneLastRemote[host] = time.Now()
	return true
}

func pruneOldUploadsBounded(dir string, loadSessions func() []session.Session) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(128)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	if len(entries) == 0 {
		return
	}
	cutoff := time.Now().Add(-uploadRetainAge)
	unreferenced := map[string][]byte{}
	var oldestUpload time.Time
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, iErr := e.Info()
		if iErr != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		name := e.Name()
		unreferenced[name] = []byte(name)
		if oldestUpload.IsZero() || info.ModTime().Before(oldestUpload) {
			oldestUpload = info.ModTime()
		}
	}
	if len(unreferenced) == 0 || loadSessions == nil {
		return
	}
	// Only remove stale uploads after verifying no non-archived local Session
	// transcript references them within the scan budget.
	if !filterReferencedUploads(loadSessions(), unreferenced, oldestUpload, uploadPruneScanBudget) {
		return
	}
	if len(unreferenced) == 0 {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	for name := range unreferenced {
		_ = root.Remove(name)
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

func validStagedRemotePath(raw, expectedBase string) (string, bool) {
	p := strings.TrimRight(raw, "\r\n")
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	if path.Clean(p) != p || path.Base(p) != expectedBase {
		return "", false
	}
	return p, true
}

func cleanupRemoteUploads(ctx context.Context, h config.Host, storedNames []string) {
	if len(storedNames) == 0 || isPowerShellHost(h) {
		return
	}
	const script = `d="${XDG_STATE_HOME:-$HOME/.local/state}/ax/uploads"; [ ! -L "$d" ] && [ -d "$d" ] || exit 0; for f in "$@"; do rm -f -- "$d/$f"; done`
	cmd, err := remotePosixCommand(h, script, storedNames...)
	if err != nil {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	_, _ = execRemoteHostLimited(pctx, cmd, 1024)
}

func (s *Service) SaveSessionAttachment(ctx context.Context, id, filename, mimeType string, data []byte) (AttachmentResult, error) {
	res, err := s.SaveSessionAttachments(ctx, id, []AttachmentUpload{{
		Name: filename,
		MIME: mimeType,
		Data: data,
	}})
	if err != nil {
		return AttachmentResult{}, err
	}
	return res[0], nil
}

func (s *Service) SaveSessionAttachments(ctx context.Context, id string, items []AttachmentUpload) ([]AttachmentResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, fmt.Errorf("%w: empty attachment batch", ErrInvalidInput)
	}
	var totalBytes int64
	type prepared struct {
		storedName  string
		displayName string
		mime        string
		kind        string
		data        []byte
	}
	prepped := make([]prepared, 0, len(items))
	for _, it := range items {
		if len(it.Data) == 0 {
			return nil, fmt.Errorf("%w: empty attachment", ErrInvalidInput)
		}
		if len(it.Data) > MaxAttachmentBytes {
			return nil, fmt.Errorf("%w: attachment exceeds %d MiB limit", ErrInvalidInput, MaxAttachmentBytes>>20)
		}
		totalBytes += int64(len(it.Data))
		if totalBytes > MaxAttachmentBytes {
			return nil, fmt.Errorf("%w: total upload exceeds %d MiB limit", ErrInvalidInput, MaxAttachmentBytes>>20)
		}
		storedName, displayName := sanitizeUploadName(it.Name, it.MIME)
		detectedMIME := strings.TrimSpace(strings.Split(it.MIME, ";")[0])
		if m, _, ok := MediaInfoForPath(storedName); ok {
			detectedMIME = m
		} else if detectedMIME == "" {
			detectedMIME = http.DetectContentType(it.Data)
		}
		_, kind, isMedia := MediaInfoForPath(storedName)
		if !isMedia {
			kind = "file"
		}
		prepped = append(prepped, prepared{
			storedName:  storedName,
			displayName: displayName,
			mime:        detectedMIME,
			kind:        kind,
			data:        it.Data,
		})
	}

	cfg, m, err := s.configAndMux()
	if err != nil {
		return nil, err
	}

	var localSessions []session.Session
	trimmedID := strings.TrimSpace(id)
	if trimmedID != "" {
		if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, trimmedID); isPeer {
			if pErr != nil {
				return nil, pErr
			}
			wantOwner := "ssh"
			if useRelay {
				wantOwner = "relay"
			}
			if _, _, err := s.resolveSessionFreshForOwner(ctx, cfg, host+"/"+remoteID, wantOwner, relayConn); err != nil {
				return nil, err
			}
			if useRelay {
				return s.relaySaveAttachments(ctx, host, remoteID, items, relayConn)
			}
			h, ok := findConfiguredHost(cfg, host)
			if !ok {
				return nil, fmt.Errorf("%w: unknown host %q", ErrNotFound, host)
			}
			if isPowerShellHost(h) {
				return nil, fmt.Errorf("%w: remote uploads are not supported on PowerShell hosts", ErrInvalidInput)
			}
			const stageScript = `umask 077; d="${XDG_STATE_HOME:-$HOME/.local/state}/ax/uploads"; ` +
				`[ ! -L "$d" ] || exit 43; mkdir -p "$d" && chmod 700 "$d" && [ ! -L "$d" ] || exit 43; ` +
				`tmp="$d/.ax-tmp-$2"; out="$d/$1"; trap 'rm -f -- "$tmp"' EXIT; ` +
				`set -C; cat > "$tmp" || exit 45; ` +
				`ln "$tmp" "$out" 2>/dev/null || { [ ! -e "$out" ] && mv -f -- "$tmp" "$out"; } || exit 45; ` +
				`rm -f -- "$tmp"; trap - EXIT; ` +
				`if [ "$3" = "1" ]; then find "$d" -maxdepth 1 -type f -mtime +90 -delete 2>/dev/null || true; fi; ` +
				`printf '%s\n' "$out"`
			results := make([]AttachmentResult, 0, len(prepped))
			stagedNames := make([]string, 0, len(prepped))
			for idx, p := range prepped {
				pruneFlag := "0"
				if idx == len(prepped)-1 && shouldPruneRemote(host) {
					pruneFlag = "1"
				}
				cmd, cErr := remotePosixCommand(h, stageScript, p.storedName, randomHexToken(8), pruneFlag)
				if cErr != nil {
					cleanupRemoteUploads(context.Background(), h, stagedNames)
					return nil, cErr
				}
				pctx, cancel := context.WithTimeout(ctx, peerUploadTimeout)
				out, execErr := execRemoteHostWithStdinLimited(pctx, cmd, p.data, remoteStageOutCap)
				cancel()
				if execErr != nil {
					cleanupRemoteUploads(context.Background(), h, stagedNames)
					return nil, peerExecErr("stage attachment", host, execErr)
				}
				remotePath, valid := validStagedRemotePath(string(out), p.storedName)
				if !valid {
					cleanupRemoteUploads(context.Background(), h, append(stagedNames, p.storedName))
					return nil, fmt.Errorf("remote host %q returned invalid staged path", host)
				}
				stagedNames = append(stagedNames, p.storedName)
				results = append(results, AttachmentResult{
					Path: remotePath,
					Name: p.displayName,
					MIME: p.mime,
					Size: int64(len(p.data)),
					Kind: p.kind,
				})
			}
			return results, nil
		}
		var sessions []session.Session
		if _, sessions, err = s.resolveLocalSession(cfg, trimmedID); err != nil {
			// Allow staging the first prompt's files before the transcript
			// exists only for a verified active Pi or omp identity.
			if !errors.Is(err, ErrNotFound) || uuid.Validate(trimmedID) != nil || m == nil || !m.Active() {
				return nil, err
			}
			p, paneErr := discoverSessionPane(m, sessions, cfg.HarnessNames(), trimmedID)
			if paneErr != nil {
				return nil, paneErr
			}
			if !verifiedRoutedSession(p, trimmedID) {
				return nil, err
			}
		}
		localSessions = sessions
	}

	uploadDir := axdir.State("uploads")
	if err := os.MkdirAll(uploadDir, 0o700); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(uploadDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	results := make([]AttachmentResult, 0, len(prepped))
	written := make([]string, 0, len(prepped))
	rollback := func() {
		for _, name := range written {
			_ = root.Remove(name)
		}
	}
	for _, p := range prepped {
		f, oErr := root.OpenFile(p.storedName, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if oErr != nil {
			rollback()
			return nil, oErr
		}
		if _, wErr := f.Write(p.data); wErr != nil {
			_ = f.Close()
			_ = root.Remove(p.storedName)
			rollback()
			return nil, wErr
		}
		if cErr := f.Close(); cErr != nil {
			_ = root.Remove(p.storedName)
			rollback()
			return nil, cErr
		}
		written = append(written, p.storedName)
		results = append(results, AttachmentResult{
			Path: filepath.Join(uploadDir, p.storedName),
			Name: p.displayName,
			MIME: p.mime,
			Size: int64(len(p.data)),
			Kind: p.kind,
		})
	}
	if shouldPruneLocal() {
		pruneOldUploadsBounded(uploadDir, func() []session.Session {
			if localSessions != nil {
				return localSessions
			}
			return s.indexFn(cfg)
		})
	}
	return results, nil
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

func isFilesystemRoot(p string) bool {
	c := filepath.Clean(p)
	if c == "" || c == "." || c == string(filepath.Separator) {
		return true
	}
	return filepath.Dir(c) == c
}

func transcriptArtifactRoot(sessFile string) string {
	f := strings.TrimSpace(sessFile)
	if f == "" {
		return ""
	}
	dir := filepath.Clean(filepath.Dir(f))
	if dir == "" || dir == "." {
		return ""
	}
	base := filepath.Base(dir)
	parent := filepath.Dir(dir)
	if base == "logs" && filepath.Base(parent) == ".system_generated" {
		return filepath.Dir(parent)
	}
	if base == ".system_generated" {
		return parent
	}
	return dir
}

func sessionMediaRoots(sessDir, sessFile string) []string {
	var candidates []string
	if d := strings.TrimSpace(sessDir); d != "" {
		candidates = append(candidates, d)
	}
	if u := axdir.State("uploads"); u != "" {
		candidates = append(candidates, u)
	}
	if tr := transcriptArtifactRoot(sessFile); tr != "" {
		candidates = append(candidates, tr)
	}

	seen := map[string]bool{}
	var roots []string
	add := func(d string) {
		c := filepath.Clean(d)
		if isFilesystemRoot(c) || seen[c] {
			return
		}
		seen[c] = true
		roots = append(roots, c)
	}
	for _, d := range candidates {
		c := filepath.Clean(d)
		if isFilesystemRoot(c) {
			continue
		}
		real, err := filepath.EvalSymlinks(c)
		if err == nil && real != "" {
			if isFilesystemRoot(real) {
				continue
			}
			add(c)
			add(real)
			continue
		}
		add(c)
	}
	return roots
}

func codexMediaID(sess session.Session) string {
	if sess.Format != "codex" && !(sess.Format == "" && sess.Harness == "codex") {
		return ""
	}
	if len(sess.ID) != 36 || uuid.Validate(sess.ID) != nil {
		return ""
	}
	return sess.ID
}

// Generated outputs are scoped to the indexed Codex Session, even when the
// Session working directory happens to be the user's entire home directory.
func mediaRootsForPath(sess session.Session, target string) []string {
	home := config.ExpandHome(strings.TrimSpace(os.Getenv("CODEX_HOME")))
	if home == "" {
		home = config.ExpandHome("~/.codex")
	}
	if filepath.IsAbs(home) && !isFilesystemRoot(home) {
		for _, folder := range []string{"generated_images", "generated_videos"} {
			base := filepath.Join(home, folder)
			rel, err := filepath.Rel(base, target)
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
			id := codexMediaID(sess)
			if id == "" || !strings.HasPrefix(rel, id+string(filepath.Separator)) {
				return nil
			}
			out := filepath.Join(base, id)
			for _, dir := range []string{base, out} {
				if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
					return nil
				}
			}
			return []string{out}
		}
	}
	return sessionMediaRoots(sess.Dir, sess.File)
}

// A file explicitly shared from the user's desktop can be read by a
// background connector without granting it access to the whole project.
// Only look up copies after the original path has passed root confinement.
// The opaque filename has no media extension and cannot itself be requested.
func sharedMediaKey(id, absolute string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+absolute)))
}

func sameMediaRevision(orig, copyInfo os.FileInfo) bool {
	if orig == nil || copyInfo == nil || !orig.Mode().IsRegular() || !copyInfo.Mode().IsRegular() || orig.Size() != copyInfo.Size() {
		return false
	}
	// Node/Bun utimesSync passes IEEE-754 seconds (~250ns quantization) or
	// Date values (1ms precision), so allow up to 1ms skew while still
	// rejecting edits, deletions, size changes, and symlink substitutions.
	diff := orig.ModTime().Sub(copyInfo.ModTime())
	return diff >= -time.Millisecond && diff <= time.Millisecond
}

func sharedMediaFile(id, absolute string) *os.File {
	root, err := os.OpenRoot(axdir.StatePath("session-media"))
	if err != nil {
		return nil
	}
	defer root.Close()
	f, err := openConfinedFile(root, sharedMediaKey(id, absolute))
	if err != nil {
		if realDir, rErr := filepath.EvalSymlinks(filepath.Dir(absolute)); rErr == nil && realDir != "" {
			alt := filepath.Join(realDir, filepath.Base(absolute))
			if alt != absolute {
				f, err = openConfinedFile(root, sharedMediaKey(id, alt))
			}
		}
		if err != nil {
			return nil
		}
	}
	// Published copies preserve the original modification time. Never mask
	// an edit, deletion or symlink substitution with an older preview.
	orig, err := os.Lstat(absolute)
	copyInfo, statErr := f.Stat()
	if err != nil || statErr != nil || !sameMediaRevision(orig, copyInfo) {
		_ = f.Close()
		return nil
	}
	return f
}

func openMediaPath(dir, rel string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return openConfinedFile(root, rel)
}

// macOS can suspend open(2) indefinitely behind a Documents permission
// prompt. Bound both the wait and the number of outstanding kernel calls.
var pendingMediaOpens = make(chan struct{}, 4)

func boundedMediaOpen(ctx context.Context, open func() (*os.File, error)) (*os.File, error) {
	type result struct {
		file *os.File
		err  error
	}
	done := make(chan result)
	select {
	case pendingMediaOpens <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	go func() {
		defer func() { <-pendingMediaOpens }()
		f, err := open()
		select {
		case done <- result{f, err}:
		case <-ctx.Done():
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	select {
	case r := <-done:
		return r.file, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *Service) OpenSessionMedia(ctx context.Context, id, rawPath string) (*MediaFile, error) {
	return s.OpenSessionMediaWithOptions(ctx, id, rawPath, MediaOpenOptions{})
}

func (s *Service) OpenSessionMediaWithOptions(ctx context.Context, id, rawPath string, opts MediaOpenOptions) (*MediaFile, error) {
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

	if host, remoteID, isPeer, useRelay, relayConn, pErr := s.resolvePeerKey(cfg, id); isPeer {
		if pErr != nil {
			return nil, pErr
		}
		wantOwner := "ssh"
		if useRelay {
			wantOwner = "relay"
		}
		sess, _, err := s.resolveSessionFreshForOwner(ctx, cfg, host+"/"+remoteID, wantOwner, relayConn)
		if err != nil {
			return nil, err
		}
		if useRelay {
			return s.relayOpenMedia(ctx, host, remoteID, cleanReq, ext, mediaMIME, kind, opts, relayConn)
		}
		h, ok := findConfiguredHost(cfg, host)
		if !ok {
			return nil, fmt.Errorf("%w: unknown host %q", ErrNotFound, host)
		}
		opts.codexID = codexMediaID(sess)
		return readRemoteSessionMedia(ctx, h, remoteID, sess.Dir, sess.File, cleanReq, ext, mediaMIME, kind, opts)
	}

	sess, _, err := s.resolveLocalSession(cfg, id)
	if err != nil {
		return nil, err
	}

	if strings.HasPrefix(cleanReq, `\\`) || strings.HasPrefix(cleanReq, "//") {
		return nil, fmt.Errorf("%w: network share media paths are not permitted", ErrInvalidInput)
	}
	expanded := config.ExpandHome(cleanReq)
	if strings.HasPrefix(expanded, `\\`) || strings.HasPrefix(expanded, "//") {
		return nil, fmt.Errorf("%w: network share media paths are not permitted", ErrInvalidInput)
	}
	if !filepath.IsAbs(expanded) {
		if strings.TrimSpace(sess.Dir) == "" {
			return nil, fmt.Errorf("%w: relative media path without session directory", ErrInvalidInput)
		}
		expanded = filepath.Join(sess.Dir, expanded)
	}
	expanded = filepath.Clean(expanded)
	if strings.HasPrefix(expanded, `\\`) || strings.HasPrefix(expanded, "//") {
		return nil, fmt.Errorf("%w: network share media paths are not permitted", ErrInvalidInput)
	}

	reqVol := filepath.VolumeName(expanded)
	for _, rootDir := range mediaRootsForPath(sess, expanded) {
		if !strings.EqualFold(filepath.VolumeName(rootDir), reqVol) {
			continue
		}
		rel, rErr := filepath.Rel(rootDir, expanded)
		if rErr != nil || rel == "" || rel == "." || !filepath.IsLocal(rel) {
			continue
		}
		f := sharedMediaFile(sess.ID, expanded)
		if f == nil {
			if runtime.GOOS == "darwin" && rootDir != axdir.StatePath("uploads") {
				openCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
				f, err = boundedMediaOpen(openCtx, func() (*os.File, error) { return openMediaPath(rootDir, rel) })
				cancel()
				if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrPermission) {
					return nil, fmt.Errorf("%w: the Mac connector could not access this file; check folder permissions", ErrInvalidInput)
				}
			} else {
				f, err = openMediaPath(rootDir, rel)
			}
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				continue
			}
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
		mediaMIME = mediaHeaderMIME(ext, headBuf[:n])
		if mediaMIME == "" {
			_ = f.Close()
			return nil, fmt.Errorf("%w: file contents do not match media type %s", ErrInvalidInput, ext)
		}
		if _, seekErr := f.Seek(0, io.SeekStart); seekErr != nil {
			_ = f.Close()
			return nil, seekErr
		}
		if opts.Thumbnail && kind == "image" {
			if data := mediaThumbnail(ctx, f, info.Size(), mediaMIME); data != nil {
				_ = f.Close()
				return &MediaFile{Name: filepath.Base(expanded), ContentType: http.DetectContentType(data), Kind: kind, ModTime: info.ModTime(), Data: data, Size: int64(len(data))}, nil
			}
		}
		return &MediaFile{
			Name:        filepath.Base(expanded),
			ContentType: mediaMIME,
			Kind:        kind,
			ModTime:     info.ModTime(),
			File:        f,
			Size:        info.Size(),
		}, nil
	}
	return nil, fmt.Errorf("%w: media file not found within allowed session roots", ErrNotFound)
}

const peerMediaPython = `import errno, os, stat, sys

mode = sys.argv[1]
offset = int(sys.argv[2])
length = int(sys.argv[3])
max_bytes = int(sys.argv[4])
req = sys.argv[5]
sess_dir = sys.argv[6]
sess_id = sys.argv[7]
sess_file = sys.argv[8]
codex_id = sys.argv[9]
home = os.environ.get("HOME", "")

def is_root_path(p):
    c = os.path.normpath(p)
    return c in ("", ".", "/") or os.path.dirname(c) == c

def transcript_root(sf):
    if not sf:
        return ""
    d = os.path.normpath(os.path.dirname(sf))
    b = os.path.basename(d)
    p = os.path.dirname(d)
    if b == "logs" and os.path.basename(p) == ".system_generated":
        return os.path.dirname(p)
    if b == ".system_generated":
        return p
    return d

if req.startswith("~/"):
    target = os.path.join(home, req[2:])
elif req.startswith("/"):
    target = req
else:
    if not sess_dir:
        sys.exit(43)
    target = os.path.join(sess_dir, req)
target = os.path.normpath(target)

raw_roots = []
if sess_dir:
    raw_roots.append(sess_dir)
xdg = os.environ.get("XDG_STATE_HOME") or os.path.join(home, ".local", "state")
if xdg:
    raw_roots.append(os.path.join(xdg, "ax", "uploads"))
if sess_id and all(ch.isalnum() or ch in "-_." for ch in sess_id) and "/" not in sess_id and sess_id not in (".", ".."):
    raw_roots.append(os.path.join(home, ".gemini", "antigravity-cli", "brain", sess_id))
    raw_roots.append(os.path.join(home, ".gemini", "antigravity", "brain", sess_id))
tr = transcript_root(sess_file)
if tr:
    raw_roots.append(tr)
codex_home = os.path.expanduser(os.environ.get('CODEX_HOME', '').strip() or os.path.join(home, '.codex'))
if os.path.isabs(codex_home) and not is_root_path(codex_home):
    for folder in ('generated_images', 'generated_videos'):
        base = os.path.normpath(os.path.join(codex_home, folder))
        if not target.startswith(base + '/'):
            continue
        if len(codex_id) != 36 or not all(c in '0123456789abcdefABCDEF-' for c in codex_id):
            sys.exit(43)
        out = os.path.join(base, codex_id)
        if not target.startswith(out + '/') or os.path.islink(base) or os.path.islink(out):
            sys.exit(43)
        raw_roots = [out]
        break

roots = []
seen = set()
for r in raw_roots:
    if is_root_path(r):
        continue
    try:
        rp = os.path.realpath(r)
    except OSError:
        continue
    if is_root_path(rp) or rp in seen or not os.path.isdir(rp):
        continue
    seen.add(rp)
    roots.append(rp)

cands = [target]
try:
    rp_parent = os.path.realpath(os.path.dirname(target))
    alt = os.path.join(rp_parent, os.path.basename(target))
    if alt != target:
        cands.append(alt)
except OSError:
    pass

def open_confined(root_dir, rel_path):
    root_fd = os.open(root_dir, os.O_RDONLY | os.O_DIRECTORY)
    stack = [root_fd]
    parts = [p for p in rel_path.split("/") if p and p != "."]
    hops = 0
    try:
        idx = 0
        while idx < len(parts):
            seg = parts[idx]
            if seg == "..":
                if len(stack) <= 1:
                    raise PermissionError("escape")
                os.close(stack.pop())
                idx += 1
                continue
            is_last = (idx == len(parts) - 1)
            flags = os.O_RDONLY | os.O_NOFOLLOW | (os.O_NONBLOCK if is_last else os.O_DIRECTORY)
            try:
                nxt = os.open(seg, flags, dir_fd=stack[-1])
            except OSError as e:
                if e.errno in (errno.ELOOP, errno.ENOTDIR, getattr(errno, "EMLINK", -1)):
                    try:
                        link = os.readlink(seg, dir_fd=stack[-1])
                    except OSError:
                        raise e
                    hops += 1
                    if hops > 8 or os.path.isabs(link):
                        raise PermissionError("symlink")
                    link_parts = [p for p in link.split("/") if p and p != "."]
                    parts = parts[:idx] + link_parts + parts[idx + 1:]
                    continue
                raise
            if is_last:
                return nxt
            stack.append(nxt)
            idx += 1
        raise FileNotFoundError("empty")
    finally:
        for fd in stack:
            try:
                os.close(fd)
            except OSError:
                pass

fd = -1
matched_root = False
for root_dir in roots:
    rel = ""
    for c in cands:
        try:
            r = os.path.relpath(c, root_dir)
        except ValueError:
            continue
        if r and r != "." and not r.startswith("..") and not os.path.isabs(r):
            rel = r
            break
    if not rel:
        continue
    matched_root = True
    try:
        fd = open_confined(root_dir, rel)
        break
    except PermissionError:
        sys.exit(43)
    except FileNotFoundError:
        continue
    except OSError:
        sys.exit(43)

if fd < 0:
    sys.exit(44 if matched_root else 43)

try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        sys.exit(43)
    if st.st_size > max_bytes:
        sys.exit(42)
    header = f"AXMEDIA {st.st_size} {st.st_mtime_ns}\n".encode("ascii")
    sys.stdout.buffer.write(header)
    if offset > 0:
        os.lseek(fd, offset, os.SEEK_SET)
    rem = min(length, max(0, st.st_size - offset))
    while rem > 0:
        chunk = os.read(fd, min(65536, rem))
        if not chunk:
            break
        sys.stdout.buffer.write(chunk)
        rem -= len(chunk)
    sys.stdout.buffer.flush()
finally:
    os.close(fd)
`

func parseRemoteMediaPacket(raw []byte) (size int64, modTime time.Time, payload []byte, err error) {
	nl := bytes.IndexByte(raw, '\n')
	if nl <= 0 {
		return 0, time.Time{}, nil, fmt.Errorf("%w: malformed remote media header", ErrInvalidInput)
	}
	fields := strings.Fields(string(raw[:nl]))
	if len(fields) != 3 || fields[0] != "AXMEDIA" {
		return 0, time.Time{}, nil, fmt.Errorf("%w: malformed remote media header", ErrInvalidInput)
	}
	sz, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil || sz < 0 || sz > MaxMediaBytes {
		return 0, time.Time{}, nil, fmt.Errorf("%w: invalid remote media size", ErrInvalidInput)
	}
	ns, err := strconv.ParseInt(fields[2], 10, 64)
	if err != nil || ns < 0 {
		return 0, time.Time{}, nil, fmt.Errorf("%w: invalid remote media timestamp", ErrInvalidInput)
	}
	return sz, time.Unix(0, ns).UTC(), raw[nl+1:], nil
}

func runPeerMediaPython(ctx context.Context, h config.Host, mode string, offset, length int64, reqPath, sessDir, sessID, sessFile, codexID string) ([]byte, error) {
	const wrapper = `py=$(command -v python3 || command -v python) || exit 46; exec "$py" -c "$@"`
	cmd, err := remotePosixCommand(
		h,
		wrapper,
		peerMediaPython,
		mode,
		strconv.FormatInt(offset, 10),
		strconv.FormatInt(length, 10),
		strconv.FormatInt(MaxMediaBytes, 10),
		reqPath,
		sessDir,
		sessID,
		sessFile,
		codexID,
	)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, peerActionTimeout)
	defer cancel()
	out, err := execRemoteHostLimited(pctx, cmd, length+256)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 44:
				return nil, fmt.Errorf("%w: remote media not found", ErrNotFound)
			case 43:
				return nil, fmt.Errorf("%w: remote media outside allowed session roots", ErrInvalidInput)
			case 42:
				return nil, fmt.Errorf("%w: remote media exceeds %d MiB limit", ErrInvalidInput, MaxMediaBytes>>20)
			case 46:
				return nil, fmt.Errorf("%w: remote media preview requires python3 on peer %q", ErrInvalidInput, h.Name)
			}
		}
		return nil, peerExecErr("read media", h.Name, err)
	}
	return out, nil
}

type remoteMediaReadSeeker struct {
	ctx      context.Context
	host     config.Host
	reqPath  string
	sessDir  string
	sessID   string
	sessFile string
	codexID  string
	size     int64
	modTime  time.Time
	pos      int64
	head     []byte
	bufStart int64
	buf      []byte
	rangeEnd int64
	hasRange bool
}

func (r *remoteMediaReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = r.pos + offset
	case io.SeekEnd:
		next = r.size + offset
	default:
		return 0, fmt.Errorf("%w: invalid seek whence", ErrInvalidInput)
	}
	if next < 0 {
		return 0, fmt.Errorf("%w: negative seek position", ErrInvalidInput)
	}
	r.pos = next
	return r.pos, nil
}

func (r *remoteMediaReadSeeker) Read(p []byte) (int, error) {
	if r.pos >= r.size {
		return 0, io.EOF
	}
	if r.pos < int64(len(r.head)) {
		n := copy(p, r.head[r.pos:])
		r.pos += int64(n)
		return n, nil
	}
	if r.pos >= r.bufStart && r.pos < r.bufStart+int64(len(r.buf)) {
		n := copy(p, r.buf[r.pos-r.bufStart:])
		r.pos += int64(n)
		return n, nil
	}
	want := r.size - r.pos
	if r.hasRange && r.rangeEnd >= r.pos {
		if rem := r.rangeEnd - r.pos + 1; rem < want {
			want = rem
		}
	}
	if want > remoteSliceChunkSize {
		want = remoteSliceChunkSize
	}
	if want <= 0 {
		return 0, io.EOF
	}
	raw, err := runPeerMediaPython(r.ctx, r.host, "slice", r.pos, want, r.reqPath, r.sessDir, r.sessID, r.sessFile, r.codexID)
	if err != nil {
		return 0, err
	}
	sz, mt, payload, err := parseRemoteMediaPacket(raw)
	if err != nil {
		return 0, err
	}
	if sz != r.size || !mt.Equal(r.modTime) {
		return 0, fmt.Errorf("%w: remote media changed during read", ErrInvalidInput)
	}
	if len(payload) == 0 {
		return 0, io.EOF
	}
	r.bufStart = r.pos
	r.buf = payload
	n := copy(p, payload)
	r.pos += int64(n)
	return n, nil
}

func readRemoteSessionMedia(ctx context.Context, h config.Host, sessID, sessDir, sessFile, reqPath, ext, mediaMIME, kind string, opts MediaOpenOptions) (*MediaFile, error) {
	if isPowerShellHost(h) {
		return nil, fmt.Errorf("%w: remote media preview is not supported on PowerShell hosts", ErrInvalidInput)
	}
	inlineCap := int64(remoteInlineMediaCap)
	if opts.MetaOnly || opts.HasRange {
		inlineCap = 4096
	}
	raw, err := runPeerMediaPython(ctx, h, "open", 0, inlineCap, reqPath, sessDir, sessID, sessFile, opts.codexID)
	if err != nil {
		return nil, err
	}
	size, modTime, payload, err := parseRemoteMediaPacket(raw)
	if err != nil {
		return nil, err
	}
	mediaMIME = mediaHeaderMIME(ext, payload[:min(len(payload), 4096)])
	if mediaMIME == "" {
		return nil, fmt.Errorf("%w: remote file contents do not match media type %s", ErrInvalidInput, ext)
	}
	name := path.Base(reqPath)
	if int64(len(payload)) == size {
		return &MediaFile{
			Name:        name,
			ContentType: mediaMIME,
			Kind:        kind,
			ModTime:     modTime,
			Data:        payload,
			Size:        size,
		}, nil
	}
	return &MediaFile{
		Name:        name,
		ContentType: mediaMIME,
		Kind:        kind,
		ModTime:     modTime,
		Size:        size,
		Reader: &remoteMediaReadSeeker{
			ctx:      ctx,
			host:     h,
			reqPath:  reqPath,
			sessDir:  sessDir,
			sessID:   sessID,
			sessFile: sessFile,
			codexID:  opts.codexID,
			size:     size,
			modTime:  modTime,
			head:     payload,
			rangeEnd: opts.RangeEnd,
			hasRange: opts.HasRange,
		},
	}, nil
}

var _ io.Closer = (*MediaFile)(nil)
