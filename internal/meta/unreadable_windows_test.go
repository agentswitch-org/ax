package meta

import (
	"testing"

	"golang.org/x/sys/windows"
)

func withUnreadableFile(t *testing.T, path string, check func()) {
	t.Helper()
	// Chmod on Windows only toggles the read-only attribute. Deny read sharing
	// on the original file so its contents and timestamps stay unchanged.
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	check()
}
