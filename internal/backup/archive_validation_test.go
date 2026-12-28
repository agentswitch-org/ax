package backup_test

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/agentswitch-org/ax/internal/backup"
	"github.com/agentswitch-org/ax/internal/session"
)

// Construct the wire format independently of WriteArchive. Early v1 records
// may have sparse details; the checksum is over the original JSON bytes.
func v1Fixture(t *testing.T, dir string, change func(*backup.SessionSummary)) []byte {
	t.Helper()
	raw := fmt.Sprintf(`{"schema_version":1,"origin":{"session_id":%q,"harness":"claude","format":"claude","dir":%q},"summary":{},"messages":[{"role":"user","parts":[{"kind":"text","text":"private fixture"}]}]}`+"\n", parentID, dir)
	s := backup.SessionSummary{Entry: "sessions/claude_example.json", SessionID: parentID, Harness: "claude", Format: "claude", Dir: dir, MessageCount: 1, Bytes: int64(len(raw)), SHA256: fmt.Sprintf("%X", sha256.Sum256([]byte(raw)))}
	entry := s.Entry
	change(&s)
	m := backup.Manifest{SchemaVersion: 1, BackupID: "legacy", Kind: "full", SessionCount: 1, Sessions: []backup.SessionSummary{s}}
	manifest, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range map[string][]byte{"manifest.json": manifest, entry: []byte(raw)} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestBackupRecordAgreement(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*backup.SessionSummary)
		want   string
	}{
		{"missing digest", func(s *backup.SessionSummary) { s.SHA256 = "" }, "SHA-256"},
		{"short digest", func(s *backup.SessionSummary) { s.SHA256 = "abcd" }, "SHA-256"},
		{"wrong digest", func(s *backup.SessionSummary) { s.SHA256 = strings.Repeat("0", 64) }, "checksum"},
		{"wrong ID", func(s *backup.SessionSummary) { s.SessionID = childID }, "identity"},
		{"wrong harness", func(s *backup.SessionSummary) { s.Harness = "codex" }, "identity"},
		{"wrong format", func(s *backup.SessionSummary) { s.Format = "omp" }, "identity"},
		{"wrong parent", func(s *backup.SessionSummary) { s.Parent = childID }, "identity"},
		{"wrong child flag", func(s *backup.SessionSummary) { s.Subagent = true }, "identity"},
		{"wrong store", func(s *backup.SessionSummary) { s.Store = "other" }, "identity"},
		{"wrong directory", func(s *backup.SessionSummary) { s.Dir = "/elsewhere" }, "identity"},
		{"wrong size", func(s *backup.SessionSummary) { s.Bytes++ }, "metadata"},
		{"wrong title", func(s *backup.SessionSummary) { s.Title = "wrong" }, "metadata"},
		{"wrong native flag", func(s *backup.SessionSummary) { s.HasNative = true }, "metadata"},
		{"wrong count", func(s *backup.SessionSummary) { s.MessageCount++ }, "metadata"},
		{"valid legacy", func(*backup.SessionSummary) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, cfg := fixtureHost(t, "claude")
			var selected string
			data := v1Fixture(t, home, func(s *backup.SessionSummary) { tc.change(s); selected = s.SessionID })
			vr, _, err := backup.Verify(t.Context(), cfg, "-", "", bytes.NewReader(data))
			ok := tc.want == ""
			if err != nil || vr.OK != ok || !strings.Contains(strings.Join(vr.Errors, " "), tc.want) {
				t.Fatalf("verify: %+v %v", vr, err)
			}
			rec, _, err := backup.ReadSessionRecord(t.Context(), cfg, "-", "", selected, bytes.NewReader(data))
			if ok {
				if err != nil || rec.Origin.SessionID != selected || len(rec.Messages) != 1 {
					t.Fatalf("preview: %+v %v", rec, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || len(rec.Messages) != 0 {
				t.Fatalf("preview returned %+v, %v", rec, err)
			}
			for _, dry := range []bool{true, false} {
				r, err := backup.Restore(t.Context(), cfg, backup.RestoreOptions{ArchiveRef: "-", Stdin: bytes.NewReader(data), All: true, DryRun: dry})
				if err != nil || len(r.Items) != 1 || r.Written != (ok && !dry) || (r.Restored == 1) != ok || !strings.Contains(r.Items[0].Error, tc.want) {
					t.Fatalf("restore dry=%t: %+v %v", dry, r, err)
				}
			}
			if rows := session.IndexSaved(cfg); ok && (len(rows) != 1 || rows[0].ID != selected) || !ok && len(rows) != 0 {
				t.Fatalf("unexpected stored Sessions: %+v", rows)
			}
		})
	}
}

func TestBackupPartialRecordFailure(t *testing.T) {
	home, cfg := fixtureHost(t, "claude")
	bad, good := canonical(parentID, "claude", home), canonical(childID, "claude", home)
	bad.Summary.ID = childID // Recomputed digest still covers a conflicting identity.
	var buf bytes.Buffer
	if _, err := backup.WriteArchive(&buf, backup.Manifest{}, []backup.SessionRecord{bad, good}); err != nil {
		t.Fatal(err)
	}
	vr, _, err := backup.Verify(t.Context(), cfg, "-", "", bytes.NewReader(buf.Bytes()))
	if err != nil || vr.OK || vr.Verified != 1 || len(vr.Errors) != 1 {
		t.Fatalf("verify: %+v %v", vr, err)
	}
	r, _, err := backup.ReadSessionRecord(t.Context(), cfg, "-", "", childID[:8], bytes.NewReader(buf.Bytes()))
	if err != nil || r.Origin.SessionID != childID {
		t.Fatalf("unrelated preview: %+v %v", r, err)
	}
	res, err := backup.Restore(t.Context(), cfg, backup.RestoreOptions{ArchiveRef: "-", Stdin: &buf, All: true})
	rows := session.IndexSaved(cfg)
	if err != nil || res.Restored != 1 || res.Errors != 1 || len(rows) != 1 || rows[0].ID != childID {
		t.Fatalf("partial restore: %+v %v, stored %+v", res, err, rows)
	}
}
