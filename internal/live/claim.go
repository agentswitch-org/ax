package live

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/agentswitch-org/ax/internal/axdir"
)

func Claim(id string) (func(), error) {
	if err := axdir.ValidateSessionID(id); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(axdir.State("claims"), id), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := axdir.Lock(f, false); err != nil {
		f.Close()
		return nil, fmt.Errorf("session %s is already in use: %w", id, err)
	}
	return func() { f.Close() }, nil
}
