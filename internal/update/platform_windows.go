package update

import (
	"errors"
	"os/exec"
)

// Windows installs are versioned side-by-side. Never overwrite an in-use exe.
func owned(_, _ string) bool   { return false }
func detach(_ *exec.Cmd) error { return errors.New("automatic updates require a Unix controller") }
