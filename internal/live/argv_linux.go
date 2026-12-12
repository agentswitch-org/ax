package live

import (
	"os"
	"path/filepath"
	"strconv"
)

func processArgv(pid int) []string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	return nulArgs(b, -1)
}
