package backup

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestSQLiteSnapshotIncludesWALAndConsistentOpenCodeRows(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`PRAGMA journal_mode=WAL;PRAGMA wal_autocheckpoint=0;
 CREATE TABLE session_v2(id TEXT PRIMARY KEY);INSERT INTO session_v2 VALUES ('s1');
 CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,data TEXT);
 CREATE TABLE session_part(message_id TEXT,session_id TEXT,ordinal INTEGER,type TEXT,data TEXT);
 INSERT INTO session_message VALUES ('m1','s1','user',0,1,'{"role":"user"}');
 INSERT INTO session_part VALUES ('m1','s1',0,'text','{"text":"before"}');`)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	src := session.Session{Details: session.Details{ID: "s1"}, Isolated: true, Database: path}
	conv, err := convert.ReadOpenCodeSnapshot(tx, src)
	if err != nil || len(conv.Messages) != 1 || conv.Messages[0].Parts[0].Text != "before" {
		t.Fatalf("read snapshot: %v %v", conv.Messages, err)
	}
	exec(`UPDATE session_part SET data='{"text":"after"}'`)
	native, err := captureOpenCodeRows(tx, src)
	if err != nil {
		t.Fatal(err)
	}
	if part := native.SQLite.Tables[2].Rows[0][4]; part != `{"text":"before"}` {
		t.Fatalf("mixed revisions: %v", part)
	}
	if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
		t.Fatal("fixture missing WAL")
	}
	raw, err := snapshotSQLiteFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "snapshot.db")
	if err := os.WriteFile(dest, raw, 0600); err != nil {
		t.Fatal(err)
	}
	snapshot, err := openSQLite(dest, "ro")
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	var data string
	if err := snapshot.QueryRow("SELECT data FROM session_part").Scan(&data); err != nil || data != `{"text":"after"}` {
		t.Fatalf("missing WAL commit: %q %v", data, err)
	}
	bad := filepath.Join(dir, "bad.db")
	if err := os.WriteFile(bad, []byte("broken database"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshotSQLiteFile(bad); err == nil {
		t.Fatal("accepted failed SQLite snapshot")
	}
}
