package serve

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/metrics"
)

// LogLevel defines the three supported verbosity levels for `ax serve`:
// error, info (default), and debug.
type LogLevel int

const (
	LogLevelError LogLevel = iota
	LogLevelInfo
	LogLevelDebug
)

// ParseLogLevel parses "error", "info" (or empty default), or "debug".
func ParseLogLevel(raw string) (LogLevel, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "info":
		return LogLevelInfo, nil
	case "error":
		return LogLevelError, nil
	case "debug":
		return LogLevelDebug, nil
	default:
		return LogLevelInfo, fmt.Errorf("serve: invalid log level %q (must be error, info, or debug)", raw)
	}
}

// String returns the canonical lowercase name of the log level.
func (l LogLevel) String() string {
	switch l {
	case LogLevelError:
		return "error"
	case LogLevelDebug:
		return "debug"
	default:
		return "info"
	}
}

// ServerLogger writes bounded, key=value server log lines to an io.Writer
// (stderr for `ax serve`) without emitting session IDs, prompts, raw URLs,
// query strings, credentials, or user identities.
type ServerLogger struct {
	mu    sync.Mutex
	level LogLevel
	out   io.Writer
	now   func() time.Time
}

func newServerLogger(level LogLevel, out io.Writer) *ServerLogger {
	if out == nil {
		out = io.Discard
	}
	return &ServerLogger{
		level: level,
		out:   out,
		now:   time.Now,
	}
}

func (l *ServerLogger) Level() LogLevel {
	if l == nil {
		return LogLevelInfo
	}
	return l.level
}

func (l *ServerLogger) enabled(lvl LogLevel) bool {
	return l != nil && l.out != nil && l.out != io.Discard && lvl <= l.level
}

func (l *ServerLogger) log(lvl LogLevel, event string, kv ...any) {
	if !l.enabled(lvl) {
		return
	}
	var b strings.Builder
	b.WriteString(l.now().UTC().Format(time.RFC3339))
	b.WriteString(" level=")
	b.WriteString(lvl.String())
	b.WriteString(" event=")
	b.WriteString(sanitizeLogToken(event))
	for i := 0; i+1 < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok || k == "" {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(sanitizeLogToken(k))
		b.WriteByte('=')
		b.WriteString(formatLogValue(kv[i+1]))
	}
	b.WriteByte('\n')

	l.mu.Lock()
	_, _ = io.WriteString(l.out, b.String())
	l.mu.Unlock()
}

func (l *ServerLogger) Error(event string, kv ...any) { l.log(LogLevelError, event, kv...) }
func (l *ServerLogger) Info(event string, kv ...any)  { l.log(LogLevelInfo, event, kv...) }
func (l *ServerLogger) Debug(event string, kv ...any) { l.log(LogLevelDebug, event, kv...) }

