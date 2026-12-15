package serve

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/metrics"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/wire"
)

func TestParseLogLevelAndConfigValidation(t *testing.T) {
	cases := []struct {
		in   string
		want LogLevel
		ok   bool
	}{
		{"", LogLevelInfo, true},
		{"info", LogLevelInfo, true},
		{"INFO", LogLevelInfo, true},
		{"error", LogLevelError, true},
		{"Error", LogLevelError, true},
		{"debug", LogLevelDebug, true},
		{"warn", LogLevelInfo, false},
		{"trace", LogLevelInfo, false},
		{"verbose", LogLevelInfo, false},
	}
	for _, tc := range cases {
		got, err := ParseLogLevel(tc.in)
		if tc.ok {
			if err != nil || got != tc.want {
				t.Errorf("ParseLogLevel(%q) = (%v, %v), want (%v, nil)", tc.in, got, err, tc.want)
			}
		} else if err == nil {
			t.Errorf("ParseLogLevel(%q) unexpectedly succeeded with %v", tc.in, got)
		}
	}

	sc := config.ServerConfig{LogLevel: "warn"}
	if err := sc.Validate(); err == nil {
		t.Fatalf("expected invalid server.log_level to fail validation")
	}
	sc = config.ServerConfig{Listen: "127.0.0.1:7742", MetricsListen: "127.0.0.1:7742", LogLevel: "info"}
	if err := sc.Validate(); err == nil {
		t.Fatalf("expected identical listen and metrics_listen to fail validation")
	}
	sc = config.ServerConfig{Listen: "127.0.0.1:7742", MetricsListen: "127.0.0.1:9090", LogLevel: "DEBUG"}
	if err := sc.Validate(); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	if sc.LogLevel != "debug" {
		t.Fatalf("expected normalized log_level=debug, got %q", sc.LogLevel)
	}
}

func TestServerLogLevelFilteringAndRedaction(t *testing.T) {
	newSrv := func(lvl LogLevel) (*Server, *bytes.Buffer) {
		var buf bytes.Buffer
		svc := service.New(service.Options{
			LoadConfig: func() (config.Config, error) {
				return config.Config{Mux: "none"}, nil
			},
			IndexSessions: func(config.Config) []session.Session { return nil },
		})
		proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "https://ax.example.com", nil)
		if err != nil {
			t.Fatal(err)
		}
		hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
			Header:       "X-Lab-Operator",
			AllowedUsers: []string{"alice@example.com"},
			Proxy:        proxy,
		})
		if err != nil {
			t.Fatal(err)
		}
		tokAuth, err := NewTokenAuthenticator("tok-secret-123")
		if err != nil {
			t.Fatal(err)
		}
		s, err := New(Options{
			Service:   svc,
			Auth:      NewChainAuthenticator(hdrAuth, tokAuth),
			Proxy:     proxy,
			EnableUI:  true,
			LogLevel:  lvl,
			LogWriter: &buf,
		})
		if err != nil {
			t.Fatal(err)
		}
		return s, &buf
	}

	srv, buf := newSrv(LogLevelInfo)
	reqHealth := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	srv.ServeHTTP(httptest.NewRecorder(), reqHealth)
	if buf.Len() != 0 {
		t.Fatalf("info level should suppress debug health probe log, got: %s", buf.String())
	}

	reqUnauth := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess-secret-999/turns?prompt=supersecret&token=tok-secret-123", nil)
	srv.ServeHTTP(httptest.NewRecorder(), reqUnauth)
	out := buf.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "msg=http_auth_rejected") || !strings.Contains(out, "route=/api/v1/sessions/{id}/turns") {
		t.Fatalf("expected bounded auth rejection log at info level, got: %s", out)
	}
	for _, secret := range []string{"sess-secret-999", "supersecret", "tok-secret-123", "alice@example.com"} {
		if strings.Contains(out, secret) {
			t.Fatalf("sensitive value %q leaked into server log: %s", secret, out)
		}
	}

	buf.Reset()
	reqAuthed := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess-secret-999/turns?prompt=supersecret", nil)
	reqAuthed.RemoteAddr = "127.0.0.1:43210"
	reqAuthed.Header.Set("X-Lab-Operator", "alice@example.com")
	srv.ServeHTTP(httptest.NewRecorder(), reqAuthed)
	out = buf.String()
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "msg=http_request") || !strings.Contains(out, "route=/api/v1/sessions/{id}/turns") {
		t.Fatalf("expected bounded http_request log, got: %s", out)
	}
	for _, secret := range []string{"sess-secret-999", "supersecret", "alice@example.com"} {
		if strings.Contains(out, secret) {
			t.Fatalf("sensitive value %q leaked into authenticated request log: %s", secret, out)
		}
	}

	srvErr, bufErr := newSrv(LogLevelError)
	srvErr.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil))
	if bufErr.Len() != 0 {
		t.Fatalf("error level should suppress 401 info log, got: %s", bufErr.String())
	}
	srvErr.logger.Error("synthetic_failure", "status", 500)
	if !strings.Contains(bufErr.String(), "level=ERROR") || !strings.Contains(bufErr.String(), "msg=synthetic_failure") || !strings.Contains(bufErr.String(), "status=500") {
		t.Fatalf("expected error entry at error level, got: %s", bufErr.String())
	}

	srvDbg, bufDbg := newSrv(LogLevelDebug)
	srvDbg.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
	srvDbg.MetricsHandler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/metrics", nil))
	dbgOut := bufDbg.String()
	if !strings.Contains(dbgOut, "level=DEBUG") || !strings.Contains(dbgOut, "msg=http_request") || !strings.Contains(dbgOut, "route=/api/v1/health") {
		t.Fatalf("expected debug health log, got: %s", dbgOut)
	}
	if !strings.Contains(dbgOut, "level=DEBUG") || !strings.Contains(dbgOut, "msg=metrics_scrape") || !strings.Contains(dbgOut, "status=200") {
		t.Fatalf("expected debug metrics_scrape log, got: %s", dbgOut)
	}
}

