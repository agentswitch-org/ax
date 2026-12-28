package backup

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
)

// CreateOptions configures `ax backup create`.
type CreateOptions struct {
	Target          string    // configured [[backup]] name, URI/path, or "-" for stdout
	Output          io.Writer // used when Target == "-" (defaults to os.Stdout)
	ChangedOnly     bool      // only include sessions modified since last watermark for this target
	Since           time.Time // only include sessions with activity >= Since
	Sessions        []string  // explicit session IDs (exact or unique prefix)
	Harnesses       []string  // filter by harness name(s)
	DirGlob         string    // filter by session dir substring or glob
	IncludeArchived bool      // include archived sessions (default: include all unless false? default true for backups!)
	ExcludeArchived bool      // opt-out of archived sessions
	NoNative        bool      // omit lossless native payload (canonical messages only)
	IncludeMedia    bool      // keep arbitrarily large inline base64 media
	MaxMediaBytes   int       // per-attachment cap when IncludeMedia is false (default DefaultMaxMediaBytes)
	Now             time.Time // optional clock override for deterministic tests
}

// CreateResult summarizes a completed backup write.
type CreateResult struct {
	BackupID     string   `json:"backup_id"`
	Filename     string   `json:"filename"`
	Location     string   `json:"location"`
	Kind         string   `json:"kind"`
	CreatedAt    string   `json:"created_at"`
	NodeID       string   `json:"node_id"`
	Hostname     string   `json:"hostname"`
	SessionCount int      `json:"session_count"`
	Skipped      int      `json:"skipped,omitempty"`
	Bytes        int64    `json:"bytes"`
	Warnings     []string `json:"warnings,omitempty"`
	Partial      bool     `json:"partial,omitempty"`
}

// BackupEntry combines storage object metadata with optional manifest metadata.
type BackupEntry struct {
	Object   ObjectInfo `json:"object"`
	Manifest *Manifest  `json:"manifest,omitempty"`
	Error    string     `json:"error,omitempty"`
}

// FilterOptions filters sessions inside a backup (or merged across backups).
type FilterOptions struct {
	Sessions []string
	Harness  string
	Host     string
	Dir      string
	Query    string
	Since    time.Time
}

// MergedSession represents the latest backed-up revision of a session across
// all discovered .axbak files in a backup location.
type MergedSession struct {
	BackupName string         `json:"backup_name"`
	BackupID   string         `json:"backup_id"`
	BackupTime time.Time      `json:"backup_time"`
	NodeID     string         `json:"node_id"`
	Hostname   string         `json:"hostname"`
	Summary    SessionSummary `json:"summary"`
}

// RestoreOptions configures `ax backup restore`.
type RestoreOptions struct {
	From          string            // backup location name or URI (when ArchiveRef is a name/id)
	ArchiveRef    string            // backup filename, backup ID, direct URI/path, or "-"
	Stdin         io.Reader         // used when ArchiveRef == "-"
	All           bool              // restore every session in the archive
	Filter        FilterOptions     // selective subset filter (sessions/harness/dir/query)
	TargetHarness string            // optional cross-harness restore destination
	DirOverride   string            // optional single target directory override
	RemapDirs     map[string]string // old prefix -> new prefix
	Conflict      ConflictPolicy    // skip (default), fork, or overwrite
	AllowLoss     bool              // accept canonical losses
	ForceCanon    bool              // ignore native payload even for same-harness restore
	DryRun        bool              // plan only; write nothing
}

// RestoreResult summarizes a restore operation.
type RestoreResult struct {
	BackupID    string         `json:"backup_id"`
	Archive     string         `json:"archive"`
	DryRun      bool           `json:"dry_run,omitempty"`
	Total       int            `json:"total"`
	Restored    int            `json:"restored"`
	Forked      int            `json:"forked"`
	Overwritten int            `json:"overwritten"`
	Skipped     int            `json:"skipped"`
	Errors      int            `json:"errors"`
	Items       []ImportResult `json:"items"`
	Written     bool           `json:"-"` // At least one Session was published, not merely planned.
}

type watermarkState struct {
	Targets map[string]map[string]sessionWatermark `json:"targets"`
}

type sessionWatermark struct {
	Last        int64  `json:"last"`
	MetaUpdated int64  `json:"meta_updated,omitempty"`
	Artifacts   string `json:"artifacts"`
}

func watermarkPath() string {
	return axdir.StatePath("backup-watermarks.json")
}

