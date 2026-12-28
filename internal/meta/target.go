package meta

import (
	"os"
	"path/filepath"

	"github.com/agentswitch-org/ax/internal/axdir"
)

// PreferredTarget is local display metadata, not portable Session metadata.
// An initial observation must never overwrite a concurrent move.
func PreferredTarget(id, initial string) (string, error) {
	path := axdir.StatePath("preferred-targets", openedName(id))
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		if initial == "" {
			return "", nil
		}
		if err = axdir.WriteFileExclusive(path, []byte(initial), 0600); err == nil {
			return initial, nil
		} else if os.IsExist(err) {
			data, err = os.ReadFile(path)
		}
	}
	return string(data), err
}

// SetPreferredTarget replaces the preference after a verified placement.
func SetPreferredTarget(id, key string) error {
	return axdir.WriteFileAtomic(filepath.Join(axdir.State("preferred-targets"), openedName(id)), []byte(key), 0600)
}
