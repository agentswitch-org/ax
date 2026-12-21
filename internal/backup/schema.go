// Package backup implements AX's normalized, self-contained session backup
// format (.axbak ZIP containers), harness exporters/importers, dumb storage
// targets (file://, s3://, sftp://, stdio -), and discovery/restore primitives.
package backup

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/meta"
	"github.com/agentswitch-org/ax/internal/session"
)

const (
	// SchemaVersion is the normalized ax.backup.v1 archive schema version.
	SchemaVersion = 1

	// ArchiveExt is the canonical filename extension for AX backup containers.
	ArchiveExt = ".axbak"

	// DefaultMaxMediaBytes caps individual inline base64 attachments unless
	// IncludeMedia is requested.
	DefaultMaxMediaBytes = 10 << 20 // 10 MiB

	KindFull        = "full"
	KindIncremental = "incremental"
	KindSelective   = "selective"
)

// ConflictPolicy controls how Restore handles an existing local session with
// the same ID in the target harness.
type ConflictPolicy string

const (
	ConflictSkip      ConflictPolicy = "skip"
	ConflictFork      ConflictPolicy = "fork"
	ConflictOverwrite ConflictPolicy = "overwrite"
)

func ParseConflictPolicy(raw string) (ConflictPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "skip":
		return ConflictSkip, nil
	case "fork":
		return ConflictFork, nil
	case "overwrite":
		return ConflictOverwrite, nil
	default:
		return "", fmt.Errorf("invalid conflict policy %q (must be skip, fork, or overwrite)", raw)
	}
}

// Manifest is stored at manifest.json inside every .axbak ZIP container so
// local and remote explorers (including S3/SFTP range readers) can list,
// filter, and inspect every backed-up session without downloading transcripts.
type Manifest struct {
	SchemaVersion int              `json:"schema_version"`
	BackupID      string           `json:"backup_id"`
	Kind          string           `json:"kind"`
	CreatedAt     time.Time        `json:"created_at"`
	NodeID        string           `json:"node_id"`
	Hostname      string           `json:"hostname"`
	OS            string           `json:"os"`
	AxVersion     string           `json:"ax_version,omitempty"`
	SessionCount  int              `json:"session_count"`
	Sessions      []SessionSummary `json:"sessions"`
	Omissions     []string         `json:"omissions,omitempty"`
}

// SessionSummary is the lightweight index row embedded in Manifest for each
// session entry inside sessions/<Entry>.
type SessionSummary struct {
	Entry         string    `json:"entry"`
	SessionID     string    `json:"session_id"`
	Harness       string    `json:"harness"`
	Format        string    `json:"format"`
	Store         string    `json:"store,omitempty"`
	Dir           string    `json:"dir,omitempty"`
	Title         string    `json:"title,omitempty"`
	Name          string    `json:"name,omitempty"`
	Group         string    `json:"group,omitempty"`
	Labels        []string  `json:"labels,omitempty"`
	Model         string    `json:"model,omitempty"`
	ModelProvider string    `json:"model_provider,omitempty"`
	Created       time.Time `json:"created,omitzero"`
	Last          time.Time `json:"last,omitzero"`
	InTok         int       `json:"in_tok,omitempty"`
	OutTok        int       `json:"out_tok,omitempty"`
	CacheReadTok  int       `json:"cache_read_tok,omitempty"`
	CacheWriteTok int       `json:"cache_write_tok,omitempty"`
	Cost          float64   `json:"cost,omitempty"`
	HasCost       bool      `json:"has_cost,omitempty"`
	Parent        string    `json:"parent,omitempty"`
	Subagent      bool      `json:"subagent,omitempty"`
	Archived      bool      `json:"archived,omitempty"`
	RestoredFrom  string    `json:"restored_from,omitempty"`
	MessageCount  int       `json:"message_count"`
	HasNative     bool      `json:"has_native,omitempty"`
	OmittedMedia  int       `json:"omitted_media,omitempty"`
	SHA256        string    `json:"sha256"`
	Bytes         int64     `json:"bytes"`
}

// SessionRecord is the full normalized payload stored at sessions/<Entry>
// inside a .axbak container.
type SessionRecord struct {
	SchemaVersion int             `json:"schema_version"`
	Origin        SessionOrigin   `json:"origin"`
	Summary       session.Details `json:"summary"`
	Created       time.Time       `json:"created,omitzero"`
	Effort        string          `json:"effort,omitempty"`
	Meta          meta.Meta       `json:"meta,omitzero"`
	Messages      []Message       `json:"messages"`
	OmittedMedia  []OmittedMedia  `json:"omitted_media,omitempty"`
	Losses        map[string]int  `json:"losses,omitempty"`
	Native        *NativePayload  `json:"native,omitempty"`
}

// SessionOrigin identifies where the backed-up session came from.
type SessionOrigin struct {
	NodeID       string `json:"node_id"`
	Hostname     string `json:"hostname,omitempty"`
	OS           string `json:"os,omitempty"`
	Harness      string `json:"harness"`
	Format       string `json:"format"`
	Store        string `json:"store,omitempty"`
	SessionID    string `json:"session_id"`
	Dir          string `json:"dir,omitempty"`
	ParentID     string `json:"parent_id,omitempty"`
	RestoredFrom string `json:"restored_from,omitempty"`
}

// Tokens captures optional per-message token counters.
type Tokens struct {
	In         int `json:"in,omitempty"`
	Out        int `json:"out,omitempty"`
	CacheRead  int `json:"cache_read,omitempty"`
	CacheWrite int `json:"cache_write,omitempty"`
}

