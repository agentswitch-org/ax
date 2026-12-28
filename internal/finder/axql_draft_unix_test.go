//go:build unix

package finder

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestAXQLDraftUnixPrivatePermissionsSymlinkAndReadOnlyDir(t *testing.T) {
	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
	}

	// 1. Verify private user-only non-executable permissions: 0700 dir, 0600 file & lock.
	t.Run("private_permissions", func(t *testing.T) {
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		fx := newAXQLFixture(t, sessions, nil)
		t.Setenv("XDG_STATE_HOME", stateDir)
		p := fx.picker
		p.handle(ev{t: evRune, r: ';'})
		for _, r := range "SELECT id\nFROM sessions" {
			if r == '\n' {
				p.handle(ev{t: evEnter})
			} else {
				p.handle(ev{t: evRune, r: r})
			}
		}
		p.finish()

		dirPath := filepath.Join(stateDir, "ax")
		draftPath := filepath.Join(dirPath, axqlDraftFilename)
		lockPath := filepath.Join(dirPath, axqlDraftLockFilename)

		di, err := os.Lstat(dirPath)
		if err != nil {
			t.Fatal(err)
		}
		if got := di.Mode().Perm(); got != 0o700 {
			t.Fatalf("state dir perm = %#o, want 0700", got)
		}
		for _, fp := range []string{draftPath, lockPath} {
			fi, err := os.Lstat(fp)
			if err != nil {
				t.Fatalf("lstat %s: %v", fp, err)
			}
			perm := fi.Mode().Perm()
			if perm != 0o600 {
				t.Fatalf("%s perm = %#o, want 0600", fp, perm)
			}
			if perm&0o177 != 0 {
				t.Fatalf("%s must be user-only non-executable, got %#o", fp, perm)
			}
		}
	})

	// 2. Symlinked draft file, lock file, and state directory must all be refused.
	t.Run("symlink_refusal", func(t *testing.T) {
		root := t.TempDir()
		decoy := filepath.Join(root, "decoy.txt")
		if err := os.WriteFile(decoy, []byte("keep-untouched"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Symlinked draft file.
		state1 := filepath.Join(root, "state1")
		if err := os.MkdirAll(filepath.Join(state1, "ax"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(decoy, filepath.Join(state1, "ax", axqlDraftFilename)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", state1)
		if _, _, err := loadAXQLDraftFile(); err == nil {
			t.Fatal("expected symlinked draft file load to be refused")
		}
		if _, _, err := saveAXQLDraftFile(axqlDraftState{Query: "SELECT 1", UpdatedAt: time.Now().UnixNano()}, 0); err == nil {
			t.Fatal("expected symlinked draft file save to be refused")
		}
		if got, _ := os.ReadFile(decoy); string(got) != "keep-untouched" {
			t.Fatalf("symlinked draft file modified decoy: %q", string(got))
		}

		// Symlinked lock file.
		state2 := filepath.Join(root, "state2")
		if err := os.MkdirAll(filepath.Join(state2, "ax"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(decoy, filepath.Join(state2, "ax", axqlDraftLockFilename)); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", state2)
		if _, _, err := saveAXQLDraftFile(axqlDraftState{Query: "SELECT 1", UpdatedAt: time.Now().UnixNano()}, 0); err == nil {
			t.Fatal("expected symlinked lock file save to be refused")
		}
		if got, _ := os.ReadFile(decoy); string(got) != "keep-untouched" {
			t.Fatalf("symlinked lock file modified decoy: %q", string(got))
		}

		// Symlinked state directory.
		state3 := filepath.Join(root, "state3")
		realDir := filepath.Join(root, "real-target")
		if err := os.MkdirAll(state3, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(realDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realDir, filepath.Join(state3, "ax")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("XDG_STATE_HOME", state3)
		if _, _, err := loadAXQLDraftFile(); err == nil {
			t.Fatal("expected symlinked state dir load to be refused")
		}
		if _, _, err := saveAXQLDraftFile(axqlDraftState{Query: "SELECT 1", UpdatedAt: time.Now().UnixNano()}, 0); err == nil {
			t.Fatal("expected symlinked state dir save to be refused")
		}
		if _, err := os.Stat(filepath.Join(realDir, axqlDraftFilename)); !os.IsNotExist(err) {
			t.Fatal("symlinked state dir wrote into target dir")
		}
	})

	t.Run("unreadable_draft", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses file permissions")
		}
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		path := axqlDraftPath()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("original"), 0); err != nil {
			t.Fatal(err)
		}
		if _, _, err := saveAXQLDraftFile(axqlDraftState{Query: "new", UpdatedAt: 1}, 0); !os.IsPermission(err) {
			t.Fatalf("expected permission failure, got %v", err)
		}
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != "original" {
			t.Fatalf("unreadable draft was replaced: %q, %v", data, err)
		}
	})

	// 3. Read-only state directory fails safely without blocking exit.
	t.Run("readonly_dir", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0500 directory permissions")
		}
		root := t.TempDir()
		stateDir := filepath.Join(root, "state")
		axDir := filepath.Join(stateDir, "ax")
		if err := os.MkdirAll(axDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(axDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(axDir, 0o700) })

		fx := newAXQLFixture(t, sessions, nil)
		t.Setenv("XDG_STATE_HOME", stateDir)
		p := fx.picker
		p.handle(ev{t: evRune, r: ';'})
		for _, r := range "SELECT 1" {
			p.handle(ev{t: evRune, r: r})
		}
		p.handle(ev{t: evEsc})
		p.handle(ev{t: evEsc})
		p.finish()
		if _, err := os.Stat(filepath.Join(axDir, axqlDraftFilename)); !os.IsNotExist(err) {
			t.Fatal("unexpected file written into read-only directory")
		}
	})
}

type axqlSubprocSummary struct {
	Draft         string `json:"draft"`
	Cursor        int    `json:"cursor"`
	ExecCount     int    `json:"exec_count"`
	ChosenSession string `json:"chosen_session"`
}

// TestAXQLDraftSubprocessHelper runs a real interactive picker over its
// controlling PTY when invoked by TestAXQLDraftRealProcessReopenPTY.
func TestAXQLDraftSubprocessHelper(t *testing.T) {
	stateDir := os.Getenv("AXQL_DRAFT_SUBPROC_STATE")
	summaryPath := os.Getenv("AXQL_DRAFT_SUBPROC_SUMMARY")
	if stateDir == "" || summaryPath == "" {
		return
	}
	t.Setenv("XDG_STATE_HOME", stateDir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(filepath.Dir(stateDir), "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(filepath.Dir(stateDir), "data"))

	now := time.Now().UTC()
	sessions := []session.Session{
		{Details: session.Details{ID: "s1", Name: "alpha", Harness: "claude", Dir: "/src/a", Last: now}},
		{Details: session.Details{ID: "s2", Name: "bravo", Harness: "codex", Dir: "/src/b", Last: now.Add(-time.Minute)}},
	}
	var execCount int
	p := &picker{
		View: View{
			Sessions: sessions,
			AXQL: func(ctx context.Context, req service.AXQLRequest, allowWrite bool) (service.AXQLResponse, error) {
				execCount++
				return service.AXQLResponse{}, nil
			},
		},
	}
	p.Config.AXQL.Editor = "builtin"
	var chosen string
	if err := p.run(func(ch Choice) error {
		if len(ch.Picked) > 0 {
			chosen = ch.Picked[0].ID
		}
		return nil
	}); err != nil {
		t.Fatalf("picker.run failed: %v", err)
	}
	out := axqlSubprocSummary{
		Draft:         p.axqlLastQuery,
		Cursor:        p.axqlLastCursor,
		ExecCount:     execCount,
		ChosenSession: chosen,
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(summaryPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func runAXQLPickerSubprocess(t *testing.T, stateDir string, drive func(write func(string), waitFor func(int, string) string, outputLen func() int)) axqlSubprocSummary {
	t.Helper()
	summaryPath := filepath.Join(t.TempDir(), "summary.json")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestAXQLDraftSubprocessHelper$")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AX_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"AXQL_DRAFT_SUBPROC_STATE="+stateDir,
		"AXQL_DRAFT_SUBPROC_SUMMARY="+summaryPath,
		"TERM=xterm-256color",
	)
	cmd.Env = env

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 100})
	if err != nil {
		t.Fatal(err)
	}
	defer ptmx.Close()

	var (
		mu  sync.Mutex
		buf bytes.Buffer
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		tmp := make([]byte, 4096)
		for {
			n, rerr := ptmx.Read(tmp)
			if n > 0 {
				mu.Lock()
				buf.Write(tmp[:n])
				mu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	outputStr := func() string {
		mu.Lock()
		defer mu.Unlock()
		return buf.String()
	}
	outputLen := func() int {
		mu.Lock()
		defer mu.Unlock()
		return buf.Len()
	}
	write := func(s string) {
		t.Helper()
		if _, werr := ptmx.WriteString(s); werr != nil {
			t.Fatalf("pty write %q: %v", s, werr)
		}
	}
	waitFor := func(offset int, substr string) string {
		t.Helper()
		deadline := time.Now().Add(6 * time.Second)
		for time.Now().Before(deadline) {
			out := outputStr()
			if len(out) > offset && strings.Contains(view.StripANSI(out[offset:]), substr) {
				return out
			}
			time.Sleep(10 * time.Millisecond)
		}
		out := outputStr()
		tail := out
		if len(out) > offset {
			tail = out[offset:]
		}
		t.Fatalf("timed out waiting for subprocess PTY output %q; tail:\n%s", substr, view.StripANSI(tail))
		return ""
	}

	// Wait until picker has rendered its native Sessions list before driving.
	waitFor(0, "alpha")
	drive(write, waitFor, outputLen)

	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case werr := <-waitDone:
		if werr != nil {
			t.Fatalf("subprocess exited with error: %v\nPTY output:\n%s", werr, view.StripANSI(outputStr()))
		}
	case <-time.After(6 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatalf("subprocess timed out waiting to exit\nPTY output:\n%s", view.StripANSI(outputStr()))
	}
	<-readDone

	raw, err := os.ReadFile(summaryPath)
	if err != nil {
		t.Fatalf("read summary: %v\nPTY output:\n%s", err, view.StripANSI(outputStr()))
	}
	var sum axqlSubprocSummary
	if err := json.Unmarshal(raw, &sum); err != nil {
		t.Fatalf("unmarshal summary: %v", err)
	}
	return sum
}

func TestAXQLDraftRealProcessReopenPTY(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")

	wantMultiline := "SELECT id, name\nFROM sessions\nWHERE live = true"

	// Process 1: Open AXQL, type multiline draft, verify Visual -> Esc -> Normal in
	// one key (never closing editor), then Esc closes editor, then 'q' quits.
	sum1 := runAXQLPickerSubprocess(t, stateDir, func(write func(string), waitFor func(int, string) string, outputLen func() int) {
		off := outputLen()
		write(";")
		waitFor(off, "[INSERT]")

		write("SELECT id, name\rFROM sessions\rWHERE live = true")
		waitFor(off, "WHERE live = true")

		// INSERT -> Esc -> NORMAL -> v + h -> VISUAL -> Esc returns to NORMAL in ONE key (never closes!).
		off = outputLen()
		write("\x1b")
		waitFor(off, "[NORMAL]")

		off = outputLen()
		write("vh")
		waitFor(off, "[VISUAL]")

		off = outputLen()
		write("\x1b")
		normOut := waitFor(off, "[NORMAL]")
		if !strings.Contains(view.StripANSI(normOut[off:]), "WHERE live = true") {
			t.Fatalf("Esc from VISUAL lost draft text:\n%s", view.StripANSI(normOut[off:]))
		}

		off = outputLen()
		write("\x1b")
		waitFor(off, "i filter")
		write("q")
	})
	if sum1.Draft != wantMultiline || sum1.ExecCount != 0 {
		t.Fatalf("process 1 summary = %+v, want draft=%q exec=0", sum1, wantMultiline)
	}

	// Process 2 (real fresh process reopen): Press AXQL -> exact multiline draft
	// restored WITHOUT executing! Then intentionally clear it to empty and quit.
	sum2 := runAXQLPickerSubprocess(t, stateDir, func(write func(string), waitFor func(int, string) string, outputLen func() int) {
		off := outputLen()
		write(";")
		reopenOut := waitFor(off, "WHERE live = true")
		plain := view.StripANSI(reopenOut[off:])
		if !strings.Contains(plain, "SELECT id, name") || !strings.Contains(plain, "FROM sessions") {
			t.Fatalf("process 2 reopen missing multiline draft:\n%s", plain)
		}
		if strings.Contains(plain, "[RESULTS]") {
			t.Fatalf("process 2 reopen unexpectedly executed draft:\n%s", plain)
		}
		// Intentionally clear entire multiline draft to empty and quit.
		off = outputLen()
		write("\x1b")
		waitFor(off, "[NORMAL]")
		write("gVGd")
		off = outputLen()
		write("\x1b")
		waitFor(off, "i filter")
		write("q")
	})
	if sum2.Draft != "" || sum2.ExecCount != 0 {
		t.Fatalf("process 2 summary = %+v, want empty draft exec=0", sum2)
	}

	// Process 3 (real fresh process reopen): Empty clear persisted! Then type a
	// new multiline draft, hide AXQL, and visit Session 's1' via Enter!
	wantAfterVisit := "SELECT id\nFROM sessions\nLIMIT 3"
	sum3 := runAXQLPickerSubprocess(t, stateDir, func(write func(string), waitFor func(int, string) string, outputLen func() int) {
		off := outputLen()
		write(";")
		emptyOut := waitFor(off, "[INSERT]")
		if strings.Contains(view.StripANSI(emptyOut[off:]), "WHERE live = true") {
			t.Fatalf("process 3 unexpectedly resurrected cleared draft:\n%s", view.StripANSI(emptyOut[off:]))
		}
		write("SELECT id\rFROM sessions\rLIMIT 3")
		waitFor(off, "LIMIT 3")
		// Hide AXQL via NORMAL -> AXQL, then visit Session s1 via Enter!
		off = outputLen()
		write("\x1b")
		waitFor(off, "[NORMAL]")
		off = outputLen()
		write(";")
		// The initial cursor is on the directory header, not its first Session.
		waitFor(off, "collapse group")
		write("j\r")
	})
	if sum3.ChosenSession != "s1" || sum3.Draft != wantAfterVisit || sum3.ExecCount != 0 {
		t.Fatalf("process 3 visit summary = %+v, want session=s1 draft=%q exec=0", sum3, wantAfterVisit)
	}

	// Process 4 (real fresh process reopen after visiting a Session with hidden AXQL):
	// Press AXQL -> exact multiline draft restored without executing!
	sum4 := runAXQLPickerSubprocess(t, stateDir, func(write func(string), waitFor func(int, string) string, outputLen func() int) {
		off := outputLen()
		write(";")
		out := waitFor(off, "LIMIT 3")
		plain := view.StripANSI(out[off:])
		if !strings.Contains(plain, "SELECT id") || !strings.Contains(plain, "FROM sessions") {
			t.Fatalf("process 4 reopen after visit missing draft:\n%s", plain)
		}
		off = outputLen()
		write("\x1b")
		waitFor(off, "[NORMAL]")
		off = outputLen()
		write("\x1b")
		waitFor(off, "i filter")
		write("q")
	})
	if sum4.Draft != wantAfterVisit || sum4.ExecCount != 0 {
		t.Fatalf("process 4 reopen summary = %+v, want draft=%q exec=0", sum4, wantAfterVisit)
	}
}
