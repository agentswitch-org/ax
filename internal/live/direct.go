package live

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/agentswitch-org/ax/internal/axdir"
)

const directPrefix = "direct:"

func validID(id string) error {
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, "/\\\x00") {
		return fmt.Errorf("invalid session ID %q", id)
	}
	return nil
}

func StartDirect(id string, pid int, command string) error {
	if err := validID(id); err != nil {
		return err
	}
	token := processStartToken(pid)
	if token == "" {
		return fmt.Errorf("cannot verify the launch process identity")
	}
	rec := strings.Join([]string{"0", strconv.Itoa(pid), directPrefix + token, command}, "\t")
	return axdir.WriteFileAtomic(filepath.Join(dir(), id), []byte(rec), 0600)
}

func CheckIdle(id string) error {
	if e, ok := Snapshot()[id]; ok && Running(e) {
		return fmt.Errorf("session %s is already running as process %d; open its terminal instead of starting another process", id, e.PID)
	}
	return nil
}
