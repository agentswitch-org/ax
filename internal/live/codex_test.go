package live

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

func TestCodexFileOwnerRequiresBothHandles(t *testing.T) {
	root := t.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	h := config.Harness{Format: "codex", Stores: []config.Store{{Glob: filepath.Join(root, "sessions", "*", "*", "*", "rollout-*.jsonl")}}}
	r := filepath.Join(root, "sessions", "2026", "12", "12", "rollout-date-"+id+".jsonl")
	l := filepath.Join(root, "thread-writer-locks", id+".lock")
	for _, tc := range []struct {
		paths []string
		want  string
	}{{[]string{l, r}, id}, {[]string{r}, ""}, {[]string{l}, ""}, {[]string{r, filepath.Join(root, "elsewhere", "thread-writer-locks", id+".lock")}, ""}, {[]string{l, r, filepath.Join(root, "thread-writer-locks", "other.lock")}, ""}} {
		if got := codexFileOwner(h, tc.paths); got != tc.want {
			t.Fatalf("%v: %q", tc, got)
		}
	}

	alias := config.Harness{Name: "cx", Format: "codex", Launch: "cx", Stores: h.Stores}
	batch := map[int]ProcOpenFiles{4242: {Comm: "cx", Files: []string{l, r}}}
	if got := CodexOwnedSessionFromBatch(alias, 4242, batch); got != id {
		t.Fatalf("expected Codex alias cx comm to pass FD verification, got %q", got)
	}
	if got := CodexOwnedSessionFromBatch(alias, 4242, map[int]ProcOpenFiles{4242: {Comm: "vim", Files: []string{l, r}}}); got != "" {
		t.Fatalf("expected unrelated comm vim to be rejected, got %q", got)
	}
	if got := codexOwnedSessionFromMap(alias, 4242, nil); got != "" {
		t.Fatalf("expected nil batch map to return empty without recursing, got %q", got)
	}
	if got := CodexOwnedSessionFromBatch(alias, 99999999, nil); got != "" {
		t.Fatalf("expected nil batch for nonexistent PID to return empty without recursing, got %q", got)
	}
}

func TestCodexCommMatchesEnvGenvExclusionsAndTruncation(t *testing.T) {
	// Leading assignments + genv wrapper should unwrap to the real binary name.
	h := config.Harness{
		Name:       "cx",
		Format:     "codex",
		LaunchArgv: []string{"FOO=1", "genv", "BAR=2", "/opt/bin/codex-custom-wrapper", "--search"},
		Resume:     "env FOO=1 /opt/bin/codex-custom-wrapper resume {id}",
	}
	if !codexCommMatches(h, "codex-custom-wrapper") {
		t.Fatal("expected exact unwrapped binary name to match")
	}
	// Linux comm truncates process names to 15 bytes.
	if !codexCommMatches(h, "codex-custom-wr") {
		t.Fatal("expected Linux 15-byte truncated comm to match")
	}
	// Darwin pbi_name truncates process names to 31 bytes (2*MAXCOMLEN - 1);
	// other OSes must not broaden comm matching to 31-byte prefixes.
	hLong := config.Harness{
		Name:   "codex-very-long-custom-wrapper-binary",
		Format: "codex",
		Launch: "/opt/bin/codex-very-long-custom-wrapper-binary",
	}
	if got := codexCommMatches(hLong, "codex-very-long-custom-wrapper-"); got != (runtime.GOOS == "darwin") {
		t.Fatalf("31-byte comm match on %s = %v, want %v", runtime.GOOS, got, runtime.GOOS == "darwin")
	}
	if codexCommMatches(hLong, "codex-very") {
		t.Fatal("expected arbitrary short prefix not to match")
	}
	// Excluded generic runtime/wrapper names must never match Codex comm.
	for _, excluded := range []string{"env", "genv", "node", "python3", "bash", "zsh", "sh"} {
		hBad := config.Harness{Name: excluded, Format: "codex", Launch: excluded + " /opt/script.js"}
		if codexCommMatches(hBad, excluded) {
			t.Fatalf("expected excluded runtime/wrapper %q not to match codexCommMatches", excluded)
		}
	}
	// Unsupported env -0 in launch must fail closed rather than matching "env" or "-0".
	hNull := config.Harness{Name: "custom", Format: "codex", LaunchArgv: []string{"env", "-0", "custombin"}}
	if codexCommMatches(hNull, "custombin") || codexCommMatches(hNull, "-0") {
		t.Fatal("expected env -0 in LaunchArgv not to match")
	}
}

