package backup

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOMPJournalExchange(t *testing.T) {
	for _, mode := range []string{"late writer", "changed and closed", "replaced inode", "idle"} {
		t.Run(mode, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
			r, err := os.OpenRoot(home)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			f := fileChange{src: "new", dest: "active.jsonl", replace: true}
			if err := r.WriteFile(f.dest, []byte("old"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := r.WriteFile(f.src, []byte("new"), 0600); err != nil {
				t.Fatal(err)
			}
			res := ImportResult{RestoredID: "test", Path: filepath.Join(home, f.dest)}
			pin, err := pinJournal(res.Path)
			if err != nil {
				t.Fatal(err)
			}
			defer pin.Close()
			planned, err := pin.Stat()
			if err != nil {
				t.Fatal(err)
			}
			want := "old"
			switch mode {
			case "late writer":
				// Open after the final preflight and don't append a byte until
				// AX has exchanged the files and decided whether to roll back.
				cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", `exec 3>>"$1"; printf +; read -r line && printf %s "$line" >&3`, "writer", res.Path)
				stdin, err := cmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				stdout, err := cmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				defer stdin.Close()
				var ready [1]byte
				if _, err := io.ReadFull(stdout, ready[:]); err != nil || ready[0] != '+' {
					t.Fatalf("writer handshake: %v", err)
				}
				err = pin.publish(r, f, pin.File, planned, SessionRecord{}, &res)
				if _, e := io.WriteString(stdin, "+late\n"); e != nil {
					t.Fatal(e)
				}
				if e := cmd.Wait(); e != nil {
					t.Fatal(e)
				}
				if !errors.Is(err, errJournalBusy) || !strings.Contains(err.Error(), "fork") {
					t.Fatalf("expected late writer rollback, got %v", err)
				}
				want = "old+late"
			case "changed and closed":
				want = "old+changed"
				if err := r.WriteFile(f.dest, []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
			case "replaced inode":
				want = "another journal"
				if err := r.WriteFile("other", []byte(want), 0600); err != nil {
					t.Fatal(err)
				}
				if err := r.Rename("other", f.dest); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "late writer" {
				err = pin.publish(r, f, pin.File, planned, SessionRecord{}, &res)
				if mode == "idle" {
					if err != nil {
						t.Fatal(err)
					}
					want = "new"
				} else if err == nil {
					t.Fatal("overwrote changed journal")
				}
			}
			if got, err := r.ReadFile(f.dest); err != nil || string(got) != want {
				t.Fatalf("visible journal %q, want %q: %v", got, want, err)
			}
			if mode == "idle" || mode == "late writer" {
				recovered, err := os.ReadFile(res.RecoveryPath)
				if err != nil || mode == "idle" && string(recovered) != "old" || mode == "late writer" && string(recovered) != "new" {
					t.Fatalf("wrong recovery file %q: %v", recovered, err)
				}
			} else if res.RecoveryPath != "" {
				t.Fatal("exchanged a journal already known to have changed")
			}
		})
	}
}

func TestJournalReadersRequireCompleteWitness(t *testing.T) {
	const reader = "p12\x00\nf4\x00ar\x00\n"
	for name, data := range map[string]string{
		"empty":           "",
		"wrong process":   "p13\x00\nf4\x00ar\x00\n",
		"wrong fd":        "p12\x00\nf5\x00ar\x00\n",
		"truncated":       reader + "f5\x00ar",
		"missing access":  reader + "f5\x00\n",
		"unknown access":  reader + "f5\x00a \x00\n",
		"orphan process":  reader + "p13\x00\n",
		"partial warning": reader + "lsof: permission denied\n",
	} {
		if err := checkJournalReaders(data, 12, 4); err == nil || errors.Is(err, errJournalBusy) {
			t.Errorf("%s: unresolved evidence returned %v", name, err)
		}
	}
	for _, mode := range []string{"w", "u"} {
		if err := checkJournalReaders(reader+"p13\x00\nf5\x00a"+mode+"\x00\n", 12, 4); !errors.Is(err, errJournalBusy) {
			t.Errorf("writer access %s: %v", mode, err)
		}
	}
}
