//go:build !darwin && !linux && !windows

package backup

import "errors"

func pinJournal(string) (*journalPin, error) {
	return nil, errors.ErrUnsupported
}