func TestPrometheusEndpointAndFormatValidation(t *testing.T) {
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{
				Mux: "none",
				Hosts: []config.Host{
					{Name: "worker-a", Transport: "ssh worker-a"},
					{Name: "worker-b", Transport: "ssh worker-b"},
				},
			}, nil
		},
		IndexSessions: func(config.Config) []session.Session { return nil },
		FetchPeer: func(_ context.Context, h config.Host) (wire.Report, error) {
			return wire.Report{
				SchemaVersion: 9,
				NodeID:        "node-" + h.Name,
				Hostname:      h.Name,
				Sessions: []wire.Session{
					{Details: session.Details{ID: "sess-private-" + h.Name, Harness: "pi", Title: "secret prompt title"}},
				},
			}, nil
		},
	})
	srv, err := New(Options{
		Service:  svc,
		Token:    "prom-test-token",
		EnableUI: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	rec401 := httptest.NewRecorder()
	srv.ServeHTTP(rec401, httptest.NewRequest(http.MethodGet, "/api/v1/sessions/sess-private-worker-a/turns?prompt=secret", nil))
	if rec401.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec401.Code)
	}

	reqJSON := httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil)
	reqJSON.Header.Set("Authorization", "Bearer prom-test-token")
	recJSON := httptest.NewRecorder()
	srv.ServeHTTP(recJSON, reqJSON)
	if recJSON.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/metrics JSON status = %d", recJSON.Code)
	}
	var snap metrics.Snapshot
	if err := json.Unmarshal(recJSON.Body.Bytes(), &snap); err != nil {
		t.Fatalf("GET /api/v1/metrics did not return valid JSON Snapshot: %v", err)
	}

	mh := srv.MetricsHandler()
	recNotFound := httptest.NewRecorder()
	mh.ServeHTTP(recNotFound, httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil))
	if recNotFound.Code != http.StatusNotFound {
		t.Fatalf("MetricsHandler /api/v1/sessions = %d, want 404", recNotFound.Code)
	}
	recMethod := httptest.NewRecorder()
	mh.ServeHTTP(recMethod, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if recMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("MetricsHandler POST /metrics = %d, want 405", recMethod.Code)
	}

	recProm := httptest.NewRecorder()
	mh.ServeHTTP(recProm, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recProm.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d", recProm.Code)
	}
	if ct := recProm.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain; version=0.0.4") {
		t.Fatalf("unexpected Content-Type: %q", ct)
	}
	body := recProm.Body.String()
	validatePrometheusText(t, body)

	for _, want := range []string{
		"ax_sessions_indexed ",
		"ax_session_cost_dollars ",
		`ax_session_tokens{kind="in"} `,
		"ax_serve_up 1",
		"ax_serve_info{version=",
		"ax_serve_start_time_seconds ",
		`ax_serve_sessions{state="working"} `,
		`ax_serve_peers{status="online"} `,
		`ax_serve_peer_up{host="worker-a"} `,
		`ax_serve_active_streams{kind="sse"} 0`,
		`ax_serve_auth_failures_total{reason="unauthorized"} 1`,
		`ax_http_requests_total{method="GET",route="/api/v1/sessions/{id}/turns",status_class="4xx"} 1`,
		`ax_http_errors_total{method="GET",route="/api/v1/sessions/{id}/turns",status_class="4xx"} 1`,
		`ax_http_request_duration_seconds_bucket{method="GET",route="/api/v1/sessions/{id}/turns",le="+Inf"} 1`,
		`ax_http_request_duration_seconds_count{method="GET",route="/api/v1/sessions/{id}/turns"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing expected Prometheus line %q in:\n%s", want, body)
		}
	}

	for _, forbidden := range []string{"sess-private-worker-a", "secret prompt title", "prom-test-token", "prompt=secret"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("forbidden sensitive value %q appeared in /metrics output", forbidden)
		}
	}
}

func TestInstrumentedSSEAndAuthenticatedSessionOpen(t *testing.T) {
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) {
			return config.Config{Mux: "none"}, nil
		},
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "sess-open-1", Harness: "pi", Title: "hello"}}}
		},
		PollInterval: 20 * time.Millisecond,
	})
	srv, err := New(Options{
		Service:   svc,
		Token:     "sse-test-token",
		EnableUI:  true,
		PingEvery: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv)
	defer ts.Close()

	reqSess, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/sessions", nil)
	reqSess.Header.Set("Authorization", "Bearer sse-test-token")
	respSess, err := http.DefaultClient.Do(reqSess)
	if err != nil {
		t.Fatal(err)
	}
	respSess.Body.Close()
	if respSess.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/sessions status = %d, want 200", respSess.StatusCode)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	reqSSE, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	reqSSE.Header.Set("Authorization", "Bearer sse-test-token")
	respSSE, err := http.DefaultClient.Do(reqSSE)
	if err != nil {
		t.Fatal(err)
	}
	if respSSE.StatusCode != http.StatusOK {
		respSSE.Body.Close()
		t.Fatalf("GET /api/v1/events status = %d, want 200", respSSE.StatusCode)
	}

	scanner := bufio.NewScanner(respSSE.Body)
	if !scanner.Scan() {
		respSSE.Body.Close()
		t.Fatalf("expected flushed SSE line through statusRecorder, got EOF/err: %v", scanner.Err())
	}

	recOpen := httptest.NewRecorder()
	srv.MetricsHandler().ServeHTTP(recOpen, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if !strings.Contains(recOpen.Body.String(), `ax_serve_active_streams{kind="sse"} 1`) {
		t.Fatalf("expected active sse stream gauge=1 while connected, got:\n%s", recOpen.Body.String())
	}

	cancel()
	respSSE.Body.Close()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if srv.telemetry.sseStreams.Load() == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := srv.telemetry.sseStreams.Load(); got != 0 {
		t.Fatalf("expected active sse stream gauge=0 after close, got %d", got)
	}
}

var (
	promMetricNameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	promLabelNameRe  = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

func validatePrometheusText(t *testing.T, body string) {
	t.Helper()
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	if len(lines) == 0 {
		t.Fatal("empty Prometheus response")
	}
	for i, line := range lines {
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# HELP ") || strings.HasPrefix(line, "# TYPE ") {
			continue
		}
		if strings.HasPrefix(line, "#") {
			t.Errorf("line %d: unexpected comment %q", i+1, line)
			continue
		}
		nameEnd := strings.IndexAny(line, "{ \t")
		if nameEnd <= 0 || !promMetricNameRe.MatchString(line[:nameEnd]) {
			t.Errorf("line %d: invalid Prometheus metric name in %q", i+1, line)
			continue
		}
		rest := line[nameEnd:]
		if strings.HasPrefix(rest, "{") {
			rest = rest[1:]
			inQuote := false
			escaped := false
			closeIdx := -1
			for j := 0; j < len(rest); j++ {
				c := rest[j]
				if escaped {
					escaped = false
					continue
				}
				if inQuote {
					if c == '\\' {
						escaped = true
					} else if c == '"' {
						inQuote = false
					}
					continue
				}
				if c == '"' {
					inQuote = true
				} else if c == '}' {
					closeIdx = j
					break
				}
			}
			if closeIdx < 0 {
				t.Errorf("line %d: unterminated label set in %q", i+1, line)
				continue
			}
			labelBlock := rest[:closeIdx]
			if labelBlock != "" {
				for p := 0; p < len(labelBlock); {
					eq := strings.IndexByte(labelBlock[p:], '=')
					if eq <= 0 || !promLabelNameRe.MatchString(labelBlock[p:p+eq]) {
						t.Errorf("line %d: invalid label name in %q", i+1, line)
						break
					}
					p += eq + 1
					if p >= len(labelBlock) || labelBlock[p] != '"' {
						t.Errorf("line %d: expected quoted label value in %q", i+1, line)
						break
					}
					p++
					esc := false
					closed := false
					for p < len(labelBlock) {
						c := labelBlock[p]
						p++
						if esc {
							esc = false
							continue
						}
						if c == '\\' {
							esc = true
						} else if c == '"' {
							closed = true
							break
						}
					}
					if !closed {
						t.Errorf("line %d: unterminated label quote in %q", i+1, line)
						break
					}
					if p < len(labelBlock) {
						if labelBlock[p] != ',' {
							t.Errorf("line %d: expected comma between labels in %q", i+1, line)
							break
						}
						p++
					}
				}
			}
			rest = rest[closeIdx+1:]
		}
		val := strings.TrimSpace(rest)
		if val == "" {
			t.Errorf("line %d: missing value in %q", i+1, line)
			continue
		}
		if _, err := strconv.ParseFloat(val, 64); err != nil {
			t.Errorf("line %d: invalid numeric value %q in %q", i+1, val, line)
		}
	}
}
