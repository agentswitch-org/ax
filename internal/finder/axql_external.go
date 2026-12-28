package finder

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"

	"github.com/agentswitch-org/ax/internal/queryfile"
)

var errEditorTerminalLost = errors.New("editor terminal no longer owned by picker")

func (p *picker) editAXQLExternally() bool {
	s := p.sc
	if s == nil || s.tty == nil || s.out == nil {
		p.axql.notice = "No terminal for editor; edit inline"
		return false
	}
	ctx, stop := signal.NotifyContext(context.Background(), terminalExitSignals...)
	defer stop()
	edited, err := queryfile.Edit(ctx, "worksheet", p.axql.ed.text, func(cmd *exec.Cmd) error {
		// Use the controlling terminal even if stdin/stdout are redirected.
		// Open before handing off: suspend closes and joins the picker reader.
		tty, err := openTTY()
		if err != nil {
			return errors.New("no controlling terminal; edit inline")
		}
		defer tty.Close()
		// The foreground editor handles Ctrl-C. Do not let the same signal
		// terminate AX or leave a private worksheet behind.
		interrupt := make(chan os.Signal, 1)
		signal.Notify(interrupt, os.Interrupt)
		defer signal.Stop(interrupt)
		p.stopHold()
		p.axql.pendingEvs = nil
		old := s.old
		if !s.suspend() {
			return errInputReaderBusy
		}
		cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, s.out, s.out
		err = runTerminalEditor(cmd, tty)
		// Restore even if the editor died in raw mode, but never change a
		// terminal another job has taken over.
		if !errors.Is(err, errEditorTerminalLost) {
			restoreInput(tty, old)
		}
		return err
	})
	if ctx.Err() != nil || errors.Is(err, errEditorTerminalLost) {
		return true
	}
	if s.tty == nil {
		if resumeErr := s.resume(); resumeErr != nil {
			fmt.Fprintln(os.Stderr, "ax: restore picker:", resumeErr)
			return true
		}
		p.syncAXQLEditorModes()
		if p.axqlResultsActive() {
			p.syncAXQLPreview()
		}
	}
	if err != nil {
		p.axql.notice = ""
		p.axql.errText = sanitizeAXQLDisplay(err.Error())
		p.axql.errHint = "Keep editing inline or set VISUAL or EDITOR"
		return false
	}
	p.applyAXQLExternalEdit(edited)
	return false
}

func (p *picker) applyAXQLExternalEdit(edited string) {
	ed := &p.axql.ed
	text := sanitizeAXQLQueryText(edited)
	if text == ed.text || strings.TrimSpace(text) == "" {
		p.axql.notice = "Worksheet unchanged"
		return
	}
	// Tabs expand in the inline editor, so check the normalized size too.
	if len(text) > ed.maxBytes() {
		p.axql.notice = fmt.Sprintf("Edit rejected: exceeds %d bytes", ed.maxBytes())
		return
	}
	ed.text, ed.cursor, ed.errSpan = text, clampByteCursor(text, ed.cursor), nil
	ed.enterInsert()
	p.axql.invalidatePendingOnEdit()
	p.syncAXQLDraft()
	p.axql.errText, p.axql.errHint = "", ""
	p.axql.notice = "Worksheet updated; not run or saved"
}
