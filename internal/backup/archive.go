package backup

import (
	"archive/zip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"time"
)

const manifestEntryName = "manifest.json"

// WriteArchive writes a complete, self-contained .axbak ZIP archive to w.
// Each SessionRecord is serialized to sessions/<entry>.json, hashed with
// SHA-256, and indexed in manifest.json.
func WriteArchive(w io.Writer, manifest Manifest, records []SessionRecord) (Manifest, error) {
	if manifest.SchemaVersion == 0 {
		manifest.SchemaVersion = SchemaVersion
	}
	if manifest.BackupID == "" {
		manifest.BackupID = NewBackupID()
	}
	if manifest.CreatedAt.IsZero() {
		manifest.CreatedAt = time.Now().UTC()
	}
	if manifest.Kind == "" {
		manifest.Kind = KindFull
	}

	zw := zip.NewWriter(w)
	seenEntries := map[string]int{}
	summaries := make([]SessionSummary, 0, len(records))

	for i := range records {
		rec := records[i]
		if rec.SchemaVersion == 0 {
			rec.SchemaVersion = SchemaVersion
		}
		entry := SessionEntryName(rec.Origin.Harness, rec.Origin.SessionID)
		base := entry
		for n := 2; seenEntries[entry] > 0; n++ {
			ext := path.Ext(base)
			entry = fmt.Sprintf("%s_%d%s", strings.TrimSuffix(base, ext), n, ext)
		}
		seenEntries[entry]++

		raw, err := json.Marshal(rec)
		if err != nil {
			_ = zw.Close()
			return Manifest{}, fmt.Errorf("marshal session %s: %w", rec.Origin.SessionID, err)
		}
		sum := sha256.Sum256(raw)
		sumHex := hex.EncodeToString(sum[:])

		hdr := &zip.FileHeader{
			Name:     entry,
			Method:   zip.Deflate,
			Modified: manifest.CreatedAt,
		}
		fw, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return Manifest{}, fmt.Errorf("write zip entry %s: %w", entry, err)
		}
		if _, err := fw.Write(raw); err != nil {
			_ = zw.Close()
			return Manifest{}, fmt.Errorf("write session %s: %w", entry, err)
		}

		summaries = append(summaries, SessionSummary{
			Entry:         entry,
			SessionID:     rec.Origin.SessionID,
			Harness:       rec.Origin.Harness,
			Format:        rec.Origin.Format,
			Store:         rec.Origin.Store,
			Dir:           rec.Origin.Dir,
			Title:         rec.Summary.Title,
			Name:          rec.Meta.Name,
			Group:         rec.Meta.Group,
			Labels:        rec.Meta.Labels,
			Model:         rec.Summary.Model,
			ModelProvider: rec.Summary.ModelProvider,
			Created:       rec.Created,
			Last:          rec.Summary.Last,
			InTok:         rec.Summary.InTok,
			OutTok:        rec.Summary.OutTok,
			CacheReadTok:  rec.Summary.CacheReadT,
			CacheWriteTok: rec.Summary.CacheWriteT,
			Cost:          rec.Summary.Cost,
			HasCost:       rec.Summary.HasCost,
			Parent:        rec.Origin.ParentID,
			Subagent:      rec.Summary.Subagent,
			Archived:      rec.Meta.Archived || rec.Summary.Archived,
			RestoredFrom:  rec.Origin.RestoredFrom,
			MessageCount:  len(rec.Messages),
			HasNative:     rec.Native != nil,
			OmittedMedia:  len(rec.OmittedMedia),
			SHA256:        sumHex,
			Bytes:         int64(len(raw)),
		})
	}

	manifest.SessionCount = len(summaries)
	manifest.Sessions = summaries

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		_ = zw.Close()
		return Manifest{}, fmt.Errorf("marshal manifest: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	mhdr := &zip.FileHeader{
		Name:     manifestEntryName,
		Method:   zip.Deflate,
		Modified: manifest.CreatedAt,
	}
	mw, err := zw.CreateHeader(mhdr)
	if err != nil {
		_ = zw.Close()
		return Manifest{}, fmt.Errorf("create manifest entry: %w", err)
	}
	if _, err := mw.Write(manifestBytes); err != nil {
		_ = zw.Close()
		return Manifest{}, fmt.Errorf("write manifest entry: %w", err)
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
		files[f.Name] = f
	}
	return &ArchiveReader{zr: zr, files: files}, nil
}

