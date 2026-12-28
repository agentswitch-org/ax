//go:build darwin || linux

package broker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"charm.land/cvt"
	"github.com/charmbracelet/x/ansi"
	"github.com/creack/pty"
	"golang.org/x/term"
)

func termLine(term *cvt.Emulator, y int) string {
	lines := strings.Split(term.String(), "\n")
	if y < 0 || y >= len(lines) {
		return ""
	}
	return lines[y]
}

func TestRenderPassiveVerticalMinimalPanNoED2(t *testing.T) {
	// Reproduces real OMP 19.8.6 + tmux 3.8: passive 165x50 watching 269x78
	// canonical as output grows and the editing prompt moves past row 49.
	// Vertical pan must step minimally (row 49 stays at 49, never jumping to
	// 37 or 41 via 3/4 follow) and must never emit ED2 on pan.
	d := newDisplay(269, 78)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 269, Rows: 78}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)

	passive, err := d.join(nil, 1, request{Viewport: true, Cols: 165, Rows: 50}, nil)
	if err != nil {
		t.Fatal(err)
	}
	term := cvt.NewEmulator(165, 50)
	defer term.Close()
	term.Write(nextPaint(t, passive))

	// Grow conversation rows so the editing prompt advances from row 45 to 77.
	for promptRow := 45; promptRow <= 77; promptRow++ {
		var frame bytes.Buffer
		frame.WriteString(ansi.SetModeSynchronizedOutput)
		frame.WriteString("\x1b[?25l\x1b[H")
		for y := range promptRow {
			fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[Klog line %02d %s", y+1, y, strings.Repeat("x", 180))
		}
		fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[Kprompt> draft-%02d\x1b[?25h", promptRow+1, promptRow)
		frame.WriteString(ansi.ResetModeSynchronizedOutput)

		d.output(frame.Bytes())
		nextPaint(t, owner)
		out := nextPaint(t, passive)
		if bytes.Contains(out, []byte("\x1b[2J")) {
			t.Fatalf("promptRow=%d: vertical pan emitted ED2: %q", promptRow, out)
		}
		term.Write(out)

		wantOriginY := max(0, promptRow-49)
		if passive.origin.Y != wantOriginY || passive.origin.X != 0 {
			t.Fatalf("promptRow=%d: origin=%v, want (0,%d)", promptRow, passive.origin, wantOriginY)
		}
		wantScreenRow := min(promptRow, 49)
		if got := term.CursorPosition().Y; got != wantScreenRow {
			t.Fatalf("promptRow=%d: screen cursor row=%d, want %d (jumped)", promptRow, got, wantScreenRow)
		}
		if line := strings.TrimSpace(termLine(term, wantScreenRow)); line != fmt.Sprintf("prompt> draft-%02d", promptRow) {
			t.Fatalf("promptRow=%d: screen row %d=%q", promptRow, wantScreenRow, line)
		}
		if first := strings.TrimSpace(termLine(term, 0)); !strings.HasPrefix(first, fmt.Sprintf("log line %02d ", wantOriginY)) {
			t.Fatalf("promptRow=%d: top visible row=%q, want prefix log line %02d", promptRow, first, wantOriginY)
		}
	}
}

func TestRenderPassive239x65HiddenCursorAndPrimaryPassthrough(t *testing.T) {
	// Matches active 239x65 iTerm/tmux alongside 269x78 Rex attachments:
	// 1) As passive 239x65 viewing 269x78, wide updates with hidden cursor
	//    parked far right or jumping left/vertically must not pan or flash.
	// 2) As primary 239x65 with 269x78 passive, raw OMP frames pass straight
	//    through verbatim.
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(269, 78)
	defer d.vt.Close()
	rex, err := d.join(nil, 1, request{Viewport: true, Cols: 269, Rows: 78}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, rex)

	// Populate 78 rows with wide OMP-style content and a visible prompt at row 75.
	var init bytes.Buffer
	init.WriteString(ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[H")
	for y := range 75 {
		fmt.Fprintf(&init, "\x1b[%d;1H\x1b[Kleft-%02d %s right-%02d", y+1, y, strings.Repeat(".", 240), y)
	}
	init.WriteString("\x1b[76;1H\x1b[Kprompt> hello\x1b[77;1H\x1b[K" + strings.Repeat("-", 269))
	init.WriteString("\x1b[78;1H\x1b[Kstatus-left" + strings.Repeat(" ", 240) + "status-right")
	init.WriteString("\x1b[76;14H\x1b[?25h" + ansi.ResetModeSynchronizedOutput)
	d.output(init.Bytes())
	nextPaint(t, rex)

	iterm, err := d.join(nil, 1, request{Viewport: true, Cols: 239, Rows: 65}, master)
	if err != nil {
		t.Fatal(err)
	}
	screen := cvt.NewEmulator(239, 65)
	defer screen.Close()
	screen.Write(nextPaint(t, iterm))
	startOrigin := iterm.origin
	if startOrigin.X != 0 || !strings.Contains(termLine(screen, 64), "status-left") ||
		!strings.Contains(termLine(screen, 62), "prompt> hello") {
		t.Fatalf("initial crop clipped prompt or status: origin=%v", startOrigin)
	}

	// Wide updates with hidden cursor parked far right (col 269), jumping to
	// left (col 1) and row 1, then toggling visible back at the prompt.
	updates := []string{
		ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[78;260Htick1\x1b[78;269H" + ansi.ResetModeSynchronizedOutput,
		ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[1;1H\x1b[78;1H" + ansi.ResetModeSynchronizedOutput,
		ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[70;1H\x1b[Kleft-69 spin\x1b[70;269H" + ansi.ResetModeSynchronizedOutput,
		ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[20;269H\x1b[76;14H\x1b[?25h" + ansi.ResetModeSynchronizedOutput,
	}
	for i, chunk := range updates {
		d.output([]byte(chunk))
		if got := string(nextPaint(t, rex)); got != chunk {
			t.Fatalf("update %d: primary rex altered raw bytes", i)
		}
		if iterm.out.count == 0 {
			continue
		}
		out := nextPaint(t, iterm)
		if bytes.Contains(out, []byte("\x1b[2J")) {
			t.Fatalf("update %d: passive 239x65 emitted ED2: %q", i, out)
		}
		screen.Write(out)
		if iterm.origin != startOrigin {
			t.Fatalf("update %d: passive 239x65 jumped from %v to %v", i, startOrigin, iterm.origin)
		}
	}
	// Hidden-cursor-only movement off-viewport must emit no frame at all.
	d.output([]byte("\x1b[?25l"))
	nextPaint(t, rex)
	if iterm.out.count > 0 {
		screen.Write(nextPaint(t, iterm))
	}
	d.output([]byte("\x1b[1;269H\x1b[78;1H\x1b[40;250H"))
	nextPaint(t, rex)
	if iterm.out.count != 0 {
		t.Fatalf("hidden cursor movement emitted spurious frame: %q", nextPaint(t, iterm))
	}

	// Activate 239x65 as primary owner: raw passthrough must be verbatim.
	if err := d.activate(iterm, master); err != nil {
		t.Fatal(err)
	}
	nextPaint(t, iterm)
	nextPaint(t, rex)
	if ws, err := pty.GetsizeFull(slave); err != nil || ws.Cols != 239 || ws.Rows != 65 {
		t.Fatalf("PTY did not resize to primary 239x65: %+v, %v", ws, err)
	}
	rawFrame := ansi.SetModeSynchronizedOutput + "\x1b[?25l\x1b[65;1H\x1b[Kprompt> primary-239x65\x1b[6n\x1b[?25h" + ansi.ResetModeSynchronizedOutput
	d.output([]byte(rawFrame))
	if got := string(nextPaint(t, iterm)); got != rawFrame {
		t.Fatalf("primary 239x65 did not receive raw passthrough: got %q, want %q", got, rawFrame)
	}
	rexFrame := nextPaint(t, rex)
	if bytes.Contains(rexFrame, []byte("\x1b[6n")) || !bytes.Contains(rexFrame, []byte("primary-239x65")) {
		t.Fatalf("passive 269x78 projection invalid: %q", rexFrame)
	}
}

func TestRenderHiddenCursorGrowthAndPanWithoutED2(t *testing.T) {
	d := newDisplay(120, 40)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 120, Rows: 40}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)
	small, err := d.join(nil, 1, request{Viewport: true, Cols: 60, Rows: 20}, nil)
	if err != nil {
		t.Fatal(err)
	}
	term := cvt.NewEmulator(60, 20)
	defer term.Close()
	term.Write(nextPaint(t, small))

	// Hide cursor and stream rows 0..29: viewport must pan smoothly downward
	// without ED2, then stay anchored when hidden cursor returns to (0,0).
	d.output([]byte("\x1b[?25l"))
	nextPaint(t, owner)
	if small.out.count > 0 {
		term.Write(nextPaint(t, small))
	}
	for y := range 30 {
		d.output([]byte(fmt.Sprintf("\x1b[%d;1Hrow-%02d", y+1, y)))
		nextPaint(t, owner)
		out := nextPaint(t, small)
		if bytes.Contains(out, []byte("\x1b[2J")) {
			t.Fatalf("row %d: hidden growth emitted ED2: %q", y, out)
		}
		term.Write(out)
	}
	if small.origin.Y != 10 || small.origin.X != 0 {
		t.Fatalf("after hidden growth origin=%v, want (0,10)", small.origin)
	}
	if !strings.Contains(termLine(term, 19), "row-29") {
		t.Fatalf("bottom row missing after hidden growth: %q", termLine(term, 19))
	}

	// Visible cursor excursions to the far right or top-left must NOT pan or
	// shake a passive physical viewport (stay left-anchored at origin (0,10)).
	// Web/legacy (!viewport) projections still pan horizontally/vertically
	// without emitting ED2.
	legacy := attachGrid(t, d, nil, 60, 20)
	legacyTerm := cvt.NewEmulator(60, 20)
	defer legacyTerm.Close()
	legacyTerm.Write(nextPaint(t, legacy))

	d.output([]byte("\x1b[30;100Htail\x1b[?25h"))
	nextPaint(t, owner)
	if small.out.count != 0 {
		out := nextPaint(t, small)
		if bytes.Contains(out, []byte("\x1b[2J")) {
			t.Fatalf("passive viewport emitted ED2: %q", out)
		}
		term.Write(out)
	}
	if small.origin.X != 0 || small.origin.Y != 10 {
		t.Fatalf("passive viewport jumped on visible cursor excursion: origin=%v, want (0,10)", small.origin)
	}
	out := nextPaint(t, legacy)
	if bytes.Contains(out, []byte("\x1b[2J")) {
		t.Fatalf("horizontal pan emitted ED2: %q", out)
	}
	legacyTerm.Write(out)
	if legacy.origin.X == 0 || !strings.Contains(legacyTerm.String(), "tail") {
		t.Fatalf("legacy projection did not pan horizontally: origin=%v, grid=%q", legacy.origin, legacyTerm.String())
	}

	d.output([]byte("\x1b[1;1H"))
	nextPaint(t, owner)
	if small.out.count != 0 {
		out = nextPaint(t, small)
		if bytes.Contains(out, []byte("\x1b[2J")) {
			t.Fatalf("passive viewport emitted ED2: %q", out)
		}
		term.Write(out)
	}
	if small.origin.X != 0 || small.origin.Y != 10 {
		t.Fatalf("passive viewport shook vertically on visible cursor sweep: origin=%v, want (0,10)", small.origin)
	}
	out = nextPaint(t, legacy)
	if bytes.Contains(out, []byte("\x1b[2J")) {
		t.Fatalf("pan back to top-left emitted ED2: %q", out)
	}
	legacyTerm.Write(out)
	if legacy.origin.X != 0 || legacy.origin.Y != 0 {
		t.Fatalf("legacy projection did not return to (0,0): %v", legacy.origin)
	}
	if !strings.Contains(termLine(legacyTerm, 0), "row-00") || strings.Contains(legacyTerm.String(), "tail") {
		t.Fatalf("stale cells after pan without ED2: %q", legacyTerm.String())
	}
}

func TestRenderPrimaryResizeGrowHistoryAndLegacy(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(165, 50)
	defer d.vt.Close()
	primary, err := d.join(nil, 1, request{Viewport: true, Cols: 165, Rows: 50}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, primary)

	// Populate history + prompt at bottom row 49 (1-based 50).
	var buf bytes.Buffer
	for i := range 90 {
		fmt.Fprintf(&buf, "hist-%03d\r\n", i)
	}
	buf.WriteString("\x1b[50;1Hprompt> draft-49")
	d.output(buf.Bytes())
	nextPaint(t, primary)

	// 1. Live primary grows 165x50 -> 239x65 (including mid-sync): must resize
	// PTY without emitting a synthetic ED2 snapshot of stale row 49 or setting
	// v.pending.
	d.output([]byte(ansi.SetModeSynchronizedOutput + "\x1b[50;1H\x1b[Kprompt> in-flight"))
	nextPaint(t, primary)
	if err := d.resize(primary, master, 239, 65); err != nil {
		t.Fatal(err)
	}
	if primary.out.count != 0 {
		t.Fatalf("live primary grow emitted stale snapshot: %q", nextPaint(t, primary))
	}
	if primary.pending {
		t.Fatal("live primary grow marked viewer pending mid-sync")
	}
	if ws, err := pty.GetsizeFull(slave); err != nil || ws.Cols != 239 || ws.Rows != 65 {
		t.Fatalf("PTY not resized to 239x65: %+v, %v", ws, err)
	}
	endChunk := "\x1b[65;1H\x1b[Kprompt> draft-64" + ansi.ResetModeSynchronizedOutput
	d.output([]byte(endChunk))
	if got := string(nextPaint(t, primary)); got != endChunk {
		t.Fatalf("primary did not preserve raw stream across grow: got %q, want %q", got, endChunk)
	}

	// 2. Primary scrolled into history: resize while STILL scrolled must redraw
	// reflowed history (not be suppressed by the live primary resize skip).
	d.scroll(primary, 20)
	firstHist := nextPaint(t, primary)
	if bytes.Contains(firstHist, []byte("\x1b[2J")) {
		t.Fatalf("history paint emitted ED2: %q", firstHist)
	}
	if primary.history == nil {
		t.Fatal("expected primary to remain scrolled in history")
	}
	if err := d.resize(primary, master, 120, 40); err != nil {
		t.Fatal(err)
	}
	if primary.history == nil {
		t.Fatal("expected primary to stay scrolled after shrink")
	}
	if primary.out.count == 0 {
		t.Fatal("resizing primary while still scrolled suppressed history redraw")
	}
	reflowed := nextPaint(t, primary)
	if bytes.Contains(reflowed, []byte("\x1b[2J")) {
		t.Fatalf("history resize emitted ED2: %q", reflowed)
	}

	// 3. Primary scrolled near bottom: growing tall enough exits history back
	// to live and must paint live.
	d.scroll(primary, -18)
	if primary.out.count > 0 {
		nextPaint(t, primary)
	}
	if primary.history == nil {
		t.Fatal("expected primary still slightly scrolled")
	}
	if err := d.resize(primary, master, 200, 120); err != nil {
		t.Fatal(err)
	}
	if primary.history != nil {
		t.Fatal("expected grow resize to exit history")
	}
	if primary.out.count == 0 {
		t.Fatal("primary resize exiting history did not refresh live screen")
	}
	liveFrame := nextPaint(t, primary)
	if !bytes.Contains(liveFrame, []byte("prompt> draft-64")) {
		t.Fatalf("exiting history lost live draft: %q", liveFrame)
	}

	// 4. Legacy primary (!viewport): resize remains silent (no synthetic paint),
	// promotion still refreshes.
	dl := newDisplay(80, 24)
	defer dl.vt.Close()
	legacy, err := dl.join(nil, 0, request{Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, legacy)
	if err := dl.resize(legacy, master, 100, 30); err != nil {
		t.Fatal(err)
	}
	if legacy.out.count != 0 {
		t.Fatalf("legacy primary resize emitted unexpected frame: %q", nextPaint(t, legacy))
	}
}

func TestRenderScrollNoOpAndSingleActivateRefresh(t *testing.T) {
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer master.Close()
	defer slave.Close()

	d := newDisplay(80, 24)
	defer d.vt.Close()
	owner, err := d.join(nil, 1, request{Viewport: true, Cols: 80, Rows: 24}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, owner)

	// No scrollback yet: live, wheel-down, and wheel-up must all be no-ops.
	d.scroll(owner, 0)
	d.scroll(owner, -3)
	d.scroll(owner, 3)
	if owner.out.count != 0 {
		t.Fatalf("no-op scroll emitted frame: %q", nextPaint(t, owner))
	}

	var buf bytes.Buffer
	for i := range 40 {
		fmt.Fprintf(&buf, "line-%02d\r\n", i)
	}
	d.output(buf.Bytes())
	nextPaint(t, owner)

	// Scroll to top of history, then scroll up again -> second bump is a no-op.
	d.scroll(owner, 100)
	hist := nextPaint(t, owner)
	if bytes.Contains(hist, []byte("\x1b[2J")) {
		t.Fatalf("paintHistory emitted ED2: %q", hist)
	}
	d.scroll(owner, 3)
	if owner.out.count != 0 {
		t.Fatalf("scroll past top of history emitted redundant frame: %q", nextPaint(t, owner))
	}
	d.scroll(owner, 0)
	nextPaint(t, owner)
	d.scroll(owner, 0)
	if owner.out.count != 0 {
		t.Fatalf("live op when already live emitted redundant frame: %q", nextPaint(t, owner))
	}

	// Typing while scrolled on a smaller passive viewer must activate and
	// refresh only once (not twice).
	small, err := d.join(nil, 1, request{Viewport: true, Cols: 60, Rows: 20}, master)
	if err != nil {
		t.Fatal(err)
	}
	nextPaint(t, small)
	d.scroll(small, 5)
	nextPaint(t, small)
	if _, err := d.input(small, master, request{Op: "write", Data: []byte("a")}, true); err != nil {
		t.Fatal(err)
	}
	if small.out.count != 1 {
		t.Fatalf("expected 1 refresh on scrolled passive activate, got %d", small.out.count)
	}
}

func TestRenderRealTmuxPassiveGrowthAndPrimaryGrow(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	// Grow synchronized output, then pin the prompt to the bottom on resize.
	script := `
stty -echo
pad=$(printf '%*s' 180 '' | tr ' ' '=')
draw_grow() {
  local p=$1
  printf '\033[?2026h\033[?25l\033[H'
  local r=1
  while [ "$r" -lt "$p" ]; do
    printf '\033[%d;1H\033[Krow-%02d %s' "$r" "$r" "$pad"
    r=$((r + 1))
  done
  printf '\033[%d;1H\033[Kprompt> draft-%02d\033[?25h\033[?2026l' "$p" "$p"
}
draw_bottom() {
  local sz=$(stty size)
  local r=$(printf '%s' "$sz" | awk '{print $1}')
  local c=$(printf '%s' "$sz" | awk '{print $2}')
  printf '\033[?2026h\033[?25l'
  local i=1
  while [ "$i" -lt "$r" ]; do
    printf '\033[%d;1H\033[K' "$i"
    i=$((i + 1))
  done
  printf '\033[%d;1H\033[Kprompt> sized-%dx%d\033[?25h\033[?2026l' "$r" "$c" "$r"
}
trap 'draw_bottom' WINCH
printf 'READY\r\n'
while IFS= read -r cmd; do
  case "$cmd" in
    step:*) draw_grow "${cmd#step:}" ;;
    size) draw_bottom ;;
    quit) exit 0 ;;
  esac
done
`
	spec := isolate(t)
	spec.Cols, spec.Rows = 269, 78
	spec.Argv = []string{"sh", "-c", script}
	inst := start(t, spec)

	cleanEnv := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "AX_TEST_HELPER=1", "TERM=xterm-256color")

	// Primary 269x78 Rex-sized native viewer started directly at 269x78 to avoid
	// an asynchronous 80x24 -> 269x78 startup SIGWINCH racing with tmux attach.
	rexCmd := exec.CommandContext(t.Context(), os.Args[0], "__ax_view", inst.ID, inst.RunID)
	rexCmd.Env = append(append([]string(nil), cleanEnv...), "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	rexTTY, err := pty.StartWithSize(rexCmd, &pty.Winsize{Cols: 269, Rows: 78})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = rexTTY.Close()
		if rexCmd.ProcessState == nil && rexCmd.Process != nil {
			_ = rexCmd.Process.Kill()
			_ = rexCmd.Wait()
		}
	})
	until(t, rexTTY, "READY")

	// Start tmux and attach the 165x51 client (165x50 pane + 1-row status) before
	// launching the passive viewer so attach-time focus-in (\x1b[I) and client
	// sizing settle before the viewer joins as a genuine passive secondary.
	mk := exec.CommandContext(t.Context(), tmuxPath, "-f", "/dev/null", "-S", sock,
		"new-session", "-d", "-x", "165", "-y", "50", "-s", "t", "/bin/sh", "-c", "sleep 30")
	mk.Env = cleanEnv
	if out, err := mk.CombinedOutput(); err != nil {
		t.Fatalf("tmux new-session failed: %v (%s)", err, out)
	}

	// Attach a real throwaway client PTY to tmux so tmux actively renders.
	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "t")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 165, Rows: 51})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		_ = attach.Process.Kill()
		_ = attach.Wait()
	})
	go io.Copy(io.Discard, clientTTY)

	tmuxOut := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), tmuxPath, append([]string{"-S", sock}, args...)...)
		cmd.Env = cleanEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, out)
		}
		return string(out)
	}

	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("list-clients")) != "" &&
			strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "t:0.0", "#{pane_width}x#{pane_height}")) == "165x50"
	})
	tmuxOut("respawn-pane", "-k", "-t", "t:0.0", os.Args[0], "viewer", inst.ID, inst.RunID)

	eventually(t, func() bool {
		info, ok := Lookup(inst.ID)
		return ok && len(info.Clients) == 2 &&
			strings.Contains(tmuxOut("capture-pane", "-p", "-t", "t:0.0"), "READY")
	})

	historySize := func() int {
		t.Helper()
		text := strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "t:0.0", "#{history_size}"))
		n, err := strconv.Atoi(text)
		if err != nil {
			t.Fatalf("invalid tmux history size %q: %v", text, err)
		}
		return n
	}
	// Measure only the active redraws, not tmux's initial client attachment.
	before := historySize()
	for p := 48; p <= 65; p++ {
		if err := Send(t.Context(), inst.ID, inst.RunID, fmt.Sprintf("step:%d\n", p), false, false); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("prompt> draft-%02d", p)
		until(t, rexTTY, want)
		var captured string
		eventually(t, func() bool {
			captured = tmuxOut("capture-pane", "-p", "-t", "t:0.0")
			return strings.Contains(captured, want)
		})
		lines := strings.Split(strings.TrimSuffix(captured, "\n"), "\n")
		promptIdx := -1
		for idx, l := range lines {
			if strings.Contains(l, want) {
				promptIdx = idx
				break
			}
		}
		wantIdx := min(p-1, 49)
		if promptIdx != wantIdx {
			t.Fatalf("step %d: tmux pane prompt row=%d, want %d (jumped/clipped)", p, promptIdx, wantIdx)
		}
	}
	if after := historySize(); after != before {
		t.Fatalf("passive redraws polluted tmux scrollback: before=%d after=%d", before, after)
	}

	// Phase 2: Activate tmux pane as 165x50 primary, then grow tmux pane
	// 165x50 -> 239x65 (window 239x66 with status bar). Verify SIGWINCH redraws
	// cleanly at 239x65 bottom row 64 without ED2 scrollback growth.
	tmuxOut("send-keys", "-t", "t:0.0", "size", "Enter")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "t:0.0"), "prompt> sized-165x50")
	})
	before = historySize()
	if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 239, Rows: 66}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "t:0.0", "#{pane_width}x#{pane_height}")) == "239x65"
	})
	var grown string
	eventually(t, func() bool {
		grown = tmuxOut("capture-pane", "-p", "-t", "t:0.0")
		return strings.Contains(grown, "prompt> sized-239x65")
	})
	grownLines := strings.Split(strings.TrimSuffix(grown, "\n"), "\n")
	if len(grownLines) != 65 || !strings.Contains(grownLines[64], "prompt> sized-239x65") {
		t.Fatalf("grown 239x65 pane missing bottom prompt at row 64 (lines=%d): last=%q", len(grownLines), grownLines[len(grownLines)-1])
	}
	if after := historySize(); after > before {
		t.Fatalf("primary grow polluted tmux scrollback: before=%d after=%d", before, after)
	}

	// Cleanup viewers cleanly.
	_ = Send(t.Context(), inst.ID, inst.RunID, "quit\n", false, false)
	rexTTY.WriteString("\x1d")
	drainViewer(t, rexCmd, rexTTY, true)
}

