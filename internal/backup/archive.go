package backup

import (
	"archive/zip"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

const manifestEntryName = "manifest.json"

func writeZipEntry(zw *zip.Writer, name string, mod time.Time, data []byte, createOp, writeOp string) error {
	fw, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: mod})
	if err != nil {
		return fmt.Errorf("%s: %w", createOp, err)
	}
	if _, err := fw.Write(data); err != nil {
		return fmt.Errorf("%s: %w", writeOp, err)
	}
	return nil
}

// WriteArchive writes a complete, self-contained .axbak ZIP archive to w.
// Each SessionRecord is serialized to sessions/<entry>.json, hashed with
// SHA-256, and indexed in manifest.json.
func WriteArchive(w io.Writer, manifest Manifest, records []SessionRecord) (Manifest, error) {
	manifest.SchemaVersion = cmp.Or(manifest.SchemaVersion, SchemaVersion)
	manifest.BackupID = cmp.Or(manifest.BackupID, NewBackupID())
	if manifest.CreatedAt.IsZero() {
		manifest.CreatedAt = time.Now().UTC()
	}
	manifest.Kind = cmp.Or(manifest.Kind, KindFull)

	zw := zip.NewWriter(w)
	fail := func(err error) (Manifest, error) {
		_ = zw.Close()
		return Manifest{}, err
	}
	seenEntries := map[string]int{}
	summaries := make([]SessionSummary, 0, len(records))

	for i := range records {
		rec := records[i]
		rec.SchemaVersion = cmp.Or(rec.SchemaVersion, SchemaVersion)
		entry := SessionEntryName(rec.Origin.Harness, rec.Origin.SessionID)
		base := entry
		for n := 2; seenEntries[entry] > 0; n++ {
			ext := path.Ext(base)
			entry = fmt.Sprintf("%s_%d%s", strings.TrimSuffix(base, ext), n, ext)
		}
		seenEntries[entry]++

		raw, err := json.Marshal(rec)
		if err != nil {
			return fail(fmt.Errorf("marshal session %s: %w", rec.Origin.SessionID, err))
		}
		sum := sha256.Sum256(raw)
		if err := writeZipEntry(zw, entry, manifest.CreatedAt, raw, "write zip entry "+entry, "write session "+entry); err != nil {
			return fail(err)
		}

		summaries = append(summaries, SessionSummary{
			Entry: entry, SessionID: rec.Origin.SessionID, Harness: rec.Origin.Harness,
			Format: rec.Origin.Format, Store: rec.Origin.Store, Dir: rec.Origin.Dir,
			Title: rec.Summary.Title, Name: rec.Meta.Name, Group: rec.Meta.Group, Labels: rec.Meta.Labels,
			Model: rec.Summary.Model, ModelProvider: rec.Summary.ModelProvider,
			Created: rec.Created, Last: rec.Summary.Last,
			InTok: rec.Summary.InTok, OutTok: rec.Summary.OutTok,
			CacheReadTok: rec.Summary.CacheReadT, CacheWriteTok: rec.Summary.CacheWriteT,
			Cost: rec.Summary.Cost, HasCost: rec.Summary.HasCost,
			Parent: rec.Origin.ParentID, Subagent: rec.Summary.Subagent,
			Archived: rec.Meta.Archived || rec.Summary.Archived, RestoredFrom: rec.Origin.RestoredFrom,
			MessageCount: len(rec.Messages), HasNative: rec.Native != nil,
			OmittedMedia: len(rec.OmittedMedia), SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(raw)),
		})
	}

	manifest.SessionCount = len(summaries)
	manifest.Sessions = summaries

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fail(fmt.Errorf("marshal manifest: %w", err))
	}
	if err := writeZipEntry(zw, manifestEntryName, manifest.CreatedAt, append(manifestBytes, '\n'), "create manifest entry", "write manifest entry"); err != nil {
		return fail(err)
	}
	if err := zw.Close(); err != nil {
		return Manifest{}, fmt.Errorf("close backup archive: %w", err)
	}
	return manifest, nil
}

// ArchiveReader provides random-access reading of a .axbak ZIP container over
// any io.ReaderAt (local file, S3 Range reader, SFTP ReaderAt, or memory buffer).
type ArchiveReader struct {
	zr    *zip.Reader
	files map[string]*zip.File
}

// OpenArchive opens a .axbak ZIP container using only its ZIP Central Directory
// (tail bytes) without reading any session payloads yet.
func OpenArchive(ra io.ReaderAt, size int64) (*ArchiveReader, error) {
	zr, err := zip.NewReader(ra, size)
	if err != nil {
		return nil, fmt.Errorf("open backup archive: %w", err)
	}
	files := make(map[string]*zip.File, len(zr.File))
	for _, f := range zr.File {
		if err := validateZipEntryName(f.Name); err != nil {
			return nil, err
		}
		if _, exists := files[f.Name]; exists {
			return nil, fmt.Errorf("duplicate backup entry %q", f.Name)
		}
		files[f.Name] = f
	}
	return &ArchiveReader{zr: zr, files: files}, nil
}

func validateZipEntryName(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("invalid archive entry name %q", name)
	}
	if cleaned := path.Clean(name); cleaned == ".." || strings.HasPrefix(cleaned, "../") || cleaned != name {
		return fmt.Errorf("unsafe archive entry path %q", name)
	}
	return nil
}

