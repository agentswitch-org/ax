//go:build !windows

package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

func (s *Server) handlePaneStream(w http.ResponseWriter, r *http.Request) {
	if !s.allowTerminalWebSocket(w, r) {
		return
	}
	q := r.URL.Query()
	if q.Has("managed") || q.Has("managed_run_id") {
		writeError(w, http.StatusBadRequest, "managed terminals require a Session ID")
		return
	}
	loc := locationFromQuery(q)
	if s.locationIsRemote(r.Context(), loc) && !s.requireRemoteWrite(w, r) {
		return
	}
	cfg, err := s.svc.ResolvePaneStream(r.Context(), loc, q.Get("pane_id"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}

	ws, ok := s.openTerminalWebSocket(w, r, "pane")
	if !ok {
		return
	}
	defer ws.close()
	runCtx, cancel, conn, writer := ws.ctx, ws.stop, ws.conn, ws.writer
	if err := cfg.Check(runCtx); err != nil {
		_ = writer.errMsg(err.Error())
		return
	}

	reqCols, _ := strconv.Atoi(q.Get("cols"))
	reqRows, _ := strconv.Atoi(q.Get("rows"))
	initState := queryTmuxPaneState(runCtx, cfg)
	if !initState.matchesTarget(cfg) {
		_ = writer.errMsg("pane moved out of Target")
		return
	}
	var (
		winSizeMu       sync.Mutex
		didResizeWindow bool
		origWindowSize  string
	)
	resizeIfDetached := func(cols, rows int) bool {
		if cols <= 0 || rows <= 0 {
			return false
		}
		cols, rows = int(clampUint16(cols, 20, 400)), int(clampUint16(rows, 5, 200))
		winSizeMu.Lock()
		defer winSizeMu.Unlock()
		if !didResizeWindow {
			origWindowSize = queryTmuxWindowSizeOption(runCtx, cfg)
		}
		if resizeDetachedTmuxWindow(runCtx, cfg, cols, rows) != nil {
			return false
		}
		didResizeWindow = true
		return true
	}
	defer func() {
		winSizeMu.Lock()
		shouldRestore := didResizeWindow
		orig := origWindowSize
		winSizeMu.Unlock()
		if shouldRestore {
			rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer rcancel()
			if cfg.Check(rctx) == nil {
				st := queryTmuxPaneState(rctx, cfg)
				if st.matchesTarget(cfg) && st.WindowPanes == 1 && !st.WindowLinked {
					restoreTmuxWindowSizeOption(rctx, cfg, orig)
				}
			}
		}
	}()
	if initState.Resizable && reqCols > 0 && reqRows > 0 {
		cols, rows := int(clampUint16(reqCols, 20, 400)), int(clampUint16(reqRows, 5, 200))
		if cols != initState.Cols || rows != initState.Rows {
			if resizeIfDetached(cols, rows) {
				initState = queryTmuxPaneState(runCtx, cfg)
			}
		}
	}

	_ = writer.text(map[string]any{
		"type":      "meta",
		"pane_id":   cfg.PaneID,
		"mode":      "tmux-pane-stream",
		"cols":      initState.Cols,
		"rows":      initState.Rows,
		"resizable": initState.Resizable,
	})

	// 1. Attach tmux control-mode (-C) FIRST so no output emitted during the
	//    initial screen capture is lost; buffer early %output until the initial
	//    ANSI snapshot is sent.

	argv := make([]string, 0, 8)
	if cfg.Socket != "" {
		argv = append(argv, "-S", cfg.Socket)
	}
	argv = append(argv, "-C", "attach-session", "-t", cfg.SessionID, "-f", "ignore-size")
	cmd := exec.CommandContext(runCtx, cfg.TmuxBin, argv...)
	cmd.Env = buildChildEnv(map[string]string{"TERM": "xterm-256color"}, []string{"TMUX", "TMUX_PANE"})

	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = writer.errMsg("stdin pipe: " + err.Error())
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = writer.errMsg("stdout pipe: " + err.Error())
		return
	}
	if err := cmd.Start(); err != nil {
		_ = writer.errMsg("start tmux control mode: " + err.Error())
		return
	}

	var stdinMu sync.Mutex
	sendCmd := func(line string) error {
		stdinMu.Lock()
		defer stdinMu.Unlock()
		_, err := io.WriteString(stdin, line+"\n")
		return err
	}

	defer func() {
		_ = sendCmd("detach-client")
		_ = stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()

	conn.SetReadLimit(1 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})

	// Gate live %output delivery until initial screen snapshot is written.
	var (
		snapMu      sync.Mutex
		snapReady   bool
		bufferedOut [][]byte
	)
	deliverOutput := func(chunk []byte) error {
		snapMu.Lock()
		if !snapReady {
			bufferedOut = append(bufferedOut, chunk)
			snapMu.Unlock()
			return nil
		}
		snapMu.Unlock()
		return writer.write(websocket.BinaryMessage, chunk)
	}

	var (
		cprProbeMu     sync.Mutex
		lastCPRProbeAt time.Time
		detached       atomic.Bool
	)
	noteCPRProbe := func(chunk []byte) {
		if bytes.Contains(chunk, []byte("\x1b[6n")) || bytes.Contains(chunk, []byte("\x1b[?6n")) {
			cprProbeMu.Lock()
			lastCPRProbeAt = time.Now()
			cprProbeMu.Unlock()
		}
	}
	hasRecentCPRProbe := func() bool {
		cprProbeMu.Lock()
		defer cprProbeMu.Unlock()
		if lastCPRProbeAt.IsZero() || time.Since(lastCPRProbeAt) > time.Second {
			return false
		}
		return true
	}
	verifyOwnership := func() bool {
		if detached.Load() {
			return false
		}
		if cfg.Check(runCtx) != nil {
			detached.Store(true)
			return false
		}
		return !detached.Load()
	}

	detachExit := func() {
		detached.Store(true)
		_ = writer.exit(0)
		cancel()
	}

	outputPrefix := "%output " + cfg.PaneID + " "
	var sizeMu sync.Mutex
	lastCols, lastRows, lastResizable := initState.Cols, initState.Rows, initState.Resizable
	emitPaneSize := func(st tmuxPaneState, seq uint64) {
		if st.Cols <= 0 || st.Rows <= 0 {
			return
		}
		sizeMu.Lock()
		changed := st.Cols != lastCols || st.Rows != lastRows || st.Resizable != lastResizable
		lastCols, lastRows, lastResizable = st.Cols, st.Rows, st.Resizable
		sizeMu.Unlock()
		if !changed && seq == 0 {
			return
		}
		msg := map[string]any{"type": "pane_size", "cols": st.Cols, "rows": st.Rows, "resizable": st.Resizable}
		if seq != 0 {
			msg["seq"] = seq
		}
		_ = writer.text(msg)
	}
	resizeWorker := startPaneResizeCoalescer(runCtx, func(c *paneResizeCoalescer, req paneResizeReq) bool {
		st := queryTmuxPaneState(runCtx, cfg)
		if !st.matchesTarget(cfg) || !verifyOwnership() {
			detachExit()
			return false
		}
		if newer, ok := c.takePending(); ok {
			req = newer
		}
		if st.Resizable && (req.cols != st.Cols || req.rows != st.Rows) {
			resized := resizeIfDetached(req.cols, req.rows)
			if c.hasPendingNow() {
				return true
			}
			if resized {
				st = queryTmuxPaneState(runCtx, cfg)
				if !st.matchesTarget(cfg) || !verifyOwnership() {
					detachExit()
					return false
				}
			}
		}
		if runCtx.Err() != nil {
			return false
		}
		if !c.hasPendingNow() {
			emitPaneSize(st, req.seq)
		}
		return true
	})
	defer func() {
		cancel()
		resizeWorker.stop()
	}()
	go func() {
		defer cancel()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var lastLayoutEmit time.Time
		for sc.Scan() {
			line := sc.Text()
			if raw, ok := strings.CutPrefix(line, outputPrefix); ok {
				if !verifyOwnership() {
					return
				}
				decoded := unescapeTmuxOutput(raw)
				noteCPRProbe(decoded)
				if err := deliverOutput(decoded); err != nil {
					return
				}
				continue
			}
			if isTmuxLayoutEvent(line) {
				st := queryTmuxPaneState(runCtx, cfg)
				if !st.matchesTarget(cfg) {
					detached.Store(true)
					_ = writer.text(map[string]any{"type": "layout_changed"})
					_ = writer.exit(0)
					return
				}
				if strings.HasPrefix(line, "%layout-change ") && (!st.Resizable || !resizeWorker.hasPendingNow()) {
					emitPaneSize(st, 0)
				}
				if time.Since(lastLayoutEmit) >= 120*time.Millisecond {
					lastLayoutEmit = time.Now()
					_ = writer.text(map[string]any{"type": "layout_changed"})
				}
				continue
			}
			if strings.HasPrefix(line, "%exit") {
				_ = writer.exit(0)
				return
			}
		}
		if err := sc.Err(); err != nil && runCtx.Err() == nil {
			_ = writer.errMsg("tmux stream read error: " + err.Error())
		}
		if runCtx.Err() == nil {
			_ = writer.exit(1)
		}
	}()

	snapState := queryTmuxPaneState(runCtx, cfg)
	if !snapState.matchesTarget(cfg) || !verifyOwnership() {
		detachExit()
		return
	}
	emitPaneSize(snapState, 0)
	initBytes := captureTmuxPaneSnapshot(runCtx, cfg, snapState)
	if !verifyOwnership() {
		return
	}
	snapMu.Lock()
	var flushErr error
	if len(initBytes) > 0 {
		flushErr = writer.write(websocket.BinaryMessage, initBytes)
	}
	for _, chunk := range bufferedOut {
		if flushErr != nil {
			break
		}
		flushErr = writer.write(websocket.BinaryMessage, chunk)
	}
	bufferedOut, snapReady = nil, true
	snapMu.Unlock()
	if flushErr != nil {
		cancel()
		return
	}

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			cancel()
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		switch msgType {
		case websocket.BinaryMessage:
			if !verifyOwnership() {
				detachExit()
				return
			}
			filtered := stripTmuxClientProbeRepliesWithCPR(data, hasRecentCPRProbe())
			if len(filtered) == 0 {
				continue
			}
			if detached.Load() {
				detachExit()
				return
			}
			if err := sendHexKeys(sendCmd, cfg.PaneID, filtered); err != nil {
				cancel()
				return
			}
		case websocket.TextMessage:
			var ctrl termControlMsg
			if json.Unmarshal(data, &ctrl) == nil && ctrl.Type == "resize" && ctrl.Cols > 0 && ctrl.Rows > 0 {
				resizeWorker.enqueue(ctrl.Cols, ctrl.Rows, ctrl.Seq)
			}
		}
	}
}

