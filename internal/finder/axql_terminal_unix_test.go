//go:build unix

package finder

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func privateWorksheetPicker(t *testing.T, name string) *picker {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s not installed", name)
	}
	fx := newAXQLFixture(t, nil, nil)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(fx.root, "cache"))
	t.Setenv("LC_ALL", "C")
	for _, key := range []string{"VIMINIT", "EXINIT", "VIM", "VIMRUNTIME", "LINES", "COLUMNS"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	p := fx.picker
	p.Config.AXQL.Editor = name
	return p
}

func TestAXQLAutoNeovimPrivatePTY(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a GUI popup with no nvim on PATH, but a usable mise shim.
	mise := t.TempDir()
	shims := filepath.Join(mise, "shims")
	if err := os.Mkdir(shims, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nvim, filepath.Join(shims, "nvim")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MISE_DATA_DIR", mise)
	t.Setenv("PATH", "/usr/bin:/bin")
	p.Config.AXQL.Editor = ""
	h := startAXQLPrivatePTY(t, p, 40, 12)
	p.sc.tty = h.slave
	h.runInline(func(start int) {
		h.waitForOutput(start, "Neovim")
		out := h.waitForOutput(start, "-- INSERT --")
		h.write("zz")
		out = h.waitForOutput(len(out), "SELECT name FROM hosts;")
		h.write("\x1b:wq")
		out = h.waitForOutput(len(out), ":wq")
		if !strings.Contains(view.StripANSI(out[start:]), "Neovim") {
			t.Fatal("compact editor lost its provider")
		}
		h.write("\r")
	})
	if p.axqlLastQuery != "SELECT name FROM hosts;" {
		t.Fatalf("native mapping or :wq failed: %q", p.axqlLastQuery)
	}
}

func TestAXQLNvimCompletionPrivatePTY(t *testing.T) {
	p := newNvimTestPicker(t, nil)
	p.Config.AXQL.Editor = "nvim"
	h := startAXQLPrivatePTY(t, p, 40, 12)
	p.sc.tty = h.slave
	h.runInline(func(start int) {
		out := h.waitForOutput(start, "Neovim  [INSERT]")
		h.write("SELECT upd")
		out = h.waitForOutput(len(out), "updated_timestamp")
		h.write("\t\x19")
		out = h.waitForOutput(len(out), "SELECT updated_timestamp")
		h.write("\x1b:wq")
		h.waitForOutput(len(out), ":wq")
		h.write("\r")
	})
	if p.axqlLastQuery != "SELECT updated_timestamp" {
		t.Fatalf("narrow completion saved %q", p.axqlLastQuery)
	}
}

func TestAXQLNativePrivatePTY(t *testing.T) {
	for _, name := range []string{"vim", "vi", "nano"} {
		t.Run(name, func(t *testing.T) {
			p := privateWorksheetPicker(t, name)
			h := startAXQLPrivatePTY(t, p, 100, 30)
			p.sc.tty = h.slave
			done := make(chan struct{})
			go func() {
				defer close(done)
				p.runEventLoop(nil, func(Choice) error { return nil })
			}()
			defer func() {
				p.sc.events <- ev{t: evEOF}
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("picker did not release PTY")
				}
			}()
			h.write(";")
			h.waitForOutput(0, name+"  [PTY]")
			// Wait for the editor's own first frame, not AX's shortcut hint.
			out := h.waitForOutput(0, worksheetFile)
			if name != "nano" {
				h.write("i")
			}
			const query = "SELECT name\nFROM hosts;"
			h.write("\x1b[200~" + query + "\x1b[201~")
			out = h.waitForOutput(len(out), "FROM hosts;")
			if name == "nano" {
				h.write("\x0f")
				out = h.waitForOutput(len(out), worksheetFile)
				h.write("\r\x18")
			} else {
				h.write("\x1b:wq")
				out = h.waitForOutput(len(out), ":wq")
				h.write("\r")
			}
			out = h.waitForOutput(len(out), "Review · Ctrl-R")
			if strings.Contains(view.StripANSI(out), "[RESULTS]") {
				t.Fatal("saving executed SQL")
			}
			st, ok, err := loadAXQLDraftFile()
			if err != nil || !ok || strings.TrimSpace(st.Query) != query {
				t.Fatalf("draft = %+v: %v", st, err)
			}
			h.write("\x12")
			out = h.waitForOutput(len(out), "[RESULTS]")
			h.write("i")
			out = h.waitForOutput(len(out), name+"  [PTY]")
			out = h.waitForOutput(strings.LastIndex(out, "[PTY]"), "FROM hosts;")
			if name == "nano" {
				h.write("\x18")
			} else {
				h.write(":q\r")
			}
			out = h.waitForOutput(len(out), "Review · Ctrl-R")
			h.write("\x1b")
			h.waitForOutput(len(out), "[RESULTS]")
		})
	}
}