// Part is a normalized content block inside a canonical backup Message.
type Part struct {
	Kind      string          `json:"kind"` // "text", "thinking", "call", "image"
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	MIME      string          `json:"mime,omitempty"`
	Data      string          `json:"data,omitempty"`
	URL       string          `json:"url,omitempty"`
	Custom    bool            `json:"custom,omitempty"`
	Namespace string          `json:"namespace,omitempty"`
}

// Message is one normalized turn/message inside SessionRecord.Messages.
type Message struct {
	Role   string    `json:"role"` // "user", "assistant", "tool"
	Model  string    `json:"model,omitempty"`
	Time   time.Time `json:"time,omitzero"`
	CallID string    `json:"call_id,omitempty"`
	Tool   string    `json:"tool,omitempty"`
	Error  bool      `json:"error,omitempty"`
	Tokens *Tokens   `json:"tokens,omitempty"`
	Parts  []Part    `json:"parts"`
}

// OmittedMedia records an inline attachment omitted due to MaxMediaBytes.
type OmittedMedia struct {
	MessageIndex int    `json:"message_index"`
	PartIndex    int    `json:"part_index"`
	MIME         string `json:"mime,omitempty"`
	DecodedBytes int    `json:"decoded_bytes"`
	Reason       string `json:"reason"`
}

// NativePayload is an optional lossless harness-native snapshot carried
// alongside the canonical Messages so same-harness restore preserves branches,
// exact token ledgers, and harness-specific metadata.
type NativePayload struct {
	Format   string          `json:"format"`
	Version  int             `json:"version,omitempty"`
	Encoding string          `json:"encoding,omitempty"` // "files", "sqlite", "external"
	Files    []NativeFile    `json:"files,omitempty"`
	SQLite   *NativeSQLite   `json:"sqlite,omitempty"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// NativeFile carries a single raw native file relative to the harness session.
type NativeFile struct {
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
}

// NativeSQLite carries logical SQLite rows for a single session so restore can
// merge cleanly into a live multi-session database without overwriting other
// sessions or copying live WAL files.
type NativeSQLite struct {
	Variant string        `json:"variant,omitempty"` // e.g. "opencode-v2", "opencode-v1", "antigravity"
	Tables  []NativeTable `json:"tables"`
}

// NativeTable stores column names and JSON-encoded row values for one table.
type NativeTable struct {
	Name    string            `json:"name"`
	Columns []string          `json:"columns"`
	Rows    [][]any           `json:"rows"`
	Blobs   map[string]string `json:"blobs,omitempty"` // optional "row:col" -> base64 for BLOB values
}

// NewBackupID generates a compact, globally unique identifier for a backup.
func NewBackupID() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// FormatFilename produces a sortable, unique timestamped backup filename:
// <YYYYMMDDTHHMMSSZ>-<safe-host>-<backup-id>.axbak.
func FormatFilename(at time.Time, hostOrNode, backupID string) string {
	ts := at.UTC().Format("20060102T150405Z")
	safe := sanitizeToken(hostOrNode)
	if safe == "" {
		safe = "node"
	}
	if len(safe) > 32 {
		safe = safe[:32]
	}
	id := sanitizeToken(backupID)
	if id == "" {
		id = NewBackupID()
	}
	return fmt.Sprintf("%s-%s-%s%s", ts, safe, id, ArchiveExt)
}

func sanitizeToken(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// SessionEntryName produces a safe deterministic ZIP entry path for a session.
func SessionEntryName(harnessName, sessionID string) string {
	h := sanitizeToken(harnessName)
	if h == "" {
		h = "harness"
	}
	id := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '_'
	}, sessionID)
	id = strings.Trim(id, ".")
	if id == "" {
		id = NewBackupID()
	}
	return "sessions/" + h + "_" + id + ".json"
}

// ApplyMediaLimit caps inline base64 attachments in rec.Messages when
// maxMediaBytes > 0. Oversized inline payloads are recorded in rec.OmittedMedia
// and the native envelope is dropped if it would bypass the size cap.
func ApplyMediaLimit(rec *SessionRecord, maxMediaBytes int) {
	if maxMediaBytes <= 0 || rec == nil {
		return
	}
	omitted := 0
	for mi := range rec.Messages {
		parts := rec.Messages[mi].Parts
		kept := make([]Part, 0, len(parts))
		for pi, p := range parts {
			if p.Kind == "image" && p.Data != "" {
				decodedLen := base64.StdEncoding.DecodedLen(len(p.Data))
				if raw, err := base64.StdEncoding.DecodeString(p.Data); err == nil {
					decodedLen = len(raw)
				}
				if decodedLen > maxMediaBytes {
					rec.OmittedMedia = append(rec.OmittedMedia, OmittedMedia{
						MessageIndex: mi,
						PartIndex:    pi,
						MIME:         p.MIME,
						DecodedBytes: decodedLen,
						Reason:       fmt.Sprintf("inline media exceeds %d byte cap (use --include-media to keep)", maxMediaBytes),
					})
					omitted++
					continue
				}
			}
			kept = append(kept, p)
		}
		rec.Messages[mi].Parts = kept
	}
	// If oversized inline media was stripped from canonical parts, also check
	// whether the raw native payload exceeds the cap and drop it so the cap
	// actually bounds archive size.
	if omitted > 0 && rec.Native != nil {
		var rawBytes int
		for _, f := range rec.Native.Files {
			rawBytes += base64.StdEncoding.DecodedLen(len(f.ContentBase64))
		}
		if rawBytes > maxMediaBytes {
			rec.Native = nil
		}
	}
}