func runBurstHarness() int {
	fd := int(os.Stdin.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return 1
	}
	defer term.Restore(fd, old)

	writeAll := func(b []byte) {
		for len(b) > 0 {
			n, err := os.Stdout.Write(b)
			if err != nil {
				return
			}
			b = b[n:]
		}
	}
	pad := strings.Repeat("-", 165)
	redrawBig := func(tag string) {
		c, r, _ := term.GetSize(fd)
		var buf bytes.Buffer
		buf.WriteString("\x1b[?2026h\x1b[?25l\x1b[2J\x1b[H")
		line := fmt.Sprintf("\x1b[38;2;180;210;255m| [%s %dx%d] %s \x1b[38;2;130;230;170mworker-output\x1b[0m\r\n", tag, c, r, pad)
		// ~225 B * 8000 ~= 1.8 MiB (well above the old 544 KiB Darwin / 1 MiB raw cliffs)
		for range 8000 {
			buf.WriteString(line)
		}
		fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[Kprompt> %s %dx%d\x1b[?25h\x1b[?2026l", r, tag, c, r)
		writeAll(buf.Bytes())
	}
	burstNoSync := func() {
		c, r, _ := term.GetSize(fd)
		for f := 1; f <= 90; f++ {
			var buf bytes.Buffer
			buf.WriteString("\x1b[?25l\x1b[H")
			for y := 1; y <= 12; y++ {
				fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[K\x1b[38;2;150;220;255mburst-%03d-%02d %s\x1b[0m", y, f, y, pad)
			}
			fmt.Fprintf(&buf, "\x1b[%d;1H\x1b[Kprompt> burst-%03d %dx%d\x1b[?25h", r, f, c, r)
			writeAll(buf.Bytes())
		}
	}

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)
	lastCols, _, _ := term.GetSize(fd)
	writeAll([]byte("\x1b[?2004h\x1b[?1004h\x1b[?2026h\x1b[Hprompt> READY\x1b[?2026l"))

	cmds := make(chan []byte, 8)
	go func() {
		defer close(cmds)
		var b [4096]byte
		for {
			n, err := os.Stdin.Read(b[:])
			if n > 0 {
				cmds <- bytes.Clone(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	var pending []byte
	for {
		select {
		case <-winch:
			c, _, _ := term.GetSize(fd)
			if c > 0 && c != lastCols {
				lastCols = c
				redrawBig("winch")
			}
		case chunk, ok := <-cmds:
			if !ok {
				return 0
			}
			pending = append(pending, chunk...)
			switch {
			case bytes.Contains(pending, []byte("BURST")):
				pending = pending[:0]
				burstNoSync()
			case bytes.Contains(pending, []byte("PING")):
				pending = pending[:0]
				c, r, _ := term.GetSize(fd)
				writeAll([]byte(fmt.Sprintf("\x1b[?2026h\x1b[%d;1H\x1b[Kprompt> PONG-%dx%d\x1b[?2026l", r, c, r)))
			case bytes.Contains(pending, []byte("QUIT")):
				return 0
			case len(pending) > 1024:
				pending = pending[len(pending)-256:]
			}
		}
	}
}

func TestRenderRealTmuxFocusClickAndBurstStability(t *testing.T) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux not installed")
	}
	sockDir, err := os.MkdirTemp("/tmp", "ax-tm-stab-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	t.Cleanup(func() {
		_ = exec.Command(tmuxPath, "-S", sock, "kill-server").Run()
	})

	spec := isolate(t)
	spec.Cols, spec.Rows = 269, 78
	spec.Argv = []string{os.Args[0], "burst-harness"}
	inst := start(t, spec)

	startViewer := func(cols, rows uint16, extraEnv ...string) (*exec.Cmd, *os.File) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
		cmd.Env = append(os.Environ(), extraEnv...)
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd, f
	}
	rexCmd, rexTTY := startViewer(269, 78, "TERM_PROGRAM=rex", "OSC7577_TOKEN=")
	until(t, rexTTY, "READY")

	ternCmd, ternTTY := startViewer(210, 59, "TERM_PROGRAM=tern", "OSC7577_TOKEN=")
	until(t, ternTTY, "READY")
	drainCtx := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, rexTTY)
		close(drainCtx)
	}()
	go func() { _, _ = io.Copy(io.Discard, ternTTY) }()

	cleanEnv := make([]string, 0, len(os.Environ())+5)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "TMUX=") || strings.HasPrefix(kv, "TMUX_PANE=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cleanEnv = append(cleanEnv, "AX_TEST_HELPER=1", "TERM=xterm-256color", "LANG=en_US.UTF-8", "LC_ALL=en_US.UTF-8")

	tmuxOut := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), tmuxPath, append([]string{"-S", sock}, args...)...)
		cmd.Env = cleanEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v failed: %v (%s)", args, err, out)
		}
		return string(out)
	}

	// Window 0: unrelated empty shell; attach and blur the tmux client first so
	// attach-time focus-in settles on window 0 before window 1 joins as a passive
	// viewer while Rex (269x78) holds initial geometry.
	tmuxOut("-f", "/dev/null", "new-session", "-d", "-x", "239", "-y", "66", "-s", "main", "/bin/sh", "-c", "sleep 60")
	tmuxOut("set-option", "-g", "focus-events", "on")
	tmuxOut("set-option", "-g", "mouse", "on")
	tmuxOut("set-option", "-g", "status-position", "top")
	tmuxOut("set-option", "-g", "remain-on-exit", "on")
	errLog := filepath.Join(sockDir, "viewer.err")

	attach := exec.CommandContext(t.Context(), tmuxPath, "-S", sock, "attach-session", "-t", "main")
	attach.Env = cleanEnv
	clientTTY, err := pty.StartWithSize(attach, &pty.Winsize{Cols: 239, Rows: 66})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientTTY.Close()
		_ = attach.Process.Kill()
		_ = attach.Wait()
	})
	go io.Copy(io.Discard, clientTTY)

	clientFocused := func() (attached, focused bool) {
		flags := strings.TrimSpace(tmuxOut("list-clients", "-F", "#{client_flags}"))
		if flags == "" {
			return false, false
		}
		return true, strings.Contains(flags, "focused")
	}
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && focused
	})
	_, _ = clientTTY.WriteString("\x1b[O")
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && !focused
	})

	tmuxOut("new-window", "-t", "main:", "/bin/sh", "-c",
		fmt.Sprintf("exec %q viewer %q %q 2>%q", os.Args[0], inst.ID, inst.RunID, errLog))

	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "main:1.0"), "READY")
	})
	eventually(t, func() bool {
		info, ok := Lookup(inst.ID)
		return ok && len(info.Clients) == 3
	})

	assertAlive := func(stage string) {
		t.Helper()
		st := strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "main:1.0", "#{pane_dead}:#{pane_dead_status}"))
		if st != "0:" {
			errTxt, _ := os.ReadFile(errLog)
			t.Fatalf("%s: tmux viewer died (%s), stderr=%q", stage, st, string(errTxt))
		}
		info, ok := Lookup(inst.ID)
		if !ok || len(info.Clients) != 3 {
			t.Fatalf("%s: expected 3 connected viewers, got ok=%v clients=%v", stage, ok, info.Clients)
		}
	}

	// 1. With iTerm/tmux blurred, secondary Tern resizes while Rex (269x78)
	// emits a 90-frame non-sync burst, then focus returns to iTerm/tmux.
	_, _ = rexTTY.WriteString("BURST\n")
	if err := pty.Setsize(ternTTY, &pty.Winsize{Cols: 200, Rows: 55}); err != nil {
		t.Fatal(err)
	}
	if err := pty.Setsize(ternTTY, &pty.Winsize{Cols: 210, Rows: 59}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "main:1.0"), "prompt> burst-090 269x78")
	})
	_, _ = clientTTY.WriteString("\x1b[I")
	eventually(t, func() bool {
		attached, focused := clientFocused()
		return attached && focused
	})
	assertAlive("after focus-out, burst, resize, focus-in")

	// 2. Passive mouse click press + release in iTerm/tmux must NOT trigger
	// SIGWINCH; then genuine focused native resize (239x66 -> 238x66) triggers
	// SIGWINCH 269->238 and a ~2.5 MiB full history redraw cleanly.
	_, _ = clientTTY.WriteString("\x1b[<0;100;30M")
	_, _ = clientTTY.WriteString("\x1b[<0;100;30m")
	time.Sleep(150 * time.Millisecond)
	if cap := tmuxOut("capture-pane", "-p", "-t", "main:1.0"); strings.Contains(cap, "prompt> winch ") {
		t.Fatalf("passive mouse click triggered unexpected SIGWINCH redraw: %q", cap)
	}
	assertAlive("after passive mouse click")

	if err := pty.Setsize(clientTTY, &pty.Winsize{Cols: 238, Rows: 66}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(tmuxOut("capture-pane", "-p", "-t", "main:1.0"), "prompt> winch 238x65"); {
		if time.Now().After(deadline) {
			errTxt, _ := os.ReadFile(errLog)
			cap := tmuxOut("capture-pane", "-p", "-t", "main:1.0")
			lines := strings.Split(strings.TrimRight(cap, "\n"), "\n")
			last := ""
			if len(lines) > 0 {
				last = lines[len(lines)-1]
			}
			t.Fatalf("timeout waiting for 2.5 MiB winch redraw; pane=%q last=%q stderr=%q",
				strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "main:1.0", "#{pane_dead}:#{pane_dead_status}:#{mouse_any_flag}:#{mouse_sgr_flag}")), last, string(errTxt))
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertAlive("after focused resize + 2.5 MiB SIGWINCH redraw")

	// 3. Confirm tmux viewer remains interactive after the burst.
	_, _ = clientTTY.WriteString("PING\n")
	eventually(t, func() bool {
		return strings.Contains(tmuxOut("capture-pane", "-p", "-t", "main:1.0"), "PONG-238x65")
	})
	assertAlive("after interactive ping")

	// 4. Ctrl+] must still intentionally detach only the tmux viewer cleanly.
	_, _ = clientTTY.Write([]byte{0x1d})
	eventually(t, func() bool {
		return strings.TrimSpace(tmuxOut("display-message", "-p", "-t", "main:1.0", "#{pane_dead}:#{pane_dead_status}")) == "1:0"
	})
	eventually(t, func() bool {
		info, ok := Lookup(inst.ID)
		return ok && len(info.Clients) == 2
	})

	// Cleanup remaining viewers and managed run cleanly.
	_, _ = rexTTY.Write([]byte{0x1d})
	_, _ = ternTTY.Write([]byte{0x1d})
	<-drainCtx
	_ = rexCmd.Wait()
	_ = ternCmd.Wait()
	_ = Stop(t.Context(), inst.ID, inst.RunID)
}

