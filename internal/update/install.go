package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"debug/buildinfo"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/build"
	"golang.org/x/mod/semver"
)

// Info is also the capability probe. "version" is safe on old peers where
// an unknown verb like "update" could otherwise start an agent.
type Info struct {
	Protocol     int    `json:"update_protocol"`
	Version      string `json:"version"`
	Commit       string `json:"commit"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	Distribution string `json:"distribution"`
	ManagedBy    string `json:"managed_by,omitempty"`
	Advice       string `json:"advice,omitempty"`
	Paused       string `json:"paused,omitempty"`
}

func (i Info) supported() bool {
	return i.Protocol == 1 && i.Distribution == "release" && stable(i.Version) && i.Advice == "" &&
		(i.OS == "linux" || i.OS == "darwin" || i.OS == "windows") && (i.Arch == "amd64" || i.Arch == "arm64")
}

func (i Info) homebrew() bool {
	return i.Protocol == 1 && i.Distribution == "release" && (i.ManagedBy == "homebrew" || i.ManagedBy == "homebrew-rc")
}

func Current() Info {
	i := Info{Protocol: 1, Version: build.Display(), Commit: build.Commit, Distribution: build.Distribution, OS: runtime.GOOS, Arch: runtime.GOARCH}
	path, _ := os.Executable()
	home, _ := os.UserHomeDir()
	i.Advice, i.ManagedBy = inspectInstall(i, path, os.Args[0], home)
	if i.supported() {
		var hold string
		if axdir.ReadJSON(holdPathFor(path), &hold) == nil && stable(hold) {
			i.Paused = hold
		}
	}
	return i
}

func advice(i Info, path, invoked, home string) string {
	msg, _ := inspectInstall(i, path, invoked, home)
	return msg
}

func invokedMatches(path, invoked string) bool {
	if path == "" || invoked == "" {
		return false
	}
	actual, err := exec.LookPath(invoked)
	if err != nil {
		return false
	}
	actual, err = filepath.Abs(actual)
	if err != nil {
		return false
	}
	fiActual, err := os.Lstat(actual)
	if err != nil || fiActual.Mode()&os.ModeSymlink != 0 {
		return false
	}
	fiPath, err := os.Lstat(path)
	if err != nil || fiPath.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return os.SameFile(fiActual, fiPath)
}

func inspectInstall(i Info, path, invoked, home string) (string, string) {
	switch {
	case i.Distribution == "go":
		return "Go install: run go install github.com/agentswitch-org/ax/cmd/ax@latest", "go"
	case i.Distribution != "release":
		return "source build: rebuild with make build from the desired revision; ax will not replace it", "source"
	case strings.Contains(path, "/Caskroom/ax-rc/"):
		return "Homebrew: run ax update (or brew upgrade --cask agentswitch-org/ax/ax-rc)", "homebrew-rc"
	case strings.Contains(path, "/Caskroom/") || strings.Contains(path, "/Cellar/"):
		return "Homebrew: run ax update (or brew upgrade --cask agentswitch-org/ax/ax)", "homebrew"
	case strings.Contains(path, "/mise/") || strings.Contains(invoked, "/mise/"):
		return "mise: update with mise or the original installation method", "mise"
	case i.OS != "linux" && i.OS != "darwin" && i.OS != "windows" || i.Arch != "amd64" && i.Arch != "arm64":
		return "no supported standalone archive; build from source", ""
	case !stable(i.Version):
		return "non-stable build: use the original installation method", ""
	}
	if !invokedMatches(path, invoked) || !owned(path, home) {
		return "use the original installer or package manager; self-update requires a user-owned, non-linked standalone release", ""
	}
	return "", managedByPlatform(path)
}

// A transfer comes from the authenticated SSH operator, not a URL supplied by
// the destination. The receiver also checks the exact preflight identity.
type transfer struct {
	From     Info   `json:"from"`
	To       string `json:"to"`
	Digest   string `json:"sha256"`
	Size     int    `json:"size"`
	Rollback bool   `json:"rollback,omitempty"`
}

func extractArchive(osName string, data []byte, dst io.Writer) error {
	if osName == "windows" {
		return extractZip(data, dst)
	}
	return extract(data, dst)
}

func extract(data []byte, dst io.Writer) error {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer gz.Close()
	bounded := &io.LimitedReader{R: gz, N: 2 * maxBinary}
	r := tar.NewReader(bounded)
	found := false
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		// No archive path is ever used as a filesystem path.
		if h.Name != "ax" {
			continue
		}
		if found || h.Typeflag != tar.TypeReg || h.Size < 1 || h.Size > maxBinary {
			return errors.New("invalid ax archive entry")
		}
		if _, err := io.Copy(dst, r); err != nil {
			return err
		}
		found = true
	}
	if _, err := io.Copy(io.Discard, bounded); err != nil || !found || bounded.N == 0 {
		return errors.New("invalid or oversized release archive")
	}
	return nil
}

type backup struct {
	Version    string `json:"version"`
	Digest     string `json:"sha256"`
	ReplacedBy string `json:"replaced_by"`
}

// Only execute a staged file after checking its digest. It must actually run
// here and identify itself as the requested platform, release and protocol.
func smoke(ctx context.Context, path, tag string) error {
	info, err := buildinfo.ReadFile(path)
	if err != nil || info.Path != "github.com/agentswitch-org/ax/cmd/ax" {
		return errors.New("staged file is not an AgentSwitch CLI build")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version", "--json").Output()
	var i Info
	if err != nil || json.Unmarshal(out, &i) != nil || i.Protocol != 1 || i.Version != tag || i.Distribution != "release" || i.OS != runtime.GOOS || i.Arch != runtime.GOARCH {
		return fmt.Errorf("staged ax did not run as %s for %s/%s; keeping the current binary", tag, runtime.GOOS, runtime.GOARCH)
	}
	return nil
}

func apply(ctx context.Context, req transfer, data []byte) (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	return applyPlatform(ctx, path, Current, smoke, req, data)
}

type replacePlatformOptions struct {
	stagePattern string
	chmodStage   bool
	swap         func(stageName, path string) error
}

func sameExecutableFile(path string, orig os.FileInfo) bool {
	fi, err := os.Lstat(path)
	return err == nil && os.SameFile(orig, fi) && fi.Size() == orig.Size() && fi.ModTime().Equal(orig.ModTime())
}

func uniqueSiblingPath(path, tag string) (string, error) {
	for range 8 {
		var rnd [8]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", err
		}
		cand := fmt.Sprintf("%s.%s-%d-%x", path, tag, os.Getpid(), rnd)
		if _, err := os.Lstat(cand); errors.Is(err, os.ErrNotExist) {
			return cand, nil
		}
	}
	return "", errors.New("could not allocate unique displacement path")
}

func swapExecutableRenameAside(stageName, path string) error {
	// Windows cannot overwrite a running executable directly, but allows
	// renaming it aside within the same directory before placing the new one.
	// Use a unique sibling path so an unrelated user file such as path+".old"
	// is never removed or overwritten.
	displaced, err := uniqueSiblingPath(path, "ax-displaced")
	if err != nil {
		return err
	}
	if err := os.Rename(path, displaced); err != nil {
		return err
	}
	if err := os.Rename(stageName, path); err != nil {
		if restoreErr := os.Rename(displaced, path); restoreErr != nil {
			return fmt.Errorf("replace executable: %w (rollback failed: %v)", err, restoreErr)
		}
		return err
	}
	_ = os.Remove(displaced)
	return nil
}

func replace(ctx context.Context, path string, current func() Info, verify func(context.Context, string, string) error, req transfer, data []byte) (string, error) {
	return replaceWith(ctx, path, current, verify, req, data, defaultReplaceOptions())
}

func replaceWith(ctx context.Context, path string, current func() Info, verify func(context.Context, string, string) error, req transfer, data []byte, opts replacePlatformOptions) (string, error) {
	if !req.From.supported() || req.From != current() {
		return "", errors.New("installation changed or is not self-managed; check the version again")
	}
	lock, err := os.OpenFile(path+".update-lock", os.O_CREATE|os.O_RDWR, 0o600)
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
	prev := path + ".previous"
	pattern := opts.stagePattern
	if pattern == "" {
		pattern = ".ax-stage-*"
	}
	stage, err := os.CreateTemp(filepath.Dir(path), pattern)
	if err != nil {
		return "", err
	}
	stageName := stage.Name()
	defer os.Remove(stageName)
	defer stage.Close()
	if req.Rollback {
		var b backup
		fi, err := os.Lstat(prev)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() > maxBinary || axdir.ReadJSON(prev+".json", &b) != nil || !stable(b.Version) || b.ReplacedBy != req.From.Version {
			return "", errors.New("no matching previous installation")
		}
		prevData, err := os.ReadFile(prev)
		if err != nil || hash(prevData) != b.Digest {
			return "", errors.New("previous binary checksum mismatch")
		}
		req.To = b.Version
		if _, err := stage.Write(prevData); err != nil {
			return "", err
		}
	} else {
		if !stable(req.To) || semver.Compare(req.To, req.From.Version) <= 0 || req.Size <= 0 || req.Size > maxArchive {
			return "", errors.New("not a newer stable release or invalid archive size")
		}
		if len(data) != req.Size || hash(data) != req.Digest {
			return "", errors.New("incomplete archive or transfer checksum mismatch")
		}
		if err := extractArchive(req.From.OS, data, stage); err != nil {
			return "", err
		}
	}
	var chmodErr error
	if opts.chmodStage {
		chmodErr = stage.Chmod(orig.Mode().Perm())
	}
	if err := errors.Join(chmodErr, stage.Sync(), stage.Close()); err != nil {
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
	if !req.Rollback {
		old, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if err := axdir.WriteFileAtomic(prev, old, 0o600); err != nil {
			return "", err
		}
		if err := axdir.WriteJSON(prev+".json", backup{req.From.Version, hash(old), req.To}); err != nil {
			return "", err
		}
	} else if err := axdir.WriteJSON(holdPathFor(path), req.From.Version); err != nil {
		return "", err
	}
	if !sameExecutableFile(path, orig) {
		return "", errors.New("executable changed during update")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	swap := opts.swap
	if swap == nil {
		swap = os.Rename
	}
	if err := swap(stageName, path); err != nil {
		return "", err
	}
	return req.To, nil
}
