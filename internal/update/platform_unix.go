//go:build unix

package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func owned(path, home string) bool {
	uid := os.Geteuid()
	if uid == 0 || uid != os.Getuid() {
		return false
	}
	for p := path; ; p = filepath.Dir(p) {
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid|0022) != 0 {
			return false
		}
		stat, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(stat.Uid) != uid {
			return false
		}
		if p == path && (!fi.Mode().IsRegular() || stat.Nlink != 1 || fi.Mode().Perm()&0100 == 0) {
			return false
		}
		if p == home {
			return true
		}
		if p == filepath.Dir(p) {
			return false
		}
	}
}

func detach(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
