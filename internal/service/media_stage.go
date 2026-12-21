package service

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	defaultStageMaxFiles       = 32
	defaultStageTimeout        = 3 * time.Second
	sessionMediaPruneInterval  = 10 * time.Minute
	sessionMediaTempStaleAge   = time.Hour
	sessionMediaMetaSuffix     = ".meta"
	maxInlineCodeMediaRefBytes = 2048
)

var (
	protectedMediaFolders = [...]string{"Documents", "Desktop", "Downloads"}

	sessionMediaPruneMu   sync.Mutex
	sessionMediaPruneLast time.Time
)

type MediaStageResult struct {
	Staged  int `json:"staged"`
	Skipped int `json:"skipped"`
}

type MediaStageOptions struct {
	IsProtected func(string) bool
	MaxFiles    int
	Timeout     time.Duration
	SkipPrune   bool
}

type stagedMediaMeta struct {
	SessionID string `json:"session_id"`
	Path      string `json:"path"`
}

// IsProtectedMediaDir reports whether p is equal to or inside one of the
// macOS TCC-protected user folders (Documents, Desktop, Downloads) under home.
// Matching uses filepath.Rel after filepath.Clean with case-insensitive volume
// and prefix comparisons.
func IsProtectedMediaDir(home, p string) bool {
	home = strings.TrimSpace(home)
	p = strings.TrimSpace(p)
	if home == "" || p == "" {
		return false
	}
	if p == "~" {
		return false
	}
	if len(p) > 1 && p[0] == '~' && (p[1] == '/' || p[1] == '\\') {
		p = filepath.Join(home, p[2:])
	}
	homeClean := filepath.Clean(home)
	targetClean := filepath.Clean(p)
	if !filepath.IsAbs(homeClean) || !filepath.IsAbs(targetClean) {
		return false
	}
	if protectedContainsAny(homeClean, targetClean) {
		return true
	}
	// Resolve symlinked home/parent prefixes (such as /var -> /private/var on macOS)
	// without following a symlink at targetClean itself.
	realHome, hErr := filepath.EvalSymlinks(homeClean)
	if hErr == nil && realHome != "" {
		realHome = filepath.Clean(realHome)
		if !strings.EqualFold(realHome, homeClean) && protectedContainsAny(realHome, targetClean) {
			return true
		}
	}
	parent := filepath.Dir(targetClean)
	if parent != targetClean {
		if realParent, pErr := filepath.EvalSymlinks(parent); pErr == nil && realParent != "" {
			realTarget := filepath.Clean(filepath.Join(realParent, filepath.Base(targetClean)))
			if !strings.EqualFold(realTarget, targetClean) {
				if protectedContainsAny(homeClean, realTarget) {
					return true
				}
				if hErr == nil && realHome != "" && protectedContainsAny(realHome, realTarget) {
					return true
				}
			}
		}
	}
	return false
}

func protectedContainsAny(homeClean, targetClean string) bool {
	if !strings.EqualFold(filepath.VolumeName(homeClean), filepath.VolumeName(targetClean)) {
		return false
	}
	lowTarget := strings.ToLower(targetClean)
	for _, folder := range protectedMediaFolders {
		base := filepath.Clean(filepath.Join(homeClean, folder))
		rel, err := filepath.Rel(strings.ToLower(base), lowTarget)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}

// IsProtectedMediaPath checks whether p resides under a macOS TCC-protected
// user directory on darwin. On non-darwin platforms it returns false.
func IsProtectedMediaPath(p string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	return IsProtectedMediaDir(home, p)
}

// ExtractMediaRefs extracts unique local media path references from Markdown
// images, Markdown links, inline code spans, file:// URLs, and plain path
// tokens whose extension is supported by MediaInfoForPath. Fenced code blocks
// and external URLs are skipped, matching the web renderer in markdown.js.
func ExtractMediaRefs(text string) []string {
	if text == "" || !strings.ContainsRune(text, '.') {
		return nil
	}
	var refs []string
	seen := map[string]struct{}{}
	add := func(raw string) {
		norm := normalizeExtractedMediaRef(raw)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		refs = append(refs, norm)
	}

	var fenceChar byte
	var fenceLen int

	for rest := text; len(rest) > 0; {
		var line string
		if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
			line = rest[:nl]
			rest = rest[nl+1:]
		} else {
			line = rest
			rest = ""
		}
		line = strings.TrimSuffix(line, "\r")

		// Strip blockquote markers so fences inside blockquotes are tracked too.
		stripped := strings.TrimSpace(line)
		for strings.HasPrefix(stripped, ">") {
			stripped = strings.TrimSpace(strings.TrimPrefix(stripped, ">"))
		}

		if fenceLen > 0 {
			if isClosingFence(stripped, fenceChar, fenceLen) {
				fenceChar = 0
				fenceLen = 0
			}
			continue
		}
		if ch, n := parseOpeningFence(stripped); n > 0 {
			fenceChar = ch
			fenceLen = n
			continue
		}
		if !strings.ContainsRune(line, '.') {
			continue
		}
		scanMarkdownLineMediaRefs(line, add)
	}
	return refs
}

