package relayagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/relayagent"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/gorilla/websocket"
)

func TestBuildWebSocketURL(t *testing.T) {
	cases := []struct {
		raw      string
		insecure bool
		want     string
		wantErr  bool
	}{
		{"https://ax.example.com", false, "wss://ax.example.com/api/v1/peers/connect", false},
		{"https://ax.example.com/sub/", false, "wss://ax.example.com/sub/api/v1/peers/connect", false},
		{"wss://ax.example.com/api/v1/peers/connect", false, "wss://ax.example.com/api/v1/peers/connect", false},
		{"ax.example.com", false, "wss://ax.example.com/api/v1/peers/connect", false},
		{"http://127.0.0.1:7742", false, "ws://127.0.0.1:7742/api/v1/peers/connect", false},
		{"http://localhost:7742", false, "ws://localhost:7742/api/v1/peers/connect", false},
		{"http://ax.example.com", false, "", true},
		{"http://ax.example.com", true, "ws://ax.example.com/api/v1/peers/connect", false},
		{"ftp://ax.example.com", false, "", true},
		{"", false, "", true},
	}
	for _, tc := range cases {
		got, err := relayagent.BuildWebSocketURL(tc.raw, tc.insecure)
		if tc.wantErr {
			if err == nil {
				t.Errorf("BuildWebSocketURL(%q, %v) = %q, want error", tc.raw, tc.insecure, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("BuildWebSocketURL(%q, %v) = (%q, %v), want (%q, nil)", tc.raw, tc.insecure, got, err, tc.want)
		}
	}
}

func TestServerPeerConfigValidation(t *testing.T) {
	valid := config.ServerConfig{
		PeerTokenEnv: "AX_PEER_TOKEN",
		Peers: []config.ServerPeer{
			{Name: "laptop-a", TokenEnv: "AX_PEER_TOKEN_LAPTOP_A"},
			{Name: "laptop-b", Token: "secret-b"},
		},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid peer config rejected: %v", err)
	}
	invalid := []config.ServerConfig{
		{Peers: []config.ServerPeer{{Name: "local", Token: "x"}}},
		{Peers: []config.ServerPeer{{Name: "bad/name", Token: "x"}}},
		{Peers: []config.ServerPeer{{Name: "laptop-a"}}},
		{Peers: []config.ServerPeer{{Name: "laptop-a", Token: "x", TokenEnv: "AX_TOK"}}},
		{Peers: []config.ServerPeer{{Name: "laptop-a", TokenEnv: "1BAD"}}},
		{Peers: []config.ServerPeer{{Name: "laptop-a", Token: "x"}, {Name: "laptop-a", Token: "y"}}},
		{PeerTokenEnv: "BAD-ENV"},
	}
	for i, sc := range invalid {
		if err := sc.Validate(); err == nil {
			t.Errorf("case %d: expected validation error for %+v", i, sc)
		}
	}
}

func TestPeerRelayEndpointAuthAndOrigin(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", NodeID: "server-node-1"}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tokAuth, err := serve.NewTokenAuthenticator("api-secret")
	if err != nil {
		t.Fatal(err)
	}

	disabledSrv, err := serve.New(serve.Options{
		Service:  svc,
		Auth:     tokAuth,
		EnableUI: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	tsDisabled := httptest.NewServer(disabledSrv)
	defer tsDisabled.Close()
	resp, err := http.Get(tsDisabled.URL + "/api/v1/peers/connect")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disabled peer endpoint status = %d, want 403", resp.StatusCode)
	}

	peerAuth := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	})
	enabledSrv, err := serve.New(serve.Options{
		Service:  svc,
		Auth:     tokAuth,
		PeerAuth: peerAuth,
		EnableUI: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(enabledSrv)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/peers/connect", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing bearer status = %d, want 401", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/v1/peers/connect", nil)
	req.Header.Set("Authorization", "Bearer wrong-secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status = %d, want 401", resp.StatusCode)
	}

	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/api/v1/peers/connect", nil)
	req.Header.Set("Authorization", "Bearer named-peer-secret")
	req.Header.Set("Origin", "https://evil.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("origin header status = %d, want 403", resp.StatusCode)
	}
}

func TestPeerRelayEndToEndRPCMediaAndLifecycle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	transcriptPath := filepath.Join(workDir, "sess-1.jsonl")
	transcriptBody := strings.Join([]string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hello from laptop-a"}}`,
		`{"type":"assistant","timestamp":"2026-01-01T00:00:01Z","message":{"role":"assistant","content":[{"type":"text","text":"relay reply confirmed"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcriptBody), 0o600); err != nil {
		t.Fatal(err)
	}

	peerSess := session.Session{
		Details: session.Details{
			ID:      "sess-relay-1",
			Harness: "claude",
			Title:   "Relay Session",
			Dir:     workDir,
			Last:    time.Now().UTC(),
		},
		File:   transcriptPath,
		Format: "claude",
	}

	peerSvc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{NodeID: "peer-node-1"}, nil
		},
		Mux: mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{peerSess}
		},
		PollInterval: 100 * time.Millisecond,
	})

	serverSvc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux:    "none",
				NodeID: "server-node-1",
				Server: config.ServerConfig{
					Peers: []config.ServerPeer{{Name: "laptop-a", Token: "named-peer-secret"}},
				},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		PollInterval:  100 * time.Millisecond,
	})

	tokAuth, err := serve.NewTokenAuthenticator("api-secret")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	})
	srv, err := serve.New(serve.Options{
		Service:  serverSvc,
		Auth:     tokAuth,
		PeerAuth: peerAuth,
		EnableUI: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	agent, err := relayagent.New(relayagent.Options{
		ServerURL:    ts.URL,
		Name:         "spoofed-name",
		Token:        "named-peer-secret",
		PollInterval: 100 * time.Millisecond,
		Service:      peerSvc,
		Log:          io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- agent.Run(ctx)
	}()

	apiGet := func(path string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer api-secret")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}

	deadline := time.Now().Add(5 * time.Second)
	var snap service.Snapshot
	for time.Now().Before(deadline) {
		code, body := apiGet("/api/v1/sessions")
		if code == http.StatusOK && json.Unmarshal(body, &snap) == nil {
			if snap.PeerStatus["laptop-a"] == "online" && len(snap.Sessions) == 1 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if snap.PeerStatus["laptop-a"] != "online" {
		t.Fatalf("peer_status = %+v, want laptop-a online", snap.PeerStatus)
	}
	if len(snap.Sessions) != 1 || snap.Sessions[0].Key != "laptop-a/sess-relay-1" {
		t.Fatalf("sessions = %+v, want laptop-a/sess-relay-1 (pinned name)", snap.Sessions)
	}

	code, body := apiGet("/api/v1/sessions/sess-relay-1/turns?host=laptop-a&limit=10")
	if code != http.StatusOK || !strings.Contains(string(body), "relay reply confirmed") {
		t.Fatalf("turns status=%d body=%s", code, string(body))
	}

	chk, err := serverSvc.CheckHost(context.Background(), "laptop-a")
	if err != nil {
		t.Fatalf("CheckHost(laptop-a): %v", err)
	}
	if chk.NodeID != "peer-node-1" || chk.Host != "laptop-a" {
		t.Fatalf("CheckHost = %+v", chk)
	}

	dirsRes, err := serverSvc.BrowseHostDirs(context.Background(), "laptop-a", workDir)
	if err != nil {
		t.Fatalf("BrowseHostDirs(laptop-a): %v", err)
	}
	if !dirsRes.Exists {
		t.Fatalf("expected %s to exist on peer", workDir)
	}

	hits, err := serverSvc.Search(context.Background(), "relay reply confirmed", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) == 0 || hits[0].Host != "laptop-a" || hits[0].ID != "sess-relay-1" {
		t.Fatalf("Search hits = %+v", hits)
	}

	largePayload := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("AX_RELAY_CHUNK_DATA_"), 16000)...)
	saved, err := serverSvc.SaveSessionAttachments(context.Background(), "laptop-a/sess-relay-1", []service.AttachmentUpload{{
		Name: "big-image.png",
		MIME: "image/png",
		Data: largePayload,
	}})
	if err != nil {
		t.Fatalf("SaveSessionAttachments over relay: %v", err)
	}
	if len(saved) != 1 || saved[0].Size != int64(len(largePayload)) {
		t.Fatalf("saved = %+v", saved)
	}

	metaFile, err := serverSvc.OpenSessionMediaWithOptions(context.Background(), "laptop-a/sess-relay-1", saved[0].Path, service.MediaOpenOptions{MetaOnly: true})
	if err != nil {
		t.Fatalf("OpenSessionMedia MetaOnly: %v", err)
	}
	_ = metaFile.Close()
	if metaFile.Size != int64(len(largePayload)) {
		t.Fatalf("metaFile.Size = %d, want %d", metaFile.Size, len(largePayload))
	}

	fullFile, err := serverSvc.OpenSessionMediaWithOptions(context.Background(), "laptop-a/sess-relay-1", saved[0].Path, service.MediaOpenOptions{})
	if err != nil {
		t.Fatalf("OpenSessionMedia full: %v", err)
	}
	gotBytes, err := io.ReadAll(fullFile.Reader)
	_ = fullFile.Close()
	if err != nil {
		t.Fatalf("read relay media: %v", err)
	}
	if !bytes.Equal(gotBytes, largePayload) {
		t.Fatalf("relay media mismatch: got %d bytes, want %d", len(gotBytes), len(largePayload))
	}

	rangeFile, err := serverSvc.OpenSessionMediaWithOptions(context.Background(), "laptop-a/sess-relay-1", saved[0].Path, service.MediaOpenOptions{
		HasRange:   true,
		RangeStart: 100,
		RangeEnd:   199,
	})
	if err != nil {
		t.Fatalf("OpenSessionMedia range: %v", err)
	}
	gotRange, err := io.ReadAll(rangeFile.Reader)
	_ = rangeFile.Close()
	if err != nil {
		t.Fatalf("read relay media range: %v", err)
	}
	if !bytes.Equal(gotRange, largePayload[100:200]) {
		t.Fatalf("relay media range mismatch: got %q, want %q", string(gotRange), string(largePayload[100:200]))
	}

	metricsRec := httptest.NewRecorder()
	srv.MetricsHandler().ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(metricsRec.Body.String(), `ax_serve_peers{status="online"} 1`) ||
		!strings.Contains(metricsRec.Body.String(), `ax_serve_peer_up{host="laptop-a"} 1`) {
		t.Fatalf("expected online peer metrics while connected:\n%s", metricsRec.Body.String())
	}

	cancel()
	<-done

	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		code, body := apiGet("/api/v1/sessions")
		if code == http.StatusOK && json.Unmarshal(body, &snap) == nil {
			if snap.PeerStatus["laptop-a"] == "offline" && len(snap.Sessions) == 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if snap.PeerStatus["laptop-a"] != "offline" || len(snap.Sessions) != 0 {
		t.Fatalf("after disconnect: peer_status=%+v sessions=%d", snap.PeerStatus, len(snap.Sessions))
	}
}

func TestPeerRelayRejectsSelfLoopAndNamedCollision(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	serverSvc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none", NodeID: "same-node-id"}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tokAuth, err := serve.NewTokenAuthenticator("api-secret")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	})
	srv, err := serve.New(serve.Options{
		Service:  serverSvc,
		Auth:     tokAuth,
		PeerAuth: peerAuth,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	wsURL, _ := relayagent.BuildWebSocketURL(ts.URL, true)

	dialHello := func(tok string, hello peerlink.HelloMsg) error {
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+tok)
		ws, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			return err
		}
		defer ws.Close()
		c := peerlink.NewConn(ws, peerlink.Handlers{})
		raw, _ := json.Marshal(hello)
		_ = c.SendFrame(peerlink.Frame{Type: peerlink.FrameHello, Payload: raw})
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, err = c.ReadFrame()
		return err
	}

	if err := dialHello("shared-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "laptop-a",
		NodeID: "other-node",
	}); err == nil {
		t.Fatalf("expected shared token claiming named peer 'laptop-a' to be closed")
	}

	if err := dialHello("named-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "laptop-a",
		NodeID: "same-node-id",
	}); err == nil {
		t.Fatalf("expected self-loop connection to be closed")
	}
}

func TestPeerLinkPTYStreamMultiplexing(t *testing.T) {
	upgrader := websocket.Upgrader{}
	resized := make(chan [2]uint16, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		var conn *peerlink.Conn
		conn = peerlink.NewConn(ws, peerlink.Handlers{
			OnPTYOpen: func(_ context.Context, id uint64, req peerlink.PTYOpenReq) {
				_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYData, StreamID: id, Data: []byte("ready:" + req.SessionID)})
			},
			OnPTYData: func(id uint64, data []byte) {
				_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYData, StreamID: id, Data: bytes.ToUpper(data)})
			},
			OnPTYResize: func(_ uint64, cols, rows uint16) {
				select {
				case resized <- [2]uint16{cols, rows}:
				default:
				}
			},
			OnPTYClose: func(id uint64, _ int, _ string) {
				_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FramePTYClose, StreamID: id, ExitCode: 0})
			},
		})
		_ = conn.Run(r.Context())
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ws, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := peerlink.NewConn(ws, peerlink.Handlers{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = client.Run(ctx) }()

	st, err := client.OpenPTY(peerlink.PTYOpenReq{
		SessionID: "demo-1",
		Cols:      100,
		Rows:      30,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	ev := <-st.Events()
	if string(ev.Data) != "ready:demo-1" {
		t.Fatalf("first event = %q, want ready:demo-1", string(ev.Data))
	}
	if err := st.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	ev = <-st.Events()
	if string(ev.Data) != "PING" {
		t.Fatalf("echo event = %q, want PING", string(ev.Data))
	}
	if err := st.Resize(132, 42); err != nil {
		t.Fatal(err)
	}
	select {
	case sz := <-resized:
		if sz != [2]uint16{132, 42} {
			t.Fatalf("resize = %v, want [132 42]", sz)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resize")
	}
}
