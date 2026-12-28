package peerlink

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/gorilla/websocket"
)

func TestRelayClientAttribution(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	joined := make(chan broker.ClientOrigin, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var upgrader websocket.Upgrader
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		owner := NewConn(ws, Handlers{
			OnRPC: func(ctx context.Context, method string, raw json.RawMessage) (any, error) {
				if string(raw) != `{"session_id":"fixture"}` {
					t.Errorf("changed legacy payload: %s", raw)
				}
				return broker.ClientOriginFrom(ctx), nil
			},
			OnPTYOpen: func(ctx context.Context, _ uint64, _ PTYOpenReq) { joined <- broker.ClientOriginFrom(ctx) },
		})
		_ = owner.Run(ctx)
	}))
	defer srv.Close()
	ws, _, err := websocket.DefaultDialer.DialContext(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	gateway := NewConn(ws, Handlers{})
	defer gateway.Close()
	go func() { _ = gateway.Run(ctx) }()
	web := caller.HTTP(ctx, strings.Repeat("a", 32))
	want := broker.ClientOriginFrom(web)
	want.Location = "relay"
	for _, method := range []string{MethodLaunch, MethodResume, MethodTurns, MethodReport, MethodSend, MethodStageDraft, MethodControlRun, MethodForkLocal, MethodImportIRCommit} {
		var got broker.ClientOrigin
		if err := gateway.Call(web, method, map[string]string{"session_id": "fixture"}, &got); err != nil {
			t.Fatal(err)
		}
		if method == MethodTurns || method == MethodReport {
			if got != (broker.ClientOrigin{}) {
				t.Fatalf("passive %s tagged as a client: %+v", method, got)
			}
		} else if got != want {
			t.Fatalf("%s: got %+v want %+v", method, got, want)
		}
	}
	stream, err := gateway.OpenPTY(web, PTYOpenReq{SessionID: "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	select {
	case got := <-joined:
		if got != want {
			t.Fatalf("joined as %+v, want %+v", got, want)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