func sanitizeLogToken(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == '.' || c == '/' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func formatLogValue(v any) string {
	switch val := v.(type) {
	case int:
		return strconv.Itoa(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case uint64:
		return strconv.FormatUint(val, 10)
	case bool:
		return strconv.FormatBool(val)
	case float64:
		return strconv.FormatFloat(val, 'f', 3, 64)
	case string:
		if val == "" {
			return `""`
		}
		needsQuote := false
		for i := 0; i < len(val); i++ {
			c := val[i]
			if c <= ' ' || c == '"' || c == '=' || c == '\\' || c >= 0x7f {
				needsQuote = true
				break
			}
		}
		if !needsQuote {
			return val
		}
		return strconv.Quote(val)
	default:
		return strconv.Quote(fmt.Sprint(v))
	}
}

// Prometheus histogram buckets (seconds) tuned for local/SSH-backed HTTP APIs.
var httpDurationBuckets = [...]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

// Bounded route allowlist mapped from Go http.ServeMux patterns so raw URLs,
// session IDs, hostnames, and query parameters never enter labels or logs.
var boundedRoutes = map[string]string{
	"GET /{$}":                               "/",
	"GET /manifest.webmanifest":              "/manifest.webmanifest",
	"GET /assets/icon.svg":                   "/assets",
	"GET /assets/app.css":                    "/assets",
	"GET /assets/js/{file}":                  "/assets",
	"GET /assets/markdown.js":                "/assets",
	"GET /assets/xterm.js":                   "/assets",
	"GET /assets/xterm.css":                  "/assets",
	"GET /assets/addon-fit.js":               "/assets",
	"GET /api/v1/health":                     "/api/v1/health",
	"POST /api/v1/auth":                      "/api/v1/auth",
	"POST /api/v1/auth/logout":               "/api/v1/auth/logout",
	"GET /api/v1/auth/sso/login":             "/api/v1/auth/sso/login",
	"GET /api/v1/auth/callback":              "/api/v1/auth/callback",
	"GET /api/v1/sessions":                   "/api/v1/sessions",
	"POST /api/v1/sessions":                  "/api/v1/sessions",
	"GET /api/v1/sessions/{id}/turns":        "/api/v1/sessions/{id}/turns",
	"GET /api/v1/sessions/{id}/target":       "/api/v1/sessions/{id}/target",
	"GET /api/v1/sessions/{id}/terminal":     "/api/v1/sessions/{id}/terminal",
	"POST /api/v1/sessions/{id}/visit":       "/api/v1/sessions/{id}/visit",
	"POST /api/v1/sessions/{id}/focus":       "/api/v1/sessions/{id}/focus",
	"POST /api/v1/sessions/{id}/resume":      "/api/v1/sessions/{id}/resume",
	"POST /api/v1/sessions/{id}/send":        "/api/v1/sessions/{id}/send",
	"POST /api/v1/sessions/{id}/permissions": "/api/v1/sessions/{id}/permissions",
	"PATCH /api/v1/sessions/{id}":            "/api/v1/sessions/{id}",
	"POST /api/v1/sessions/{id}/move":        "/api/v1/sessions/{id}/move",
	"POST /api/v1/sessions/{id}/convert":     "/api/v1/sessions/{id}/convert",
	"DELETE /api/v1/sessions/{id}":           "/api/v1/sessions/{id}",
	"GET /api/v1/targets/layout":             "/api/v1/targets/layout",
	"GET /api/v1/targets/pane-stream":        "/api/v1/targets/pane-stream",
	"POST /api/v1/targets/action":            "/api/v1/targets/action",
	"GET /api/v1/search":                     "/api/v1/search",
	"GET /api/v1/locations":                  "/api/v1/locations",
	"POST /api/v1/locations":                 "/api/v1/locations",
	"GET /api/v1/locations/terminal":         "/api/v1/locations/terminal",
	"POST /api/v1/locations/focus":           "/api/v1/locations/focus",
	"POST /api/v1/locations/action":          "/api/v1/locations/action",
	"GET /api/v1/hosts":                      "/api/v1/hosts",
	"GET /api/v1/hosts/{host}/check":         "/api/v1/hosts/{host}/check",
	"GET /api/v1/hosts/{host}/dirs":          "/api/v1/hosts/{host}/dirs",
	"GET /api/v1/adapters":                   "/api/v1/adapters",
	"GET /api/v1/metrics":                    "/api/v1/metrics",
	"GET /api/v1/events":                     "/api/v1/events",
}

func isStreamingRoute(route string) bool {
	switch route {
	case "/api/v1/events", "/api/v1/sessions/{id}/terminal", "/api/v1/locations/terminal", "/api/v1/targets/pane-stream":
		return true
	default:
		return false
	}
}

func boundedMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
		return m
	default:
		return "OTHER"
	}
}

func statusClass(code int) string {
	switch {
	case code >= 200 && code < 300:
		return "2xx"
	case code >= 300 && code < 400:
		return "3xx"
	case code >= 400 && code < 500:
		return "4xx"
	case code >= 500 && code < 600:
		return "5xx"
	default:
		return "other"
	}
}

