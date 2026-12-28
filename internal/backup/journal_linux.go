package backup

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// A read lease conflicts with any open writer, including aliases and writers
// outside our /proc visibility. Closing f releases it. Unsupported filesystems
// cannot prove the absence of writers and must not fall back to a PID scan.
func pinJournal(path string) (*journalPin, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_SETLEASE, unix.F_RDLCK); err != nil {
		f.Close()
		if errors.Is(err, unix.EAGAIN) {
			return nil, errJournalBusy
		}
		return nil, err
	}
	return &journalPin{File: f}, nil
}