func loadWatermarks() watermarkState {
	var st watermarkState
	_ = axdir.ReadJSON(watermarkPath(), &st)
	if st.Targets == nil {
		st.Targets = map[string]map[string]sessionWatermark{}
	}
	return st
}

func saveWatermarks(st watermarkState) error {
	_ = axdir.State()
	return axdir.WriteJSON(watermarkPath(), st)
}

func watermarkKey(st Store, opts CreateOptions) string {
	location := st.Location()
	switch v := st.(type) {
	case *s3Store:
		location += fmt.Sprintf("\x00%s\x00%s\x00%s\x00%t", v.endpoint, v.region, v.profile, v.pathStyle)
	case *fileStore:
		if p, err := filepath.Abs(location); err == nil {
			location = p
		}
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%t:%t:%d", location, opts.NoNative, opts.IncludeMedia, opts.MaxMediaBytes))))
}

func currentWatermark(s session.Session) sessionWatermark {
	paths := []string{s.File}
	if s.Database != "" {
		paths = append(paths, s.Database, s.Database+"-wal")
	}
	switch s.Format {
	case "grok":
		dir := filepath.Dir(s.File)
		paths = append(paths, filepath.Join(dir, "summary.json"), filepath.Join(dir, "usage.json"))
	case "antigravity":
		root := filepath.Dir(s.Database)
		db := filepath.Join(root, "conversations", s.ID+".db")
		logs := filepath.Join(root, "brain", s.ID, ".system_generated", "logs")
		paths = append(paths, db, db+"-wal", filepath.Join(logs, "transcript.jsonl"), filepath.Join(logs, "transcript_full.jsonl"))
	}
	hash := sha256.New()
	for _, path := range paths {
		if path == "" {
			continue
		}
		if info, err := os.Stat(path); err == nil {
			fmt.Fprintf(hash, "%q:%d:%d;", path, info.Size(), info.ModTime().UnixNano())
		}
	}
	return sessionWatermark{Last: s.Last.UnixNano(), MetaUpdated: meta.Load(s.ID).Updated.UnixNano(), Artifacts: fmt.Sprintf("%x", hash.Sum(nil))}
}

// Create builds a self-contained .axbak ZIP archive from local indexed
// sessions and writes it to the configured backup location or stdout ("-").
func Create(ctx context.Context, cfg config.Config, opts CreateOptions) (CreateResult, error) {
	now := opts.Now.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nodeID := axdir.LoadOrCreateNodeID(cfg.NodeID)
	hostname, _ := os.Hostname()
	backupID := NewBackupID()

	var targetStore Store
	var targetLocation string
	toStdout := strings.TrimSpace(opts.Target) == "-"
	if toStdout {
		targetLocation = "-"
	} else {
		var err error
		targetStore, err = OpenStore(cfg, opts.Target)
		if err != nil {
			return CreateResult{}, err
		}
		targetLocation = targetStore.Location()
	}

	sessions := session.IndexSaved(cfg)
	byID := make(map[string]int, len(sessions))
	var ids []SessionSummary
	for i := range sessions {
		s := &sessions[i]
		byID[sessionKey(s.Harness, s.ID)] = i
		if len(opts.Sessions) > 0 && (len(opts.Harnesses) == 0 || matchesAnyFold(s.Harness, opts.Harnesses)) {
			ids = append(ids, SessionSummary{SessionID: s.ID})
		}
	}
	wanted, err := selectIDs(ids, opts.Sessions)
	if err != nil {
		return CreateResult{}, err
	}

	harnessByName := map[string]config.Harness{}
	for _, h := range cfg.Harnesses {
		harnessByName[strings.ToLower(h.Name)] = h
	}

	var wmState watermarkState
	var prevMarks map[string]sessionWatermark
	var wmTarget string
	if opts.ChangedOnly && !toStdout {
		wmTarget = watermarkKey(targetStore, opts)
		wmState = loadWatermarks()
		prevMarks = wmState.Targets[wmTarget]
	}

	kind := KindFull
	if opts.ChangedOnly || !opts.Since.IsZero() {
		kind = KindIncremental
	}
	if len(opts.Sessions) > 0 || len(opts.Harnesses) > 0 || strings.TrimSpace(opts.DirGlob) != "" {
		kind = KindSelective
	}

	var records []SessionRecord
	var warnings []string
	newMarks := map[string]sessionWatermark{}
	skipped := 0
	selected := make([]bool, len(sessions))
	unchanged := make(map[int]bool)
	links := map[int]NativeFile{}
	resolveGrokLink := func(i int, s session.Session) (NativeFile, error) {
		if link, ok := links[i]; ok {
			return link, nil
		}
		parent, ok := byID[sessionKey(s.Harness, s.Parent)]
		if !ok {
			return NativeFile{}, fmt.Errorf("missing parent %s", s.Parent)
		}
		link, err := grokRelationship(sessions[parent], s.ID)
		if err == nil {
			links[i] = link
		}
		return link, err
	}
	for i, s := range sessions {
		if err := ctx.Err(); err != nil {
			return CreateResult{}, err
		}
		if opts.ExcludeArchived && s.Archived {
			continue
		}
		if len(opts.Harnesses) > 0 && !matchesAnyFold(s.Harness, opts.Harnesses) {
			continue
		}
		if len(wanted) > 0 && !wanted[s.ID] {
			continue
		}
		if opts.DirGlob != "" && !matchesDir(s.Dir, opts.DirGlob) {
			continue
		}
		if !opts.Since.IsZero() && !s.Last.IsZero() && s.Last.Before(opts.Since) {
			continue
		}

		if linkedChild(s.Format, s.Subagent) {
			if _, ok := byID[sessionKey(s.Harness, s.Parent)]; !ok || opts.NoNative {
				warnings = append(warnings, fmt.Sprintf("%s/%s: child requires a native parent Session", s.Harness, s.ID))
				continue
			}
			if s.Format == "grok" {
				if _, err := resolveGrokLink(i, s); err != nil {
					warnings = append(warnings, fmt.Sprintf("%s/%s: %v", s.Harness, s.ID, err))
					continue
				}
			}
		}
		if wmTarget != "" {
			key := sessionKey(s.Harness, s.ID)
			wm := currentWatermark(s)
			if link, ok := links[i]; ok {
				wm.Artifacts += fmt.Sprintf(":%x", sha256.Sum256([]byte(link.Path+link.ContentBase64)))
			}
			newMarks[key] = wm
			if prev, ok := prevMarks[key]; ok && prev == wm {
				unchanged[i] = true
				continue
			}
		}
		// A changed child needs its parent even if the parent was filtered
		// out or unchanged. Never create an orphan incremental by design.
		for j := i; !selected[j]; {
			selected[j] = true
			p := &sessions[j]
			if !linkedChild(p.Format, p.Subagent) {
				break
			}
			next, ok := byID[sessionKey(p.Harness, p.Parent)]
			if !ok {
				break
			}
			j = next
		}
	}
	for i, s := range sessions {
		if !selected[i] {
			if unchanged[i] {
				skipped++
			}
			continue
		}
		if err := ctx.Err(); err != nil {
			return CreateResult{}, err
		}
		h, ok := harnessByName[strings.ToLower(cmp.Or(s.Harness, s.Format))]
		if !ok {
			h = config.Harness{Name: s.Harness, Format: cmp.Or(s.Format, s.Harness)}
		}
		rec, err := ExportSession(cfg, h, s, ExportOptions{
			IncludeNative: !opts.NoNative,
			IncludeMedia:  opts.IncludeMedia,
			MaxMediaBytes: opts.MaxMediaBytes,
			NodeID:        nodeID,
			Hostname:      hostname,
		})
		if err == nil && rec.Native != nil && s.Format == "grok" && s.Subagent {
			var link NativeFile
			if link, err = resolveGrokLink(i, s); err == nil {
				rec.Native.Files = append(rec.Native.Files, link)
			}
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("%s/%s: %v", s.Harness, s.ID, err))
			continue
		}
		records = append(records, rec)
	}

	manifest := Manifest{
		SchemaVersion: SchemaVersion,
		BackupID:      backupID,
		Kind:          kind,
		CreatedAt:     now,
		NodeID:        nodeID,
		Hostname:      hostname,
		OS:            runtime.GOOS,
		AxVersion:     build.Version,
		Omissions:     warnings,
	}

	filename := FormatFilename(now, cmp.Or(hostname, nodeID), backupID)
	var written int64

	if toStdout {
		out := opts.Output
		if out == nil {
			out = os.Stdout
		}
		cw := &countingWriter{w: out}
		var err error
		manifest, err = WriteArchive(cw, manifest, records)
		if err != nil {
			return CreateResult{}, err
		}
		written = cw.n
	} else {
		var buf bytes.Buffer
		var err error
		manifest, err = WriteArchive(&buf, manifest, records)
		if err != nil {
			return CreateResult{}, err
		}
		written, err = targetStore.Put(ctx, filename, bytes.NewReader(buf.Bytes()))
		if err != nil {
			return CreateResult{}, err
		}
	}

	if wmTarget != "" && len(newMarks) > 0 && len(manifest.Omissions) == 0 {
		if wmState.Targets[wmTarget] == nil {
			wmState.Targets[wmTarget] = map[string]sessionWatermark{}
		}
		for k, v := range newMarks {
			wmState.Targets[wmTarget][k] = v
		}
		if err := saveWatermarks(wmState); err != nil {
			warnings = append(warnings, err.Error())
		}
	}

	return CreateResult{
		BackupID:     manifest.BackupID,
		Filename:     filename,
		Location:     targetLocation,
		Kind:         manifest.Kind,
		CreatedAt:    manifest.CreatedAt.UTC().Format(time.RFC3339),
		NodeID:       nodeID,
		Hostname:     hostname,
		SessionCount: manifest.SessionCount,
		Skipped:      skipped,
		Bytes:        written,
		Warnings:     warnings,
		Partial:      len(manifest.Omissions) > 0,
	}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// List discovers .axbak backups in target, optionally loading each archive's
// manifest via fast random-access range reads and filtering by host/since.
func List(ctx context.Context, cfg config.Config, fromTarget, hostFilter string, since time.Time, readManifests bool) ([]BackupEntry, string, error) {
	st, err := OpenStore(cfg, fromTarget)
	if err != nil {
		return nil, "", err
	}
	objs, err := st.List(ctx)
	if err != nil {
		return nil, st.Location(), err
	}
	entries := make([]BackupEntry, 0, len(objs))
	for _, o := range objs {
		if err := ctx.Err(); err != nil {
			return nil, st.Location(), err
		}
		entry := BackupEntry{Object: o}
		if readManifests {
			if m, err := readStoreManifest(ctx, st, o.Name); err != nil {
				entry.Error = err.Error()
			} else {
				entry.Manifest = &m
			}
		}
		if hostFilter != "" {
			matchedHost := strings.Contains(strings.ToLower(o.Name), strings.ToLower(hostFilter))
			if entry.Manifest != nil {
				matchedHost = strings.EqualFold(entry.Manifest.Hostname, hostFilter) ||
					strings.EqualFold(entry.Manifest.NodeID, hostFilter) ||
					strings.Contains(strings.ToLower(entry.Manifest.Hostname), strings.ToLower(hostFilter))
			}
			if !matchedHost {
				continue
			}
		}
		if !since.IsZero() {
			stamp := o.ModTime
			if entry.Manifest != nil && !entry.Manifest.CreatedAt.IsZero() {
				stamp = entry.Manifest.CreatedAt
			}
			if !stamp.IsZero() && stamp.Before(since) {
				continue
			}
		}
		entries = append(entries, entry)
	}
	return entries, st.Location(), nil
}

func readStoreManifest(ctx context.Context, st Store, name string) (Manifest, error) {
	ra, size, err := st.OpenReaderAt(ctx, name)
	if err != nil {
		return Manifest{}, err
	}
	defer ra.Close()
	ar, err := OpenArchive(ra, size)
	if err != nil {
		return Manifest{}, err
	}
	return ar.ReadManifest()
}

// Inspect reads only manifest.json from an archive (via range read when remote)
// and filters its sessions according to filter.
func Inspect(ctx context.Context, cfg config.Config, archiveRef, fromTarget string, filter FilterOptions, stdin io.Reader) (Manifest, ObjectInfo, error) {
	ar, cl, info, err := OpenSingleArchive(ctx, cfg, archiveRef, fromTarget, stdin)
	if err != nil {
		return Manifest{}, ObjectInfo{}, err
	}
	defer cl.Close()

	m, err := ar.ReadManifest()
	if err != nil {
		return Manifest{}, info, err
	}
	filtered := FilterSummaries(m.Sessions, filter)
	m.Sessions = filtered
	m.SessionCount = len(filtered)
	return m, info, nil
}

// InspectMerged discovers all backups in fromTarget and merges their manifests
// by (node_id, harness, session_id), keeping the newest backed-up revision per
// session so users can find and retrieve any dead-host session in one view.
func InspectMerged(ctx context.Context, cfg config.Config, fromTarget string, filter FilterOptions) ([]MergedSession, string, error) {
	entries, loc, err := List(ctx, cfg, fromTarget, filter.Host, time.Time{}, true)
	if err != nil {
		return nil, loc, err
	}
	seen := map[string]MergedSession{}
	for _, e := range entries {
		if e.Manifest == nil {
			continue
		}
		for _, s := range FilterSummaries(e.Manifest.Sessions, filter) {
			key := e.Manifest.NodeID + "/" + s.Harness + "/" + s.SessionID
			cand := MergedSession{
				BackupName: e.Object.Name,
				BackupID:   e.Manifest.BackupID,
				BackupTime: e.Manifest.CreatedAt,
				NodeID:     e.Manifest.NodeID,
				Hostname:   e.Manifest.Hostname,
				Summary:    s,
			}
			if prev, ok := seen[key]; !ok || cand.BackupTime.After(prev.BackupTime) {
				seen[key] = cand
			}
		}
	}
	out := make([]MergedSession, 0, len(seen))
	for _, v := range seen {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b MergedSession) int {
		at, bt := cmp.Or(a.Summary.Last, a.BackupTime), cmp.Or(b.Summary.Last, b.BackupTime)
		return cmp.Or(bt.Compare(at), strings.Compare(a.Summary.SessionID, b.Summary.SessionID))
	})
	return out, loc, nil
}