type reqMetricKey struct {
	method string
	route  string
	class  string
}

type histKey struct {
	method string
	route  string
}

type histSeries struct {
	buckets [len(httpDurationBuckets)]uint64
	count   uint64
	sum     float64
}

type serveTelemetry struct {
	startedAt time.Time

	mu           sync.Mutex
	requests     map[reqMetricKey]uint64
	errors       map[reqMetricKey]uint64
	durations    map[histKey]*histSeries
	authFailures map[string]uint64

	sseStreams      atomic.Int64
	terminalStreams atomic.Int64
	paneStreams     atomic.Int64
}

func newServeTelemetry() *serveTelemetry {
	return &serveTelemetry{
		startedAt:    time.Now(),
		requests:     map[reqMetricKey]uint64{},
		errors:       map[reqMetricKey]uint64{},
		durations:    map[histKey]*histSeries{},
		authFailures: map[string]uint64{"unauthorized": 0, "forbidden": 0, "rate_limited": 0},
	}
}

func (t *serveTelemetry) observeRequest(method, route string, status int, dur time.Duration) {
	if t == nil {
		return
	}
	m := boundedMethod(method)
	cls := statusClass(status)
	rk := reqMetricKey{method: m, route: route, class: cls}

	t.mu.Lock()
	t.requests[rk]++
	if status >= 400 {
		t.errors[rk]++
	}
	if !isStreamingRoute(route) {
		hk := histKey{method: m, route: route}
		hs, ok := t.durations[hk]
		if !ok {
			hs = &histSeries{}
			t.durations[hk] = hs
		}
		secs := dur.Seconds()
		if secs < 0 {
			secs = 0
		}
		hs.count++
		hs.sum += secs
		for i, upper := range httpDurationBuckets {
			if secs <= upper {
				hs.buckets[i]++
			}
		}
	}
	t.mu.Unlock()
}

func (t *serveTelemetry) recordAuthFailure(reason string) {
	if t == nil {
		return
	}
	switch reason {
	case "unauthorized", "forbidden", "rate_limited":
	default:
		return
	}
	t.mu.Lock()
	t.authFailures[reason]++
	t.mu.Unlock()
}

func (t *serveTelemetry) streamOpen(kind string) {
	if t == nil {
		return
	}
	switch kind {
	case "sse":
		t.sseStreams.Add(1)
	case "terminal":
		t.terminalStreams.Add(1)
	case "pane":
		t.paneStreams.Add(1)
	}
}

func (t *serveTelemetry) streamClose(kind string) {
	if t == nil {
		return
	}
	switch kind {
	case "sse":
		t.sseStreams.Add(-1)
	case "terminal":
		t.terminalStreams.Add(-1)
	case "pane":
		t.paneStreams.Add(-1)
	}
}

func promEscape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

