//go:build unix

package update

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

var (
	privateGroupOnce sync.Once
	privateGroupGID  uint32
	privateGroupOK   bool
)

func isPrivateGroup(gid uint32) bool {
	if int(gid) != os.Getegid() {
		return false
	}
	privateGroupOnce.Do(func() {
		privateGroupGID = uint32(os.Getegid())
		u, err := user.Current()
		if err != nil || u.Username == "" {
			return
		}
		g, err := user.LookupGroupId(strconv.FormatUint(uint64(privateGroupGID), 10))
		if err != nil || g.Name == "" || g.Name != u.Username {
			return
		}
		raw, err := os.ReadFile("/etc/group")
		if err != nil {
			// Cannot inspect group membership; fail closed.
			return
		}
		privateGroupOK = groupEntryIsSoleUser(string(raw), g.Name, u.Username)
	})
	return privateGroupOK && gid == privateGroupGID
}

// groupEntryIsSoleUser reports whether groupName in /etc/group has no other
// listed members besides username (standard Linux User Private Group).
func groupEntryIsSoleUser(etcGroup, groupName, username string) bool {
	if groupName == "" || groupName != username {
		return false
	}
	found := false
	for line := range strings.SplitSeq(etcGroup, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) < 4 || parts[0] != groupName {
			continue
		}
		found = true
		members := strings.TrimSpace(parts[3])
		if members == "" {
			continue
		}
		for m := range strings.SplitSeq(members, ",") {
			m = strings.TrimSpace(m)
			if m != "" && m != username {
				return false
			}
		}
	}
	return found
}

func modeUnsafeWrite(mode os.FileMode, gid uint32) bool {
	if mode&0o002 != 0 {
		return true
	}
	if mode&0o020 != 0 && !isPrivateGroup(gid) {
		return true
	}
	return false
}

// owned verifies that path is a directly invoked, user-owned standalone binary
// in a user-owned, non-world-writable directory with safe ancestors up to root.
// Allows custom AX_INSTALL_DIR paths, symlinked $HOME parents (e.g. /home ->
// /var/home), and standard Linux User Private Group 0775 directories while
// refusing root, setuid/setgid, symlinks, hardlinks, and shared writable dirs.
func owned(path, _ string) bool {
	uid := os.Geteuid()
	if uid == 0 || uid != os.Getuid() || !filepath.IsAbs(path) {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid) != 0 {
		return false
	}
	stat, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != uid || stat.Nlink != 1 || fi.Mode().Perm()&0o100 == 0 || modeUnsafeWrite(fi.Mode(), stat.Gid) {
		return false
	}
	dir := filepath.Dir(path)
	dfi, err := os.Lstat(dir)
	if err != nil || !dfi.IsDir() || dfi.Mode()&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid) != 0 {
		return false
	}
	dstat, ok := dfi.Sys().(*syscall.Stat_t)
	if !ok || int(dstat.Uid) != uid || modeUnsafeWrite(dfi.Mode(), dstat.Gid) {
		return false
	}
	evalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false
	}
	for p := filepath.Dir(evalDir); ; p = filepath.Dir(p) {
		afi, err := os.Lstat(p)
		if err != nil || !afi.IsDir() || afi.Mode()&(os.ModeSymlink|os.ModeSetuid|os.ModeSetgid) != 0 {
			return false
		}
		astat, ok := afi.Sys().(*syscall.Stat_t)
		if !ok {
			return false
		}
		switch {
		case int(astat.Uid) == uid:
			if modeUnsafeWrite(afi.Mode(), astat.Gid) {
				return false
			}
		case astat.Uid == 0:
			// Root-owned sticky dirs (like /tmp) protect user-owned subdirs
			// from rename/unlink by other users.
			if afi.Mode()&0o022 != 0 && afi.Mode()&os.ModeSticky == 0 {
				return false
			}
		default:
			return false
		}
		if p == filepath.Dir(p) {
			return true
		}
	}
}

func managedByPlatform(string) string { return "" }

func holdPathFor(exePath string) string { return exePath + ".update-hold" }

func defaultReplaceOptions() replacePlatformOptions {
	return replacePlatformOptions{
		stagePattern: ".ax-stage-*",
		chmodStage:   true,
		swap:         os.Rename,
	}
}

func applyPlatform(ctx context.Context, path string, current func() Info, verify func(context.Context, string, string) error, req transfer, data []byte) (string, error) {
	return replace(ctx, path, current, verify, req, data)
}

func detach(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
