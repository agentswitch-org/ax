package meta

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func TestMetaRejectsUnsafeIDAndBadJSON(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)
	loadAll.Lock()
	loadAll.out, loadAll.dir, loadAll.mtime, loadAll.scanned = nil, "", 0, 0
	loadAll.Unlock()

	if err := Save("host/id", Meta{Name: "nope", Archived: true}); err == nil {
		t.Fatal("Save accepted a slash id")
	}
	if err := Update(`..\secret`, func(m *Meta) { m.Name = "nope" }); err == nil {
		t.Fatal("Update accepted an unsafe id")
	}
	if Load("host/id").Name != "" {
		t.Fatal("Load read through a slash id")
	}
	dir := axdir.State("meta")
	for _, tc := range []struct{ name, body string }{
		{"good.json", `{"name":"kept","archived":true,"labels":["project=ax"]}`},
		{"empty.json", `{}`},
		{"null.json", `null`},
		{"broken.json", `{"name":`},
		{"array.json", `[]`},
	} {
		if err := os.WriteFile(filepath.Join(dir, tc.name), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := LoadAll()
	if got["good"].Name != "kept" || !got["good"].Archived || len(got["good"].Labels) != 1 {
		t.Fatalf("valid metadata missing: %+v", got["good"])
	}
	if _, ok := got["empty"]; !ok {
		t.Fatal("empty object is real metadata")
	}
	if len(got["empty"].Labels) != 0 || got["empty"].Archived {
		t.Fatalf("empty object changed: %+v", got["empty"])
	}
	for _, id := range []string{"null", "broken", "array"} {
		if _, ok := got[id]; ok {
			t.Fatalf("bad file %s masqueraded as metadata", id)
		}
	}
	if err := os.WriteFile(readPath("good"), []byte(`{"name":"broken","archived":"bad"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if m := LoadAll()["good"]; !m.Archived || m.Name != "kept" || len(m.Labels) != 1 {
		t.Fatalf("lost cached metadata: %+v", m)
	}
	if err := Update("good", func(*Meta) { t.Fatal("edited invalid metadata") }); err == nil {
		t.Fatal("expected metadata error")
	}
	if _, err := os.Stat(filepath.Join(root, "ax", "meta", "host")); !os.IsNotExist(err) {
		t.Fatal("meta path escaped the meta directory")
	}
}