// ReadSessionRecord reads a single session record from an archive by session ID
// (exact or unique prefix) using targeted ZIP range reads.
func ReadSessionRecord(ctx context.Context, cfg config.Config, archiveRef, fromTarget, sessionID string, stdin io.Reader) (SessionRecord, Manifest, error) {
	ar, cl, _, err := OpenSingleArchive(ctx, cfg, archiveRef, fromTarget, stdin)
	if err != nil {
		return SessionRecord{}, Manifest{}, err
	}
	defer cl.Close()

	m, err := ar.ReadManifest()
	if err != nil {
		return SessionRecord{}, Manifest{}, err
	}
	ids, err := selectIDs(m.Sessions, []string{sessionID})
	if err != nil {
		return SessionRecord{}, m, err
	}
	for _, s := range m.Sessions {
		if ids[s.SessionID] {
			rec, err := ar.ReadSession(s)
			return rec, m, err
		}
	}
	return SessionRecord{}, m, fmt.Errorf("Session %q not found", sessionID)
}

// Verify checks ZIP integrity, schema version, and SHA-256 digests of every
// session inside an archive.
func Verify(ctx context.Context, cfg config.Config, archiveRef, fromTarget string, stdin io.Reader) (VerifyResult, ObjectInfo, error) {
	ar, cl, info, err := OpenSingleArchive(ctx, cfg, archiveRef, fromTarget, stdin)
	if err != nil {
		return VerifyResult{}, ObjectInfo{}, err
	}
	defer cl.Close()
	return ar.Verify(), info, nil
}

