//go:build windows

package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"github.com/agentswitch-org/ax/internal/axdir"
	"golang.org/x/mod/semver"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func forbiddenWindowsRoots() []string {
	var roots []string
	for _, key := range []string{"SystemRoot", "WINDIR", "ProgramFiles", "ProgramFiles(x86)", "ProgramW6432", "ProgramData"} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			roots = append(roots, v)
		}
	}
	return roots
}

func owned(path, _ string) bool {
	if !filepath.IsAbs(path) || !strings.HasSuffix(strings.ToLower(path), ".exe") {
		return false
	}
	if windowsForbiddenDir(path, forbiddenWindowsRoots()) {
		return false
	}
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	dir := filepath.Dir(path)
	dfi, err := os.Lstat(dir)
	if err != nil || !dfi.IsDir() || dfi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return true
}

func managedByPlatform(path string) string {
	if _, ok := windowsVersionsRoot(path, os.Getenv("LOCALAPPDATA")); ok {
		return "windows-side-by-side"
	}
	return ""
}

func holdPathFor(exePath string) string {
	return windowsHoldPath(exePath, os.Getenv("LOCALAPPDATA"))
}

func detach(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS | windows.CREATE_NO_WINDOW,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

type windowsSideBackup struct {
	Version    string `json:"version"`
	Path       string `json:"path"`
	Digest     string `json:"sha256"`
	ReplacedBy string `json:"replaced_by"`
}

func defaultReplaceOptions() replacePlatformOptions {
	return replacePlatformOptions{
		stagePattern: ".ax-stage-*.exe",
		chmodStage:   false,
		swap:         swapExecutableRenameAside,
	}
}

func applyPlatform(ctx context.Context, path string, current func() Info, verify func(context.Context, string, string) error, req transfer, data []byte) (string, error) {
	if versionsRoot, ok := windowsVersionsRoot(path, os.Getenv("LOCALAPPDATA")); ok {
		return replaceWindowsSideBySide(ctx, path, versionsRoot, current, verify, req, data)
	}
	return replace(ctx, path, current, verify, req, data)
}

func replaceWindowsSideBySide(ctx context.Context, path, versionsRoot string, current func() Info, verify func(context.Context, string, string) error, req transfer, data []byte) (string, error) {
	if !req.From.supported() || req.From != current() {
		return "", errors.New("installation changed or is not self-managed; check the version again")
	}
	axRoot := filepath.Dir(versionsRoot)
	if err := os.MkdirAll(axRoot, 0o700); err != nil {
		return "", err
	}
	lock, err := os.OpenFile(filepath.Join(axRoot, "update.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if err := axdir.Lock(lock, false); err != nil {
		return "", fmt.Errorf("cannot lock installation: %w", err)
	}
	orig, err := os.Lstat(path)
	if err != nil || !orig.Mode().IsRegular() || orig.Size() > maxBinary || req.From != current() {
		return "", errors.New("installation changed before update")
	}
	backupMetaPath := filepath.Join(axRoot, "update-previous.json")
	if req.Rollback {
		var b windowsSideBackup
		if axdir.ReadJSON(backupMetaPath, &b) != nil || !stable(b.Version) || b.ReplacedBy != req.From.Version {
			return "", errors.New("no matching previous installation")
		}
		if _, ok := windowsVersionsRoot(b.Path, os.Getenv("LOCALAPPDATA")); !ok {
			return "", errors.New("invalid previous installation path")
		}
		prevBytes, err := os.ReadFile(b.Path)
		if err != nil || hash(prevBytes) != b.Digest {
			return "", errors.New("previous binary checksum mismatch")
		}
		if err := verify(ctx, b.Path, b.Version); err != nil {
			return "", err
		}
		if err := axdir.WriteJSON(holdPathFor(path), req.From.Version); err != nil {
			return "", err
		}
		if !sameExecutableFile(path, orig) {
			return "", errors.New("executable changed during update")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if err := setWindowsUserPath(filepath.Dir(b.Path), versionsRoot); err != nil {
			return "", err
		}
		return b.Version, nil
	}
	if !stable(req.To) || semver.Compare(req.To, req.From.Version) <= 0 || req.Size <= 0 || req.Size > maxArchive {
		return "", errors.New("not a newer stable release or invalid archive size")
	}
	if len(data) != req.Size || hash(data) != req.Digest {
		return "", errors.New("incomplete archive or transfer checksum mismatch")
	}
	verDir := filepath.Join(versionsRoot, strings.TrimPrefix(req.To, "v"))
	if err := os.MkdirAll(verDir, 0o700); err != nil {
		return "", err
	}
	stage, err := os.CreateTemp(verDir, ".ax-stage-*.exe")
	if err != nil {
		return "", err
	}
	stageName := stage.Name()
	defer os.Remove(stageName)
	defer stage.Close()
	if err := extractZip(data, stage); err != nil {
		return "", err
	}
	if err := errors.Join(stage.Sync(), stage.Close()); err != nil {
		return "", err
	}
	if err := verify(ctx, stageName, req.To); err != nil {
		return "", err
	}
	if err := verify(ctx, path, req.From.Version); err != nil {
		return "", fmt.Errorf("cannot confirm current installation: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	oldBytes, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	targetExe := filepath.Join(verDir, "ax.exe")
	_ = os.Remove(targetExe)
	if err := os.Rename(stageName, targetExe); err != nil {
		return "", err
	}
	if err := axdir.WriteJSON(backupMetaPath, windowsSideBackup{
		Version:    req.From.Version,
		Path:       path,
		Digest:     hash(oldBytes),
		ReplacedBy: req.To,
	}); err != nil {
		return "", err
	}
	if !sameExecutableFile(path, orig) {
		return "", errors.New("executable changed during update")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := setWindowsUserPath(verDir, versionsRoot); err != nil {
		return "", err
	}
	return req.To, nil
}

func setWindowsUserPath(targetDir, versionsRoot string) error {
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return fmt.Errorf("open HKCU\\Environment: %w", err)
	}
	defer key.Close()
	existing, valType, err := key.GetStringValue("Path")
	if err != nil && !errors.Is(err, registry.ErrNotExist) {
		return fmt.Errorf("read user PATH: %w", err)
	}
	updated := rewriteWindowsPath(existing, targetDir, versionsRoot)
	if valType == registry.SZ && !strings.Contains(updated, "%") {
		err = key.SetStringValue("Path", updated)
	} else {
		err = key.SetExpandStringValue("Path", updated)
	}
	if err != nil {
		return fmt.Errorf("update user PATH: %w", err)
	}
	broadcastWindowsEnvChange()
	return nil
}

func broadcastWindowsEnvChange() {
	user32 := windows.NewLazySystemDLL("user32.dll")
	proc := user32.NewProc("SendMessageTimeoutW")
	envPtr, err := windows.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	const (
		hwndBroadcast   = 0xffff
		wmSettingChange = 0x001a
		smtoAbortIfHung = 0x0002
	)
	var result uintptr
	_, _, _ = proc.Call(
		hwndBroadcast,
		wmSettingChange,
		0,
		uintptr(unsafe.Pointer(envPtr)),
		smtoAbortIfHung,
		2000,
		uintptr(unsafe.Pointer(&result)),
	)
}
