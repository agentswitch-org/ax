package backup

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func pinJournal(path string) (*journalPin, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	// Permit readers and replacement, but no existing or new write handles.
	h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, errJournalBusy
	}
	if err != nil {
		return nil, err
	}
	return &journalPin{File: os.NewFile(uintptr(h), path)}, nil
}
