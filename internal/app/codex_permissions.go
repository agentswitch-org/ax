package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// Use only the control socket of the selected local transcript's store. No
// daemon startup, thread/resume, thread/start, keystrokes or approval replies.
func codexPermissions(h config.Harness, s session.Session, mode string) (bool, error) {
	if s.Host != "" || s.Subagent || s.LivePane != "" || uuid.Validate(s.ID) != nil || !nativeCodexModes(h) {
		return false, nil
	}
	st, ok := h.TranscriptStore(s.File)
	if !ok || st.Xlate != "" {
		return false, nil
	}
	socket, err := codexSocket(st)
	if err != nil || socket == "" {
		return false, err
	}
	return codexModeAt(socket, s.ID, mode)
}

func nativeCodexModes(h config.Harness) bool {
	return h.Format == "codex" && h.SkipPermissions == "--dangerously-bypass-approvals-and-sandbox" && h.GuardedPermissions == "--sandbox workspace-write --ask-for-approval on-request"
}

func codexSocket(st config.Store) (string, error) {
	if st.Xlate != "" {
		return "", nil
	}
	var root string
	for _, suffix := range []string{"/sessions/*/*/*/rollout-*.jsonl", "/archived_sessions/rollout-*.jsonl"} {
		if dir, ok := strings.CutSuffix(filepath.ToSlash(st.Glob), suffix); ok {
			root = filepath.FromSlash(dir)
			break
		}
	}
	if !filepath.IsAbs(root) || strings.ContainsAny(root, "*?[") {
		return "", nil
	}
	socket := filepath.Join(root, "app-server-control", "app-server-control.sock")
	if info, err := os.Stat(socket); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	} else if info.Mode()&os.ModeSocket == 0 {
		return "", errors.New("Codex control endpoint is not a local socket")
	}
	return socket, nil
}

type codexControl struct {
	*websocket.Conn
	seq int
}

func (c *codexControl) call(method string, params, result any) error {
	c.seq++
	if err := c.WriteJSON(map[string]any{"id": c.seq, "method": method, "params": params}); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		var r struct {
			ID     json.RawMessage
			Result json.RawMessage
			Error  *struct {
				Code    int
				Message string
			}
		}
		if err := c.ReadJSON(&r); err != nil {
			return err
		}
		if string(r.ID) != fmt.Sprint(c.seq) {
			continue
		}
		if r.Error != nil {
			return fmt.Errorf("Codex rejected %s (%d): %.240s", method, r.Error.Code, r.Error.Message)
		}
		if len(r.Result) == 0 {
			return errors.New("invalid Codex response")
		}
		if result != nil {
			return json.Unmarshal(r.Result, result)
		}
		return nil
	}
	return errors.New("no matching Codex response")
}
func codexModeAt(socket, id, mode string) (bool, error) {
	if mode != "" && mode != "on" && mode != "off" {
		return false, errors.New("unknown permission mode")
	}
	return visitCodexThreads(socket, func(c *codexControl, ids []string) (bool, error) {
		if !slices.Contains(ids, id) {
			return false, nil
		}
		if mode == "" {
			return true, nil
		}
		policy, profile := "on-request", ":workspace"
		if mode == "on" {
			policy, profile = "never", ":danger-full-access"
		}
		return true, c.call("thread/settings/update", map[string]any{"threadId": id, "approvalPolicy": policy, "permissions": profile}, nil)
	})
}

func visitCodexThreads(socket string, visit func(*codexControl, []string) (bool, error)) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	d := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	ws, _, err := d.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		return false, err
	}
	defer ws.Close()
	deadline, _ := ctx.Deadline()
	ws.SetWriteDeadline(deadline)
	ws.SetReadDeadline(deadline)
	ws.SetReadLimit(1 << 20)
	c := codexControl{Conn: ws}
	if err = c.call("initialize", map[string]any{"clientInfo": map[string]string{"name": "ax", "title": "AgentSwitch", "version": "0.3"}, "capabilities": map[string]bool{"experimentalApi": true}}, nil); err != nil {
		return false, err
	}
	if err = ws.WriteJSON(map[string]string{"method": "initialized"}); err != nil {
		return false, err
	}
	cursor := ""
	for range 16 {
		var r struct {
			Data       []string
			NextCursor string
		}
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err = c.call("thread/loaded/list", params, &r); err != nil {
			return false, err
		}
		if done, err := visit(&c, r.Data); done || err != nil {
			return done, err
		}
		if r.NextCursor == "" {
			return false, nil
		}
		cursor = r.NextCursor
	}
	return false, errors.New("incomplete Codex thread inventory")
}