func (a *ArchiveReader) readJSONEntry(entryName, expectedSHA string, dst any) error {
	if err := validateZipEntryName(entryName); err != nil {
		return err
	}
	f, ok := a.files[entryName]
	if !ok {
		if entryName == manifestEntryName {
			return errors.New("backup archive missing manifest.json")
		}
		return fmt.Errorf("backup archive missing entry %q", entryName)
	}
	rc, err := f.Open()
	if err != nil {
		return fmt.Errorf("open %s: %w", entryName, err)
	}
	defer rc.Close()

	raw, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("read %s: %w", entryName, err)
	}
	if expectedSHA != "" {
		sum := sha256.Sum256(raw)
		if actual := hex.EncodeToString(sum[:]); !strings.EqualFold(actual, expectedSHA) {
			return fmt.Errorf("checksum mismatch for %s: got %s, want %s", entryName, actual, expectedSHA)
		}
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("decode %s: %w", entryName, err)
	}
	return nil
}

// ReadManifest reads and validates manifest.json from the archive.
func (a *ArchiveReader) ReadManifest() (Manifest, error) {
	var m Manifest
	if err := a.readJSONEntry(manifestEntryName, "", &m); err != nil {
		return Manifest{}, err
	}
	if m.SchemaVersion != SchemaVersion {
		return Manifest{}, fmt.Errorf("unsupported backup schema version %d (expected %d)", m.SchemaVersion, SchemaVersion)
	}
	if m.SessionCount != len(m.Sessions) {
		return Manifest{}, fmt.Errorf("manifest session_count (%d) != sessions length (%d)", m.SessionCount, len(m.Sessions))
	}
	seen := make(map[string]bool, len(m.Sessions))
	for _, s := range m.Sessions {
		if !strings.HasPrefix(s.Entry, "sessions/") || seen[s.Entry] {
			return Manifest{}, fmt.Errorf("invalid or repeated manifest entry %q", s.Entry)
		}
		seen[s.Entry] = true
	}
	return m, nil
}

// ReadSession checks the selected row against the record before returning any
// transcript. Keep this per-record so range reads and partial restores don't
// need to fetch unrelated Sessions. Every v1 writer includes a digest and size.
func (a *ArchiveReader) ReadSession(s SessionSummary) (SessionRecord, error) {
	if len(s.SHA256) != sha256.Size*2 {
		return SessionRecord{}, fmt.Errorf("missing or invalid SHA-256 for %s", s.Entry)
	}
	var rec SessionRecord
	if err := a.readJSONEntry(s.Entry, s.SHA256, &rec); err != nil {
		return SessionRecord{}, err
	}
	if rec.SchemaVersion != SchemaVersion {
		return SessionRecord{}, fmt.Errorf("unsupported session record schema version %d in %s", rec.SchemaVersion, s.Entry)
	}
	o, d := &rec.Origin, &rec.Summary
	if s.SessionID == "" || s.Harness == "" || s.Format == "" ||
		s.SessionID != o.SessionID || s.Harness != o.Harness || s.Format != o.Format ||
		s.Parent != o.ParentID || s.Subagent != d.Subagent || s.Store != o.Store || s.Dir != o.Dir ||
		s.RestoredFrom != o.RestoredFrom ||
		// Sparse summaries are supported, but must not contradict the origin.
		d.ID != "" && d.ID != o.SessionID || d.Harness != "" && d.Harness != o.Harness ||
		d.Parent != "" && d.Parent != o.ParentID || d.Store != "" && d.Store != o.Store ||
		d.Dir != "" && d.Dir != o.Dir {
		return SessionRecord{}, fmt.Errorf("manifest identity mismatch for %s", s.Entry)
	}
	if s.Bytes <= 0 || uint64(s.Bytes) != a.files[s.Entry].UncompressedSize64 ||
		s.MessageCount != len(rec.Messages) || s.HasNative != (rec.Native != nil) || s.OmittedMedia != len(rec.OmittedMedia) ||
		s.Title != d.Title || s.Name != rec.Meta.Name || s.Group != rec.Meta.Group || !slices.Equal(s.Labels, rec.Meta.Labels) ||
		s.Model != d.Model || s.ModelProvider != d.ModelProvider || !s.Created.Equal(rec.Created) || !s.Last.Equal(d.Last) ||
		s.InTok != d.InTok || s.OutTok != d.OutTok || s.CacheReadTok != d.CacheReadT || s.CacheWriteTok != d.CacheWriteT ||
		s.Cost != d.Cost || s.HasCost != d.HasCost || s.Archived != (rec.Meta.Archived || d.Archived) {
		return SessionRecord{}, fmt.Errorf("manifest metadata mismatch for %s", s.Entry)
	}
	return rec, nil
}

// VerifyResult summarizes archive integrity checks.
type VerifyResult struct {
	OK           bool     `json:"ok"`
	BackupID     string   `json:"backup_id,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	NodeID       string   `json:"node_id,omitempty"`
	Hostname     string   `json:"hostname,omitempty"`
	CreatedAt    string   `json:"created_at,omitempty"`
	SessionCount int      `json:"session_count"`
	Verified     int      `json:"verified"`
	Errors       []string `json:"errors,omitempty"`
}

// Verify checks manifest validity and every session entry's readability,
// JSON schema, and SHA-256 digest.
func (a *ArchiveReader) Verify() VerifyResult {
	var res VerifyResult
	m, err := a.ReadManifest()
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}
	res.BackupID, res.Kind, res.NodeID, res.Hostname = m.BackupID, m.Kind, m.NodeID, m.Hostname
	res.CreatedAt, res.SessionCount = m.CreatedAt.UTC().Format(time.RFC3339), len(m.Sessions)
	for _, omission := range m.Omissions {
		res.Errors = append(res.Errors, "export omitted: "+omission)
	}
	for _, s := range m.Sessions {
		rec, err := a.ReadSession(s)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %v", s.SessionID, s.Entry, err))
			continue
		}
		if err := requireChildNative(rec); err != nil {
			res.Errors = append(res.Errors, err.Error())
			continue
		}
		res.Verified++
	}
	res.OK = len(res.Errors) == 0
	return res
}
