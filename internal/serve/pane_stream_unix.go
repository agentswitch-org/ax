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
	"time"

	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

func (s *Server) handlePaneStream(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly || s.noTerminal {
		writeError(w, http.StatusForbidden, "interactive terminal is disabled on this server")
		return
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin terminal request rejected")
		return
	}
	q := r.URL.Query()
	loc := mux.Location{
		Instance:  q.Get("instance"),
		SessionID: q.Get("session_id"),
		Session:   q.Get("session"),
		WindowID:  q.Get("window_id"),
		Window:    q.Get("window"),
	}
	paneID := q.Get("pane_id")
	if _, err := s.svc.ResolvePaneStream(r.Context(), loc, paneID); err != nil {
		writeServiceErr(w, err)
		return
	}

	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.telemetry.streamOpen("pane")
	s.logger.Debug("stream_open", "kind", "pane")
	defer func() {
		s.telemetry.streamClose("pane")
		s.logger.Debug("stream_close", "kind", "pane")
	}()
	runCtx, cancel, writer := s.webSocketStream(r, conn)
	defer cancel()
	if runCtx.Err() != nil {
		return
	}
	cfg, err := s.svc.ResolvePaneStream(runCtx, loc, paneID)
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": err.Error()})
		return
	}

	reqCols, _ := strconv.Atoi(q.Get("cols"))
	reqRows, _ := strconv.Atoi(q.Get("rows"))
	initState := queryTmuxPaneState(runCtx, cfg)
	if initState.Resizable && reqCols >= 20 && reqRows >= 5 && (reqCols != initState.Cols || reqRows != initState.Rows) {
		if resizeDetachedTmuxWindow(runCtx, cfg, reqCols, reqRows) == nil {
			initState = queryTmuxPaneState(runCtx, cfg)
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
		_ = writer.text(map[string]any{"type": "error", "message": "stdin pipe: " + err.Error()})
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": "stdout pipe: " + err.Error()})
		return
	}
	if err := cmd.Start(); err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": "start tmux control mode: " + err.Error()})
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

	outputPrefix := "%output " + cfg.PaneID + " "
	var sizeMu sync.Mutex
	lastCols, lastRows := initState.Cols, initState.Rows
	emitPaneSize := func(st tmuxPaneState) {
		if st.Cols <= 0 || st.Rows <= 0 {
			return
		}
		sizeMu.Lock()
		changed := st.Cols != lastCols || st.Rows != lastRows
		lastCols, lastRows = st.Cols, st.Rows
		sizeMu.Unlock()
		if changed {
			_ = writer.text(map[string]any{
				"type":      "pane_size",
				"cols":      st.Cols,
				"rows":      st.Rows,
				"resizable": st.Resizable,
			})
		}
	}
	go func() {
		defer cancel()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		var lastLayoutEmit time.Time
		for sc.Scan() {
			line := sc.Text()
			if raw, ok := strings.CutPrefix(line, outputPrefix); ok {
				decoded := unescapeTmuxOutput(raw)
				if err := deliverOutput(decoded); err != nil {
					return
				}
				continue
			}
			if strings.HasPrefix(line, "%layout-change ") ||
				strings.HasPrefix(line, "%window-pane-changed ") ||
				strings.HasPrefix(line, "%window-close ") ||
				strings.HasPrefix(line, "%window-add ") {
				if strings.HasPrefix(line, "%layout-change ") {
					emitPaneSize(queryTmuxPaneState(runCtx, cfg))
				}
				if time.Since(lastLayoutEmit) >= 120*time.Millisecond {
					lastLayoutEmit = time.Now()
					_ = writer.text(map[string]any{"type": "layout_changed"})
				}
				continue
			}
			if strings.HasPrefix(line, "%exit") {
				_ = writer.text(map[string]any{"type": "exit", "code": 0})
				return
			}
		}
		if err := sc.Err(); err != nil && runCtx.Err() == nil {
			_ = writer.text(map[string]any{"type": "error", "message": "tmux stream read error: " + err.Error()})
		}
		if runCtx.Err() == nil {
			_ = writer.text(map[string]any{"type": "exit", "code": 1})
		}
	}()

	snapState := queryTmuxPaneState(runCtx, cfg)
	emitPaneSize(snapState)
	initBytes := captureTmuxPaneSnapshot(runCtx, cfg, snapState)
	snapMu.Lock()
	var flushErr error
	if len(initBytes) > 0 {
		flushErr = writer.write(websocket.BinaryMessage, initBytes)
	}
	if flushErr == nil {
		for _, chunk := range bufferedOut {
			if err := writer.write(websocket.BinaryMessage, chunk); err != nil {
				flushErr = err
				break
			}
		}
	}
	bufferedOut = nil
	snapReady = true
	snapMu.Unlock()
	if flushErr != nil {
		cancel()
		return
	}

	// WebSocket input -> hex-encoded `send-keys -H` over tmux control stdin.
	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			cancel()
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		switch msgType {
		case websocket.BinaryMessage:
			filtered := stripTmuxClientProbeReplies(data)
			if len(filtered) == 0 {
				continue
			}
			if err := sendHexKeys(sendCmd, cfg.PaneID, filtered); err != nil {
				cancel()
				return
			}
		case websocket.TextMessage:
			var ctrl termControlMsg
			if err := json.Unmarshal(data, &ctrl); err == nil {
				if ctrl.Type == "resize" && ctrl.Cols >= 20 && ctrl.Rows >= 5 {
					st := queryTmuxPaneState(runCtx, cfg)
					if st.Resizable && (ctrl.Cols != st.Cols || ctrl.Rows != st.Rows) {
						if resizeDetachedTmuxWindow(runCtx, cfg, ctrl.Cols, ctrl.Rows) == nil {
							emitPaneSize(queryTmuxPaneState(runCtx, cfg))
						}
					} else {
						emitPaneSize(st)
					}
					continue
				}
			}
		}
	}
}

