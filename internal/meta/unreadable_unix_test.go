//go:build !windows

package meta

import (
	"os"
	"testing"
)

func withUnreadableFile(t *testing.T, path string, check func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		// Root can read mode 000. Put a directory at the record path instead.
		if err := os.Rename(path, path+".saved"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".saved", path); err != nil {
				t.Fatal(err)
			}
		}()
		check()
		return
	}
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(path, 0600); err != nil {
			t.Fatal(err)
		}
	}()
	check()
}