func TestCodexSymlinkStoreAndBusyState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink fixture requires Unix symlink permissions")
	}
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-codex")
	linkRoot := filepath.Join(base, "link-codex")
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	const otherID = "01a26931-327c-79f2-8e36-31915f0a477e"

	rolloutDir := filepath.Join(realRoot, "sessions", "2026", "12", "25")
	lockDir := filepath.Join(realRoot, "thread-writer-locks")
	if err := os.MkdirAll(rolloutDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(lockDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Fatal(err)
	}

	realRollout := filepath.Join(rolloutDir, "rollout-2026-12-25-"+id+".jsonl")
	realLock := filepath.Join(lockDir, id+".lock")
	if err := os.WriteFile(realRollout, []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lockFile, err := os.Create(realLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()

	// Resolve realRoot through any OS symlinks (e.g. /var -> /private/var on Darwin)
	// to simulate kernel vnode paths returned by proc_info.
	kernelRoot, err := filepath.EvalSymlinks(realRoot)
	if err != nil {
		t.Fatal(err)
	}
	kernelRollout := filepath.Join(kernelRoot, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+id+".jsonl")
	kernelLock := filepath.Join(kernelRoot, "thread-writer-locks", id+".lock")

	h := config.Harness{
		Name:   "codex",
		Format: "codex",
		Stores: []config.Store{{Glob: filepath.Join(linkRoot, "sessions", "*", "*", "*", "rollout-*.jsonl")}},
	}
	if got := codexFileOwner(h, []string{kernelLock, kernelRollout}); got != id {
		t.Fatalf("symlinked store owner = %q, want %q", got, id)
	}
	// Duplicate FD to the same lock via symlink and resolved path is not a conflict.
	linkLock := filepath.Join(linkRoot, "thread-writer-locks", id+".lock")
	if got := codexFileOwner(h, []string{kernelLock, linkLock, kernelRollout}); got != id {
		t.Fatalf("duplicate same lock = %q, want %q", got, id)
	}
	// A symlinked alias lock with a different basename must never match.
	aliasLock := filepath.Join(lockDir, otherID+".lock")
	if err := os.Symlink(realLock, aliasLock); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{aliasLock, kernelRollout}); got != "" {
		t.Fatalf("alias lock accepted as %q", got)
	}
	// Symlink and hardlink aliases with the same basename in an unrelated store must never match.
	otherLockDir := filepath.Join(base, "other-store", "thread-writer-locks")
	if err := os.MkdirAll(otherLockDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherSymLock := filepath.Join(otherLockDir, id+".lock")
	if err := os.Symlink(realLock, otherSymLock); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{otherSymLock, kernelRollout}); got != "" {
		t.Fatalf("cross-store symlink alias lock accepted as %q", got)
	}
	if err := os.Remove(otherSymLock); err != nil {
		t.Fatal(err)
	}
	otherHardLock := filepath.Join(otherLockDir, id+".lock")
	if err := os.Link(realLock, otherHardLock); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{otherHardLock, kernelRollout}); got != "" {
		t.Fatalf("cross-store hardlink alias lock accepted as %q", got)
	}
	// Cross-store symlink and hardlink aliases of the rollout file must never match.
	otherRolloutDir := filepath.Join(base, "other-store", "sessions", "2026", "12", "25")
	if err := os.MkdirAll(otherRolloutDir, 0700); err != nil {
		t.Fatal(err)
	}
	otherSymRollout := filepath.Join(otherRolloutDir, "rollout-2026-12-25-"+id+".jsonl")
	if err := os.Symlink(realRollout, otherSymRollout); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{kernelLock, otherSymRollout}); got != "" {
		t.Fatalf("cross-store symlink rollout accepted as %q", got)
	}
	if err := os.Remove(otherSymRollout); err != nil {
		t.Fatal(err)
	}
	otherHardRollout := filepath.Join(otherRolloutDir, "rollout-2026-12-25-"+id+".jsonl")
	if err := os.Link(realRollout, otherHardRollout); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{kernelLock, otherHardRollout}); got != "" {
		t.Fatalf("cross-store hardlink rollout accepted as %q", got)
	}
	// A missing/unverified lock path under an expanded symlink root must never match.
	missingLock := filepath.Join(kernelRoot, "thread-writer-locks", otherID+".lock")
	missingRollout := filepath.Join(kernelRoot, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+otherID+".jsonl")
	if got := codexFileOwner(h, []string{missingLock, missingRollout}); got != "" {
		t.Fatalf("missing lock/rollout under expanded root accepted as %q", got)
	}
	if got := codexFileOwner(h, []string{filepath.Join(kernelRoot, "thread-writer-locks", id+".lock"), missingRollout}); got != "" {
		t.Fatalf("missing rollout accepted as %q", got)
	}
	if err := os.Remove(realLock); err != nil {
		t.Fatal(err)
	}
	if got := codexFileOwner(h, []string{kernelLock, kernelRollout}); got != "" {
		t.Fatalf("unverified missing lock accepted as %q", got)
	}
	// Recreate lockFile to verify busy state through symlinked store.
	lockFile.Close()
	lockFile, err = os.Create(realLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	// Busy check works through symlinked store and resolved kernel path.
	if CodexWriterBusy(h, kernelRollout, id) {
		t.Fatal("unlocked codex writer reported busy")
	}
	if err := axdir.Lock(lockFile, false); err != nil {
		t.Fatal(err)
	}
	if !CodexWriterBusy(h, kernelRollout, id) {
		t.Fatal("locked codex writer via symlinked store not reported busy")
	}
	lockFile.Close()
	if CodexWriterBusy(h, kernelRollout, id) {
		t.Fatal("closed codex writer still reported busy")
	}
}