func validateZipEntryName(name string) error {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, "\\") || strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("invalid archive entry name %q", name)
	}
	cleaned := path.Clean(name)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || cleaned != name {
		return fmt.Errorf("unsafe archive entry path %q", name)
	}
	return nil
}

// ReadManifest reads and validates manifest.json from the archive.
func (a *ArchiveReader) ReadManifest() (Manifest, error) {
	f, ok := a.files[manifestEntryName]
	if !ok {
		return Manifest{}, errors.New("backup archive missing manifest.json")
	}
	rc, err := f.Open()
	if err != nil {
		return Manifest{}, fmt.Errorf("open manifest.json: %w", err)
	}
	defer rc.Close()

	raw, err := io.ReadAll(rc)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest.json: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("decode manifest.json: %w", err)
	}
	if m.SchemaVersion != SchemaVersion {
		return Manifest{}, fmt.Errorf("unsupported backup schema version %d (expected %d)", m.SchemaVersion, SchemaVersion)
	}
	return m, nil
}

// ReadSession reads a single session entry from the archive and verifies its
// SHA-256 checksum when expectedSHA is non-empty.
func (a *ArchiveReader) ReadSession(entryName, expectedSHA string) (SessionRecord, error) {
	if err := validateZipEntryName(entryName); err != nil {
		return SessionRecord{}, err
	}
	f, ok := a.files[entryName]
	if !ok {
		return SessionRecord{}, fmt.Errorf("backup archive missing entry %q", entryName)
	}
	rc, err := f.Open()
	if err != nil {
		return SessionRecord{}, fmt.Errorf("open %s: %w", entryName, err)
	}
	defer rc.Close()

	raw, err := io.ReadAll(rc)
	if err != nil {
		return SessionRecord{}, fmt.Errorf("read %s: %w", entryName, err)
	}
	if expectedSHA != "" {
		sum := sha256.Sum256(raw)
		actual := hex.EncodeToString(sum[:])
		if !strings.EqualFold(actual, expectedSHA) {
			return SessionRecord{}, fmt.Errorf("checksum mismatch for %s: got %s, want %s", entryName, actual, expectedSHA)
		}
	}
	var rec SessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return SessionRecord{}, fmt.Errorf("decode %s: %w", entryName, err)
	}
	if rec.SchemaVersion != SchemaVersion {
		return SessionRecord{}, fmt.Errorf("unsupported session record schema version %d in %s", rec.SchemaVersion, entryName)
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
	res := VerifyResult{}
	m, err := a.ReadManifest()
	if err != nil {
		res.Errors = append(res.Errors, err.Error())
		return res
	}
	res.BackupID = m.BackupID
	res.Kind = m.Kind
	res.NodeID = m.NodeID
	res.Hostname = m.Hostname
	res.CreatedAt = m.CreatedAt.UTC().Format(time.RFC3339)
	res.SessionCount = len(m.Sessions)
	for _, omission := range m.Omissions {
		res.Errors = append(res.Errors, "export omitted: "+omission)
	}
	if m.SessionCount != len(m.Sessions) {
		res.Errors = append(res.Errors, fmt.Sprintf("manifest session_count (%d) != sessions length (%d)", m.SessionCount, len(m.Sessions)))
	}
	for _, s := range m.Sessions {
		rec, err := a.ReadSession(s.Entry, s.SHA256)
		if err != nil {
			res.Errors = append(res.Errors, fmt.Sprintf("%s (%s): %v", s.SessionID, s.Entry, err))
			continue
		}
		if rec.Origin.SessionID != s.SessionID {
			res.Errors = append(res.Errors, fmt.Sprintf("%s: manifest session_id mismatch with record (%s)", s.Entry, rec.Origin.SessionID))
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
