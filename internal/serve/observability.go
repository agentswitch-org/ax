package serve

import (
	"bufio"
	"cmp"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/metrics"
)

type LogLevel int

const (
	LogLevelError LogLevel = iota
	LogLevelInfo
	LogLevelDebug
)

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

func (l LogLevel) slogLevel() slog.Level {
	switch l {
	case LogLevelError:
		return slog.LevelError
	case LogLevelDebug:
		return slog.LevelDebug
	default:
		return slog.LevelInfo
	}
}

func newServerLogger(level LogLevel, out io.Writer) *slog.Logger {
	if out == nil {
		out = io.Discard
	}
	return slog.New(slog.NewTextHandler(out, &slog.HandlerOptions{
		Level: level.slogLevel(),
	}))
}

var httpDurationBuckets = [...]float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}

func boundedRoute(pattern string) string {
	if pattern == "" {
		return "unmatched"
	}
	_, path, ok := strings.Cut(pattern, " ")
	if !ok {
		path = pattern
	}
	switch path {
	case "/{$}":
		return "/"
	case "/s/{id...}":
		return "/s/{id}"
	case "/assets/{file...}":
		return "/assets"
	default:
		return path
	}
}

func isStreamingRoute(route string) bool {
	switch route {
	case "/api/v1/events", "/api/v1/sessions/{id}/events", "/api/v1/sessions/{id}/terminal", "/api/v1/locations/terminal", "/api/v1/targets/pane-stream", "/api/v1/targets/control", "/api/v1/peers/connect":
		return true
	default:
		return false
	}
}

func boundedMethod(m string) string {
	switch m {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions:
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

func (t *serveTelemetry) streamDelta(kind string, delta int64) {
	if t == nil {
		return
	}
	switch kind {
	case "sse":
		t.sseStreams.Add(delta)
	case "terminal":
		t.terminalStreams.Add(delta)
	case "pane":
		t.paneStreams.Add(delta)
	}
}

func (t *serveTelemetry) streamOpen(kind string)  { t.streamDelta(kind, 1) }
func (t *serveTelemetry) streamClose(kind string) { t.streamDelta(kind, -1) }

func promEscape(v string) string {
	v = strings.ReplaceAll(v, `\`, `\\`)
	v = strings.ReplaceAll(v, `"`, `\"`)
	v = strings.ReplaceAll(v, "\n", `\n`)
	return v
}

func writePromHeader(b *strings.Builder, name, typ, help string) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
}

func writePromReqCounters(b *strings.Builder, name, help string, counts map[reqMetricKey]uint64) {
	writePromHeader(b, name, "counter", help)
	keys := slices.Collect(maps.Keys(counts))
	slices.SortFunc(keys, func(a, b reqMetricKey) int {
		return cmp.Or(strings.Compare(a.route, b.route), strings.Compare(a.method, b.method), strings.Compare(a.class, b.class))
	})
	for _, k := range keys {
		fmt.Fprintf(b, "%s{method=\"%s\",route=\"%s\",status_class=\"%s\"} %d\n",
			name, k.method, promEscape(k.route), k.class, counts[k])
	}
}

func (s *Server) RenderProm(r *http.Request) (string, error) {
	summary, err := s.svc.ObservabilitySummary(r.Context())
	if err != nil {
		return "", err
	}

	var b strings.Builder
	b.WriteString(metrics.RenderProm(summary.LocalMetrics))

	writePromHeader(&b, "ax_serve_up", "gauge", "Whether the ax serve process is running (always 1).")
	fmt.Fprintln(&b, "ax_serve_up 1")

	writePromHeader(&b, "ax_serve_info", "gauge", "Static build metadata for ax serve.")
	fmt.Fprintf(&b, "ax_serve_info{version=\"%s\"} 1\n", promEscape(build.Display()))

	writePromHeader(&b, "ax_serve_start_time_seconds", "gauge", "Start time of ax serve in Unix seconds.")
	fmt.Fprintf(&b, "ax_serve_start_time_seconds %d\n", s.telemetry.startedAt.Unix())

	writePromHeader(&b, "ax_serve_sessions", "gauge", "Aggregate session count by runtime state across local and online peer hosts.")
	for _, st := range [...]string{"working", "waiting", "idle", "stopped", "archived"} {
		fmt.Fprintf(&b, "ax_serve_sessions{state=\"%s\"} %d\n", st, summary.SessionStates[st])
	}

	writePromHeader(&b, "ax_serve_peers", "gauge", "Count of configured remote peer hosts by connectivity status.")
	for _, st := range [...]string{"online", "offline", "checking"} {
		fmt.Fprintf(&b, "ax_serve_peers{status=\"%s\"} %d\n", st, summary.PeerStatusCounts[st])
	}
	if len(summary.PeerUp) > 0 {
		writePromHeader(&b, "ax_serve_peer_up", "gauge", "Whether a configured remote peer host is currently online (1) or not (0).")
		for _, h := range slices.Sorted(maps.Keys(summary.PeerUp)) {
			val := 0
			if summary.PeerUp[h] {
				val = 1
			}
			fmt.Fprintf(&b, "ax_serve_peer_up{host=\"%s\"} %d\n", promEscape(h), val)
		}
	}

	writePromHeader(&b, "ax_serve_active_streams", "gauge", "Currently open live event and terminal streams.")
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"sse\"} %d\n", s.telemetry.sseStreams.Load())
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"terminal\"} %d\n", s.telemetry.terminalStreams.Load())
	fmt.Fprintf(&b, "ax_serve_active_streams{kind=\"pane\"} %d\n", s.telemetry.paneStreams.Load())

	s.telemetry.mu.Lock()
	reqVals := maps.Clone(s.telemetry.requests)
	errVals := maps.Clone(s.telemetry.errors)
	hvals := make(map[histKey]histSeries, len(s.telemetry.durations))
	for k, v := range s.telemetry.durations {
		hvals[k] = *v
	}
	authFails := maps.Clone(s.telemetry.authFailures)
	s.telemetry.mu.Unlock()

	writePromHeader(&b, "ax_serve_auth_failures_total", "counter", "Total rejected authentication or authorization checks by reason.")
	for _, reason := range [...]string{"unauthorized", "forbidden", "rate_limited"} {
		fmt.Fprintf(&b, "ax_serve_auth_failures_total{reason=\"%s\"} %d\n", reason, authFails[reason])
	}

	writePromReqCounters(&b, "ax_http_requests_total", "Total HTTP requests handled by ax serve.", reqVals)
	writePromReqCounters(&b, "ax_http_errors_total", "Total HTTP 4xx and 5xx responses returned by ax serve.", errVals)

	hkeys := slices.Collect(maps.Keys(hvals))
	slices.SortFunc(hkeys, func(a, b histKey) int {
		return cmp.Or(strings.Compare(a.route, b.route), strings.Compare(a.method, b.method))
	})
	writePromHeader(&b, "ax_http_request_duration_seconds", "histogram", "HTTP request latency distribution for non-streaming routes.")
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
	errorCode   string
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
