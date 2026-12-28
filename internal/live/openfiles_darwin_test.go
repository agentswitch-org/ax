//go:build darwin

package live

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/config"
)

// TestDarwinOpenFilesHelper acts as an isolated synthetic child process when
// re-exec'd with AX_TEST_DARWIN_FD_HELPER=1. It never touches user state.
func TestDarwinOpenFilesHelper(t *testing.T) {
	if os.Getenv("AX_TEST_DARWIN_FD_HELPER") != "1" {
		return
	}
	held := map[string]*os.File{}
	defer func() {
		for _, f := range held {
			_ = f.Close()
		}
	}()

	var churnCancel func()
	var churnWG sync.WaitGroup
	defer func() {
		if churnCancel != nil {
			churnCancel()
			churnWG.Wait()
		}
	}()

	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		parts := strings.SplitN(line, "\t", 3)
		switch parts[0] {
		case "open", "lock":
			if len(parts) < 3 {
				fmt.Println("err bad args")
				continue
			}
			key, path := parts[1], parts[2]
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				fmt.Println("err", err)
				continue
			}
			f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
			if err != nil {
				fmt.Println("err", err)
				continue
			}
			if parts[0] == "lock" {
				if err := axdir.Lock(f, false); err != nil {
					_ = f.Close()
					fmt.Println("err", err)
					continue
				}
			}
			if prev, ok := held[key]; ok {
				_ = prev.Close()
			}
			held[key] = f
			fmt.Println("ok")
		case "opendir":
			if len(parts) < 3 {
				fmt.Println("err bad args")
				continue
			}
			f, err := os.Open(parts[2])
			if err != nil {
				fmt.Println("err", err)
				continue
			}
			if prev, ok := held[parts[1]]; ok {
				_ = prev.Close()
			}
			held[parts[1]] = f
			fmt.Println("ok")
		case "openmany":
			if len(parts) < 3 {
				fmt.Println("err bad args")
				continue
			}
			count, err := strconv.Atoi(parts[1])
			if err != nil {
				fmt.Println("err", err)
				continue
			}
			dir := parts[2]
			ok := true
			for i := range count {
				p := filepath.Join(dir, fmt.Sprintf("f-%03d.tmp", i))
				f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
				if err != nil {
					fmt.Println("err", err)
					ok = false
					break
				}
				held[fmt.Sprintf("many-%d", i)] = f
			}
			if ok {
				fmt.Println("ok")
			}
		case "close":
			if len(parts) >= 2 {
				if f, ok := held[parts[1]]; ok {
					_ = f.Close()
					delete(held, parts[1])
				}
			}
			fmt.Println("ok")
		case "churn-start":
			if len(parts) < 2 {
				fmt.Println("err bad args")
				continue
			}
			target := parts[1]
			done := make(chan struct{})
			churnCancel = func() { close(done) }
			churnWG.Add(1)
			go func() {
				defer churnWG.Done()
				for {
					select {
					case <-done:
						return
					default:
						f, err := os.Open(target)
						if err == nil {
							_ = f.Close()
						}
					}
				}
			}()
			fmt.Println("ok")
		case "churn-stop":
			if churnCancel != nil {
				churnCancel()
				churnWG.Wait()
				churnCancel = nil
			}
			fmt.Println("ok")
		case "exit":
			fmt.Println("ok")
			return
		default:
			fmt.Println("err unknown")
		}
	}
}

type darwinHelperProc struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader
	pid int
}

func startDarwinHelper(tb testing.TB, dir, binName string) *darwinHelperProc {
	tb.Helper()
	exe, err := os.Executable()
	if err != nil {
		tb.Fatal(err)
	}
	bin := filepath.Join(dir, binName)
	if _, err := os.Stat(bin); err != nil {
		if err := os.Link(exe, bin); err != nil {
			tb.Fatal(err)
		}
	}
	cmd := exec.CommandContext(tb.Context(), bin, "-test.run=^TestDarwinOpenFilesHelper$")
	cmd.Env = append(os.Environ(), "AX_TEST_DARWIN_FD_HELPER=1", "GORACE=atexit_sleep_ms=0")
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		tb.Fatal(err)
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		tb.Fatal(err)
	}
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		tb.Fatal(err)
	}
	h := &darwinHelperProc{cmd: cmd, in: in, out: bufio.NewReader(outPipe), pid: cmd.Process.Pid}
	tb.Cleanup(func() { h.stop() })
	return h
}