// Restore retrieves either an entire backup (--all) or a filtered subset of
// sessions into local harness stores with conflict protection and dir remapping.
func Restore(ctx context.Context, cfg config.Config, opts RestoreOptions) (RestoreResult, error) {
	if strings.EqualFold(strings.TrimSpace(cfg.Mux), "none") {
		return RestoreResult{}, fmt.Errorf("local restore disabled on a stateless gateway")
	}
	f := opts.Filter
	f.Harness, f.Dir, f.Query = strings.TrimSpace(f.Harness), strings.TrimSpace(f.Dir), strings.TrimSpace(f.Query)
	filtered := len(f.Sessions) > 0 || f.Harness != "" || f.Dir != "" || f.Query != "" || !f.Since.IsZero()
	if opts.All == filtered {
		return RestoreResult{}, fmt.Errorf("choose either --all or a non-empty Session selector")
	}
	ar, cl, info, err := OpenSingleArchive(ctx, cfg, opts.ArchiveRef, opts.From, opts.Stdin)
	if err != nil {
		return RestoreResult{}, err
	}
	defer cl.Close()

	m, err := ar.ReadManifest()
	if err != nil {
		return RestoreResult{}, err
	}

	selected := m.Sessions
	if !opts.All {
		requested := f.Sessions
		f.Sessions = nil
		selected = FilterSummaries(m.Sessions, f)
		wanted, err := selectIDs(selected, requested)
		if err != nil {
			return RestoreResult{}, err
		}
		if len(wanted) > 0 {
			selected = slices.DeleteFunc(selected, func(s SessionSummary) bool { return !wanted[s.SessionID] })
		}
	}
	selected, err = orderFamilies(selected)
	if err != nil {
		return RestoreResult{}, err
	}
	parents := map[string]*ImportResult{}
	existing := session.Index(cfg)
	guard := overwriteGuard{cfg: &cfg, indexed: existing}
	res := RestoreResult{
		BackupID: m.BackupID,
		Archive:  info.Name,
		DryRun:   opts.DryRun,
		Total:    len(selected),
		Items:    make([]ImportResult, 0, len(selected)),
	}

	for _, sum := range selected {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		rec, err := ar.ReadSession(sum)
		if err != nil {
			res.Errors++
			res.Items = append(res.Items, ImportResult{
				OriginID: sum.SessionID,
				Harness:  sum.Harness,
				Status:   "error",
				Error:    err.Error(),
			})
			continue
		}
		var parent *ImportResult
		if linkedChild(sum.Format, sum.Subagent) {
			parent = parents[sessionKey(sum.Harness, sum.Parent)]
		}
		imp := ImportSession(cfg, rec, existing, ImportOptions{
			TargetHarness: opts.TargetHarness,
			DirOverride:   opts.DirOverride,
			RemapDirs:     opts.RemapDirs,
			Conflict:      opts.Conflict,
			AllowLoss:     opts.AllowLoss,
			ForceCanon:    opts.ForceCanon,
			DryRun:        opts.DryRun,
			parent:        parent,
			guard:         &guard,
		})
		res.Written = res.Written || imp.written
		res.Items = append(res.Items, imp)
		if imp.Status != "error" {
			parents[sessionKey(sum.Harness, sum.SessionID)] = &imp
			if imp.Status != "skipped" {
				// Reservations have no store path: a later overwrite in the
				// same batch cannot replace a Session we just planned.
				existing = append(existing, session.Session{Details: session.Details{ID: imp.RestoredID, Harness: imp.Harness}})
			}
		}
		switch imp.Status {
		case "restored", "would_restore":
			res.Restored++
		case "forked", "would_fork":
			res.Forked++
		case "overwritten", "would_overwrite":
			res.Overwritten++
		case "skipped":
			res.Skipped++
		default:
			res.Errors++
		}
	}
	return res, nil
}

