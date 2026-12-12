package follow

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenCodeFollowWithoutPickerReindex(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	target := Target{Format: "opencode", ID: "ses_one", Database: filepath.Join(t.TempDir(), "opencode.db"), Isolated: true}
	db, err := sql.Open("sqlite", target.Database)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`PRAGMA journal_mode=WAL;
		CREATE TABLE session_message (id TEXT, session_id TEXT, type TEXT, seq INT, time_created INT, data TEXT);
		CREATE TABLE session_part (message_id TEXT, session_id TEXT, ordinal INT, type TEXT, data TEXT);
		INSERT INTO session_message VALUES ('u','ses_one','user',4,1000,'{"text":"question"}');`); err != nil {
		t.Fatal(err)
	}
	o := Options{Since: target.Cursor(), Events: map[string]bool{"output": true}}
	if o.Since != 4 {
		t.Fatalf("cursor = %d", o.Since)
	}
	if _, err := db.Exec(`INSERT INTO session_message VALUES ('a','ses_one','assistant',7,2000,'{"finish":"stop"}');
		INSERT INTO session_part VALUES ('a','ses_one',0,'text','{"text":"answer"}')`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for event := range Stream(ctx, target, o) {
		if event.Event != "output" || event.Cursor != 7 || event.Preview != "answer" {
			t.Fatal(event)
		}
		return
	}
	t.Fatal("missing WAL update")
}