func (h *darwinHelperProc) do(tb testing.TB, line string) {
	tb.Helper()
	if _, err := io.WriteString(h.in, line+"\n"); err != nil {
		tb.Fatalf("write helper cmd %q: %v", line, err)
	}
	resp, err := h.out.ReadString('\n')
	if err != nil {
		tb.Fatalf("read helper resp for %q: %v", line, err)
	}
	if strings.TrimSpace(resp) != "ok" {
		tb.Fatalf("helper cmd %q failed: %q", line, strings.TrimSpace(resp))
	}
}

func (h *darwinHelperProc) stop() {
	if h.cmd == nil {
		return
	}
	_ = h.in.Close()
	_ = h.cmd.Wait()
	h.cmd = nil
}

func TestDarwinProcInfoABISizesAndBirthToken(t *testing.T) {
	if got := unsafe.Sizeof(darwinProcFDInfo{}); got != darwinProcFDInfoSize {
		t.Fatalf("sizeof(darwinProcFDInfo) = %d, want %d", got, darwinProcFDInfoSize)
	}
	if got := unsafe.Offsetof(darwinProcFDInfo{}.FD); got != 0 {
		t.Fatalf("offsetof(FD) = %d, want 0", got)
	}
	if got := unsafe.Offsetof(darwinProcFDInfo{}.FDType); got != 4 {
		t.Fatalf("offsetof(FDType) = %d, want 4", got)
	}

	pid := os.Getpid()
	info, status := darwinReadBSDInfo(pid)
	if status != darwinInspectOK {
		t.Fatalf("darwinReadBSDInfo(%d) status = %v, want OK", pid, status)
	}
	if int(info.pid) != pid || info.comm == "" {
		t.Fatalf("unexpected bsdinfo: %+v", info)
	}
	wantToken := fmt.Sprintf("darwinstart:%d.%d", info.startSec, info.startUsec)
	if gotToken := kernelProcessStartToken(pid); gotToken != wantToken {
		t.Fatalf("birth token mismatch: proc_bsdinfo=%q sysctl=%q", wantToken, gotToken)
	}

	// Verify strict process identity guards.
	if !(darwinBSDInfo{pid: 10, startSec: 1, comm: "agy"}).isLive(10) {
		t.Fatal("valid bsdinfo rejected")
	}
	for _, bad := range []darwinBSDInfo{
		{pid: 11, startSec: 1, comm: "agy"},
		{pid: 10, status: darwinProcZombie, startSec: 1, comm: "agy"},
		{pid: 10, flags: darwinProcFlagInExit, startSec: 1, comm: "agy"},
		{pid: 10, comm: "agy"},
	} {
		if bad.isLive(10) {
			t.Fatalf("non-live bsdinfo accepted: %+v", bad)
		}
	}
	base := darwinBSDInfo{pid: 10, startSec: 100, startUsec: 200, comm: "codex"}
	for _, diff := range []darwinBSDInfo{
		{pid: 11, startSec: 100, startUsec: 200, comm: "codex"},
		{pid: 10, startSec: 101, startUsec: 200, comm: "codex"},
		{pid: 10, startSec: 100, startUsec: 201, comm: "codex"},
	} {
		if base.sameGeneration(diff) || base.sameProcess(diff) {
			t.Fatalf("mismatched generation accepted: %+v vs %+v", base, diff)
		}
	}
	inPlaceExec := darwinBSDInfo{pid: 10, startSec: 100, startUsec: 200, comm: "agy"}
	if !base.sameGeneration(inPlaceExec) {
		t.Fatalf("same-generation exec rejected: %+v vs %+v", base, inPlaceExec)
	}
	if base.sameProcess(inPlaceExec) {
		t.Fatalf("mismatched comm accepted as consistent snapshot: %+v vs %+v", base, inPlaceExec)
	}
}