func selectIDs(rows []SessionSummary, requested []string) (map[string]bool, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	ids := make(map[string]bool, len(requested))
	for _, raw := range requested {
		id := strings.TrimSpace(raw)
		if id == "" {
			return nil, fmt.Errorf("empty Session selector")
		}
		exact, count, match := 0, 0, ""
		for _, s := range rows {
			if s.SessionID == id {
				exact++
			}
			if strings.HasPrefix(s.SessionID, id) {
				match = s.SessionID
				count++
			}
		}
		if exact == 1 {
			match = id
		} else if count != 1 {
			return nil, fmt.Errorf("Session selector %q matched %d Sessions; specify a unique ID", id, count)
		}
		ids[match] = true
	}
	return ids, nil
}

// FilterSummaries filters backup manifest summaries by session ID, harness,
// directory glob/substring, free-text query, and timestamp.
func FilterSummaries(in []SessionSummary, f FilterOptions) []SessionSummary {
	out := make([]SessionSummary, 0, len(in))
	q := strings.ToLower(strings.TrimSpace(f.Query))
	for _, s := range in {
		if len(f.Sessions) > 0 && !matchesSessionID(s.SessionID, f.Sessions) {
			continue
		}
		if f.Harness != "" && !strings.EqualFold(s.Harness, f.Harness) && !strings.EqualFold(s.Format, f.Harness) {
			continue
		}
		if f.Dir != "" && !matchesDir(s.Dir, f.Dir) {
			continue
		}
		if !f.Since.IsZero() && !s.Last.IsZero() && s.Last.Before(f.Since) {
			continue
		}
		if q != "" {
			hay := strings.ToLower(strings.Join([]string{
				s.SessionID, s.Title, s.Name, s.Group, s.Dir, s.Harness, s.Model, strings.Join(s.Labels, " "),
			}, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func matchesAnyFold(val string, list []string) bool {
	return slices.ContainsFunc(list, func(item string) bool { return strings.EqualFold(strings.TrimSpace(item), val) })
}

func matchesSessionID(id string, wanted []string) bool {
	return slices.ContainsFunc(wanted, func(w string) bool {
		w = strings.TrimSpace(w)
		return w != "" && (id == w || strings.HasPrefix(id, w))
	})
}

func matchesDir(dir, pattern string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return true
	}
	if ok, err := filepath.Match(pattern, dir); err == nil && ok {
		return true
	}
	return strings.Contains(strings.ToLower(filepath.ToSlash(dir)), strings.ToLower(filepath.ToSlash(pattern)))
}