var tmuxClientProbeReplyRe = regexp.MustCompile(
	`\x1b\[\?[0-9;]*c` +
		`|\x1b\[>[0-9;]*c` +
		`|\x1bP!\|[0-9A-Fa-f]*\x1b\\` +
		`|\x1bP[01][\$+]r[^\x1b]*\x1b\\` +
		`|\x1b\[\??[0-9]+;[0-9]+R` +
		`|\x1b\[[03]n` +
		`|\x1b\[\??[0-9;]*\$y` +
		`|\x1b\](?:4|10|11|12|17|19);[^\x07\x1b]*(?:\x07|\x1b\\)` +
		`|\x1bP>\|[^\x1b]*\x1b\\` +
		`|\x1b\[\?[0-9]+u` +
		`|\x1b\[[48];[0-9;]*t`,
)

func stripTmuxClientProbeReplies(data []byte) []byte {
	if len(data) == 0 || !bytes.ContainsRune(data, '\x1b') {
		return data
	}
	return tmuxClientProbeReplyRe.ReplaceAll(data, nil)
}

type tmuxPaneState struct {
	Cols        int
	Rows        int
	CursorX     int
	CursorY     int
	AlternateOn bool
	CursorShown bool
	WindowPanes int
	Resizable   bool
}

func runTmuxPaneQuery(ctx context.Context, cfg service.PaneStreamConfig, args ...string) ([]byte, error) {
	argv := make([]string, 0, len(args)+2)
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
	out, err := runTmuxPaneQuery(ctx, cfg, "display-message", "-p", "-t", cfg.PaneID, "#{pane_width}\t#{pane_height}\t#{cursor_x}\t#{cursor_y}\t#{alternate_on}\t#{cursor_flag}\t#{window_panes}")
	if err == nil {
		if f := strings.SplitN(strings.TrimSpace(string(out)), "\t", 7); len(f) == 7 {
			st.Cols, _ = strconv.Atoi(f[0])
			st.Rows, _ = strconv.Atoi(f[1])
			st.CursorX, _ = strconv.Atoi(f[2])
			st.CursorY, _ = strconv.Atoi(f[3])
			st.AlternateOn = f[4] == "1"
			st.CursorShown = f[5] != "0"
			st.WindowPanes, _ = strconv.Atoi(f[6])
		}
	}
	if st.WindowPanes == 1 {
		cOut, cErr := runTmuxPaneQuery(ctx, cfg, "list-clients", "-t", cfg.SessionID, "-F", "#{client_control_mode}")
		if cErr == nil {
			interactive := 0
			for _, ln := range strings.Split(strings.TrimSpace(string(cOut)), "\n") {
				if ln != "" && ln != "1" {
					interactive++
				}
			}
			st.Resizable = interactive == 0
		}
	}
	return st
}

func resizeDetachedTmuxWindow(ctx context.Context, cfg service.PaneStreamConfig, cols, rows int) error {
	if cols < 20 || rows < 5 || cols > 500 || rows > 200 {
		return nil
	}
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
	return formatTmuxPaneSnapshot(normalScreen, string(activeScreen), st)
}

func sendHexKeys(sendCmd func(string) error, paneID string, data []byte) error {
	const chunkSize = 128
	var b strings.Builder
	for offset := 0; offset < len(data); offset += chunkSize {
		end := min(len(data), offset+chunkSize)
		chunk := data[offset:end]
		b.Reset()
		b.WriteString("send-keys -H -t ")
		b.WriteString(paneID)
		var pair [2]byte
		for _, c := range chunk {
			hex.Encode(pair[:], []byte{c})
			b.WriteByte(' ')
			b.Write(pair[:])
		}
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
