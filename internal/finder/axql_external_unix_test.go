//go:build unix

package finder

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/view"
	"github.com/creack/pty"
)

func TestAXQLExternalVimPTY(t *testing.T) {
	if os.Getenv("AX_WORKSHEET_PTY") == "1" {
		p := newAXQLFixture(t, nil, nil).picker
		sc, err := openScreen()
		if err != nil {
			t.Fatal(err)
		}
		defer ShutdownInputForExec()
		defer sc.close()
		p.sc = sc
		// Only the controlling terminal is available for editor I/O.
		in, out, stderr := os.Stdin, os.Stdout, os.Stderr
		null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer null.Close()
		defer func() { os.Stdin, os.Stdout, os.Stderr = in, out, stderr }()
		os.Stdin, os.Stdout, os.Stderr = null, null, null
		openInlineAXQL(p, "SELECT name\nFROM sessions")
		if err := p.runEventLoop(nil, func(Choice) error { t.Fatal("unexpected selection"); return nil }); err != nil {
			t.Fatal(err)
		}
		if sc.cols != 101 || sc.rows != 29 || p.axql.ed.text != "SELECT name\nFROM hosts\n!" || p.axqlResultsActive() {
			t.Fatalf("after return: %dx%d, text %q, results %v", sc.cols, sc.rows, p.axql.ed.text, p.axqlResultsActive())
		}
		return
	}
	if _, err := exec.LookPath("vim"); err != nil {
		t.Skip("Vim not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAXQLExternalVimPTY$")
	cmd.Env = append(os.Environ(), "AX_WORKSHEET_PTY=1", "TERM=xterm-256color", "VIMINIT=", "EXINIT=",
		"VISUAL=vim -N -u NONE -n -i NONE -c 'set laststatus=2 statusline=EDITOR_READY'")
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 32, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	chunks := make(chan string, 8)
	go func() {
		defer close(chunks)
		buf := make([]byte, 8192)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				select {
				case chunks <- string(buf[:n]):
				case <-ctx.Done():
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	drive := func(keys, marker string) string {
		t.Helper()
		if _, err := master.WriteString(keys); err != nil {
			t.Fatal(err)
		}
		var output strings.Builder
		for {
			select {
			case chunk, ok := <-chunks:
				if !ok {
					t.Fatalf("PTY closed before %q: %s", marker, view.StripANSI(output.String()))
				}
				output.WriteString(chunk)
				if strings.Contains(view.StripANSI(output.String()), marker) {
					return output.String()
				}
			case <-ctx.Done():
				t.Fatalf("timeout waiting for %q: %s", marker, view.StripANSI(output.String()))
			}
		}
	}
	drive("", "Ctrl-X editor")
	drive("\x1bV", "[VISUAL]")
	for _, tc := range []struct{ chord, command, status string }{
		{"\x18", ":q!\r", "Worksheet unchanged"},
		{"\x1b[120;5u", ":cq!\r", "editor failed"},
		{"\x1b[27;5;120~", ":call setline(2, 'FROM hosts')\r:wq\r", "Worksheet updated"},
	} {
		out := drive(tc.chord, "EDITOR_READY")
		if !strings.Contains(out, kittyKeyboardPop+modifyOtherKeysOff+screenTeardown) {
			t.Fatal("picker modes not released before Vim")
		}
		if err := pty.Setsize(master, &pty.Winsize{Rows: 29, Cols: 101}); err != nil {
			t.Fatal(err)
		}
		out = drive(tc.command, tc.status)
		for _, want := range []string{screenEnter, mouseReporting, bracketedPasteOn + modifyOtherKeysOn + kittyKeyboardPush} {
			if !strings.Contains(out, want) {
				t.Fatalf("missing terminal restore %q", want)
			}
		}
		if tc.chord != "\x1b[27;5;120~" && !strings.Contains(view.StripANSI(out), "[VISUAL]") {
			t.Fatalf("selection lost: %s", view.StripANSI(out))
		}
	}
	drive("\x1b[200~!\x1b[201~\x1b", "[NORMAL]")
	drive(";q", "PASS")
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
