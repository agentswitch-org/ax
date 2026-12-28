package live

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func processArgv(pid int) []string {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil
	}
	return nulArgs(b, -1)
}

func processExePathErr(pid int) (string, error) {
	p, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(p, " (deleted)"), nil
}

func processExePath(pid int) string {
	p, _ := processExePathErr(pid)
	return p
}

func processImage(pid int) (string, []string, error) {
	exe, err := processExePathErr(pid)
	if err != nil {
		return "", nil, err
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return "", nil, err
	}
	return exe, nulArgs(b, -1), nil
}