// RenderProm renders Prometheus 0.0.4 exposition text combining existing
// internal/metrics.RenderProm session metrics with bounded ax serve telemetry.
func (s *Server) RenderProm(r *http.Request) (string, error) {
	summary, err := s.svc.ObservabilitySummary(r.Context())
	if err != nil {
		return "", err
	}

	var b strings.Builder
	// 1. Reuse existing aggregate session metrics from internal/metrics.
	b.WriteString(metrics.RenderProm(summary.LocalMetrics))

	// 2. Service process health and build info.
	fmt.Fprintln(&b, "# HELP ax_serve_up Whether the ax serve process is running (always 1).")
	fmt.Fprintln(&b, "# TYPE ax_serve_up gauge")
	fmt.Fprintln(&b, "ax_serve_up 1")

	fmt.Fprintln(&b, "# HELP ax_serve_info Static build metadata for ax serve.")
	fmt.Fprintln(&b, "# TYPE ax_serve_info gauge")
	fmt.Fprintf(&b, "ax_serve_info{version=\"%s\"} 1\n", promEscape(build.Display()))

	fmt.Fprintln(&b, "# HELP ax_serve_start_time_seconds Start time of ax serve in Unix seconds.")
	fmt.Fprintln(&b, "# TYPE ax_serve_start_time_seconds gauge")
	fmt.Fprintf(&b, "ax_serve_start_time_seconds %d\n", s.telemetry.startedAt.Unix())

	// 3. Aggregate session states (local + cached online peers; bounded 5-state set).
	fmt.Fprintln(&b, "# HELP ax_serve_sessions Aggregate session count by runtime state across local and online peer hosts.")
	fmt.Fprintln(&b, "# TYPE ax_serve_sessions gauge")
	for _, st := range [...]string{"working", "waiting", "idle", "stopped", "archived"} {
		fmt.Fprintf(&b, "ax_serve_sessions{state=\"%s\"} %d\n", st, summary.SessionStates[st])
	}

	// 4. Configured peer availability (bounded strictly to static [[host]] entries).
	fmt.Fprintln(&b, "# HELP ax_serve_peers Count of configured remote peer hosts by connectivity status.")
	fmt.Fprintln(&b, "# TYPE ax_serve_peers gauge")
	for _, st := range [...]string{"online", "offline", "checking"} {
		fmt.Fprintf(&b, "ax_serve_peers{status=\"%s\"} %d\n", st, summary.PeerStatusCounts[st])
	}
	if len(summary.PeerUp) > 0 {
		fmt.Fprintln(&b, "# HELP ax_serve_peer_up Whether a configured remote peer host is currently online (1) or not (0).")
		fmt.Fprintln(&b, "# TYPE ax_serve_peer_up gauge")
		hosts := make([]string, 0, len(summary.PeerUp))
		for h := range summary.PeerUp {
			hosts = append(hosts, h)
		}
		sort.Strings(hosts)
		for _, h := range hosts {
			val := 0
			if summary.PeerUp[h] {
				val = 1
			}
			fmt.Fprintf(&b, "ax_serve_peer_up{host=\"%s\"} %d\n", promEscape(h), val)
		}
	}

	// 5. Active live streams (bounded 3-kind set).
	fmt.Fprintln(&b, "# HELP ax_serve_active_streams Currently open live event and terminal streams.")
	fmt.Fprintln(&b, "# TYPE ax_serve_active_streams gauge")
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"sse\"} %d\n", s.telemetry.sseStreams.Load())
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"terminal\"} %d\n", s.telemetry.terminalStreams.Load())
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"pane\"} %d\n", s.telemetry.paneStreams.Load())

	// Snapshot HTTP counters & histograms under lock.
	s.telemetry.mu.Lock()
	reqs := make([]reqMetricKey, 0, len(s.telemetry.requests))
	reqVals := make(map[reqMetricKey]uint64, len(s.telemetry.requests))
	for k, v := range s.telemetry.requests {
		reqs = append(reqs, k)
		reqVals[k] = v
	}
	errs := make([]reqMetricKey, 0, len(s.telemetry.errors))
	errVals := make(map[reqMetricKey]uint64, len(s.telemetry.errors))
	for k, v := range s.telemetry.errors {
		errs = append(errs, k)
		errVals[k] = v
	}
	hkeys := make([]histKey, 0, len(s.telemetry.durations))
	hvals := make(map[histKey]histSeries, len(s.telemetry.durations))
	for k, v := range s.telemetry.durations {
		hkeys = append(hkeys, k)
		hvals[k] = *v
	}
	authFails := map[string]uint64{
		"unauthorized": s.telemetry.authFailures["unauthorized"],
		"forbidden":    s.telemetry.authFailures["forbidden"],
		"rate_limited": s.telemetry.authFailures["rate_limited"],
	}
	s.telemetry.mu.Unlock()

	fmt.Fprintln(&b, "# HELP ax_serve_auth_failures_total Total rejected authentication or authorization checks by reason.")
	fmt.Fprintln(&b, "# TYPE ax_serve_auth_failures_total counter")
	for _, reason := range [...]string{"unauthorized", "forbidden", "rate_limited"} {
		fmt.Fprintf(&b, "ax_serve_auth_failures_total{reason=\"%s\"} %d\n", reason, authFails[reason])
	}

	sort.Slice(reqs, func(i, j int) bool {
		if reqs[i].route != reqs[j].route {
			return reqs[i].route < reqs[j].route
		}
		if reqs[i].method != reqs[j].method {
			return reqs[i].method < reqs[j].method
		}
		return reqs[i].class < reqs[j].class
	})
	fmt.Fprintln(&b, "# HELP ax_http_requests_total Total HTTP requests handled by ax serve.")
	fmt.Fprintln(&b, "# TYPE ax_http_requests_total counter")
	for _, k := range reqs {
		fmt.Fprintf(&b, "ax_http_requests_total{method=\"%s\",route=\"%s\",status_class=\"%s\"} %d\n",
			k.method, promEscape(k.route), k.class, reqVals[k])
	}

	sort.Slice(errs, func(i, j int) bool {
		if errs[i].route != errs[j].route {
			return errs[i].route < errs[j].route
		}
		if errs[i].method != errs[j].method {
			return errs[i].method < errs[j].method
		}
		return errs[i].class < errs[j].class
	})
	fmt.Fprintln(&b, "# HELP ax_http_errors_total Total HTTP 4xx and 5xx responses returned by ax serve.")
	fmt.Fprintln(&b, "# TYPE ax_http_errors_total counter")
	for _, k := range errs {
		fmt.Fprintf(&b, "ax_http_errors_total{method=\"%s\",route=\"%s\",status_class=\"%s\"} %d\n",
			k.method, promEscape(k.route), k.class, errVals[k])
	}

	sort.Slice(hkeys, func(i, j int) bool {
		if hkeys[i].route != hkeys[j].route {
			return hkeys[i].route < hkeys[j].route
		}
		return hkeys[i].method < hkeys[j].method
	})
	fmt.Fprintln(&b, "# HELP ax_http_request_duration_seconds HTTP request latency distribution for non-streaming routes.")
	fmt.Fprintln(&b, "# TYPE ax_http_request_duration_seconds histogram")
	for _, k := range hkeys {
		hs := hvals[k]
		routeEsc := promEscape(k.route)
		for i, upper := range httpDurationBuckets {
			fmt.Fprintf(&b, "ax_http_request_duration_seconds_bucket{method=\"%s\",route=\"%s\",le=\"%g\"} %d\n",
				k.method, routeEsc, upper, hs.buckets[i])
		}
		fmt.Fprintf(&b, "ax_http_request_duration_seconds_bucket{method=\"%s\",route=\"%s\",le=\"+Inf\"} %d\n",
			k.method, routeEsc, hs.count)
		fmt.Fprintf(&b, "ax_http_request_duration_seconds_sum{method=\"%s\",route=\"%s\"} %g\n",
			k.method, routeEsc, hs.sum)
		fmt.Fprintf(&b, "ax_http_request_duration_seconds_count{method=\"%s\",route=\"%s\"} %d\n",
			k.method, routeEsc, hs.count)
	}

	return b.String(), nil
}

// MetricsHandler returns a dedicated least-privilege HTTP handler serving ONLY
// Prometheus text exposition on GET /metrics (for private loopback or cluster
// Prometheus scraping without exposing /api/v1/* or the UI).
func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		if r.URL.Path != "/metrics" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		start := time.Now()
		body, err := s.RenderProm(r)
		if err != nil {
			s.logger.Error("metrics_scrape_error", "status", http.StatusInternalServerError)
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, body)
		}
		s.logger.Debug("metrics_scrape", "status", http.StatusOK, "duration_ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	hijacked    bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.wroteHeader {
		return
	}
	r.status = code
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(p []byte) (int, error) {
	if !r.wroteHeader {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(p)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := r.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijacker not supported")
	}
	r.hijacked = true
	if !r.wroteHeader {
		r.status = http.StatusSwitchingProtocols
		r.wroteHeader = true
	}
	return h.Hijack()
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}