func TestDarwinNativeCrossProcessCodexAndAntigravity(t *testing.T) {
	const codexID = "01a26931-327c-79f2-8e36-31915f0a477d"
	dir := t.TempDir()

	// Codex store accessed through both OS /var->/private/var and an explicit symlink.
	realStore := filepath.Join(dir, "codex real store")
	linkStore := filepath.Join(dir, "codex-link")
	if err := os.MkdirAll(realStore, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realStore, linkStore); err != nil {
		t.Fatal(err)
	}
	rollout := filepath.Join(linkStore, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+codexID+".jsonl")
	lockPath := filepath.Join(linkStore, "thread-writer-locks", codexID+".lock")

	hCodex := config.Harness{
		Name:   "codex-custom-wrapper",
		Format: "codex",
		Launch: "/opt/bin/codex-custom-wrapper",
		Stores: []config.Store{{Glob: filepath.Join(linkStore, "sessions", "*", "*", "*", "rollout-*.jsonl")}},
	}

	codexProc := startDarwinHelper(t, dir, "codex-custom-wrapper")
	codexProc.do(t, "lock\tlock\t"+lockPath)
	codexProc.do(t, "open\trollout\t"+rollout)

	// Antigravity store under t.TempDir() (/var/folders -> /private/var/folders).
	agyDB := filepath.Join(dir, "agy store with spaces", "conversation_summaries.db")
	agyLock1 := filepath.Join(filepath.Dir(agyDB), "presence", agyFirst+".lock")
	agyLock2 := filepath.Join(filepath.Dir(agyDB), "presence", agySecond+".lock")
	hAgy := []config.Harness{{Format: "antigravity", DB: config.StringList{agyDB}}}

	agyProc := startDarwinHelper(t, dir, "agy")
	agyProc.do(t, "lock\tlock1\t"+agyLock1)

	batch := BatchOpenFiles([]int{codexProc.pid, agyProc.pid, codexProc.pid})
	if len(batch) != 2 {
		t.Fatalf("BatchOpenFiles len = %d, want 2: %+v", len(batch), batch)
	}
	if got := batch[codexProc.pid].Comm; got != "codex-custom-wrapper" {
		t.Fatalf("codex comm = %q, want %q", got, "codex-custom-wrapper")
	}
	if got := batch[agyProc.pid].Comm; got != "agy" {
		t.Fatalf("agy comm = %q, want %q", got, "agy")
	}
	if got := CodexOwnedSessionFromBatch(hCodex, codexProc.pid, batch); got != codexID {
		t.Fatalf("CodexOwnedSessionFromBatch = %q, want %q (files=%q)", got, codexID, batch[codexProc.pid].Files)
	}
	if got := CodexOwnedSession(hCodex, codexProc.pid); got != codexID {
		t.Fatalf("CodexOwnedSession = %q, want %q", got, codexID)
	}
	var kernelRollout string
	for _, f := range batch[codexProc.pid].Files {
		if strings.HasSuffix(f, "-"+codexID+".jsonl") {
			kernelRollout = f
			break
		}
	}
	if kernelRollout == "" || !CodexWriterBusy(hCodex, kernelRollout, codexID) {
		t.Fatalf("CodexWriterBusy(%q) = false, want true", kernelRollout)
	}
	if got, observed := SupervisedIdentity(hCodex, codexID, dir, codexProc.pid, nil); got != codexID || !observed {
		t.Fatalf("SupervisedIdentity(codex) = (%q, %v), want (%q, true)", got, observed, codexID)
	}

	if got := AntigravitySessionFromBatch(hAgy, agyProc.pid, batch); got != agyFirst {
		t.Fatalf("AntigravitySessionFromBatch = %q, want %q", got, agyFirst)
	}
	if got := AntigravitySession(hAgy, agyProc.pid); got != agyFirst {
		t.Fatalf("AntigravitySession = %q, want %q", got, agyFirst)
	}
	if got, observed := SupervisedIdentity(hAgy[0], agyFirst, dir, agyProc.pid, nil); got != agyFirst || !observed {
		t.Fatalf("SupervisedIdentity(agy) = (%q, %v), want (%q, true)", got, observed, agyFirst)
	}

	// Opening a second held presence lock must fail closed as ambiguous.
	agyProc.do(t, "lock\tlock2\t"+agyLock2)
	if got := AntigravitySession(hAgy, agyProc.pid); got != "" {
		t.Fatalf("ambiguous agy locks resolved to %q, want empty", got)
	}
	agyProc.do(t, "close\tlock1")
	if got := AntigravitySession(hAgy, agyProc.pid); got != agySecond {
		t.Fatalf("after switching lock, AntigravitySession = %q, want %q", got, agySecond)
	}

	// Closing Codex lock must drop ownership and busy state immediately.
	codexProc.do(t, "close\tlock")
	if got := CodexOwnedSession(hCodex, codexProc.pid); got != "" {
		t.Fatalf("codex without lock resolved to %q", got)
	}
	if CodexWriterBusy(hCodex, kernelRollout, codexID) {
		t.Fatal("codex writer still reported busy after lock close")
	}

	// Exited process must disappear cleanly.
	deadPID := codexProc.pid
	codexProc.do(t, "exit")
	codexProc.stop()
	if got := BatchOpenFiles([]int{deadPID}); len(got) != 0 {
		t.Fatalf("exited pid still returned in BatchOpenFiles: %+v", got)
	}
	if got := CodexOwnedSession(hCodex, deadPID); got != "" {
		t.Fatalf("exited codex pid resolved to %q", got)
	}
}

