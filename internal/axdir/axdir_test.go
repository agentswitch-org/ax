package axdir

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStatePathStateAndWriteJSON(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_STATE_HOME", root)

	wantPath := filepath.Join(root, "ax", "meta", "s1.json")
	if got := StatePath("meta", "s1.json"); got != wantPath {
		t.Fatalf("StatePath = %q, want %q", got, wantPath)
	}
	if _, err := os.Stat(filepath.Join(root, "ax")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("StatePath created root or returned unexpected stat err: %v", err)
	}

	metaDir := State("meta")
	if metaDir != filepath.Join(root, "ax", "meta") {
		t.Fatalf("State = %q, want meta dir", metaDir)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(filepath.Join(root, "ax"))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Fatalf("state root mode = %v, want 0700", got)
		}
	}

	type payload struct {
		Name string `json:"name"`
		Rank int    `json:"rank"`
	}
	target := filepath.Join(metaDir, "s1.json")
	if err := WriteJSON(target, payload{Name: "alpha", Rank: 7}); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	var got payload
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("unmarshal written json: %v", err)
	}
	if got.Name != "alpha" || got.Rank != 7 {
		t.Fatalf("written payload = %#v", got)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o600 {
			t.Fatalf("json file mode = %v, want 0600", got)
		}
	}
	entries, err := os.ReadDir(metaDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".ax-") {
			t.Fatalf("atomic temp file was left behind: %s", e.Name())
		}
	}
}

func TestAtomicWriteCleansUpFailedRename(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "existing-directory")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileAtomic(target, []byte("replacement"), 0600); err == nil {
		t.Fatal("replacing a directory reported success")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(target) {
		t.Fatalf("failed write left temporary data: %v, %v", entries, err)
	}
}

func TestWritersCreatePrivateParentsAndPreserveObstructions(t *testing.T) {
	for name, write := range map[string]func(string, []byte, os.FileMode) error{
		"exclusive": WriteFileExclusive,
		"json": func(path string, _ []byte, _ os.FileMode) error {
			return WriteJSON(path, map[string]string{"value": "fixture"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "parent", "nested", "data")
			data := []byte(`{"value":"fixture"}`)
			if err := write(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("written data = %q, %v", got, err)
			}
			if runtime.GOOS != "windows" {
				for target, want := range map[string]os.FileMode{filepath.Join(root, "parent"): 0700, filepath.Dir(path): 0700, path: 0600} {
					info, err := os.Stat(target)
					if err != nil || info.Mode().Perm() != want {
						t.Fatalf("permissions for %s: %v, %v; want %v", target, info, err, want)
					}
				}
			}
			if err := write(filepath.Join(path, "blocked", "data"), []byte("replacement"), 0600); err == nil {
				t.Fatal("file obstructing parent directory did not produce an error")
			}
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, data) {
				t.Fatalf("obstruction changed: %q, %v", got, err)
			}
		})
	}
}

func TestReadJSONPreservesReadAndDecodeErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "state.json")
	value := struct {
		Name  string
		Count int
	}{Name: "existing"}
	if err := ReadJSON(path, &value); !errors.Is(err, os.ErrNotExist) || value.Name != "existing" {
		t.Fatalf("missing file changed value or hid error: %+v, %v", value, err)
	}
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read created state directory: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{`{"Name":`, `{"Name":"decoded","Count":"invalid"}`} {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		err := ReadJSON(path, &value)
		var syntax *json.SyntaxError
		var field *json.UnmarshalTypeError
		if !errors.As(err, &syntax) && !errors.As(err, &field) {
			t.Fatalf("decode error lost for %q: %v", text, err)
		}
	}
	if err := WriteJSON(path, map[string]any{"Name": "complete", "Count": 4}); err != nil {
		t.Fatal(err)
	}
	if err := ReadJSON(path, &value); err != nil || value.Name != "complete" || value.Count != 4 {
		t.Fatalf("round trip = %+v, %v", value, err)
	}
}

func TestExclusiveWritePreservesExistingTargets(t *testing.T) {
	for _, directory := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "existing")
		if directory {
			if err := os.Mkdir(path, 0700); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := WriteFileExclusive(path, []byte("replacement"), 0600); !errors.Is(err, os.ErrExist) {
			t.Fatalf("collision error = %v", err)
		}
		if !directory {
			data, err := os.ReadFile(path)
			if err != nil || string(data) != "original" {
				t.Fatalf("existing contents changed: %q, %v", data, err)
			}
		}
		files, err := os.ReadDir(dir)
		if err != nil || len(files) != 1 || files[0].Name() != "existing" {
			t.Fatalf("temporary files remain: %v, %v", files, err)
		}
	}
}

func TestExclusiveConcurrentWritesPublishOneCompleteFile(t *testing.T) {
	const writers = 8
	path := filepath.Join(t.TempDir(), "new", "store", "session.jsonl")
	type result struct {
		data []byte
		err  error
	}
	start, done := make(chan struct{}), make(chan result, writers)
	for i := range writers {
		go func() {
			data := bytes.Repeat([]byte{byte('a' + i)}, 1024*1024)
			<-start
			done <- result{data, WriteFileExclusive(path, data, 0600)}
		}()
	}
	close(start)
	var winner []byte
	for range writers {
		r := <-done
		if r.err == nil {
			if winner != nil {
				t.Fatal("multiple writers replaced the destination")
			}
			winner = r.data
		} else if !errors.Is(r.err, os.ErrExist) {
			t.Fatal(r.err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || winner == nil || !bytes.Equal(data, winner) {
		t.Fatalf("destination is not the complete winning write: %v", err)
	}
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 1 {
		t.Fatalf("temporary files remain: %v, %v", files, err)
	}
}
