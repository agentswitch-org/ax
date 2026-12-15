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
	_ = writer.text(map[string]any{
		"type":    "meta",
		"pane_id": cfg.PaneID,
		"mode":    "tmux-pane-stream",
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

	// Control-mode stdout -> WebSocket binary frames for cfg.PaneID + layout signals.
	outputPrefix := "%output " + cfg.PaneID + " "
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

	// 2. Capture and emit initial visible ANSI grid + cursor position, then flush
	//    buffered %output while still holding snapMu before enabling direct
	//    streaming so live chunks can never overtake buffered bytes.
	initBytes := captureTmuxPaneSnapshot(runCtx, cfg)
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
			if len(data) == 0 {
				continue
			}
			if err := sendHexKeys(sendCmd, cfg.PaneID, data); err != nil {
				cancel()
				return
			}
		case websocket.TextMessage:
			var ctrl termControlMsg
			if err := json.Unmarshal(data, &ctrl); err == nil {
				if ctrl.Type == "input" {
					// Optional text fallback
					continue
				}
			}
		}
	}
}

func captureTmuxPaneSnapshot(ctx context.Context, cfg service.PaneStreamConfig) []byte {
	run := func(args ...string) ([]byte, error) {
		argv := make([]string, 0, len(args)+2)
		if cfg.Socket != "" {
			argv = append(argv, "-S", cfg.Socket)
		}
		argv = append(argv, args...)
		cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		return exec.CommandContext(cctx, cfg.TmuxBin, argv...).Output()
	}

	screen, err := run("capture-pane", "-e", "-p", "-t", cfg.PaneID)
	if err != nil {
		return nil
	}
	curOut, _ := run("display-message", "-p", "-t", cfg.PaneID, "#{cursor_x}\t#{cursor_y}")
	cx, cy := 0, 0
	if parts := strings.SplitN(strings.TrimSpace(string(curOut)), "\t", 2); len(parts) == 2 {
		cx, _ = strconv.Atoi(parts[0])
		cy, _ = strconv.Atoi(parts[1])
	}

	lines := strings.Split(strings.TrimRight(string(screen), "\n"), "\n")
	var buf bytes.Buffer
	buf.WriteString("\x1b[2J\x1b[H")
	for i, line := range lines {
		if i > 0 {
			buf.WriteString("\r\n")
		}
		buf.WriteString(line)
	}
	fmt.Fprintf(&buf, "\x1b[0m\x1b[%d;%dH", cy+1, cx+1)
	return buf.Bytes()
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