func TestAXQLNvimInheritedStdoutTimeout(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	path := filepath.Join(dir, "nvim")
	// The child holds the RPC output open after CommandContext kills its
	// parent. Keep the descendant bounded even if an assertion fails.
	if err := os.WriteFile(path, []byte("#!/bin/sh\nsleep 2; exit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	n, err := newNvimWorksheet(path, axqlDraftState{}, 60, 8, 150*time.Millisecond)
	if n != nil || err == nil || !strings.Contains(err.Error(), "timed out") || time.Since(start) > time.Second {
		t.Fatalf("startup waited for inherited stdout: %s, %v", time.Since(start), err)
	}
	if files, _ := filepath.Glob(filepath.Join(dir, "ax-nvim-*")); len(files) != 0 {
		t.Fatal("startup left a private directory")
	}
}

func TestAXQLTerminalBackpressure(t *testing.T) {
	p := privateWorksheetPicker(t, "vim")
	p.sc.tty = p.sc.out
	openInlineAXQL(p, "")
	tm := p.axql.terminal
	if tm == nil {
		t.Fatal(p.axql.notice)
	}
	// Stop a real editor after raw mode, not a shell in canonical mode.
	for !tm.bracketed {
		select {
		case data := <-tm.output:
			tm.vt.Write(data)
		case <-time.After(3 * time.Second):
			tm.close()
			t.Fatal("Vim did not negotiate bracketed paste")
		}
	}
	if err := tm.cmd.Process.Signal(syscall.SIGSTOP); err != nil {
		tm.close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		text := strings.Repeat("a", queryfile.MaxBytes)
		for range 180 {
			tm.vt.Paste(text)
		}
		p.handle(ev{t: evRune, r: 'x'})
		p.renderAXQLEditorPane(60, 8)
		p.sc.events <- ev{t: evEOF}
		p.runEventLoop(nil, func(Choice) error { return nil })
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		tm.cmd.Process.Kill()
		t.Fatal("stalled editor blocked paste, resize or EOF")
	}
	select {
	case <-tm.done:
	default:
		t.Fatal("stalled editor was not reaped")
	}
}

func TestAXQLTerminalWriteLimitAndRecovery(t *testing.T) {
	for _, extra := range []int{0, 1} {
		t.Run([]string{"max", "too large"}[extra], func(t *testing.T) {
			p := privateWorksheetPicker(t, "vim")
			p.sc.tty = p.sc.out
			initial := strings.Repeat("x", queryfile.MaxBytes-1)
			openInlineAXQL(p, initial)
			tm := p.axql.terminal
			if tm == nil {
				t.Fatal(p.axql.notice)
			}
			defer func() {
				if p.axql.terminal != nil {
					tm.close()
				}
				os.RemoveAll(tm.dir)
				p.closeAXQLEditor()
			}()
			for !tm.bracketed {
				select {
				case data := <-tm.output:
					tm.vt.Write(data)
				case <-time.After(3 * time.Second):
					t.Fatal("Vim startup")
				}
			}
			suffix := strings.Repeat("y", 1+extra)
			tm.vt.SendText("A" + suffix + "\x1b:wq\r")
			deadline := time.After(3 * time.Second)
		loop:
			for {
				select {
				case data := <-tm.output:
					tm.vt.Write(data)
				case <-tm.done:
					break loop
				case <-deadline:
					t.Fatal("Vim did not save")
				}
			}
			p.finishWorksheetTerminal()
			if extra == 0 {
				saved, ok, err := loadAXQLDraftFile()
				if err != nil || !ok || saved.Query != initial+suffix {
					t.Fatalf("lost maximum-size write: %d bytes, %v, %s", len(saved.Query), err, p.axql.notice)
				}
				return
			}
			data, err := os.ReadFile(filepath.Join(tm.dir, worksheetFile))
			if err != nil || strings.TrimSuffix(string(data), "\n") != initial+suffix || p.axql.ed.text != initial || !strings.Contains(p.axql.notice, filepath.Base(tm.dir)) || strings.Contains(p.axql.notice, tm.dir) {
				t.Fatalf("bad recovery: %d bytes, %v, %s", len(data), err, p.axql.notice)
			}
		})
	}
}

func TestAXQLTerminalControlPunctuation(t *testing.T) {
	tm := &worksheetTerminal{vt: cvt.NewEmulator(40, 5)}
	defer tm.vt.Close()
	got := make(chan string, 1)
	go func() {
		var data [4]byte
		io.ReadFull(tm.vt, data[:])
		got <- string(data[:])
	}()
	for _, r := range `\]^_` {
		tm.key(ev{t: evCtrl, r: r})
	}
	select {
	case keys := <-got:
		if keys != "\x1c\x1d\x1e\x1f" {
			t.Fatalf("control punctuation forwarded as %q", keys)
		}
	case <-time.After(time.Second):
		t.Fatal("missing control punctuation")
	}
}

func TestAXQLTerminalResizeAndDiscard(t *testing.T) {
	p := privateWorksheetPicker(t, "vim")
	t.Setenv("VIMINIT", "set nocompatible showmode")
	p.sc.tty = p.sc.out
	openInlineAXQL(p, "SELECT 1;")
	tm := p.axql.terminal
	if tm == nil {
		t.Fatal(p.axql.notice)
	}
	defer func() {
		if p.axql.terminal != nil {
			tm.close()
		}
		p.closeAXQLEditor()
	}()
	wait := func(want string, insert bool) {
		t.Helper()
		timer := time.NewTimer(3 * time.Second)
		defer timer.Stop()
		for {
			frame := view.StripANSI(strings.Join(p.renderAXQLEditorPane(40, 6), "\n"))
			if strings.Contains(frame, want) && strings.Contains(frame, "vim") &&
				strings.Contains(frame, "-- INSERT --") == insert && !tm.vt.CursorHidden() {
				return
			}
			select {
			case data := <-tm.output:
				tm.vt.Write(data)
			case <-timer.C:
				t.Fatalf("waiting for %q (insert=%t, cursor hidden=%t) in %s", want, insert, tm.vt.CursorHidden(), frame)
			}
		}
	}
	wait("SELECT 1;", false)
	size, err := pty.GetsizeFull(tm.master)
	if err != nil || size.Cols != 38 || size.Rows != 5 {
		t.Fatalf("resize: %+v %v", size, err)
	}
	p.handle(ev{t: evMouse, m: mouseEvent{x: 0, y: 0, action: mouseDown}})
	// Vim can defer the mode display while it has typeahead. Observe Insert
	// before typing so a missing banner cannot masquerade as an interrupt.
	p.handle(ev{t: evRune, r: 'A'})
	wait("SELECT 1;", true)
	for _, r := range "xyz" {
		p.handle(ev{t: evRune, r: r})
	}
	wait("SELECT 1;xyz", true)
	p.handle(ev{t: evCtrlC})
	if p.axql.terminal != tm || !p.axql.focused {
		t.Fatal("Ctrl-C escaped the native editor")
	}
	// Vim flushes typeahead on Ctrl-C. Wait for its redraw, then require
	// the command to appear without an extra Esc masking a missed Ctrl-C.
	wait("SELECT 1;xyz", false)
	for _, r := range ":q!" {
		p.handle(ev{t: evRune, r: r})
	}
	wait(":q!", false)
	p.handle(ev{t: evEnter})
	deadline := time.After(3 * time.Second)
discard:
	for {
		select {
		case data := <-tm.output:
			tm.vt.Write(data)
		case <-tm.done:
			if !tm.cmd.ProcessState.Success() {
				t.Fatalf("Vim did not discard: %v", tm.cmd.ProcessState)
			}
			p.finishWorksheetTerminal()
			break discard
		case <-deadline:
			t.Fatalf("Vim did not discard: %s", tm.vt.String())
		}
	}
	if _, err := os.Stat(tm.dir); !os.IsNotExist(err) || p.axql.ed.text != "SELECT 1;" || !p.axql.focused {
		t.Fatalf("discard: %q, cleanup: %v", p.axql.ed.text, err)
	}
	p.axql.results = []axqlResultSet{{pendingToken: "stale"}}
	p.handle(ev{t: evRune, r: 'i'})
	tm = p.axql.terminal
	if tm == nil || p.axql.results[0].pendingToken != "" {
		t.Fatal("re-entry retained approval or lost editor")
	}
}