func parseOpeningFence(trimmed string) (byte, int) {
	if len(trimmed) < 3 {
		return 0, 0
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	// CommonMark info strings on backtick fences cannot contain backticks.
	if ch == '`' && strings.IndexByte(trimmed[n:], '`') >= 0 {
		return 0, 0
	}
	return ch, n
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen || trimmed[0] != ch {
		return false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	return n >= minLen && strings.TrimSpace(trimmed[n:]) == ""
}

func scanMarkdownLineMediaRefs(s string, add func(string)) {
	n := len(s)
	i := 0
	plainStart := 0
	flushPlain := func(end int) {
		if end > plainStart {
			scanPlainMediaTokens(s[plainStart:end], add)
		}
	}

	for i < n {
		ch := s[i]
		if ch == '\\' && i+1 < n && isMarkdownEscapable(s[i+1]) {
			i += 2
			continue
		}
		if ch == '`' {
			ticks := 0
			for i+ticks < n && s[i+ticks] == '`' {
				ticks++
			}
			if closeIdx := findClosingBackticks(s, i+ticks, ticks); closeIdx >= 0 {
				flushPlain(i)
				code := s[i+ticks : closeIdx]
				if len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.Trim(code, " ") != "" {
					code = code[1 : len(code)-1]
				}
				if len(code) <= maxInlineCodeMediaRefBytes {
					add(code)
				}
				i = closeIdx + ticks
				plainStart = i
				continue
			}
			i += ticks
			continue
		}
		if ch == '!' && i+1 < n && s[i+1] == '[' {
			if label, href, end, ok := parseMarkdownLinkAt(s, i+1); ok {
				flushPlain(i)
				add(href)
				if strings.Contains(label, "![") {
					scanMarkdownLineMediaRefs(label, add)
				}
				i = end
				plainStart = i
				continue
			}
		}
		if ch == '[' {
			if label, href, end, ok := parseMarkdownLinkAt(s, i); ok {
				flushPlain(i)
				add(href)
				if strings.Contains(label, "![") {
					scanMarkdownLineMediaRefs(label, add)
				}
				i = end
				plainStart = i
				continue
			}
		}
		i++
	}
	flushPlain(n)
}

func isMarkdownEscapable(b byte) bool {
	return strings.IndexByte("\\`*_{}[]()#+-!.~|<>", b) >= 0
}

func findClosingBackticks(s string, start, count int) int {
	n := len(s)
	for i := start; i < n; {
		if s[i] == '`' {
			run := 0
			for i+run < n && s[i+run] == '`' {
				run++
			}
			if run == count {
				return i
			}
			i += run
			continue
		}
		i++
	}
	return -1
}

func parseMarkdownLinkAt(s string, start int) (label, href string, end int, ok bool) {
	n := len(s)
	if start >= n || s[start] != '[' {
		return "", "", 0, false
	}
	i := start + 1
	depth := 1
	for i < n && depth > 0 {
		if s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '`' {
			ticks := 0
			for i+ticks < n && s[i+ticks] == '`' {
				ticks++
			}
			if closeIdx := findClosingBackticks(s, i+ticks, ticks); closeIdx >= 0 {
				i = closeIdx + ticks
				continue
			}
			i += ticks
			continue
		}
		switch s[i] {
		case '[':
			depth++
		case ']':
			depth--
		}
		i++
	}
	if depth != 0 {
		return "", "", 0, false
	}
	labelEnd := i - 1
	if i >= n || s[i] != '(' {
		return "", "", 0, false
	}
	i++
	parenDepth := 1
	urlStart := i
	for i < n && parenDepth > 0 {
		if s[i] == '\\' && i+1 < n {
			i += 2
			continue
		}
		if s[i] == '\n' {
			return "", "", 0, false
		}
		switch s[i] {
		case '(':
			parenDepth++
		case ')':
			parenDepth--
		}
		i++
	}
	if parenDepth != 0 {
		return "", "", 0, false
	}
	return s[start+1 : labelEnd], s[urlStart : i-1], i, true
}

func scanPlainMediaTokens(seg string, add func(string)) {
	if !strings.ContainsRune(seg, '.') {
		return
	}
	n := len(seg)
	i := 0
	for i < n {
		// Skip characters that cannot belong to a plain token.
		for i < n && isPlainTokenBreak(seg[i]) {
			i++
		}
		if i >= n {
			break
		}
		start := i
		for i < n && !isPlainTokenBreak(seg[i]) {
			i++
		}
		// Only accept tokens preceded by start-of-segment or a valid opening delimiter.
		if start > 0 && !isPlainTokenOpenDelim(seg[start-1]) {
			continue
		}
		tok := seg[start:i]
		// Trim trailing sentence punctuation (matching markdown.js lookahead).
		tok = strings.TrimRight(tok, ".,;:!?")
		if len(tok) < 3 || !strings.ContainsRune(tok, '.') {
			continue
		}
		// Next char after trimmed token must be end-of-segment or a valid closing delimiter.
		afterIdx := start + len(tok)
		if afterIdx < n && !isPlainTokenCloseDelim(seg[afterIdx]) {
			continue
		}
		add(tok)
	}
}

func isPlainTokenBreak(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', '\v', '<', '>', '"', '\'', '`', '(', ')', '[', ']', '{', '}':
		return true
	}
	return false
}

func isPlainTokenOpenDelim(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', '\v', '(', '[', '{', '"', '\'', '<':
		return true
	}
	return false
}

func isPlainTokenCloseDelim(b byte) bool {
	switch b {
	case ' ', '\t', '\r', '\n', '\f', '\v', ')', '>', ']', '}', '"', '\'', '.', ',', ';', ':', '!', '?':
		return true
	}
	return false
}

func normalizeExtractedMediaRef(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || hasControlChar(s) {
		return ""
	}
	s = stripTrailingMarkdownTitle(s)
	s = unescapeMarkdownDest(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') ||
			(s[0] == '\'' && s[len(s)-1] == '\'') ||
			(s[0] == '<' && s[len(s)-1] == '>') {
			s = strings.TrimSpace(s[1 : len(s)-1])
		}
	}
	if s == "" || hasControlChar(s) {
		return ""
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return ""
	}
	if strings.HasPrefix(low, "file://") {
		rest := s[len("file://"):]
		if strings.HasPrefix(strings.ToLower(rest), "localhost/") {
			rest = rest[len("localhost"):]
		}
		if !strings.HasPrefix(rest, "/") {
			return ""
		}
		s = rest
	} else if strings.HasPrefix(low, "sandbox:/") {
		s = s[len("sandbox:"):]
	}
	if idx := strings.IndexAny(s, "?#"); idx >= 0 {
		s = s[:idx]
	}
	if unescaped, err := url.PathUnescape(s); err == nil {
		s = unescaped
	}
	s = strings.TrimSpace(s)
	if s == "" || hasControlChar(s) {
		return ""
	}
	// Reject non-drive URI schemes (javascript:, data:, mailto:, etc.).
	if hasNonDriveScheme(s) {
		return ""
	}
	// Reject UNC / protocol-relative paths.
	if strings.HasPrefix(s, "//") || strings.HasPrefix(s, `\\`) {
		return ""
	}
	// Require a non-empty filename stem before the extension.
	base := s
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	dot := strings.LastIndexByte(base, '.')
	if dot <= 0 || dot == len(base)-1 {
		return ""
	}
	if _, _, ok := MediaInfoForPath(base); !ok {
		return ""
	}
	return s
}

func hasControlChar(s string) bool {
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func stripTrailingMarkdownTitle(s string) string {
	if len(s) < 3 {
		return s
	}
	quote := s[len(s)-1]
	if quote != '"' && quote != '\'' {
		return s
	}
	open := strings.LastIndexByte(s[:len(s)-1], quote)
	if open <= 0 {
		return s
	}
	before := s[:open]
	if before[len(before)-1] != ' ' && before[len(before)-1] != '\t' {
		return s
	}
	return strings.TrimRight(before, " \t")
}

func unescapeMarkdownDest(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && (s[i+1] == '(' || s[i+1] == ')' || s[i+1] == ' ') {
			b.WriteByte(s[i+1])
			i++
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hasNonDriveScheme(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 0 {
		return false
	}
	if colon == 1 && isASCIIAlpha(s[0]) && len(s) >= 3 && (s[2] == '/' || s[2] == '\\') {
		return false
	}
	if !isASCIIAlpha(s[0]) {
		return false
	}
	for i := 1; i < colon; i++ {
		c := s[i]
		if !isASCIIAlpha(c) && (c < '0' || c > '9') && c != '+' && c != '.' && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// RecentNormTurns loads up to limit recent normalized turns for a local Session
// across any supported harness format, including tool outputs when available.
func RecentNormTurns(sess session.Session, limit int) []session.NormTurn {
	if limit <= 0 {
		limit = 32
	}
	format := cmp.Or(sess.Format, sess.Harness)
	if format == "opencode" && sess.Database != "" && sess.ID != "" {
		turns, _ := session.OpenCodeTurns(sess.Database, sess.ID, sess.Isolated, 0)
		if len(turns) > limit {
			turns = turns[len(turns)-limit:]
		}
		return turns
	}
	if sess.File == "" {
		return nil
	}
	raw := session.RecentTextForSession(format, sess.ID, sess.File, limit, true)
	if len(raw) == 0 {
		return nil
	}
	out := make([]session.NormTurn, 0, len(raw))
	for i, t := range raw {
		out = append(out, session.NormTurn{
			Seq:   i + 1,
			Role:  t.Role,
			Model: t.Model,
			Text:  t.Text,
			Trace: t.Trace,
		})
	}
	return out
}

// StageSessionMedia copies regular local media files referenced in turns that
// reside under a macOS TCC-protected directory into session-media so a launchd
// connector can serve them without folder-permission prompts.
func StageSessionMedia(sess session.Session, turns []session.NormTurn) (int, error) {
	res, err := StageSessionMediaWithOptions(sess, turns, MediaStageOptions{})
	return res.Staged, err
}

// StageSessionMediaWithOptions is the configurable form of StageSessionMedia,
// supporting injectable protected-directory checks and work bounds.
func StageSessionMediaWithOptions(sess session.Session, turns []session.NormTurn, opts MediaStageOptions) (MediaStageResult, error) {
	var res MediaStageResult
	if sess.ID == "" || axdir.ValidateSessionID(sess.ID) != nil || len(turns) == 0 {
		return res, nil
	}
	isProtected := opts.IsProtected
	if isProtected == nil {
		isProtected = IsProtectedMediaPath
	}
	maxFiles := opts.MaxFiles
	if maxFiles <= 0 {
		maxFiles = defaultStageMaxFiles
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultStageTimeout
	}
	deadline := time.Now().Add(timeout)

	// Walk newest turns first so the most recent images are always staged
	// even if a session references more than maxFiles files.
	rawRefs := make([]string, 0, 16)
	seenRaw := map[string]struct{}{}
	collectText := func(txt string) {
		for _, r := range ExtractMediaRefs(txt) {
			if _, ok := seenRaw[r]; ok {
				continue
			}
			seenRaw[r] = struct{}{}
			rawRefs = append(rawRefs, r)
		}
	}
	for i := len(turns) - 1; i >= 0; i-- {
		t := turns[i]
		collectText(t.Text)
		for _, tr := range t.Trace {
			collectText(tr.Text)
			collectText(tr.Output)
		}
	}
	if len(rawRefs) == 0 {
		return res, nil
	}

	stagePath := axdir.StatePath("session-media")
	uploadsPath := axdir.StatePath("uploads")
	var stageDir string
	seenAbs := map[string]struct{}{}

	for _, rawRef := range rawRefs {
		if res.Staged >= maxFiles || time.Now().After(deadline) {
			break
		}
		expanded, ext, ok := resolveStageMediaTarget(sess, rawRef)
		if !ok {
			continue
		}
		if _, dup := seenAbs[expanded]; dup {
			continue
		}
		seenAbs[expanded] = struct{}{}

		if !isProtected(expanded) {
			continue
		}
		if pathWithinDir(uploadsPath, expanded) || pathWithinDir(stagePath, expanded) {
			continue
		}

		rootDir, rel, confined := findConfinedMediaRoot(sess, expanded)
		if !confined {
			continue
		}

		origInfo, err := os.Lstat(expanded)
		if err != nil || !origInfo.Mode().IsRegular() || origInfo.Size() <= 0 || origInfo.Size() > MaxMediaBytes {
			continue
		}

		key := sharedMediaKey(sess.ID, expanded)
		destPath := filepath.Join(stagePath, key)
		if destInfo, err := os.Lstat(destPath); err == nil && sameMediaRevision(origInfo, destInfo) {
			ensureStagedMediaMeta(stagePath, key, sess.ID, expanded)
			res.Skipped++
			continue
		}

		if stageDir == "" {
			stageDir = axdir.State("session-media")
		}
		staged, err := stageSingleMediaFile(rootDir, rel, ext, stageDir, key, sess.ID, expanded, origInfo)
		if err != nil {
			continue
		}
		if staged {
			res.Staged++
		}
	}

	if !opts.SkipPrune && shouldPruneSessionMedia() {
		pruneOrphanedSessionMediaBounded(stagePath)
	}
	return res, nil
}

func resolveStageMediaTarget(sess session.Session, rawRef string) (expanded, ext string, ok bool) {
	cleanReq, err := normalizeMediaRequestPath(rawRef)
	if err != nil {
		return "", "", false
	}
	if _, _, valid := MediaInfoForPath(cleanReq); !valid {
		return "", "", false
	}
	ext = strings.ToLower(filepath.Ext(cleanReq))
	if strings.HasPrefix(cleanReq, `\\`) || strings.HasPrefix(cleanReq, "//") {
		return "", "", false
	}
	expanded = config.ExpandHome(cleanReq)
	if strings.HasPrefix(expanded, `\\`) || strings.HasPrefix(expanded, "//") {
		return "", "", false
	}
	if !filepath.IsAbs(expanded) {
		if strings.TrimSpace(sess.Dir) == "" {
			return "", "", false
		}
		expanded = filepath.Join(sess.Dir, expanded)
	}
	expanded = filepath.Clean(expanded)
	if strings.HasPrefix(expanded, `\\`) || strings.HasPrefix(expanded, "//") {
		return "", "", false
	}
	return expanded, ext, true
}

func findConfinedMediaRoot(sess session.Session, expanded string) (rootDir, rel string, ok bool) {
	reqVol := filepath.VolumeName(expanded)
	for _, dir := range mediaRootsForPath(sess, expanded) {
		if !strings.EqualFold(filepath.VolumeName(dir), reqVol) {
			continue
		}
		r, err := filepath.Rel(dir, expanded)
		if err != nil || r == "" || r == "." || !filepath.IsLocal(r) {
			continue
		}
		return dir, r, true
	}
	return "", "", false
}

func pathWithinDir(dir, target string) bool {
	if dir == "" || target == "" {
		return false
	}
	cleanDir := filepath.Clean(dir)
	cleanTarget := filepath.Clean(target)
	if !strings.EqualFold(filepath.VolumeName(cleanDir), filepath.VolumeName(cleanTarget)) {
		return false
	}
	rel, err := filepath.Rel(cleanDir, cleanTarget)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func stageSingleMediaFile(rootDir, rel, ext, stageDir, key, sessID, expanded string, origInfo os.FileInfo) (bool, error) {
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return false, err
	}
	defer root.Close()

	src, err := openConfinedFile(root, rel)
	if err != nil {
		return false, err
	}
	defer src.Close()

	srcInfo, err := src.Stat()
	if err != nil || !srcInfo.Mode().IsRegular() || srcInfo.Size() <= 0 || srcInfo.Size() > MaxMediaBytes {
		return false, errors.New("not a stageable regular file")
	}
	if !sameMediaRevision(origInfo, srcInfo) {
		return false, errors.New("source changed before staging")
	}

	headBuf := make([]byte, min(int64(4096), srcInfo.Size()))
	n, err := io.ReadFull(src, headBuf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return false, err
	}
	if mediaHeaderMIME(ext, headBuf[:n]) == "" {
		return false, errors.New("invalid media header")
	}

	tmp, err := os.CreateTemp(stageDir, ".ax-stage-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()

	var written int64
	if n > 0 {
		w, wErr := tmp.Write(headBuf[:n])
		if wErr != nil {
			_ = tmp.Close()
			return false, wErr
		}
		written += int64(w)
	}
	copied, copyErr := io.Copy(tmp, io.LimitReader(src, MaxMediaBytes-written+1))
	written += copied
	closeErr := tmp.Close()
	if copyErr != nil {
		return false, copyErr
	}
	if closeErr != nil {
		return false, closeErr
	}
	if written != srcInfo.Size() || written > MaxMediaBytes {
		return false, errors.New("source size changed during copy")
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return false, err
	}
	if err := os.Chtimes(tmpName, srcInfo.ModTime(), srcInfo.ModTime()); err != nil {
		return false, err
	}
	destPath := filepath.Join(stageDir, key)
	if err := os.Rename(tmpName, destPath); err != nil {
		return false, err
	}
	cleanupTmp = false
	writeStagedMediaMeta(stageDir, key, sessID, expanded)
	return true, nil
}

func ensureStagedMediaMeta(stageDir, key, sessID, expanded string) {
	metaPath := filepath.Join(stageDir, key+sessionMediaMetaSuffix)
	if _, err := os.Lstat(metaPath); err == nil {
		return
	}
	writeStagedMediaMeta(stageDir, key, sessID, expanded)
}

func writeStagedMediaMeta(stageDir, key, sessID, expanded string) {
	data, err := json.Marshal(stagedMediaMeta{SessionID: sessID, Path: expanded})
	if err != nil {
		return
	}
	_ = axdir.WriteFileAtomic(filepath.Join(stageDir, key+sessionMediaMetaSuffix), data, 0o600)
}

func shouldPruneSessionMedia() bool {
	sessionMediaPruneMu.Lock()
	defer sessionMediaPruneMu.Unlock()
	if time.Since(sessionMediaPruneLast) < sessionMediaPruneInterval {
		return false
	}
	sessionMediaPruneLast = time.Now()
	return true
}

func isHexSHA256Key(name string) bool {
	if len(name) != 64 {
		return false
	}
	for i := range len(name) {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// pruneOrphanedSessionMediaBounded cleans up staged media copies only when
// their sidecar metadata confirms the original file was deleted, replaced with
// a non-regular file, or modified so it no longer matches the staged copy.
// Staged files without sidecar metadata or with live matching originals are
// never removed.
func pruneOrphanedSessionMediaBounded(dir string) {
	f, err := os.Open(dir)
	if err != nil {
		return
	}
	defer f.Close()
	entries, err := f.ReadDir(256)
	if err != nil && !errors.Is(err, io.EOF) {
		return
	}
	if len(entries) == 0 {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()

	now := time.Now()
	present := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		present[e.Name()] = struct{}{}
	}

	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		// Clean up abandoned temporary staging files older than an hour.
		if strings.HasPrefix(name, ".ax-stage-") || strings.HasPrefix(name, ".ax-tmp-") || strings.HasPrefix(name, ".ax-") {
			if info, iErr := e.Info(); iErr == nil && info.Mode().IsRegular() && now.Sub(info.ModTime()) > sessionMediaTempStaleAge {
				_ = root.Remove(name)
			}
			continue
		}
		if key, ok := strings.CutSuffix(name, sessionMediaMetaSuffix); ok && isHexSHA256Key(key) {
			if _, exists := present[key]; !exists {
				// Confirm against the filesystem in case ReadDir(256) was truncated.
				if _, sErr := root.Lstat(key); os.IsNotExist(sErr) {
					_ = root.Remove(name)
				}
			}
			continue
		}
		if !isHexSHA256Key(name) {
			continue
		}
		metaName := name + sessionMediaMetaSuffix
		mf, mErr := openConfinedFile(root, metaName)
		if mErr != nil {
			// No sidecar metadata: never delete an externally placed copy.
			continue
		}
		raw, rErr := io.ReadAll(io.LimitReader(mf, 8192))
		_ = mf.Close()
		if rErr != nil {
			continue
		}
		var meta stagedMediaMeta
		if json.Unmarshal(raw, &meta) != nil || strings.TrimSpace(meta.Path) == "" {
			continue
		}
		copyInfo, cErr := e.Info()
		if cErr != nil || !copyInfo.Mode().IsRegular() {
			continue
		}
		origInfo, oErr := os.Lstat(meta.Path)
		if oErr != nil {
			if os.IsNotExist(oErr) {
				_ = root.Remove(name)
				_ = root.Remove(metaName)
			}
			// On permission or transient errors, preserve the staged copy.
			continue
		}
		if !sameMediaRevision(origInfo, copyInfo) {
			_ = root.Remove(name)
			_ = root.Remove(metaName)
		}
	}
}

// filterReferencedUploads scans local non-archived Session transcripts within a
// bounded time budget and removes any upload filename found from unreferenced.
// Returns complete=true only when every qualifying Session was checked without
// hitting errors or the time budget.
func filterReferencedUploads(sessions []session.Session, unreferenced map[string][]byte, oldestUpload time.Time, budget time.Duration) (complete bool) {
	if len(unreferenced) == 0 {
		return true
	}
	qualifying := make([]session.Session, 0, len(sessions))
	for _, s := range sessions {
		if s.Host != "" || s.Archived {
			continue
		}
		// Fast in-memory title check before touching disk.
		if s.Title != "" {
			for name := range unreferenced {
				if strings.Contains(s.Title, name) {
					delete(unreferenced, name)
				}
			}
			if len(unreferenced) == 0 {
				return true
			}
		}
		if s.File != "" || s.Database != "" {
			qualifying = append(qualifying, s)
		}
	}
	if len(qualifying) == 0 {
		return true
	}
	slices.SortFunc(qualifying, func(a, b session.Session) int {
		return b.Last.Compare(a.Last)
	})

	maxNeedle := 0
	for _, b := range unreferenced {
		if len(b) > maxNeedle {
			maxNeedle = len(b)
		}
	}
	deadline := time.Now().Add(budget)
	mtimeFloor := oldestUpload.Add(-24 * time.Hour)
	buf := make([]byte, (64<<10)+maxNeedle)
	seenFiles := map[string]struct{}{}
	openCodeByDB := map[string][]session.Session{}

	for _, s := range qualifying {
		if len(unreferenced) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		if s.Database != "" {
			dbPath := filepath.Clean(s.Database)
			openCodeByDB[dbPath] = append(openCodeByDB[dbPath], s)
			continue
		}
		filePath := filepath.Clean(s.File)
		if _, dup := seenFiles[filePath]; dup {
			continue
		}
		seenFiles[filePath] = struct{}{}

		st, err := os.Stat(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if !st.Mode().IsRegular() {
			continue
		}
		if !oldestUpload.IsZero() && st.ModTime().Before(mtimeFloor) {
			continue
		}
		if !scanFileForUploadNames(filePath, unreferenced, buf, maxNeedle, deadline) {
			return false
		}
	}

	for dbPath, dbSessions := range openCodeByDB {
		if len(unreferenced) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		st, err := os.Stat(dbPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return false
		}
		if !oldestUpload.IsZero() && st.ModTime().Before(mtimeFloor) {
			continue
		}
		reader, err := session.NewOpenCodeReader(dbPath)
		if err != nil {
			return false
		}
		ok := true
		for _, s := range dbSessions {
			if len(unreferenced) == 0 {
				break
			}
			if time.Now().After(deadline) {
				ok = false
				break
			}
			turns, _, tErr := reader.Turns(s.ID, s.Isolated, 0)
			if tErr != nil {
				ok = false
				break
			}
			for _, turn := range turns {
				for name := range unreferenced {
					if strings.Contains(turn.Text, name) {
						delete(unreferenced, name)
					}
				}
				if len(unreferenced) == 0 {
					break
				}
			}
		}
		reader.Close()
		if !ok {
			return false
		}
	}
	return true
}

func scanFileForUploadNames(path string, unreferenced map[string][]byte, buf []byte, overlap int, deadline time.Time) bool {
	f, err := os.Open(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	defer f.Close()

	carry := 0
	for {
		if len(unreferenced) == 0 {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		n, rErr := f.Read(buf[carry:])
		if n > 0 {
			window := buf[:carry+n]
			for name, needle := range unreferenced {
				if bytes.Contains(window, needle) {
					delete(unreferenced, name)
				}
			}
			if len(unreferenced) == 0 {
				return true
			}
			if overlap > 0 {
				keep := min(overlap, len(window))
				copy(buf[:keep], window[len(window)-keep:])
				carry = keep
			} else {
				carry = 0
			}
		}
		if rErr != nil {
			return errors.Is(rErr, io.EOF)
		}
	}
}
