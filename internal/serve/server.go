// Package serve implements AX's optional local HTTP + SSE API and embedded
// zero-dependency Web Companion UI over internal/service.
package serve

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/live"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/uistate"
	"github.com/agentswitch-org/ax/internal/update"
)

//go:embed ui/index.html
var uiHTML []byte

//go:embed ui/app.css
var appCSS []byte

//go:embed ui/js/*.js
var uiJSFS embed.FS

//go:embed ui/markdown.js
var markdownJS []byte

//go:embed ui/manifest.webmanifest
var manifestJSON []byte

//go:embed ui/icon.svg
var iconSVG []byte

//go:embed ui/vendor/xterm.js
var xtermJS []byte

//go:embed ui/vendor/xterm.css
var xtermCSS []byte

//go:embed ui/vendor/addon-fit.js
var xtermFitJS []byte

//go:embed ui/vendor/mermaid.min.js
var mermaidJS []byte

const authCookieName = "ax_session"

// Options configures the HTTP + SSE API server.
type Options struct {
	Service          *service.Service
	Token            string
	Auth             Authenticator
	PeerAuth         *PeerAuthenticator
	Cookies          *SessionCookies
	Proxy            *ProxyPolicy // optional prebuilt reverse-proxy & origin policy
	PublicURL        string       // optional external base URL (e.g. https://ax.example.com)
	TrustedProxies   []string     // CIDR/IP allowlist for X-Forwarded-* and trusted SSO headers
	TrustedOrigins   []string     // additional allowed Origin headers
	OIDC             *OIDCAuthenticator
	LogoutURL        string // optional post-logout redirect URL (e.g. /oauth2/sign_out)
	ReadOnly         bool
	NoTerminal       bool
	EnableUI         bool
	PingEvery        time.Duration
	MaxBodySize      int64
	LogLevel         LogLevel
	LogWriter        io.Writer
	PlanSessionTerm  func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error)
	PlanLocationTerm func(context.Context, mux.Location) (service.TerminalPlan, error)
	LoadConfig       func() (config.Config, error)
}

// Server wraps an http.Handler serving AX's authenticated /api/v1/* endpoints
// and optional embedded Web Companion UI.
type Server struct {
	svc              *service.Service
	auth             Authenticator
	peerAuth         *PeerAuthenticator
	cookies          *SessionCookies
	proxy            *ProxyPolicy
	oidc             *OIDCAuthenticator
	logoutURL        string
	loginLimiter     *loginRateLimiter
	logger           *slog.Logger
	telemetry        *serveTelemetry
	bootID           string
	readOnly         bool
	noTerminal       bool
	enableUI         bool
	pingEvery        time.Duration
	maxBodySize      int64
	planSessionTerm  func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error)
	planLocationTerm func(context.Context, mux.Location) (service.TerminalPlan, error)
	loadConfig       func() (config.Config, error)
	mux              *http.ServeMux
}

