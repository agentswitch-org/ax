package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/agentfeed"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

func feedReport(node, run string) wire.Report {
	return wire.Report{SchemaVersion: wire.SchemaVersion, NodeID: node, Capability: &wire.Capability{AgentFeed: true, StageDraft: true}, Sessions: []wire.Session{{
		Details: session.Details{ID: "same"}, Managed: true, Runtime: state.Runtime{State: state.Live, ManagedRunID: run},
	}}}
}

func attachFeedPeer(t *testing.T, s *Service, host string, rpc peerlink.RPCHandler) *peerlink.Conn {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		var conn *peerlink.Conn
		conn = peerlink.NewConn(ws, peerlink.Handlers{OnRPC: rpc, OnPTYOpen: func(_ context.Context, id uint64, req peerlink.PTYOpenReq) {
			_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYReady, StreamID: id})
		}})
		_ = conn.Run(r.Context())
	}))
	t.Cleanup(srv.Close)
	ws, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := peerlink.NewConn(ws, peerlink.Handlers{})
	t.Cleanup(func() { conn.Close() })
	go func() { _ = conn.Run(t.Context()) }()
	rep := feedReport(host+"-node", "first")
	unregister, err := s.ActivateRelayPeer(host, rep.NodeID, true, conn, *rep.Capability)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unregister)
	s.ApplyRelayReport(host, conn, rep)
	return conn
}

func TestAgentFeedRelayOwnerIsolation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "gateway"}, nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var calls atomic.Int32
	for _, host := range []string{"one", "two", "redirect", "stale", "control"} {
		attachFeedPeer(t, s, host, func(_ context.Context, method string, payload json.RawMessage) (any, error) {
			var req peerlink.AgentFeedReq
			if method != peerlink.MethodAgentFeed || json.Unmarshal(payload, &req) != nil || req.SessionID != "same" || req.RunID != "first" {
				t.Errorf("unscoped request %s %s", method, payload)
				return nil, errors.New("wrong identity")
			}
			calls.Add(1)
			v := agentfeed.Snapshot{SessionID: req.SessionID, RunID: req.RunID, Revision: "1", Time: time.Now(), Phase: "working", Text: host}
			switch host {
			case "redirect":
				v.SessionID = "one/same"
			case "stale":
				v.RunID = "previous"
			case "control":
				v.Text = "\x1b[2J"
			}
			return peerlink.AgentFeedRes{Snapshot: &v}, nil
		})
	}
	for _, host := range []string{"one", "two"} {
		key := host + "/same"
		v, ok, err := s.AgentFeed(ctx, key)
		if err != nil || !ok || v.SessionID != key || v.Text != host {
			t.Fatal(key, v, err)
		}
	}
	for _, key := range []string{"redirect/same", "stale/same", "control/same", "one/two/same", "one/sa", "unknown/same"} {
		if v, ok, _ := s.AgentFeed(ctx, key); ok || v.Text != "" {
			t.Fatalf("foreign snapshot for %s: %+v", key, v)
		}
	}
	if n := calls.Load(); n != 5 {
		t.Fatalf("forwarded an unverified key: %d reads", n)
	}
	// A connection without the method cannot acquire it via an inventory.
	legacy := &peerlink.Conn{}
	unregister, err := s.ActivateRelayPeer("old", "old-node", true, legacy, wire.Capability{})
	if err != nil {
		t.Fatal(err)
	}
	defer unregister()
	s.ApplyRelayReport("old", legacy, feedReport("old-node", "first"))
	for range 10 {
		if _, ok, err := s.AgentFeed(ctx, "old/same"); ok || err != nil {
			t.Fatal("legacy peer must have no feed", err)
		}
	}
}

func TestAgentFeedSlowRelayAndLostConnection(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := New(Options{Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "gateway"}, nil }})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	started, release := make(chan struct{}, 2), make(chan struct{})
	var calls atomic.Int32
	conn := attachFeedPeer(t, s, "one", func(ctx context.Context, method string, payload json.RawMessage) (any, error) {
		if method == peerlink.MethodCheck {
			return peerlink.CheckRes{NodeID: "one-node"}, nil
		}
		calls.Add(1)
		started <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return peerlink.AgentFeedRes{Snapshot: &agentfeed.Snapshot{SessionID: "same", RunID: "first", Time: time.Now(), Revision: "1", Phase: "idle"}}, nil
		}
	})
	read := func() <-chan bool {
		result := make(chan bool, 1)
		go func() { _, ok, _ := s.AgentFeed(ctx, "one/same"); result <- ok }()
		select {
		case <-ctx.Done():
			t.Fatal("feed did not reach connector")
		case <-started:
		}
		return result
	}
	first := read()
	for range 5 {
		short, stop := context.WithTimeout(ctx, 5*time.Millisecond)
		_, ok, err := s.AgentFeed(short, "one/same")
		stop()
		if ok || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("canceled waiter", err)
		}
	}
	var check peerlink.CheckRes
	if err := conn.Call(ctx, peerlink.MethodCheck, nil, &check); err != nil || check.NodeID != "one-node" || calls.Load() != 1 {
		t.Fatal("ordinary call blocked or duplicate feed reads", check, err, calls.Load())
	}
	pty, err := conn.OpenPTY(t.Context(), peerlink.PTYOpenReq{SessionID: "same", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	defer pty.Close()
	select {
	case ev := <-pty.Events():
		if !ev.Ready {
			t.Fatal(ev)
		}
	case <-ctx.Done():
		t.Fatal("feed blocked terminal")
	}
	s.ApplyRelayReport("one", conn, feedReport("one-node", "replacement"))
	release <- struct{}{}
	if <-first {
		t.Fatal("late reply leaked across a run switch")
	}
	second := read()
	conn.Close()
	if <-second || ctx.Err() != nil {
		t.Fatal("lost connection failed to unblock read")
	}
	if _, ok, _ := s.AgentFeed(ctx, "one/same"); ok {
		t.Fatal("served cached snapshot on a closed connection")
	}
}
