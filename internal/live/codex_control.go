package live

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

// CodexLoadedThread describes a thread currently loaded in Codex's local
// app-server daemon. Read-only metadata from the daemon's own control socket.
type CodexLoadedThread struct {
	ID   string
	Name string
	Cwd  string
}

// CodexControlSocket locates the existing local Codex control socket for st.
// It never starts a daemon or touches remote/translated stores.
func CodexControlSocket(st config.Store) (string, error) {
	if st.Xlate != "" {
		return "", nil
	}
	root, ok := config.StoreRoot("codex", st)
	if !ok || !filepath.IsAbs(root) {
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

type codexLoadedCacheEntry struct {
	at      time.Time
	threads []CodexLoadedThread
}

var codexLoadedCache = struct {
	sync.Mutex
	bySocket map[string]codexLoadedCacheEntry
}{bySocket: map[string]codexLoadedCacheEntry{}}

// CodexLoadedThreads queries existing local Codex control sockets for currently
// loaded threads. Results are briefly cached per socket to avoid repeated dials
// during discovery ticks.
func CodexLoadedThreads(harnesses []config.Harness) []CodexLoadedThread {
	return codexLoadedThreads(harnesses, true)
}

func CodexLoadedThreadsFresh(harnesses []config.Harness) []CodexLoadedThread {
	return codexLoadedThreads(harnesses, false)
}

func codexLoadedThreads(harnesses []config.Harness, useCache bool) []CodexLoadedThread {
	seenSock := map[string]bool{}
	var out []CodexLoadedThread
	for _, h := range harnesses {
		if h.Format != "codex" {
			continue
		}
		for _, st := range h.EffectiveStores() {
			socket, err := CodexControlSocket(st)
			if err != nil {
				return nil
			}
			if socket == "" || seenSock[socket] {
				continue
			}
			seenSock[socket] = true
			var threads []CodexLoadedThread
			if useCache {
				threads, err = cachedCodexLoadedThreads(socket)
			} else {
				threads, err = freshCodexLoadedThreads(socket)
			}
			if err != nil {
				if !errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "connection refused") {
					return nil
				}
				continue
			}
			out = append(out, threads...)
		}
	}
	return out
}

func freshCodexLoadedThreads(socket string) ([]CodexLoadedThread, error) {
	threads, err := ReadCodexLoadedThreads(socket)
	codexLoadedCache.Lock()
	if err != nil {
		delete(codexLoadedCache.bySocket, socket)
		codexLoadedCache.Unlock()
		return nil, err
	}
	if len(codexLoadedCache.bySocket) >= 32 {
		clear(codexLoadedCache.bySocket)
	}
	codexLoadedCache.bySocket[socket] = codexLoadedCacheEntry{at: time.Now(), threads: threads}
	codexLoadedCache.Unlock()
	return threads, nil
}

func cachedCodexLoadedThreads(socket string) ([]CodexLoadedThread, error) {
	const ttl = 2 * time.Second
	codexLoadedCache.Lock()
	entry, ok := codexLoadedCache.bySocket[socket]
	codexLoadedCache.Unlock()
	if ok && time.Since(entry.at) < ttl {
		return entry.threads, nil
	}
	threads, err := ReadCodexLoadedThreads(socket)
	if err != nil {
		return nil, err
	}
	codexLoadedCache.Lock()
	if len(codexLoadedCache.bySocket) >= 32 {
		clear(codexLoadedCache.bySocket)
	}
	codexLoadedCache.bySocket[socket] = codexLoadedCacheEntry{at: time.Now(), threads: threads}
	codexLoadedCache.Unlock()
	return threads, nil
}

type codexRPC struct {
	*websocket.Conn
	seq int
}

func (c *codexRPC) call(method string, params, result any) error {
	c.seq++
	if err := c.WriteJSON(map[string]any{"id": c.seq, "method": method, "params": params}); err != nil {
		return err
	}
	for range 100 {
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
			return &codexRejection{fmt.Errorf("Codex rejected %s (%d): %.240s", method, r.Error.Code, r.Error.Message)}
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

// ReadCodexLoadedThreads reads the loaded thread IDs and their (name, cwd)
// metadata from a local Codex control socket.
func ReadCodexLoadedThreads(socket string) ([]CodexLoadedThread, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	c, err := connectCodexControl(ctx, socket)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	loaded := map[string]bool{}
	var order []string
	cursor := ""
	truncated := true
	for range 16 {
		var r struct {
			Data       []string
			NextCursor string
		}
		params := map[string]any{"limit": 100}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if err := c.call("thread/loaded/list", params, &r); err != nil {
			return nil, err
		}
		for _, id := range r.Data {
			if len(id) == 36 && uuid.Validate(id) == nil && !loaded[id] {
				loaded[id] = true
				order = append(order, id)
			}
		}
		if r.NextCursor == "" {
			truncated = false
			break
		}
		cursor = r.NextCursor
	}
	if truncated {
		return nil, errors.New("Codex loaded thread list truncated")
	}
	if len(order) == 0 {
		return nil, nil
	}
	byID := make(map[string]CodexLoadedThread, len(order))
	const directReadLimit = 32
	if len(order) <= directReadLimit {
		// thread/read on just the loaded thread IDs is O(loaded) (~0.5ms each),
		// whereas thread/list scans every historical rollout file on disk (~600ms+).
		for _, id := range order {
			var r struct {
				Thread struct {
					ID   string `json:"id"`
					Name string `json:"name"`
					Cwd  string `json:"cwd"`
				} `json:"thread"`
			}
			if err := c.call("thread/read", map[string]any{"threadId": id, "includeTurns": false}, &r); err == nil && r.Thread.ID == id {
				byID[id] = CodexLoadedThread{ID: id, Name: strings.TrimSpace(r.Thread.Name), Cwd: r.Thread.Cwd}
			}
		}
	}
	if len(byID) < len(order) {
		cursor = ""
		for range 6 {
			var r struct {
				Data []struct {
					ID   string `json:"id"`
					Name string `json:"name"`
					Cwd  string `json:"cwd"`
				} `json:"data"`
				NextCursor string `json:"nextCursor"`
			}
			params := map[string]any{"limit": 100}
			if cursor != "" {
				params["cursor"] = cursor
			}
			if err := c.call("thread/list", params, &r); err != nil {
				break
			}
			for _, item := range r.Data {
				if loaded[item.ID] {
					if _, exists := byID[item.ID]; !exists {
						byID[item.ID] = CodexLoadedThread{ID: item.ID, Name: strings.TrimSpace(item.Name), Cwd: item.Cwd}
					}
				}
			}
			if len(byID) == len(loaded) || r.NextCursor == "" {
				break
			}
			cursor = r.NextCursor
		}
	}
	if len(byID) < len(order) {
		return nil, fmt.Errorf("incomplete Codex loaded thread metadata: %d of %d", len(byID), len(order))
	}
	out := make([]CodexLoadedThread, 0, len(byID))
	for _, id := range order {
		if t, ok := byID[id]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

func connectCodexControl(ctx context.Context, socket string) (*codexRPC, error) {
	d := websocket.Dialer{NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	ws, resp, err := d.DialContext(ctx, "ws://localhost/", nil)
	if resp != nil && resp.Body != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, err
	}
	deadline, _ := ctx.Deadline()
	ws.SetWriteDeadline(deadline)
	ws.SetReadDeadline(deadline)
	ws.SetReadLimit(4 << 20)
	c := &codexRPC{Conn: ws}
	if err := c.call("initialize", map[string]any{
		"clientInfo":   map[string]string{"name": "ax", "title": "AgentSwitch", "version": build.Display()},
		"capabilities": map[string]bool{"experimentalApi": true},
	}, nil); err != nil {
		ws.Close()
		return nil, err
	}
	if err := ws.WriteJSON(map[string]string{"method": "initialized"}); err != nil {
		ws.Close()
		return nil, err
	}
	return c, nil
}

type codexRejection struct{ error }

var ErrCodexDeliveryUnknown = errors.New("Codex did not confirm delivery. Check the conversation before sending again")

func SendLoadedCodexText(ctx context.Context, h config.Harness, file, id, requestID, text string) (bool, error) {
	if h.Format != "codex" || uuid.Validate(id) != nil || !CodexWriterBusy(h, file, id) {
		return false, nil
	}
	st, ok := h.TranscriptStore(file)
	if !ok {
		return false, nil
	}
	socket, err := CodexControlSocket(st)
	if err != nil || socket == "" {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	c, err := connectCodexControl(ctx, socket)
	if err != nil {
		return false, err
	}
	defer c.Close()
	var read struct {
		Thread struct {
			ID, Path string
			Status   struct{ Type string }
		}
	}
	if err := c.call("thread/read", map[string]any{"threadId": id, "includeTurns": false}, &read); err != nil {
		return false, err
	}
	if read.Thread.ID != id || read.Thread.Path == "" {
		return false, nil
	}
	expected, err := os.Stat(file)
	if err != nil {
		return false, err
	}
	actual, err := os.Stat(read.Thread.Path)
	if err != nil || !os.SameFile(expected, actual) {
		return false, err
	}
	var method string
	switch read.Thread.Status.Type {
	case "active":
		method = "thread/queue/add"
	case "idle":
		method = "turn/start"
	default:
		return false, nil
	}
	if requestID == "" {
		requestID = uuid.NewString()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	params := map[string]any{"threadId": id, "clientUserMessageId": requestID, "input": []map[string]string{{"type": "text", "text": text}}}
	var ack struct {
		Turn             struct{ ID string }
		QueuedSubmission struct{ ID, ClientUserMessageID string }
	}
	if err := c.call(method, params, &ack); err != nil {
		var rejected *codexRejection
		if errors.As(err, &rejected) {
			return false, err
		}
		return false, fmt.Errorf("%w: %v", ErrCodexDeliveryUnknown, err)
	}
	if method == "turn/start" && ack.Turn.ID != "" || method == "thread/queue/add" && ack.QueuedSubmission.ID != "" && ack.QueuedSubmission.ClientUserMessageID == requestID {
		return true, nil
	}
	return false, ErrCodexDeliveryUnknown
}