func lsofBatchForParity(tb testing.TB, pid int) ProcOpenFiles {
	tb.Helper()
	ctx, cancel := context.WithTimeout(tb.Context(), 2*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "/usr/sbin/lsof", "-nP", "-w", "-a", "-p", strconv.Itoa(pid), "-Fpcn").Output()
	if ctx.Err() != nil || (err != nil && len(raw) == 0) {
		tb.Fatalf("lsof parity oracle failed: %v", err)
	}
	var cur ProcOpenFiles
	for line := range strings.SplitSeq(string(raw), "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'c':
			cur.Comm = line[1:]
		case 'n':
			cur.Files = append(cur.Files, line[1:])
		}
	}
	return cur
}

func TestDarwinNativeParityWithLsof(t *testing.T) {
	dir := t.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	proc := startDarwinHelper(t, dir, "codex-custom-wrapper")

	lockPath := filepath.Join(dir, "store with spaces", "thread-writer-locks", id+".lock")
	rolloutPath := filepath.Join(dir, "store with spaces", "sessions", "2026", "12", "25", "rollout-2026-12-25-"+id+".jsonl")
	symDir := filepath.Join(dir, "sym-dir")
	if err := os.MkdirAll(filepath.Dir(lockPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(lockPath), symDir); err != nil {
		t.Fatal(err)
	}
	viaSym := filepath.Join(symDir, "via-sym.lock")

	proc.do(t, "lock\tl1\t"+lockPath)
	proc.do(t, "open\tr1\t"+rolloutPath)
	proc.do(t, "open\ts1\t"+viaSym)
	proc.do(t, "opendir\td1\t"+dir)

	native := BatchOpenFiles([]int{proc.pid})[proc.pid]
	lsof := lsofBatchForParity(t, proc.pid)

	if native.Comm != lsof.Comm {
		t.Fatalf("comm mismatch: native=%q lsof=%q", native.Comm, lsof.Comm)
	}
	lsofSet := make(map[string]bool, len(lsof.Files))
	for _, f := range lsof.Files {
		lsofSet[f] = true
	}
	nativeSet := make(map[string]bool, len(native.Files))
	for _, f := range native.Files {
		nativeSet[f] = true
		if !lsofSet[f] {
			t.Fatalf("native reported path %q not present in lsof output", f)
		}
	}
	for _, expected := range []string{lockPath, rolloutPath, viaSym, dir} {
		realPath, err := filepath.EvalSymlinks(expected)
		if err != nil {
			t.Fatal(err)
		}
		if !lsofSet[realPath] {
			t.Fatalf("expected path %q missing from lsof oracle", realPath)
		}
		if !nativeSet[realPath] {
			t.Fatalf("expected path %q missing from native proc_info (got %q)", realPath, native.Files)
		}
	}

	// ownerFiles parity: matching comm returns only relevant paths; wrong comm returns (nil, true).
	files, ok := ownerFiles(proc.pid, "codex-custom-wrapper", func(p string) bool { return strings.HasSuffix(p, ".lock") })
	if !ok {
		t.Fatal("ownerFiles(matching comm) returned ok=false")
	}
	realLock, _ := filepath.EvalSymlinks(lockPath)
	realViaSym, _ := filepath.EvalSymlinks(viaSym)
	if !slices.Contains(files, realLock) || !slices.Contains(files, realViaSym) {
		t.Fatalf("ownerFiles missing expected .lock files: %q", files)
	}
	for _, f := range files {
		if !strings.HasSuffix(f, ".lock") {
			t.Fatalf("ownerFiles leaked unfiltered path %q", f)
		}
	}
	if wrongFiles, ok := ownerFiles(proc.pid, "agy", func(string) bool { return true }); !ok || len(wrongFiles) != 0 {
		t.Fatalf("ownerFiles(mismatched comm) = (%q, %v), want (nil, true)", wrongFiles, ok)
	}
}

func TestDarwinOpenFilesEdgeCasesAndFailureModes(t *testing.T) {
	// Invalid, overflowed, and missing PIDs.
	for _, bad := range []int{-1, 0, 99999999, (1 << 32) + os.Getpid()} {
		if m := BatchOpenFiles([]int{bad}); len(m) != 0 {
			t.Fatalf("BatchOpenFiles(%d) = %+v, want empty", bad, m)
		}
		if files, ok := ownerFiles(bad, "agy", func(string) bool { return true }); !ok || len(files) != 0 {
			t.Fatalf("ownerFiles(%d) = (%q, %v), want (nil, true)", bad, files, ok)
		}
	}
	if _, errno := darwinProcInfo(darwinProcInfoCallPIDInfo, uint32(os.Getpid()), darwinProcPIDTBSDInfo, 0, nil, math.MaxInt32+1); errno == 0 {
		t.Fatal("oversized bufSize unexpectedly succeeded")
	}

	// Permission failure on PID 1 (launchd) when non-root must fail closed conservatively.
	if os.Geteuid() != 0 {
		if _, status := darwinReadBSDInfo(1); status != darwinInspectFailed {
			t.Fatalf("darwinReadBSDInfo(1) status = %v, want Failed", status)
		}
		if m := BatchOpenFiles([]int{1}); m == nil || len(m) != 0 {
			t.Fatalf("BatchOpenFiles([1]) = %+v, want empty non-nil map", m)
		}
		if files, ok := ownerFiles(1, "launchd", func(string) bool { return true }); ok || len(files) != 0 {
			t.Fatalf("ownerFiles(1) = (%q, %v), want (nil, false)", files, ok)
		}
	}

	// Unreaped zombie process must be treated as gone (not live, never claims ownership).
	zcmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "exit 0")
	if err := zcmd.Start(); err != nil {
		t.Fatal(err)
	}
	zpid := zcmd.Process.Pid
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, status := darwinReadBSDInfo(zpid)
		if status == darwinInspectGone {
			break
		}
		if time.Now().After(deadline) {
			_ = zcmd.Wait()
			t.Fatalf("zombie pid %d remained live (status=%v)", zpid, status)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if m := BatchOpenFiles([]int{zpid}); len(m) != 0 {
		_ = zcmd.Wait()
		t.Fatalf("zombie pid returned in BatchOpenFiles: %+v", m)
	}
	if files, ok := ownerFiles(zpid, "sh", func(string) bool { return true }); !ok || len(files) != 0 {
		_ = zcmd.Wait()
		t.Fatalf("zombie ownerFiles = (%q, %v), want (nil, true)", files, ok)
	}
	_ = zcmd.Wait()

	// Dynamic buffer growth past both tiny scratch and default 256-slot stack scratch.
	dir := t.TempDir()
	manyDir := filepath.Join(dir, "many")
	if err := os.MkdirAll(manyDir, 0700); err != nil {
		t.Fatal(err)
	}
	proc := startDarwinHelper(t, dir, "codex")
	proc.do(t, "openmany\t280\t"+manyDir)

	var tinyScratch [4]darwinProcFDInfo
	fds, status := darwinListFDs(proc.pid, 0, tinyScratch[:])
	if status != darwinInspectOK || len(fds) < 280 {
		t.Fatalf("darwinListFDs growth failed: status=%v count=%d", status, len(fds))
	}
	got := BatchOpenFiles([]int{proc.pid})[proc.pid]
	lastExpected, err := filepath.EvalSymlinks(filepath.Join(manyDir, "f-279.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got.Files, lastExpected) {
		t.Fatalf("high-FD file %q missing after buffer growth (got %d files)", lastExpected, len(got.Files))
	}
}

func TestDarwinOpenFilesConcurrentFDChurnRace(t *testing.T) {
	dir := t.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	rollout := filepath.Join(dir, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+id+".jsonl")
	lockPath := filepath.Join(dir, "thread-writer-locks", id+".lock")
	churnFile := filepath.Join(dir, "churn.tmp")
	if err := os.WriteFile(churnFile, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	h := config.Harness{
		Name:   "codex",
		Format: "codex",
		Stores: []config.Store{{Glob: filepath.Join(dir, "sessions", "*", "*", "*", "rollout-*.jsonl")}},
	}

	proc := startDarwinHelper(t, dir, "codex")
	proc.do(t, "lock\tlock\t"+lockPath)
	proc.do(t, "open\trollout\t"+rollout)
	proc.do(t, "churn-start\t"+churnFile)

	var wg sync.WaitGroup
	errs := make(chan string, 16)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 60 {
				got := CodexOwnedSession(h, proc.pid)
				if got != "" && got != id {
					select {
					case errs <- fmt.Sprintf("wrong session during FD churn: %q", got):
					default:
					}
					return
				}
				files, ok := ownerFiles(proc.pid, "codex", isCodexOwnerFile)
				if ok {
					owner := codexFileOwner(h, files)
					if owner != "" && owner != id {
						select {
						case errs <- fmt.Sprintf("wrong ownerFiles during FD churn: %q", owner):
						default:
						}
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	proc.do(t, "churn-stop")
	if got := CodexOwnedSession(h, proc.pid); got != id {
		t.Fatalf("post-churn CodexOwnedSession = %q, want %q", got, id)
	}
}

func TestDarwinOpenFilesInPlaceExec(t *testing.T) {
	// On macOS, /bin/sh performs an in-place exec into the backing shell while
	// keeping the same PID and birth timestamp. BatchOpenFiles must discard any
	// straddling snapshot and retry cleanly against the post-exec image.
	for i := range 50 {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "read -r line")
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := cmd.Process.Pid
		batch := BatchOpenFiles([]int{pid})
		_ = in.Close()
		_ = cmd.Wait()
		proc, ok := batch[pid]
		if !ok || proc.Comm == "" {
			t.Fatalf("iter %d: BatchOpenFiles missed live in-place exec pid %d: %+v", i, pid, batch)
		}
	}
}

func BenchmarkDarwinBatchOpenFilesNative(b *testing.B) {
	dir := b.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	proc := startDarwinHelper(b, dir, "codex")
	proc.do(b, "lock\tl1\t"+filepath.Join(dir, "thread-writer-locks", id+".lock"))
	proc.do(b, "open\tr1\t"+filepath.Join(dir, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+id+".jsonl"))
	pids := []int{proc.pid}
	b.ResetTimer()
	for b.Loop() {
		m := BatchOpenFiles(pids)
		if len(m) != 1 {
			b.Fatalf("unexpected batch len %d", len(m))
		}
	}
}

func BenchmarkDarwinOwnerFilesNativeMatch(b *testing.B) {
	dir := b.TempDir()
	db := filepath.Join(dir, "conversation_summaries.db")
	proc := startDarwinHelper(b, dir, "agy")
	proc.do(b, "lock\tl1\t"+filepath.Join(filepath.Dir(db), "presence", agyFirst+".lock"))
	b.ResetTimer()
	for b.Loop() {
		files, ok := agyPresenceFiles(proc.pid)
		if !ok || len(files) == 0 {
			b.Fatalf("unexpected agyPresenceFiles: %q %v", files, ok)
		}
	}
}

func BenchmarkDarwinOwnerFilesNativeCommMismatch(b *testing.B) {
	pid := os.Getpid()
	b.ResetTimer()
	for b.Loop() {
		files, ok := agyPresenceFiles(pid)
		if !ok || len(files) != 0 {
			b.Fatalf("unexpected mismatch result: %q %v", files, ok)
		}
	}
}

func BenchmarkDarwinBatchOpenFilesLsofBaseline(b *testing.B) {
	dir := b.TempDir()
	const id = "01a26931-327c-79f2-8e36-31915f0a477d"
	proc := startDarwinHelper(b, dir, "codex")
	proc.do(b, "lock\tl1\t"+filepath.Join(dir, "thread-writer-locks", id+".lock"))
	proc.do(b, "open\tr1\t"+filepath.Join(dir, "sessions", "2026", "12", "25", "rollout-2026-12-25-"+id+".jsonl"))
	b.ResetTimer()
	for b.Loop() {
		cur := lsofBatchForParity(b, proc.pid)
		if cur.Comm != "codex" {
			b.Fatalf("unexpected lsof comm %q", cur.Comm)
		}
	}
}