// New constructs a Server. Either Auth or a non-empty Token must be provided
// so every API endpoint (except /api/v1/health and the login splash) requires auth.
func New(opts Options) (*Server, error) {
	if opts.Service == nil {
		return nil, errors.New("serve: service is required")
	}
	proxy := opts.Proxy
	if proxy == nil {
		var err error
		proxy, err = NewProxyPolicy(opts.TrustedProxies, opts.PublicURL, opts.TrustedOrigins)
		if err != nil {
			return nil, err
		}
	}
	cookies := opts.Cookies
	auth := opts.Auth
	if auth == nil {
		tokAuth, err := NewTokenAuthenticatorWithCookies(opts.Token, cookies, proxy)
		if err != nil {
			return nil, err
		}
		auth = tokAuth
		if cookies == nil {
			cookies = tokAuth.cookies
		}
	}
	ping := opts.PingEvery
	if ping <= 0 {
		ping = 20 * time.Second
	}
	maxBody := opts.MaxBodySize
	if maxBody <= 0 {
		maxBody = 1 << 20 // 1 MiB
	}
	var bootBytes [8]byte
	_, _ = rand.Read(bootBytes[:])
	s := &Server{
		svc:              opts.Service,
		auth:             auth,
		peerAuth:         opts.PeerAuth,
		cookies:          cookies,
		proxy:            proxy,
		oidc:             opts.OIDC,
		logoutURL:        strings.TrimSpace(opts.LogoutURL),
		loginLimiter:     newLoginRateLimiter(loginFailureLimit, loginFailureWindow),
		logger:           newServerLogger(opts.LogLevel, opts.LogWriter),
		telemetry:        newServeTelemetry(),
		bootID:           hex.EncodeToString(bootBytes[:]),
		readOnly:         opts.ReadOnly,
		noTerminal:       opts.NoTerminal,
		enableUI:         opts.EnableUI,
		pingEvery:        ping,
		maxBodySize:      maxBody,
		planSessionTerm:  opts.PlanSessionTerm,
		planLocationTerm: opts.PlanLocationTerm,
		loadConfig:       opts.LoadConfig,
		mux:              http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

// LoadOrCreateToken reads the persistent 256-bit serve token from AX's state
// directory (mode 0600), generating one if absent.
func LoadOrCreateToken() (string, error) {
	path := filepath.Join(axdir.State(""), "serve-token")
	if b, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(b)); len(tok) >= 32 {
			return tok, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("generate serve token: %w", err)
	}
	tok := hex.EncodeToString(raw)
	if err := axdir.WriteFileAtomic(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", fmt.Errorf("save serve token: %w", err)
	}
	return tok, nil
}

// IsLoopbackAddr reports whether a host:port listen address targets loopback only.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.Trim(host, "[]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	start := time.Now()
	_, pattern := s.mux.Handler(r)
	route, ok := boundedRoutes[pattern]
	if !ok {
		route = "unmatched"
	}
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	s.mux.ServeHTTP(rec, r)
	dur := time.Since(start)
	s.telemetry.observeRequest(r.Method, route, rec.status, dur)
	method := boundedMethod(r.Method)
	ms := dur.Milliseconds()
	switch {
	case rec.errorCode != "" && rec.status < 500:
		s.logger.Info("http_request", "method", method, "route", route, "status", rec.status, "duration_ms", ms, "reason", rec.errorCode)
	case rec.status >= 500:
		s.logger.Error("http_request", "method", method, "route", route, "status", rec.status, "duration_ms", ms, "reason", rec.errorCode)
	case rec.status == http.StatusUnauthorized || rec.status == http.StatusForbidden || rec.status == http.StatusTooManyRequests:
		s.logger.Info("http_auth_rejected", "method", method, "route", route, "status", rec.status, "duration_ms", ms)
	case route == "/assets" || route == "/manifest.webmanifest" || route == "/api/v1/health":
		s.logger.Debug("http_request", "method", method, "route", route, "status", rec.status, "duration_ms", ms)
	default:
		s.logger.Info("http_request", "method", method, "route", route, "status", rec.status, "duration_ms", ms)
	}
}

