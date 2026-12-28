//go:build !windows

package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

func TestTerminalInputStreamCoalescesWebSocketResizeBursts(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	queueCh := make(chan *service.TerminalInputQueue, 1)
	readerDone := make(chan struct{})
	handlerDone := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		q := terminalInputStream(ctx, func() {
			cancel()
			select {
			case <-readerDone:
			default:
				close(readerDone)
			}
		}, conn)
		queueCh <- q
		<-handlerDone
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()

	var q *service.TerminalInputQueue
	select {
	case q = <-queueCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for terminalInputStream")
	}
	defer close(handlerDone)

	sendResize := func(cols, rows int) {
		t.Helper()
		raw, _ := json.Marshal(termControlMsg{Type: "resize", Cols: cols, Rows: rows})
		if err := client.WriteMessage(websocket.TextMessage, raw); err != nil {
			t.Fatal(err)
		}
	}

	// Send Resize #1 and pop it to simulate forwardManagedInput blocked inside client.Resize.
	sendResize(140, 42)
	popCtx, cancelPop := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelPop()
	ev1, ok := q.Pop(popCtx)
	if !ok || ev1.Cols != 140 || ev1.Rows != 42 {
		t.Fatalf("first event=%+v ok=%v, want 140x42", ev1, ok)
	}

	// While Resize #1 is in flight, fire a rapid WebSocket resize burst,
	// a binary input frame, and a second resize burst.
	for _, sz := range [][2]int{{130, 40}, {120, 36}, {108, 32}, {96, 28}, {80, 24}} {
		sendResize(sz[0], sz[1])
	}
	if err := client.WriteMessage(websocket.BinaryMessage, []byte("abc")); err != nil {
		t.Fatal(err)
	}
	for _, sz := range [][2]int{{95, 29}, {86, 26}, {72, 22}} {
		sendResize(sz[0], sz[1])
	}
	_ = client.WriteControl(
		websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
		time.Now().Add(time.Second),
	)
	_ = client.Close()

	// Wait deterministically for the WebSocket reader goroutine to drain every
	// frame into the coalescing queue and hit EOF while Resize #1 stayed "in flight".
	select {
	case <-readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for WebSocket reader to drain burst")
	}

	var got []string
	for {
		ev, ok := q.Pop(popCtx)
		if !ok {
			break
		}
		if ev.Cols != 0 {
			got = append(got, fmt.Sprintf("%dx%d", ev.Cols, ev.Rows))
		} else {
			got = append(got, "data:"+string(ev.Data))
		}
	}

	want := []string{"80x24", "data:abc", "72x22"}
	if !slices.Equal(got, want) {
		t.Fatalf("coalesced WebSocket events=%v, want %v", got, want)
	}
}
