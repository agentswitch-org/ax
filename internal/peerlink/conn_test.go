package peerlink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestReadFrameLimitsInflatedBytes(t *testing.T) {
	upgrader := websocket.Upgrader{EnableCompression: true}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		if err := ws.WriteMessage(websocket.TextMessage, bytes.Repeat([]byte{' '}, MaxFrameBytes+1)); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	ws, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	if !strings.Contains(resp.Header.Get("Sec-WebSocket-Extensions"), "permessage-deflate") {
		t.Fatal("test requires negotiated compression")
	}
	if _, err := NewConn(ws, Handlers{}).ReadFrame(); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("oversized decompressed frame: %v", err)
	}
}

func TestCanceledRPCDoesNotQueueReply(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &Conn{handlers: Handlers{OnRPC: func(context.Context, string, json.RawMessage) (any, error) {
		cancel()
		return "obsolete transcript", nil
	}}}
	conn.writeMu.Lock()
	defer conn.writeMu.Unlock()
	done := make(chan struct{})
	go func() {
		conn.dispatchRPC(ctx, Frame{ID: 1, Method: MethodTurns})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("abandoned read waited for the relay writer")
	}
}