func (s *Server) routes() {
	if s.enableUI {
		s.mux.HandleFunc("GET /{$}", s.handleUI)
		s.mux.HandleFunc("GET /s/{id...}", s.handleUI)
		s.mux.HandleFunc("GET /target", s.handleUI)
		s.mux.HandleFunc("GET /manifest.webmanifest", serveAppAsset("application/manifest+json; charset=utf-8", manifestJSON))
		s.mux.HandleFunc("GET /assets/{file...}", serveUIAsset)
	}
	s.mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/peers/connect", s.handlePeerConnect)
	s.mux.HandleFunc("POST /api/v1/auth", s.requireSameOrigin(s.handleAuth))
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.requireSameOrigin(s.handleLogout))
	if s.oidc != nil {
		s.mux.HandleFunc("GET /api/v1/auth/sso/login", s.oidc.HandleStart)
		s.mux.HandleFunc("GET /api/v1/auth/callback", s.oidc.HandleCallback)
	}

	// Authenticated read endpoints.
	s.mux.HandleFunc("GET /api/v1/sessions", s.requireAuth(s.handleListSessions))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/turns", s.requireAuth(s.handleTurns))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/media", s.requireAuth(s.handleSessionMedia))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/target", s.requireAuth(s.handleSessionTarget))
	s.mux.HandleFunc("GET /api/v1/targets/layout", s.requireAuth(s.handleTargetLayout))
	s.mux.HandleFunc("GET /api/v1/search", s.requireAuth(s.handleSearch))
	s.mux.HandleFunc("GET /api/v1/locations", s.requireAuth(s.handleLocations))
	s.mux.HandleFunc("GET /api/v1/restore/plan", s.requireAuth(s.handleRestorePlan))
	s.mux.HandleFunc("GET /api/v1/backups/locations", s.requireAuth(s.handleBackupLocations))
	s.mux.HandleFunc("GET /api/v1/backups", s.requireAuth(s.handleBackupList))
	s.mux.HandleFunc("GET /api/v1/backups/inspect", s.requireAuth(s.handleBackupInspect))
	s.mux.HandleFunc("POST /api/v1/backups/verify", s.requireAuth(s.handleBackupVerify))

	s.mux.HandleFunc("GET /api/v1/hosts", s.requireAuth(s.handleHosts))
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/check", s.requireAuth(s.handleHostCheck))
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/dirs", s.requireAuth(s.handleHostDirs))
	s.mux.HandleFunc("GET /api/v1/adapters", s.requireAuth(s.handleAdapters))
	s.mux.HandleFunc("GET /api/v1/metrics", s.requireAuth(s.handleMetrics))
	s.mux.HandleFunc("GET /api/v1/events", s.requireAuth(s.handleEvents))

	// Authenticated interactive PTY WebSocket endpoints (enforce same-origin + per-identity write + !noTerminal).
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/terminal", s.requireWrite(s.handleSessionTerminal))
	s.mux.HandleFunc("GET /api/v1/locations/terminal", s.requireWrite(s.handleLocationTerminal))
	s.mux.HandleFunc("GET /api/v1/targets/pane-stream", s.requireWrite(s.handlePaneStream))
	s.mux.HandleFunc("GET /api/v1/targets/control", s.requireWrite(s.handleTargetControl))

	// Authenticated mutating endpoints (enforce Origin check + !readOnly).
	s.mux.HandleFunc("POST /api/v1/targets/action", s.requireWrite(s.handleTargetAction))
	s.mux.HandleFunc("POST /api/v1/sessions", s.requireWrite(s.handleLaunch))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/visit", s.requireWrite(s.handleVisit))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/focus", s.requireWrite(s.handleFocus))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/resume", s.requireWrite(s.handleResume))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/send", s.requireWrite(s.handleSend))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/attachments", s.requireWrite(s.handleUploadAttachment))
	s.mux.HandleFunc("POST /api/v1/attachments", s.requireWrite(s.handleUploadAttachment))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/permissions", s.requireWrite(s.handlePermissions))
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.requireWrite(s.handlePatchMeta))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/move", s.requireWrite(s.handleMoveSession))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/convert", s.requireWrite(s.handleConvert))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/fork", s.requireWrite(s.handleFork))
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.requireWrite(s.handleKill))
	s.mux.HandleFunc("POST /api/v1/locations", s.requireWrite(s.handleCreateLocation))
	s.mux.HandleFunc("POST /api/v1/locations/focus", s.requireWrite(s.handleFocusLocation))
	s.mux.HandleFunc("POST /api/v1/locations/action", s.requireWrite(s.handleChangeLocation))
	s.mux.HandleFunc("POST /api/v1/restore", s.requireWrite(s.handleRestoreExecute))
	s.mux.HandleFunc("POST /api/v1/restore/dismiss", s.requireWrite(s.handleRestoreDismiss))
	s.mux.HandleFunc("POST /api/v1/backups/create", s.requireWrite(s.handleBackupCreate))
	s.mux.HandleFunc("POST /api/v1/backups/restore", s.requireWrite(s.handleBackupRestore))

	s.mux.HandleFunc("PATCH /api/v1/ui-prefs", s.requireWrite(s.handlePatchUIPrefs))
}