type paneResizeReq struct {
	cols int
	rows int
	seq  uint64
}

type paneResizeCoalescer struct {
	mu         sync.Mutex
	pending    paneResizeReq
	hasPending bool
	closed     bool
	wake       chan struct{}
	done       chan struct{}
}

func startPaneResizeCoalescer(ctx context.Context, apply func(*paneResizeCoalescer, paneResizeReq) bool) *paneResizeCoalescer {
	c := &paneResizeCoalescer{
		wake: make(chan struct{}, 1),
		done: make(chan struct{}),
	}
	go func() {
		defer close(c.done)
		for {
			req, ok := c.waitPending(ctx)
			if !ok {
				return
			}
			if !apply(c, req) {
				return
			}
		}
	}()
	return c
}

func (c *paneResizeCoalescer) enqueue(cols, rows int, seq uint64) {
	if cols <= 0 || rows <= 0 {
		return
	}
	cols, rows = int(clampUint16(cols, 20, 400)), int(clampUint16(rows, 5, 200))
	c.mu.Lock()
	if !c.closed && (seq == 0 || !c.hasPending || seq >= c.pending.seq) {
		c.pending = paneResizeReq{cols: cols, rows: rows, seq: seq}
		c.hasPending = true
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	c.mu.Unlock()
}

func (c *paneResizeCoalescer) hasPendingNow() bool {
	c.mu.Lock()
	v := c.hasPending && !c.closed
	c.mu.Unlock()
	return v
}

func (c *paneResizeCoalescer) takePending() (paneResizeReq, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.hasPending || c.closed {
		return paneResizeReq{}, false
	}
	req := c.pending
	c.hasPending = false
	return req, true
}

func (c *paneResizeCoalescer) waitPending(ctx context.Context) (paneResizeReq, bool) {
	for {
		c.mu.Lock()
		if c.closed || ctx.Err() != nil {
			c.mu.Unlock()
			return paneResizeReq{}, false
		}
		if c.hasPending {
			req := c.pending
			c.hasPending = false
			c.mu.Unlock()
			return req, true
		}
		c.mu.Unlock()
		select {
		case <-ctx.Done():
			return paneResizeReq{}, false
		case <-c.wake:
		}
	}
}

func (c *paneResizeCoalescer) stop() {
	c.mu.Lock()
	c.closed = true
	c.hasPending = false
	select {
	case c.wake <- struct{}{}:
	default:
	}
	c.mu.Unlock()
	<-c.done
}

func isTmuxLayoutEvent(line string) bool {
	for _, prefix := range []string{
		"%layout-change ", "%window-pane-changed ", "%window-close ",
		"%unlinked-window-close ", "%session-window-changed ", "%window-add ",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

var tmuxClientProbeReplyRe = regexp.MustCompile(
	`\x1b\[\?[0-9;]*c` +
		`|\x1b\[>[0-9;]*c` +
		`|\x1bP!\|[0-9A-Fa-f]*\x1b\\` +
		`|\x1bP[01][\$+]r[^\x1b]*\x1b\\` +
		`|\x1b\[[03]n` +
		`|\x1b\[\??[0-9;]*\$y` +
		`|\x1b\](?:4|10|11|12|17|19);[^\x07\x1b]*(?:\x07|\x1b\\)` +
		`|\x1bP>\|[^\x1b]*\x1b\\` +
		`|\x1b\[\?[0-9]+u` +
		`|\x1b\[[48];[0-9;]*t`,
)

var tmuxClientCPRReplyRe = regexp.MustCompile(`\x1b\[\??[0-9]+;[0-9]+R`)

func stripTmuxClientProbeReplies(data []byte) []byte {
	return stripTmuxClientProbeRepliesWithCPR(data, false)
}

func stripTmuxClientProbeRepliesWithCPR(data []byte, allowCPR bool) []byte {
	if len(data) == 0 || !bytes.ContainsRune(data, '\x1b') {
		return data
	}
	out := tmuxClientProbeReplyRe.ReplaceAll(data, nil)
	if allowCPR && bytes.ContainsRune(out, '\x1b') {
		out = tmuxClientCPRReplyRe.ReplaceAll(out, nil)
	}
	return out
}

type tmuxPaneState struct {
	SessionID    string
	WindowID     string
	Cols         int
	Rows         int
	CursorX      int
	CursorY      int
	AlternateOn  bool
	CursorShown  bool
	MouseMode    int
	MouseSGR     bool
	HistoryLines int
	WindowPanes  int
	WindowLinked bool
	Resizable    bool
}

func (st tmuxPaneState) matchesTarget(cfg service.PaneStreamConfig) bool {
	if st.SessionID == "" || st.WindowID == "" {
		return false
	}
	return st.SessionID == cfg.SessionID && st.WindowID == cfg.WindowID
}

func runTmuxPaneQuery(ctx context.Context, cfg service.PaneStreamConfig, args ...string) ([]byte, error) {
	argv := []string{"-u"}
	if cfg.Socket != "" {
		argv = append(argv, "-S", cfg.Socket)
	}
	argv = append(argv, args...)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return exec.CommandContext(cctx, cfg.TmuxBin, argv...).Output()
}

func queryTmuxPaneState(ctx context.Context, cfg service.PaneStreamConfig) tmuxPaneState {
	st := tmuxPaneState{CursorShown: true}
	out, err := runTmuxPaneQuery(ctx, cfg, "display-message", "-p", "-t", cfg.PaneID, "#{session_id}\t#{window_id}\t#{pane_width}\t#{pane_height}\t#{cursor_x}\t#{cursor_y}\t#{alternate_on}\t#{cursor_flag}\t#{window_panes}\t#{window_linked}\t#{mouse_standard_flag}\t#{mouse_button_flag}\t#{mouse_all_flag}\t#{mouse_sgr_flag}\t#{history_size}")
	if err == nil {
		if f := strings.Split(strings.TrimRight(string(out), "\r\n"), "\t"); len(f) >= 10 {
			st.SessionID = f[0]
			st.WindowID = f[1]
			st.Cols, _ = strconv.Atoi(f[2])
			st.Rows, _ = strconv.Atoi(f[3])
			st.CursorX, _ = strconv.Atoi(f[4])
			st.CursorY, _ = strconv.Atoi(f[5])
			st.AlternateOn = f[6] == "1"
			st.CursorShown = f[7] != "0"
			st.WindowPanes, _ = strconv.Atoi(f[8])
			st.WindowLinked = f[9] == "1"
			if len(f) >= 15 {
				switch {
				case f[12] == "1":
					st.MouseMode = 1003
				case f[11] == "1":
					st.MouseMode = 1002
				case f[10] == "1":
					st.MouseMode = 1000
				}
				st.MouseSGR = f[13] == "1"
				st.HistoryLines, _ = strconv.Atoi(f[14])
			}
		}
	}
	if st.matchesTarget(cfg) && st.WindowPanes == 1 && !st.WindowLinked {
		cOut, cErr := runTmuxPaneQuery(ctx, cfg, "list-clients", "-F", "#{client_control_mode}\t#{session_id}\t#{window_id}")
		if cErr == nil {
			interactive := 0
			for _, ln := range strings.Split(strings.TrimSpace(string(cOut)), "\n") {
				if ln == "" {
					continue
				}
				cf := strings.SplitN(ln, "\t", 3)
				if len(cf) != 3 || cf[0] == "1" {
					continue
				}
				if cf[1] == cfg.SessionID || cf[2] == cfg.WindowID {
					interactive++
				}
			}
			st.Resizable = interactive == 0
		}
	}
	return st
}

func queryTmuxWindowSizeOption(ctx context.Context, cfg service.PaneStreamConfig) string {
	target := cfg.SessionID + ":" + cfg.WindowID
	out, err := runTmuxPaneQuery(ctx, cfg, "show-window-options", "-t", target, "-v", "window-size")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func restoreTmuxWindowSizeOption(ctx context.Context, cfg service.PaneStreamConfig, orig string) {
	target := cfg.SessionID + ":" + cfg.WindowID
	if orig == "" {
		_, _ = runTmuxPaneQuery(ctx, cfg, "set-window-option", "-t", target, "-u", "window-size")
		return
	}
	_, _ = runTmuxPaneQuery(ctx, cfg, "set-window-option", "-t", target, "window-size", orig)
}

func resizeDetachedTmuxWindow(ctx context.Context, cfg service.PaneStreamConfig, cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	cols, rows = int(clampUint16(cols, 20, 400)), int(clampUint16(rows, 5, 200))
	target := cfg.SessionID + ":" + cfg.WindowID
	_, err := runTmuxPaneQuery(ctx, cfg, "resize-window", "-t", target, "-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows))
	return err
}

func formatTmuxPaneSnapshot(normalScreen, activeScreen string, st tmuxPaneState) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?2004l\x1b[0m\x1b[r")
	writeGrid := func(raw string) {
		buf.WriteString("\x1b[2J\x1b[H")
		lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
		for i, line := range lines {
			fmt.Fprintf(&buf, "\x1b[%d;1H%s\x1b[0m\x1b[K", i+1, line)
		}
	}
	if st.AlternateOn {
		if normalScreen != "" {
			writeGrid(normalScreen)
		}
		buf.WriteString("\x1b[?1049h\x1b[r")
		writeGrid(activeScreen)
	} else {
		writeGrid(activeScreen)
	}
	if st.CursorShown {
		buf.WriteString("\x1b[?25h")
	} else {
		buf.WriteString("\x1b[?25l")
	}
	// The initial mouse negotiation predates our attachment. Without it
	// xterm translates wheel events in a full-screen app into cursor keys.
	if st.MouseMode != 0 {
		fmt.Fprintf(&buf, "\x1b[?%dh", st.MouseMode)
		if st.MouseSGR {
			buf.WriteString("\x1b[?1006h")
		}
	}
	fmt.Fprintf(&buf, "\x1b[0m\x1b[%d;%dH", st.CursorY+1, st.CursorX+1)
	return buf.Bytes()
}

func captureTmuxPaneSnapshot(ctx context.Context, cfg service.PaneStreamConfig, st tmuxPaneState) []byte {
	activeScreen, err := runTmuxPaneQuery(ctx, cfg, "capture-pane", "-e", "-p", "-t", cfg.PaneID)
	if err != nil {
		return nil
	}
	var normalScreen string
	if st.AlternateOn {
		if saved, sErr := runTmuxPaneQuery(ctx, cfg, "capture-pane", "-a", "-e", "-p", "-t", cfg.PaneID); sErr == nil {
			normalScreen = string(saved)
		}
	}
	screen := formatTmuxPaneSnapshot(normalScreen, string(activeScreen), st)
	if st.AlternateOn || st.HistoryLines <= 0 || st.Rows < 1 {
		return screen
	}
	// Seed normal scrollback without entering copy mode on the shared pane.
	start := strconv.Itoa(-min(500, st.HistoryLines))
	history, err := runTmuxPaneQuery(ctx, cfg, "capture-pane", "-p", "-S", start, "-E", "-1", "-t", cfg.PaneID)
	if err != nil || len(history) > 256<<10 {
		return screen
	}
	var buf bytes.Buffer
	buf.WriteString("\x1b[H")
	buf.Write(bytes.ReplaceAll(history, []byte("\n"), []byte("\r\n")))
	buf.WriteString(strings.Repeat("\r\n", st.Rows-1))
	buf.Write(screen)
	return buf.Bytes()
}

func sendHexKeys(sendCmd func(string) error, paneID string, data []byte) error {
	const chunkSize = 128
	var b strings.Builder
	for offset := 0; offset < len(data); offset += chunkSize {
		end := min(len(data), offset+chunkSize)
		chunk := data[offset:end]
		b.Reset()
		// Never broadcast shell input to other panes in a mixed Target.
		b.WriteString("if-shell -F -t ")
		b.WriteString(paneID)
		b.WriteString(" '#{==:#{synchronize-panes},0}' 'send-keys -H -t ")
		b.WriteString(paneID)
		var pair [2]byte
		for _, c := range chunk {
			hex.Encode(pair[:], []byte{c})
			b.WriteByte(' ')
			b.Write(pair[:])
		}
		b.WriteByte('\'')
		if err := sendCmd(b.String()); err != nil {
			return err
		}
	}
	return nil
}

// unescapeTmuxOutput decodes tmux control-mode `%output` octal escapes (`\015`,
// `\033`, `\134`, etc.) back into raw PTY terminal bytes.
func unescapeTmuxOutput(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctalDigit(s[i+1]) && isOctalDigit(s[i+2]) && isOctalDigit(s[i+3]) {
			v := (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0')
			out = append(out, v)
			i += 3
			continue
		}
		out = append(out, s[i])
	}
	return out
}

func isOctalDigit(b byte) bool {
	return b >= '0' && b <= '7'
}
