package finder

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"charm.land/cvt"
	"github.com/agentswitch-org/ax/internal/queryfile"
	"github.com/agentswitch-org/ax/internal/view"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
)

// The picker owns the emulator. Only terminal bytes cross the goroutine
// boundary; no parsing editor status lines, buffer guesses or Ex injection.
type worksheetTerminal struct {
	name, dir string
	cmd       *exec.Cmd
	master    *os.File
	vt        *cvt.Emulator
	output    chan []byte
	done      chan struct{}
	overflow  chan struct{}
	bracketed bool
	retain    bool
}

const worksheetFile = "worksheet.axql"

func worksheetSize(width, height int) *pty.Winsize {
	return &pty.Winsize{Cols: uint16(max(12, width-2)), Rows: uint16(max(3, height-1))}
}

func newWorksheetTerminal(name, path, text string, width, height int) (*worksheetTerminal, error) {
	dir, err := os.MkdirTemp("", "ax-worksheet-*")
	if err != nil {
		return nil, errors.New("cannot create draft; check temporary directory")
	}
	if err := os.WriteFile(filepath.Join(dir, worksheetFile), []byte(text), 0600); err != nil {
		os.RemoveAll(dir)
		return nil, errors.New("cannot write draft; check temporary directory")
	}
	var args []string
	switch name {
	case "nano":
		args = []string{"-w"} // Also supported by macOS pico. Do not reflow SQL.
	case "vi", "vim":
		// Keep argv[0] intact: macOS vi is Vim in vi-compatible mode.
		target, _ := os.Readlink(path)
		if name == "vim" || filepath.Base(target) == "vim" {
			args = []string{"-n", "-i", "NONE", "--cmd", "set nomodeline", "-c", "setlocal noundofile nobackup nowritebackup"}
		}
	}
	cmd := exec.Command(path, append(args, worksheetFile)...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "TERM=xterm-256color")
	size := worksheetSize(width, height)
	master, err := pty.StartWithSize(cmd, size)
	if err != nil {
		os.RemoveAll(dir)
		if errors.Is(err, pty.ErrUnsupported) {
			return nil, errors.New("inline PTY unsupported; choose nvim or builtin")
		}
		return nil, errors.New(name + " PTY failed; check editor and terminal")
	}
	t := &worksheetTerminal{name: name, dir: dir, cmd: cmd, master: master, vt: cvt.NewEmulator(int(size.Cols), int(size.Rows)), output: make(chan []byte, 8), done: make(chan struct{})}
	t.vt.SetCallbacks(cvt.Callbacks{
		EnableMode: func(m ansi.Mode) {
			if m == ansi.ModeBracketedPaste {
				t.bracketed = true
			}
		},
		DisableMode: func(m ansi.Mode) {
			if m == ansi.ModeBracketedPaste {
				t.bracketed = false
			}
		},
	})
	t.overflow = make(chan struct{}, 1)
	go t.pumpInput()
	go t.readOutput()
	go func() { cmd.Wait(); close(t.done) }()
	return t, nil
}

// cvt sends terminal replies and input through a synchronous pipe. Keep
// draining it even if the child stops reading. A paste fits in one packet,
// so an overloaded terminal cannot receive a partial bracketed sequence.
func (t *worksheetTerminal) pumpInput() {
	input := make(chan []byte, 128)
	defer close(input)
	go func() {
		for packet := range input {
			select {
			case <-t.done:
				return
			default:
			}
			if _, err := t.master.Write(packet); err != nil {
				return
			}
		}
	}()
	buf := make([]byte, queryfile.MaxBytes+len(ansi.BracketedPasteStart)+len(ansi.BracketedPasteEnd))
	for {
		n, err := t.vt.Read(buf)
		if err != nil {
			return
		}
		select {
		case input <- slices.Clone(buf[:n]):
		default:
			select {
			case t.overflow <- struct{}{}:
			default:
			}
		}
	}
}