func (s *Server) authenticate(r *http.Request) (Identity, bool) {
	return s.auth.Authenticate(r)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := s.authenticate(r)
		if !ok {
			s.telemetry.recordAuthFailure("unauthorized")
			writeError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		next(w, r.WithContext(withIdentity(r.Context(), id)))
	}
}

func (s *Server) sameOrigin(r *http.Request) bool {
	return s.proxy.SameOrigin(r)
}

func (s *Server) requireSameOrigin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !s.sameOrigin(r) {
			s.telemetry.recordAuthFailure("forbidden")
			writeError(w, http.StatusForbidden, "cross-origin mutation rejected")
			return
		}
		next(w, r)
	}
}

func (s *Server) requireWrite(next http.HandlerFunc) http.HandlerFunc {
	return s.requireSameOrigin(s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		id, _ := IdentityFromContext(r.Context())
		if s.readOnly || id.ReadOnly {
			s.telemetry.recordAuthFailure("forbidden")
			writeError(w, http.StatusForbidden, "server is running in read-only mode")
			return
		}
		next(w, r)
	}))
}

func serveAppAsset(contentType string, data []byte) http.HandlerFunc {
	tag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
	compress := sync.OnceValue(func() []byte {
		var buf bytes.Buffer
		writer := gzip.NewWriter(&buf)
		_, _ = writer.Write(data)
		_ = writer.Close()
		return buf.Bytes()
	})
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "public, no-cache")
		}
		w.Header().Add("Vary", "Accept-Encoding")
		body, etag := data, tag
		switch transcriptEncoding(r.Header.Values("Accept-Encoding")) {
		case "":
			w.WriteHeader(http.StatusNotAcceptable)
			return
		case "gzip":
			body = compress()
			etag = strings.TrimSuffix(tag, `"`) + `-gzip"`
			w.Header().Set("Content-Encoding", "gzip")
		}
		w.Header().Set("ETag", etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}
}

type webBundle struct {
	prefix string
	index  []byte
	files  map[string]http.HandlerFunc
}

var embeddedUI = sync.OnceValue(func() webBundle {
	files := make(map[string]http.HandlerFunc)
	hash := sha256.New()
	add := func(name, contentType string, data []byte) {
		fmt.Fprintf(hash, "%s:%x\n", name, sha256.Sum256(data))
		files[name] = serveAppAsset(contentType+"; charset=utf-8", data)
	}
	add("icon.svg", "image/svg+xml", iconSVG)
	add("app.css", "text/css", appCSS)
	add("markdown.js", "application/javascript", markdownJS)
	add("xterm.css", "text/css", xtermCSS)
	add("xterm.js", "application/javascript", xtermJS)
	add("addon-fit.js", "application/javascript", xtermFitJS)
	add("mermaid.min.js", "application/javascript", mermaidJS)

	entries, err := uiJSFS.ReadDir("ui/js")
	if err != nil {
		panic(err)
	}
	for _, entry := range entries {
		name := "js/" + entry.Name()
		data, err := uiJSFS.ReadFile("ui/" + name)
		if err != nil {
			panic(err)
		}
		add(name, "application/javascript", data)
	}
	prefix := hex.EncodeToString(hash.Sum(nil)[:12]) + "/"
	index := bytes.ReplaceAll(uiHTML, []byte("/assets/"), []byte("/assets/"+prefix))
	index = bytes.ReplaceAll(index, []byte("{{AX_VERSION}}"), []byte(html.EscapeString(build.Display())))
	return webBundle{prefix: prefix, index: index, files: files}
})