func TestRenderPausedPTYDrainAndResumedMouse(t *testing.T) {
	spec := isolate(t)
	spec.Cols, spec.Rows = 239, 65
	spec.Argv = []string{os.Args[0], "burst-harness"}
	inst := start(t, spec)
	t.Cleanup(func() { _ = Stop(context.Background(), inst.ID, inst.RunID) })

	startViewer := func(cols, rows uint16) (*exec.Cmd, *os.File) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "viewer", inst.ID, inst.RunID)
		cmd.Env = append(os.Environ(), "TERM=xterm-256color")
		f, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = f.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd, f
	}

	primaryCmd, primaryTTY := startViewer(239, 65)
	until(t, primaryTTY, "READY")
	secondaryCmd, secondaryTTY := startViewer(239, 65)
	until(t, secondaryTTY, "READY")
	eventually(t, func() bool {
		info, ok := Lookup(inst.ID)
		return ok && len(info.Clients) == 2
	})

	// Keep draining primary continuously; STOP draining secondary completely
	// while primary streams >64 frames (>471 KiB) via BURST.
	var primaryBuf syncBuffer
	primaryDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&primaryBuf, primaryTTY)
		close(primaryDone)
	}()

	_, _ = primaryTTY.WriteString("BURST\n")
	eventually(t, func() bool {
		return strings.Contains(primaryBuf.String(), "prompt> burst-090")
	})
	// Hold paused briefly after burst finishes to mirror a multi-second Space pause.
	time.Sleep(300 * time.Millisecond)

	// Resume draining secondary AND send focus-in + mouse press/release simultaneously.
	var secondaryBuf syncBuffer
	secondaryDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&secondaryBuf, secondaryTTY)
		close(secondaryDone)
	}()
	_, _ = secondaryTTY.WriteString("\x1b[I\x1b[<0;100;30M")
	time.Sleep(20 * time.Millisecond)
	_, _ = secondaryTTY.WriteString("\x1b[<0;100;30m")

	eventually(t, func() bool {
		return strings.Contains(secondaryBuf.String(), "prompt> burst-090")
	})
	info, ok := Lookup(inst.ID)
	if !ok || len(info.Clients) != 2 {
		t.Fatalf("paused secondary viewer disconnected on resumed mouse: ok=%v clients=%v out=%q", ok, info.Clients, secondaryBuf.String())
	}

	// Verify secondary stays interactive and detaches cleanly on Ctrl+].
	_, _ = secondaryTTY.WriteString("PING\n")
	eventually(t, func() bool {
		return strings.Contains(secondaryBuf.String(), "PONG-239x65")
	})
	_, _ = secondaryTTY.Write([]byte{0x1d})
	if err := secondaryCmd.Wait(); err != nil {
		t.Fatalf("secondary viewer did not exit cleanly on Ctrl+]: %v", err)
	}
	<-secondaryDone
	eventually(t, func() bool {
		info, ok := Lookup(inst.ID)
		return ok && len(info.Clients) == 1
	})

	_, _ = primaryTTY.Write([]byte{0x1d})
	_ = primaryCmd.Wait()
	<-primaryDone
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
