package relayagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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

func TestServerPeerConfigAndSecretValidation(t *testing.T) {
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
	longName := strings.Repeat("a", 65)
	invalid := []config.ServerConfig{
		{Peers: []config.ServerPeer{{Name: "local", Token: "x"}}},
		{Peers: []config.ServerPeer{{Name: "bad/name", Token: "x"}}},
		{Peers: []config.ServerPeer{{Name: longName, Token: "x"}}},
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

	if _, err := serve.NewPeerAuthenticator("", map[string]string{"a": "same", "b": "same"}); err == nil {
		t.Fatalf("expected duplicate named peer tokens to fail")
	}
	if _, err := serve.NewPeerAuthenticator("same", map[string]string{"a": "same"}); err == nil {
		t.Fatalf("expected shared token colliding with named peer to fail")
	}
	if _, err := serve.NewPeerAuthenticator("", map[string]string{"a": "api-secret"}, "api-secret"); err == nil {
		t.Fatalf("expected named peer reusing server API token to fail")
	}
	if _, err := serve.NewPeerAuthenticator("api-secret", nil, "api-secret"); err == nil {
		t.Fatalf("expected shared peer reusing server API token to fail")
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

	peerAuth, err := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	}, "api-secret")
	if err != nil {
		t.Fatal(err)
	}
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

type measuredPeerConn struct {
	net.Conn
	written *atomic.Int64
}

func (c measuredPeerConn) Write(p []byte) (int, error) {
	// Count before handing data to the socket: the gateway can finish
	// its HTTP response before the connector goroutine runs again.
	c.written.Add(int64(len(p)))
	return c.Conn.Write(p)
}

func TestPeerRelayEndToEndRPCMediaAndLifecycle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	workDir := t.TempDir()
	transcriptPath := filepath.Join(workDir, "sess-1.jsonl")
	// A substantial trace body that is still several KiB after compression.
	var output strings.Builder
	for i := range 3000 {
		output.WriteString(strconv.Itoa(i) + " ")
	}
	transcriptBody := strings.Join([]string{
		`{"type":"user","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"hello from laptop-a"}}`,
		`{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"Read","input":{"file_path":"fixture"}}]}}`,
		`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":"` + output.String() + `"}]}}`,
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
			return config.Config{NodeID: "peer-node-1", Harnesses: []config.Harness{
				{Name: "claude", Format: "claude"},
				{Name: "agy", Format: "antigravity", DB: config.StringList{filepath.Join(workDir, "agy", "conversation_summaries.db")}},
				{Name: "codex", Format: "codex", Glob: config.StringList{filepath.Join(workDir, "codex", "sessions", "*", "*", "*", "rollout-*.jsonl")}},
			}}, nil
		},
		Mux:       mux.New("none"),
		LocalOnly: true,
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
	peerAuth, err := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	}, "api-secret")
	if err != nil {
		t.Fatal(err)
	}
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

	var written atomic.Int64
	dialer := &websocket.Dialer{EnableCompression: true, NetDialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return measuredPeerConn{conn, &written}, nil
	}}
	agent, err := relayagent.New(relayagent.Options{
		Dialer:       dialer,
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

	apiDo := func(method, path string, hdrs map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, nil)
		req.Header.Set("Authorization", "Bearer api-secret")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	deadline := time.Now().Add(5 * time.Second)
	var snap service.Snapshot
	for time.Now().Before(deadline) {
		resp, body := apiDo(http.MethodGet, "/api/v1/sessions", nil)
		if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &snap) == nil {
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

	resp, body := apiDo(http.MethodGet, "/api/v1/hosts", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("hosts status = %d", resp.StatusCode)
	}
	var hostsPayload struct {
		Hosts        []string                 `json:"hosts"`
		Connections  []service.ConnectionInfo `json:"connections"`
		RelayEnabled bool                     `json:"relay_enabled"`
	}
	if err := json.Unmarshal(body, &hostsPayload); err != nil {
		t.Fatal(err)
	}
	if !hostsPayload.RelayEnabled {
		t.Fatalf("expected relay_enabled=true")
	}
	foundRelayConn := false
	for _, c := range hostsPayload.Connections {
		if c.Name == "laptop-a" && c.Kind == "relay" && c.Status == "online" && c.Sessions == 1 {
			foundRelayConn = true
		}
	}
	if !foundRelayConn {
		t.Fatalf("connections = %+v, want online relay laptop-a", hostsPayload.Connections)
	}

	page, err := serverSvc.ReadHistoryPage(ctx, "laptop-a/sess-relay-1", "0", 1)
	if err != nil || !page.More || len(page.Turns) != 1 || page.Turns[0].Text != "hello from laptop-a" {
		t.Fatalf("first forward relay page: %+v, %v", page, err)
	}
	page, err = serverSvc.ReadHistoryPage(ctx, "laptop-a/sess-relay-1", page.Cursor, 10)
	if err != nil || page.More || page.Reset || len(page.Turns) != 2 || page.Turns[1].Text != "relay reply confirmed" ||
		len(page.Turns[0].Trace) != 1 || page.Turns[0].Trace[0].Output != "" {
		t.Fatalf("second forward relay page: %+v, %v", page, err)
	}

	// Measure the connector uplink, not just the already-filtered HTTP body.
	const turnsPath = "/api/v1/sessions/sess-relay-1/turns?host=laptop-a&limit=10&status=0"
	before := written.Load()
	resp, body = apiDo(http.MethodGet, turnsPath+"&tools=summary", nil)
	summaryBytes := written.Load() - before
	if resp.StatusCode != 200 || !bytes.Contains(body, []byte(`"trace_summary":true`)) || bytes.Contains(body, []byte("2998 2999")) {
		t.Fatalf("summary status=%d bytes=%d", resp.StatusCode, len(body))
	}
	before = written.Load()
	resp, body = apiDo(http.MethodGet, turnsPath+"&tools=1", nil)
	fullBytes := written.Load() - before
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "relay reply confirmed") || !bytes.Contains(body, []byte("2998 2999")) {
		t.Fatalf("expanded turns status=%d bytes=%d", resp.StatusCode, len(body))
	}
	t.Logf("relay bytes: summary %d, expanded %d, uncompressed HTTP body %d", summaryBytes, fullBytes, len(body))
	if summaryBytes >= fullBytes/2 || fullBytes >= int64(len(body)) {
		t.Fatal("expected trace projection before relay and compression of the expanded response")
	}

	before = written.Load()
	resp, repeated := apiDo(http.MethodGet, turnsPath+"&tools=1", nil)
	repeatedBytes := written.Load() - before
	if resp.StatusCode != 200 || !bytes.Equal(repeated, body) || repeatedBytes >= fullBytes/2 {
		t.Fatalf("unchanged history: status=%d, relay bytes=%d, want identical body and smaller transfer", resp.StatusCode, repeatedBytes)
	}
	t.Logf("unchanged expanded history: %d relay bytes", repeatedBytes)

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

	mediaPath := "/api/v1/sessions/sess-relay-1/media?host=laptop-a&path=" + url.QueryEscape(saved[0].Path)

	headResp, _ := apiDo(http.MethodHead, mediaPath, nil)
	if headResp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD media status = %d, want 200", headResp.StatusCode)
	}
	if gotLen := headResp.Header.Get("Content-Length"); gotLen != strconv.Itoa(len(largePayload)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", gotLen, len(largePayload))
	}

	fullResp, fullBody := apiDo(http.MethodGet, mediaPath, nil)
	if fullResp.StatusCode != http.StatusOK || !bytes.Equal(fullBody, largePayload) {
		t.Fatalf("GET media status=%d len=%d want=%d", fullResp.StatusCode, len(fullBody), len(largePayload))
	}

	rangeResp, rangeBody := apiDo(http.MethodGet, mediaPath, map[string]string{"Range": "bytes=100-199"})
	if rangeResp.StatusCode != http.StatusPartialContent {
		t.Fatalf("GET media range status = %d, want 206; body=%q", rangeResp.StatusCode, string(rangeBody))
	}
	if !bytes.Equal(rangeBody, largePayload[100:200]) {
		t.Fatalf("GET media range mismatch: got %q, want %q", string(rangeBody), string(largePayload[100:200]))
	}

	shortResp, shortBody := apiDo(http.MethodGet, mediaPath, map[string]string{"Range": "bytes=0-1"})
	if shortResp.StatusCode != http.StatusPartialContent || !bytes.Equal(shortBody, largePayload[0:2]) {
		t.Fatalf("GET short prefix range status=%d body=%x want=%x", shortResp.StatusCode, shortBody, largePayload[0:2])
	}

	suffixResp, suffixBody := apiDo(http.MethodGet, mediaPath, map[string]string{"Range": "bytes=-10"})
	if suffixResp.StatusCode != http.StatusPartialContent || !bytes.Equal(suffixBody, largePayload[len(largePayload)-10:]) {
		t.Fatalf("GET suffix range status=%d body=%q want=%q", suffixResp.StatusCode, string(suffixBody), string(largePayload[len(largePayload)-10:]))
	}

	// Incompressible fixture: verifying one prefix must not pull the rest
	// through the same writer used for interactive RPCs.
	movie := make([]byte, 750012)
	copy(movie, "\x00\x00\x00\x18ftypisom")
	rng := rand.New(rand.NewPCG(42, 7))
	for i := 12; i < len(movie); i++ {
		movie[i] = byte(rng.Uint32())
	}
	if err := os.WriteFile(filepath.Join(workDir, "clip.mp4"), movie, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeVideo := written.Load()
	preview, err := serverSvc.OpenSessionMedia(ctx, "laptop-a/sess-relay-1", "clip.mp4")
	if err != nil {
		t.Fatal(err)
	}
	prefix := make([]byte, 4096)
	_, readErr := io.ReadFull(preview.Reader, prefix)
	if err := preview.Close(); err != nil {
		t.Fatal(err)
	}
	prefixBytes := written.Load() - beforeVideo
	if readErr != nil || !bytes.Equal(prefix, movie[:len(prefix)]) || prefixBytes >= 2*peerlink.MediaChunkSize {
		t.Fatalf("early video close: %d wire bytes for %d byte file: %v", prefixBytes, len(movie), readErr)
	}
	t.Logf("video prefix: %d wire bytes for %d byte file", prefixBytes, len(movie))
	for _, tc := range []struct {
		rangeHeader string
		want        []byte
	}{
		{"bytes=0-1", movie[:2]},
		{"bytes=0-", movie},
		{"bytes=5000-512345", movie[5000:512346]},
		{"bytes=-100", movie[len(movie)-100:]},
	} {
		resp, body := apiDo(http.MethodGet, "/api/v1/sessions/sess-relay-1/media?host=laptop-a&path=clip.mp4", map[string]string{"Range": tc.rangeHeader})
		if resp.StatusCode != 206 || resp.Header.Get("Content-Type") != "video/mp4" || !bytes.Equal(body, tc.want) {
			t.Fatalf("video %s: status=%d, got %d bytes, want %d", tc.rangeHeader, resp.StatusCode, len(body), len(tc.want))
		}
	}

	clipPath := "/api/v1/sessions/sess-relay-1/media?host=laptop-a&path=clip.mp4"
	staleResp, staleBody := apiDo(http.MethodGet, clipPath, map[string]string{"Range": "bytes=10-30", "If-Range": `"stale"`})
	if staleResp.StatusCode != http.StatusOK || !bytes.Equal(staleBody, movie) {
		t.Fatalf("stale If-Range: status=%d len=%d", staleResp.StatusCode, len(staleBody))
	}
	multiResp, multiBody := apiDo(http.MethodGet, clipPath, map[string]string{"Range": "bytes=700000-700021,100-200"})
	if multiResp.StatusCode != http.StatusPartialContent || !bytes.Contains(multiBody, movie[700000:700022]) || !bytes.Contains(multiBody, movie[100:201]) {
		t.Fatalf("non-contiguous ranges: status=%d len=%d", multiResp.StatusCode, len(multiBody))
	}
	// Same-owner forks should not upload the conversation and then send it
	// back. Include enough distinct text to detect even a compressed export.
	extra := `{"type":"user","message":{"role":"user","content":"` + output.String() + `"}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcriptBody+extra), 0o600); err != nil {
		t.Fatal(err)
	}
	launch := false
	beforeFork := written.Load()
	fork, err := serverSvc.Fork(t.Context(), service.ForkOptions{
		ID: "laptop-a/sess-relay-1", DestHost: "laptop-a", Harness: "agy", Dir: workDir, Launch: &launch,
	})
	if err != nil || fork.ID == "" || fork.Key != "laptop-a/"+fork.ID || fork.Harness != "agy" || fork.Messages < 3 || fork.Launched {
		t.Fatalf("same-host fork: %+v, %v", fork, err)
	}
	if size := written.Load() - beforeFork; size >= 4096 {
		t.Fatalf("same-host fork transferred %d bytes", size)
	} else {
		t.Logf("same-host fork: %d bytes", size)
	}
	// A saved fork with no active mux must surface a launch failure, not a
	// transport failure that invites creating the same fork a second time.
	attempt, err := serverSvc.Fork(t.Context(), service.ForkOptions{
		ID: "laptop-a/sess-relay-1", Harness: "agy", Dir: workDir, Name: "offline fork", Model: "fixture",
	})
	if err != nil || attempt.ID == "" || attempt.ID == fork.ID || attempt.LaunchError == "" || attempt.Launched ||
		attempt.Key != "laptop-a/"+attempt.ID || attempt.Messages != fork.Messages || attempt.Name != "offline fork" || attempt.Model != "fixture" {
		t.Fatalf("same-host saved fork with failed launch: %+v, %v", attempt, err)
	}

	// Explicit directory uses fork_local; inheriting it requires export and
	// chunked re-import. Both must reject before writing or attempting resume.
	lossy := strings.Replace(transcriptBody, `"tool_use_id":"a"`, `"tool_use_id":"a","is_error":true`, 1)
	if err := os.WriteFile(transcriptPath, []byte(lossy), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{workDir, ""} {
		opts := service.ForkOptions{ID: "laptop-a/sess-relay-1", Harness: "codex", Dir: dir, AllowLoss: new(false)}
		if res, err := serverSvc.Fork(t.Context(), opts); err == nil || !strings.Contains(err.Error(), "unsupported content") || res.ID != "" {
			t.Fatalf("strict fork dir=%q: %+v, %v", dir, res, err)
		}
	}
	if _, err := os.Stat(filepath.Join(workDir, "codex", "sessions")); !os.IsNotExist(err) {
		t.Fatalf("strict fork touched Codex store: %v", err)
	}
	for _, dir := range []string{workDir, ""} {
		opts := service.ForkOptions{ID: "laptop-a/sess-relay-1", Harness: "codex", Dir: dir, AllowLoss: new(true), Launch: new(false)}
		if res, err := serverSvc.Fork(t.Context(), opts); err != nil || len(res.Losses) == 0 || res.ID == "" || res.Launched {
			t.Fatalf("opted-in fork dir=%q: %+v, %v", dir, res, err)
		}
	}
	if got, err := os.ReadFile(transcriptPath); err != nil || string(got) != lossy {
		t.Fatalf("source changed after fork: %v", err)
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
		resp, body := apiDo(http.MethodGet, "/api/v1/sessions", nil)
		if resp.StatusCode == http.StatusOK && json.Unmarshal(body, &snap) == nil {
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

func TestPeerRelayRejectsSSHCaptureSelfLoopAndBoundsMetrics(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	serverSvc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux:    "none",
				NodeID: "same-node-id",
				Hosts:  []config.Host{{Name: "ssh-worker", Transport: "ssh ssh-worker"}},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tokAuth, err := serve.NewTokenAuthenticator("api-secret")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth, err := serve.NewPeerAuthenticator("shared-peer-secret", map[string]string{
		"laptop-a": "named-peer-secret",
	}, "api-secret")
	if err != nil {
		t.Fatal(err)
	}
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

	dialHello := func(tok string, hello peerlink.HelloMsg) (*websocket.Conn, error) {
		hdr := http.Header{}
		hdr.Set("Authorization", "Bearer "+tok)
		ws, _, err := websocket.DefaultDialer.Dial(wsURL, hdr)
		if err != nil {
			return nil, err
		}
		c := peerlink.NewConn(ws, peerlink.Handlers{})
		raw, _ := json.Marshal(hello)
		_ = c.SendFrame(peerlink.Frame{Type: peerlink.FrameHello, Payload: raw})
		_ = ws.SetReadDeadline(time.Now().Add(2 * time.Second))
		f, err := c.ReadFrame()
		if err != nil {
			_ = ws.Close()
			return nil, err
		}
		if f.Type != peerlink.FrameWelcome {
			_ = ws.Close()
			return nil, io.EOF
		}
		return ws, nil
	}

	if ws, err := dialHello("shared-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "ssh-worker",
		NodeID: "other-node",
	}); err == nil {
		_ = ws.Close()
		t.Fatalf("expected shared token claiming configured SSH host 'ssh-worker' to be rejected")
	}

	if ws, err := dialHello("shared-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "laptop-a",
		NodeID: "other-node",
	}); err == nil {
		_ = ws.Close()
		t.Fatalf("expected shared token claiming named peer 'laptop-a' to be rejected")
	}

	if ws, err := dialHello("named-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "laptop-a",
		NodeID: "same-node-id",
	}); err == nil {
		_ = ws.Close()
		t.Fatalf("expected self-loop connection to be rejected")
	}

	if ws, err := dialHello("named-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "laptop-a",
		NodeID: "",
	}); err == nil {
		_ = ws.Close()
		t.Fatalf("expected empty node_id connection to be rejected")
	}

	dynWS, err := dialHello("shared-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "ephemeral-box",
		NodeID: "dyn-node-1",
	})
	if err != nil {
		t.Fatalf("expected valid dynamic shared-token peer to connect: %v", err)
	}
	defer dynWS.Close()

	if hijackerWS, err := dialHello("shared-peer-secret", peerlink.HelloMsg{
		Proto:  peerlink.ProtoVersion,
		Name:   "ephemeral-box",
		NodeID: "dyn-node-other",
	}); err == nil {
		_ = hijackerWS.Close()
		t.Fatalf("expected second dynamic node claiming active alias to be rejected")
	}

	metricsRec := httptest.NewRecorder()
	srv.MetricsHandler().ServeHTTP(metricsRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	mBody := metricsRec.Body.String()
	if strings.Contains(mBody, `host="ephemeral-box"`) {
		t.Fatalf("dynamic shared-token peer must not emit unbounded Prometheus host label:\n%s", mBody)
	}
}

func TestPeerRelayReplacementDoesNotClearNewSnapshot(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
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
	})
	tokAuth, err := serve.NewTokenAuthenticator("api-secret")
	if err != nil {
		t.Fatal(err)
	}
	peerAuth, err := serve.NewPeerAuthenticator("", map[string]string{
		"laptop-a": "named-peer-secret",
	}, "api-secret")
	if err != nil {
		t.Fatal(err)
	}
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

	// An online handshake precedes the first inventory. Observe distinct
	// reports so the original peer cannot satisfy the replacement check.
	// Each fixture represents one connection. A reconnect by the old agent
	// would legitimately replace its successor while the new report is built.
	start := func(sessionID string) <-chan struct{} {
		t.Helper()
		peerSvc := service.New(service.Options{
			LoadConfig: func() (config.Config, error) { return config.Config{NodeID: "peer-node-1"}, nil },
			Mux:        mux.New("none"),
			LocalOnly:  true,
			IndexSessions: func(config.Config) []session.Session {
				return []session.Session{{Details: session.Details{ID: sessionID, Harness: "claude"}}}
			},
			PollInterval: 100 * time.Millisecond,
		})
		a, err := relayagent.New(relayagent.Options{ServerURL: ts.URL, Name: "laptop-a", Token: "named-peer-secret", Service: peerSvc, Log: io.Discard})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			if connected, err := relayagent.RunOnceForTest(a, ctx); !connected && ctx.Err() == nil {
				t.Errorf("connect %s: %v", sessionID, err)
			}
		}()
		t.Cleanup(func() { cancel(); <-done })
		return done
	}
	awaitReport := func(id string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			snap, err := serverSvc.Snapshot(t.Context(), service.ListOptions{IncludeArchived: true})
			if err != nil {
				t.Fatal(err)
			}
			if snap.PeerStatus["laptop-a"] == "online" && len(snap.Sessions) == 1 && snap.Sessions[0].Key == "laptop-a/"+id {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("never received report for %s", id)
	}
	firstDone := start("old")
	awaitReport("old")
	start("stay-alive")
	awaitReport("stay-alive")
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("replaced connection did not close")
	}

	snap, err := serverSvc.Snapshot(context.Background(), service.ListOptions{IncludeArchived: true})
	if err != nil {
		t.Fatal(err)
	}
	if snap.PeerStatus["laptop-a"] != "online" || len(snap.Sessions) != 1 || snap.Sessions[0].Key != "laptop-a/stay-alive" {
		t.Fatalf("replacement peer lost state after old peer closed: status=%+v sessions=%+v", snap.PeerStatus, snap.Sessions)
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

	st, err := client.OpenPTY(t.Context(), peerlink.PTYOpenReq{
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