func serveUIAsset(w http.ResponseWriter, r *http.Request) {
	bundle := embeddedUI()
	name, versioned := strings.CutPrefix(r.PathValue("file"), bundle.prefix)
	handler, ok := bundle.files[name]
	if !ok || strings.Contains(strings.ToLower(r.URL.EscapedPath()), "%2f") {
		http.NotFound(w, r)
		return
	}
	if versioned {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	handler(w, r)
}

const uiCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: https:; media-src 'self' https:; font-src 'self' data:; connect-src 'self' ws: wss:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'"

func (s *Server) handleUI(w http.ResponseWriter, r *http.Request) {
	if s.auth.HandleQueryLogin(w, r) {
		return
	}
	w.Header().Set("Content-Security-Policy", uiCSP)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(embeddedUI().index)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, authed := s.authenticate(r)
	readOnly := s.readOnly || (authed && id.ReadOnly)
	methods := s.auth.Methods()
	resp := map[string]any{
		"ok":                     true,
		"version":                build.Display(),
		"boot_id":                s.bootID,
		"read_only":              readOnly,
		"terminal_enabled":       !readOnly && !s.noTerminal && terminalSupported(),
		"relay_terminal_enabled": !readOnly && !s.noTerminal && s.peerAuth != nil,
		"auth_required":          len(methods) > 0,
		"auth_methods":           methods,
		"authenticated":          authed,
		"can_logout":             len(methods) > 0 && authed && (id.Provider != "header" || s.logoutURL != ""),
	}
	if authed {
		resp["identity"] = id
		if notice := update.Notice(); notice != nil {
			resp["update"] = notice
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	clientIP := s.proxy.ClientIP(r)
	done, ok := s.loginLimiter.Acquire(clientIP)
	if !ok {
		s.telemetry.recordAuthFailure("rate_limited")
		writeError(w, http.StatusTooManyRequests, ErrTooManyAttempts.Error())
		return
	}
	var creds AuthCredentials
	if err := s.decodeJSON(r, &creds); err != nil {
		done(false)
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, err := s.auth.Login(w, r, creds)
	if err != nil {
		status := http.StatusUnauthorized
		if errors.Is(err, ErrUnsupportedAuthMethod) {
			done(false)
			status = http.StatusBadRequest
		} else {
			done(true)
			s.telemetry.recordAuthFailure("unauthorized")
		}
		writeError(w, status, err.Error())
		return
	}
	done(false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"read_only": s.readOnly || id.ReadOnly,
		"identity":  id,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(w, r); err != nil {
		axlog.Printf("logout: %v", err)
		writeError(w, http.StatusInternalServerError, "logout failed to persist cookie revocation")
		return
	}
	resp := map[string]any{"ok": true}
	if s.logoutURL != "" {
		resp["logout_url"] = s.logoutURL
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := service.ListOptions{
		IncludeArchived: q.Get("archived") == "1" || q.Get("archived") == "true",
		Harness:         q.Get("harness"),
		State:           q.Get("state"),
		LocationKey:     q.Get("location"),
	}
	snap, err := s.svc.Snapshot(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.writeCompressedJSON(w, r, snap, false)
}

func requestSessionKey(r *http.Request) string {
	id := r.PathValue("id")
	host := strings.TrimSpace(r.URL.Query().Get("host"))
	if host == "" || host == "local" || strings.Contains(id, "/") {
		return id
	}
	return host + "/" + id
}

func (s *Server) handleVisit(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Touch(r.Context(), requestSessionKey(r)); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleTurns(w http.ResponseWriter, r *http.Request) {
	id := requestSessionKey(r)
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 30
	}
	tools := q.Get("tools")
	turns, liveStatus, err := s.svc.ReadTurnsWithOptions(r.Context(), id, service.TurnOptions{
		Limit: limit, IncludeTools: tools != "0" && tools != "false", IncludeStatus: q.Get("status") != "0", TraceSummary: tools == "summary",
		Watch: q.Get("watch") == "1",
	})
	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() == context.Canceled {
			if rec, ok := w.(*statusRecorder); ok {
				rec.errorCode = "client_closed"
			}
			writeError(w, 499, "Request canceled")
			return
		}
		writeServiceErr(w, err)
		return
	}
	resp := map[string]any{"id": id}
	if tools == "summary" && slices.ContainsFunc(turns, func(t session.Turn) bool { return len(t.Trace) > 0 }) {
		resp["trace_summary"] = true
	}
	resp["turns"] = turns
	if canonical := s.svc.CanonicalSessionKey(id); canonical != "" && canonical != id {
		resp["resolved_id"] = canonical
	}
	if !liveStatus.Empty() {
		resp["live_status"] = liveStatus
	}
	s.writeCompressedJSON(w, r, resp, true)
}

func (s *Server) writeCompressedJSON(w http.ResponseWriter, r *http.Request, resp any, revalidate bool) {
	w.Header().Add("Vary", "Accept-Encoding")
	encoding := transcriptEncoding(r.Header.Values("Accept-Encoding"))
	if encoding == "" {
		w.WriteHeader(http.StatusNotAcceptable)
		return
	}
	data, err := json.Marshal(resp)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not encode response")
		return
	}
	if revalidate {
		tag := fmt.Sprintf(`"%x"`, sha256.Sum256(data))
		w.Header().Set("ETag", "W/"+tag)
		for _, value := range r.Header.Values("If-None-Match") {
			for v := range strings.SplitSeq(value, ",") {
				if match := strings.TrimPrefix(strings.TrimSpace(v), "W/"); match == tag || match == "*" {
					w.WriteHeader(http.StatusNotModified)
					return
				}
			}
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	data = append(data, '\n')
	if encoding == "gzip" {
		w.Header().Set("Content-Encoding", "gzip")
		writer, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if _, err := writer.Write(data); err != nil {
			s.logger.Warn("json_response_write", "reason", "compress")
		}
		if err := writer.Close(); err != nil {
			s.logger.Warn("json_response_write", "reason", "close")
		}
		return
	}
	if _, err := w.Write(data); err != nil {
		s.logger.Warn("json_response_write", "reason", "write")
	}
}

func transcriptEncoding(headers []string) string {
	weights := map[string]float64{}
	for _, value := range headers {
		for _, token := range strings.Split(value, ",") {
			name, parameter, _ := strings.Cut(token, ";")
			name = strings.ToLower(strings.TrimSpace(name))
			if name != "*" && name != "gzip" && name != "identity" {
				continue
			}
			weight := 1.0
			if parameter != "" {
				key, val, _ := strings.Cut(strings.TrimSpace(parameter), "=")
				q, err := strconv.ParseFloat(strings.TrimSpace(val), 64)
				weight = 0
				if strings.EqualFold(strings.TrimSpace(key), "q") && err == nil && q >= 0 && q <= 1 {
					weight = q
				}
			}
			weights[name] = weight
		}
	}
	gzipWeight, explicit := weights["gzip"]
	if !explicit {
		gzipWeight = weights["*"]
	}
	identity, named := weights["identity"]
	if gzipWeight > 0 && gzipWeight >= identity {
		return "gzip"
	}
	if named && identity == 0 {
		return ""
	}
	if wildcard, ok := weights["*"]; !named && ok && wildcard == 0 {
		return ""
	}
	return "identity"
}

func (s *Server) handleSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	hits, err := s.svc.Search(r.Context(), q.Get("q"), limit)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"query": q.Get("q"), "hits": hits})
}

func (s *Server) handleLocations(w http.ResponseWriter, r *http.Request) {
	locs, err := s.svc.Locations(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, locs)
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.svc.ListHosts(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	conns, err := s.svc.ListConnections(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"hosts":         hosts,
		"connections":   conns,
		"relay_enabled": s.peerAuth != nil,
	})
}

func (s *Server) handleHostCheck(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.CheckHost(r.Context(), r.PathValue("host"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleHostDirs(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.BrowseHostDirs(r.Context(), r.PathValue("host"), r.URL.Query().Get("prefix"))
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handlePatchUIPrefs(w http.ResponseWriter, r *http.Request) {
	var patch uistate.Patch
	if err := s.decodeJSON(r, &patch); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	prefs, err := s.svc.UpdateUIPrefs(r.Context(), patch)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

func (s *Server) handleAdapters(w http.ResponseWriter, r *http.Request) {
	res, err := s.svc.Adapters(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if f := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format"))); f == "prom" || f == "prometheus" {
		body, err := s.RenderProm(r)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
		return
	}
	res, err := s.svc.Metrics(r.Context())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if id, ok := IdentityFromContext(r.Context()); ok && id.SessionNonce != "" && s.cookies != nil {
		unregister := s.cookies.RegisterStream(id.SessionNonce, cancel)
		defer unregister()
	}
	if ctx.Err() != nil {
		writeError(w, http.StatusUnauthorized, "stream authorization expired")
		return
	}
	ch, unsub := s.svc.Subscribe(ctx)
	defer unsub()

	s.telemetry.streamOpen("sse")
	s.logger.Debug("stream_open", "kind", "sse")
	defer func() {
		s.telemetry.streamClose("sse")
		s.logger.Debug("stream_close", "kind", "sse")
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ping := time.NewTicker(s.pingEvery)
	defer ping.Stop()
	includeArchived := r.URL.Query().Get("archived") != "0"

	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			if _, ok := s.authenticate(r); !ok {
				return
			}
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev := <-ch:
			if !includeArchived {
				ev = activeSessionEvent(ev)
			}
			data, err := json.Marshal(ev)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func activeSessionEvent(ev service.Event) service.Event {
	if ev.Session != nil && ev.Session.Archived {
		ev.Type = service.EventSessionRemoved
		ev.Session = nil
	}
	if ev.Snapshot != nil {
		snap := *ev.Snapshot
		snap.Sessions = make([]service.SessionView, 0, len(ev.Snapshot.Sessions))
		for _, session := range ev.Snapshot.Sessions {
			if !session.Archived {
				snap.Sessions = append(snap.Sessions, session)
			}
		}
		ev.Snapshot = &snap
	}
	return ev
}

func (s *Server) handleLaunch(w http.ResponseWriter, r *http.Request) {
	var opts service.LaunchOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.svc.Launch(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleFocus(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Focus(r.Context(), requestSessionKey(r)); err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	var opts service.ResumeOptions
	if r.Body != nil && r.ContentLength != 0 {
		if err := s.decodeJSON(r, &opts); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	opts.ID = requestSessionKey(r)
	if err := s.svc.Resume(r.Context(), opts); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ResumeIfStopped bool   `json:"resume_if_stopped,omitempty"`
		RequestID       string `json:"request_id,omitempty"`
		Text            string `json:"text"`
		Enter           *bool  `json:"enter"`
		Interrupt       bool   `json:"interrupt"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	enter := true
	if body.Enter != nil {
		enter = *body.Enter
	}
	err := s.svc.Send(r.Context(), service.SendOptions{
		RequestID:       body.RequestID,
		ResumeIfStopped: body.ResumeIfStopped,
		ID:              requestSessionKey(r),
		Text:            body.Text,
		Enter:           enter,
		Interrupt:       body.Interrupt,
	})
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePermissions(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode string `json:"mode"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.svc.SetPermissions(r.Context(), requestSessionKey(r), body.Mode); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handlePatchMeta(w http.ResponseWriter, r *http.Request) {
	var patch service.MetaPatch
	if err := s.decodeJSON(r, &patch); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.svc.UpdateMeta(r.Context(), requestSessionKey(r), patch); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleConvert(w http.ResponseWriter, r *http.Request) {
	var opts service.ConvertOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts.ID = requestSessionKey(r)
	res, err := s.svc.Convert(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleFork(w http.ResponseWriter, r *http.Request) {
	var opts service.ForkOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	opts.ID = requestSessionKey(r)
	res, err := s.svc.Fork(r.Context(), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleKill(w http.ResponseWriter, r *http.Request) {
	if err := s.svc.Kill(r.Context(), requestSessionKey(r)); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type locationPayload struct {
	Instance  string `json:"instance,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Session   string `json:"session,omitempty"`
	WindowID  string `json:"window_id,omitempty"`
	Window    string `json:"window,omitempty"`
}

func (p locationPayload) toMux() mux.Location {
	return mux.Location{
		Instance:  p.Instance,
		SessionID: p.SessionID,
		Session:   p.Session,
		WindowID:  p.WindowID,
		Window:    p.Window,
	}
}

func (s *Server) handleMoveSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Destination locationPayload `json:"destination"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	placed, err := s.svc.MoveSession(r.Context(), requestSessionKey(r), body.Destination.toMux())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"location": locationPayload{
			Instance:  placed.Instance,
			SessionID: placed.SessionID,
			Session:   placed.Session,
			WindowID:  placed.WindowID,
			Window:    placed.Window,
		},
	})
}

func (s *Server) handleCreateLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Parent locationPayload `json:"parent"`
		Mux    string          `json:"mux"`
		Name   string          `json:"name"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	parent := body.Parent.toMux()
	if owner := strings.TrimSpace(body.Mux); owner != "" {
		if strings.Contains(owner, "::") || parent.Instance != "" && !strings.HasPrefix(parent.Instance, owner+"::") {
			writeError(w, http.StatusBadRequest, "invalid or conflicting Location owner")
			return
		}
		if parent.Instance == "" {
			parent.Instance = owner + "::"
		}
	}
	loc, err := s.svc.CreateLocation(r.Context(), parent, body.Name)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, locationPayload{
		Instance:  loc.Instance,
		SessionID: loc.SessionID,
		Session:   loc.Session,
		WindowID:  loc.WindowID,
		Window:    loc.Window,
	})
}

func (s *Server) handleFocusLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Location locationPayload `json:"location"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	paneID, err := s.svc.FocusLocation(r.Context(), body.Location.toMux())
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pane_id": paneID})
}

func (s *Server) handleChangeLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scope       string          `json:"scope,omitempty"`
		Location    locationPayload `json:"location"`
		Verb        string          `json:"verb"`
		Value       string          `json:"value,omitempty"`
		Destination locationPayload `json:"destination"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.svc.ChangeLocation(r.Context(), body.Scope, body.Location.toMux(), body.Verb, body.Value, body.Destination.toMux()); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) decodeJSON(r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, s.maxBodySize)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func writeServiceErr(w http.ResponseWriter, err error) {
	code, _ := service.ClassifyServiceErr(err)
	if rec, ok := w.(*statusRecorder); ok {
		rec.errorCode = code
	}
	switch {
	case errors.Is(err, live.ErrCodexDeliveryUnknown), errors.Is(err, mux.ErrTextStaged), errors.Is(err, mux.ErrThreadUnverified), errors.Is(err, mux.ErrSessionInUse):
		writeJSON(w, http.StatusConflict, map[string]string{"code": code, "error": err.Error()})
	case errors.Is(err, service.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, service.ErrInvalidInput), errors.Is(err, service.ErrAmbiguousID):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrNoMux):
		writeError(w, http.StatusServiceUnavailable, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}