func (w *axqlWorkspace) terminalOverflow() <-chan struct{} {
	if w.terminal == nil {
		return nil
	}
	return w.terminal.overflow
}

func (t *worksheetTerminal) readOutput() {
	buf := make([]byte, 4096)
	for {
		n, err := t.master.Read(buf)
		if n > 0 {
			select {
			case t.output <- slices.Clone(buf[:n]):
			case <-t.done:
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (t *worksheetTerminal) close() {
	select {
	case <-t.done:
	default:
		t.cmd.Process.Kill()
		<-t.done
	}
	t.vt.Close()
	t.master.Close()
	if !t.retain {
		os.RemoveAll(t.dir)
	}
}

func (w *axqlWorkspace) terminalOutput() <-chan []byte {
	if w.terminal == nil {
		return nil
	}
	return w.terminal.output
}

func (w *axqlWorkspace) terminalDone() <-chan struct{} {
	if w.terminal == nil || w.ed.inPaste {
		return nil
	}
	return w.terminal.done
}

// Accept only a bounded, regular file inside the private directory. Editors
// can replace it on save; never follow a link to a different document.
func (t *worksheetTerminal) readDraft() (string, int64, error) {
	invalid := errors.New("invalid draft; use plain UTF-8 up to 8192 bytes")
	root, err := os.OpenRoot(t.dir)
	if err != nil {
		return "", 0, invalid
	}
	defer root.Close()
	info, err := root.Lstat(worksheetFile)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, invalid
	}
	f, err := root.Open(worksheetFile)
	if err != nil {
		return "", 0, invalid
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !os.SameFile(st, info) {
		return "", 0, invalid
	}
	// Some editors append LF (or CRLF) when writing an unterminated file.
	// Read one extra byte beyond that allowance to detect actual overflow.
	data, err := io.ReadAll(io.LimitReader(f, queryfile.MaxBytes+3))
	if err != nil || len(data) > queryfile.MaxBytes+2 || !utf8.Valid(data) {
		return "", 0, invalid
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\t", "  ")
	if len(text) == queryfile.MaxBytes+1 {
		text = strings.TrimSuffix(text, "\n")
	}
	if len(text) > queryfile.MaxBytes || text != sanitizeAXQLQueryText(text) {
		return "", 0, invalid
	}
	return text, info.ModTime().UnixNano(), nil
}

// Never replace the previous draft with a failed write, or remove the only
// copy of a recoverable edit. Display just AX's generated directory name.
func (t *worksheetTerminal) recoveryNotice(reason string) string {
	info, err := os.Lstat(filepath.Join(t.dir, worksheetFile))
	if err != nil || !info.Mode().IsRegular() {
		return reason
	}
	t.retain = true
	return "Kept in TMPDIR/" + filepath.Base(t.dir) + " · " + reason
}

func (p *picker) finishWorksheetTerminal() {
	w := &p.axql
	t := w.terminal
	defer t.close()
	w.terminal = nil
	w.ed.enterNormal()
	w.errText, w.errHint, w.ed.errSpan = "", "", nil
	text, editedAt, err := t.readDraft()
	if !t.cmd.ProcessState.Success() {
		w.notice = t.name + " exited with an error; check config · Ctrl-X external"
		if err != nil || text != w.ed.text {
			w.notice = t.recoveryNotice(w.notice)
		}
		return
	}
	w.returnEditor = t.name
	if err != nil {
		w.notice = t.recoveryNotice("Edit rejected: " + err.Error())
		return
	}
	if text != w.ed.text {
		w.ed = newAXQLEditor(text)
		// PTY editors expose no file cursor. Start review at the first byte,
		// never a guessed position in a different statement or a trailing EOL.
		w.ed.cursor = 0
		w.ed.enterNormal()
		p.syncAXQLDraftAt(editedAt)
		base := p.axqlDraftBaseRev
		p.persistAXQLDraft()
		if p.axqlDraftBaseRev == base {
			w.notice = t.recoveryNotice("Not saved; check state permissions and other pickers")
			return
		}
	}
	w.notice = "Review · Ctrl-R run at cursor · i reopen " + t.name
}

func (t *worksheetTerminal) key(e ev) {
	switch e.t {
	case evRune:
		t.vt.SendText(string(e.r))
	case evCtrlC:
		t.vt.SendKey(cvt.KeyPressEvent{Code: 'c', Mod: cvt.ModCtrl})
	case evCtrl:
		if e.r == '@' {
			t.vt.SendText("\x00")
		} else {
			t.vt.SendKey(cvt.KeyPressEvent{Code: e.r, Mod: cvt.ModCtrl})
		}
	default:
		codes := [...]rune{evEnter: cvt.KeyEnter, evShiftEnter: cvt.KeyEnter, evEsc: cvt.KeyEscape, evTab: cvt.KeyTab, evBack: cvt.KeyBackspace,
			evUp: cvt.KeyUp, evDown: cvt.KeyDown, evLeft: cvt.KeyLeft, evRight: cvt.KeyRight, evDelete: cvt.KeyDelete,
			evHome: cvt.KeyHome, evEnd: cvt.KeyEnd, evPgUp: cvt.KeyPgUp, evPgDn: cvt.KeyPgDown}
		if int(e.t) < len(codes) && codes[e.t] != 0 {
			t.vt.SendKey(cvt.KeyPressEvent{Code: codes[e.t]})
		}
	}
}

func (t *worksheetTerminal) mouse(m mouseEvent, rect paneRect) {
	if !rect.contains(m.x, m.y) || m.y == rect.y || m.x == rect.x {
		return
	}
	x, y := m.x-rect.x-1, m.y-rect.y-1
	button := cvt.MouseLeft + cvt.MouseButton(m.button)
	switch m.action {
	case mouseDown:
		t.vt.SendMouse(cvt.MouseClick{X: x, Y: y, Button: button})
	case mouseUp:
		t.vt.SendMouse(cvt.MouseRelease{X: x, Y: y, Button: button})
	case mouseDrag:
		t.vt.SendMouse(cvt.MouseMotion{X: x, Y: y, Button: button})
	case mouseWheel:
		t.vt.SendMouse(cvt.MouseWheel{X: x, Y: y, Button: cvt.MouseWheelUp + cvt.MouseButton(m.button)})
	}
}

func (p *picker) renderWorksheetTerminal(width, height int) []string {
	t := p.axql.terminal
	size := worksheetSize(width, height)
	w, h := int(size.Cols), int(size.Rows)
	if t.vt.Width() != w || t.vt.Height() != h {
		if err := pty.Setsize(t.master, size); err == nil {
			t.vt.Resize(w, h)
		} else {
			p.axql.notice = "Resize failed; save and reopen"
		}
	}
	out := make([]string, height)
	out[0] = p.renderAXQLHeading(width, "")
	pos := t.vt.CursorPosition()
	// Reconstruct from styled cells only. Never relay terminal control strings,
	// hyperlinks, titles or clipboard commands into the picker's terminal.
	for y := range min(height-1, t.vt.Height()) {
		var line strings.Builder
		line.WriteByte(' ')
		var style uv.Style
		for x := range t.vt.Width() {
			c := t.vt.CellAt(x, y)
			if c == nil || c.Width == 0 {
				continue
			}
			next := c.Style
			if pos.X == x && pos.Y == y && !t.vt.CursorHidden() {
				next.Attrs ^= uv.AttrReverse
			}
			if !style.Equal(&next) {
				line.WriteString(next.Diff(&style))
				style = next
			}
			text := c.Content
			if len(text) != 1 || text[0] < ' ' || text[0] >= 127 {
				text = sanitizeAXQLDisplay(text)
			}
			line.WriteString(text)
		}
		if !style.IsZero() {
			line.WriteString("\x1b[0m")
		}
		out[y+1] = view.Fit(line.String(), width)
	}
	return out
}
