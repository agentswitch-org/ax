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
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/policy"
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
	Scopes           []string
	Capabilities     *service.Capabilities
	NoTerminal       bool
	EnableUI         bool
	PingEvery        time.Duration
	MaxBodySize      int64
	LogLevel         LogLevel
	LogWriter        io.Writer
	PlanSessionTerm  func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error)
	PlanLocationTerm func(context.Context, mux.Location) (service.TerminalPlan, error)
}

// Server wraps an http.Handler serving AX's authenticated /api/v1/* endpoints
// and optional embedded Web Companion UI.
type Server struct {
	svc              *service.Service
	notifyPrompt     func(string)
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
	caps             service.Capabilities
	noTerminal       bool
	enableUI         bool
	pingEvery        time.Duration
	maxBodySize      int64
	planSessionTerm  func(context.Context, string, service.TerminalOptions) (service.TerminalPlan, error)
	planLocationTerm func(context.Context, mux.Location) (service.TerminalPlan, error)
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
	if len(opts.Scopes) > 0 {
		if _, err := policy.ParseScopes(opts.Scopes); err != nil {
			return nil, fmt.Errorf("serve: invalid scopes: %w", err)
		}
	}
	var serverCaps service.Capabilities
	if opts.Capabilities != nil {
		serverCaps = *opts.Capabilities
		if opts.ReadOnly {
			serverCaps = service.ReadOnlyCapabilities()
		}
	} else {
		var err error
		serverCaps, err = policy.FromScopes(opts.Scopes, opts.ReadOnly)
		if err != nil {
			return nil, fmt.Errorf("serve: invalid scopes: %w", err)
		}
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
		readOnly:         opts.ReadOnly || serverCaps.ReadOnly(),
		caps:             serverCaps,
		noTerminal:       opts.NoTerminal,
		enableUI:         opts.EnableUI,
		pingEvery:        ping,
		maxBodySize:      maxBody,
		planSessionTerm:  opts.PlanSessionTerm,
		planLocationTerm: opts.PlanLocationTerm,
		mux:              http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

// LoadOrCreateToken reads the persistent 256-bit serve token from AX's state
// directory (mode 0600), generating one if absent.
func LoadOrCreateToken() (string, error) {
	tok, _, err := loadOrCreateHexSecret("serve-token", "serve token", 16, false)
	return tok, err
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
	route := boundedRoute(pattern)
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
	s.mux.HandleFunc("GET /api/v1/contract", s.requireAuth(s.handleContract))
	s.mux.HandleFunc("GET /api/v1/sessions", s.requireAuth(s.handleListSessions))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/turns", s.requireAuth(s.handleTurns))
	streams := service.NewSessionStreams(s.svc)
	s.notifyPrompt = streams.NotifyPrompt
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/events", s.requireAuth(s.requireSameOrigin(s.sessionEventsHandler(streams))))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/media", s.requireAuth(s.handleSessionMedia))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/target", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.SessionTargetLayout(r.Context(), requestSessionKey(r))
	})))
	s.mux.HandleFunc("GET /api/v1/targets/layout", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.TargetLayout(r.Context(), locationFromQuery(r.URL.Query()))
	})))
	s.mux.HandleFunc("GET /api/v1/search", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		q := r.URL.Query()
		limit, _ := strconv.Atoi(q.Get("limit"))
		hits, err := s.svc.Search(r.Context(), q.Get("q"), limit)
		return map[string]any{"query": q.Get("q"), "hits": hits}, err
	})))
	s.mux.HandleFunc("GET /api/v1/query/schema", s.requireAuth(s.handleAXQLSchema))
	s.mux.HandleFunc("POST /api/v1/query/complete", s.requireSameOrigin(s.requireAuth(s.handleAXQLComplete)))
	s.mux.HandleFunc("POST /api/v1/query/statements", s.requireSameOrigin(s.requireAuth(s.handleAXQLStatements)))
	s.mux.HandleFunc("POST /api/v1/query", s.requireSameOrigin(s.requireAuth(s.handleAXQL)))
	s.mux.HandleFunc("GET /api/v1/locations", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.Locations(r.Context())
	})))
	s.mux.HandleFunc("GET /api/v1/restore/plan", s.requireAuth(s.handleRestorePlan))
	s.mux.HandleFunc("GET /api/v1/backups/locations", s.requireAuth(s.handleBackupLocations))
	s.mux.HandleFunc("GET /api/v1/backups", s.requireAuth(s.handleBackupList))
	s.mux.HandleFunc("GET /api/v1/backups/inspect", s.requireAuth(s.handleBackupInspect))
	s.mux.HandleFunc("POST /api/v1/backups/verify", s.requireAuth(s.handleBackupVerify))

	s.mux.HandleFunc("GET /api/v1/hosts", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		hosts, err := s.svc.ListHosts(r.Context())
		if err != nil {
			return nil, err
		}
		conns, err := s.svc.ListConnections(r.Context())
		return map[string]any{"hosts": hosts, "connections": conns, "relay_enabled": s.peerAuth != nil}, err
	})))
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/check", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.CheckHost(r.Context(), r.PathValue("host"))
	})))
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/dirs", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.BrowseHostDirs(r.Context(), r.PathValue("host"), r.URL.Query().Get("prefix"))
	})))
	s.mux.HandleFunc("GET /api/v1/adapters", s.requireAuth(handleRead(func(r *http.Request) (any, error) {
		return s.svc.Adapters(r.Context())
	})))
	s.mux.HandleFunc("GET /api/v1/metrics", s.requireAuth(s.handleMetrics))
	s.mux.HandleFunc("GET /api/v1/events", s.requireAuth(s.handleEvents))

	// Authenticated interactive PTY WebSocket endpoints (enforce same-origin + session:interact scope + !noTerminal).
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/terminal", s.requireScope(service.ScopeSessionInteract, s.handleSessionTerminal))
	s.mux.HandleFunc("GET /api/v1/locations/terminal", s.requireScope(service.ScopeSessionInteract, s.handleLocationTerminal))
	s.mux.HandleFunc("GET /api/v1/targets/pane-stream", s.requireScope(service.ScopeSessionInteract, s.handlePaneStream))
	s.mux.HandleFunc("GET /api/v1/targets/control", s.requireScope(service.ScopeSessionInteract, s.handleTargetControl))

	// Authenticated mutating endpoints (enforce Origin check + per-route capability scope + remote:write when targeting a peer).
	s.mux.HandleFunc("POST /api/v1/targets/action", s.requireScope(service.ScopeSessionInteract, s.handleTargetAction))
	s.mux.HandleFunc("POST /api/v1/sessions", s.requireScope(service.ScopeSessionLifecycle, s.handleLaunchSession))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/visit", s.requireScope(service.ScopeMetadataWrite, s.handleOK(true, func(r *http.Request) error {
		return s.svc.Touch(r.Context(), requestSessionKey(r))
	})))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/focus", s.requireScope(service.ScopeSessionInteract, s.handleOK(false, func(r *http.Request) error {
		return s.svc.Focus(r.Context(), requestSessionKey(r))
	})))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/resume", s.requireScope(service.ScopeSessionLifecycle, s.handleResume))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/send", s.requireScope(service.ScopeSessionInteract, s.handleSend))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/draft", s.requireScope(service.ScopeMetadataWrite, s.handleDraft))
	s.mux.HandleFunc("PUT /api/v1/sessions/{id}/draft", s.requireScope(service.ScopeMetadataWrite, s.handleDraft))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/attachments", s.requireScope(service.ScopeSessionInteract, s.handleUploadAttachment))
	s.mux.HandleFunc("POST /api/v1/attachments", s.requireScope(service.ScopeSessionInteract, s.handleUploadAttachment))
	s.mux.HandleFunc("GET /api/v1/sessions/{id}/inspect", s.requireAuth(handleRead(s.inspectSession)))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/respond", s.requireScope(service.ScopeSessionInteract, s.handleRespond))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/permissions", s.requireScope(service.ScopeSessionInteract, handleJSONOK(s, true, func(r *http.Request, body struct {
		Mode  string  `json:"mode"`
		RunID *string `json:"run_id"`
	}) error {
		return s.svc.SetPermissionsForRun(actionContext(r), requestSessionKey(r), body.Mode, body.RunID)
	})))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/run-control", s.requireSameOrigin(s.requireAuth(s.handleRunControl)))
	s.mux.HandleFunc("PATCH /api/v1/sessions/{id}", s.requireScope(service.ScopeMetadataWrite, handleJSONOK(s, true, func(r *http.Request, patch service.MetaPatch) error {
		return s.svc.UpdateMeta(r.Context(), requestSessionKey(r), patch)
	})))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/move", s.requireScope(service.ScopeSessionLifecycle, s.handleMoveSession))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/convert", s.requireScope(service.ScopeSessionLifecycle, handleJSON(s, http.StatusCreated, true, func(r *http.Request, opts service.ConvertOptions) (any, error) {
		opts.ID = requestSessionKey(r)
		return s.svc.Convert(r.Context(), opts)
	})))
	s.mux.HandleFunc("POST /api/v1/sessions/{id}/fork", s.requireScope(service.ScopeSessionLifecycle, s.handleForkSession))
	s.mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.requireScope(service.ScopeSessionLifecycle, s.handleOK(true, func(r *http.Request) error {
		return s.svc.Kill(r.Context(), requestSessionKey(r))
	})))
	s.mux.HandleFunc("POST /api/v1/locations", s.requireScope(service.ScopeLocationWrite, s.handleCreateLocation))
	s.mux.HandleFunc("POST /api/v1/locations/focus", s.requireScope(service.ScopeSessionInteract, s.handleFocusLocation))
	s.mux.HandleFunc("POST /api/v1/locations/action", s.requireScope(service.ScopeLocationWrite, s.handleLocationAction))
	s.mux.HandleFunc("POST /api/v1/restore", s.requireScope(service.ScopeSessionLifecycle, s.handleRestoreExecute))
	s.mux.HandleFunc("POST /api/v1/restore/dismiss", s.requireScope(service.ScopeMetadataWrite, s.handleOK(true, func(r *http.Request) error {
		return s.svc.DismissRestore(r.Context())
	})))
	s.mux.HandleFunc("POST /api/v1/backups/create", s.requireScope(service.ScopeSessionLifecycle, s.handleBackupCreate))
	s.mux.HandleFunc("POST /api/v1/backups/restore", s.requireScope(service.ScopeSessionLifecycle, s.handleBackupRestore))

	s.mux.HandleFunc("PATCH /api/v1/ui-prefs", s.requireScope(service.ScopeMetadataWrite, handleJSON(s, http.StatusOK, false, func(r *http.Request, patch uistate.Patch) (any, error) {
		return s.svc.UpdateUIPrefs(r.Context(), patch)
	})))
}

func (s *Server) authenticate(r *http.Request) (Identity, bool) {
	return s.auth.Authenticate(r)
}

func (s *Server) effectiveCapabilities(id Identity) service.Capabilities {
	if s.caps.IsZero() {
		return service.Capabilities{}
	}
	// Server restrictions are already in s.caps. A no-write server may
	// still carry explicit read scopes that the identity can inherit.
	if id.ReadOnly || (s.readOnly && s.caps.AllowWrite()) {
		return s.caps.Intersect(service.ReadOnlyCapabilities())
	}
	if len(id.Scopes) == 0 {
		return s.caps
	}
	userCaps, err := policy.FromScopes(id.Scopes, false)
	if err != nil {
		return s.caps.Intersect(service.ReadOnlyCapabilities())
	}
	return s.caps.Intersect(userCaps)
}

func (s *Server) callerCapabilities(r *http.Request) service.Capabilities {
	id, ok := IdentityFromContext(r.Context())
	if !ok {
		return service.Capabilities{}
	}
	return s.effectiveCapabilities(id)
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		id, ok := s.authenticate(r)
		if !ok {
			s.telemetry.recordAuthFailure("unauthorized")
			writeRequestError(w, r, http.StatusUnauthorized, "authentication required")
			return
		}
		if !validSessionHost(r) {
			writeRequestError(w, r, http.StatusBadRequest, "invalid or conflicting Session host")
			return
		}
		caps := s.effectiveCapabilities(id)
		if !caps.Has(service.ScopeRead) {
			s.telemetry.recordAuthFailure("forbidden")
			writeRequestError(w, r, http.StatusForbidden, "forbidden: requires "+service.ScopeRead+" scope")
			return
		}
		ctx := service.WithCapabilities(withIdentity(r.Context(), id), caps)
		next(w, r.WithContext(ctx))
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
			writeRequestError(w, r, http.StatusForbidden, "cross-origin mutation rejected")
			return
		}
		next(w, r)
	}
}

func actionContext(r *http.Request) context.Context {
	return caller.HTTP(r.Context(), r.Header.Get("X-AX-Web-Client"))
}

func isRemoteHostName(host string) bool {
	h := strings.TrimSpace(host)
	return h != "" && !strings.EqualFold(h, "local")
}

func validHostParam(host string) bool {
	return host != "" && host != "." && host != ".." && !strings.HasPrefix(host, "-") &&
		utf8.ValidString(host) && strings.TrimSpace(host) == host &&
		!strings.ContainsAny(host, "/\\ \t\r\n") &&
		strings.IndexFunc(host, unicode.IsControl) < 0
}

func requestSessionHost(r *http.Request) string {
	if host, _, ok := strings.Cut(r.PathValue("id"), "/"); ok {
		return strings.TrimSpace(host)
	}
	host := strings.TrimSpace(r.URL.Query().Get("host"))
	if host == "" || strings.EqualFold(host, "local") {
		return ""
	}
	return host
}

func requestTargetsRemoteSession(r *http.Request) bool {
	if r.PathValue("id") == "" {
		return false
	}
	return isRemoteHostName(requestSessionHost(r)) || strings.Contains(requestSessionKey(r), "/")
}

func (s *Server) locationIsRemote(ctx context.Context, loc mux.Location) bool {
	prefix, _, ok := mux.UnwrapValue(loc.Instance)
	if !ok || prefix == "" || strings.EqualFold(prefix, "local") || s.svc == nil {
		return false
	}
	if cfg, err := s.svc.LocalConfig(); err == nil {
		for _, h := range cfg.Hosts {
			if h.Name == prefix {
				return true
			}
		}
	}
	if conns, err := s.svc.ListConnections(ctx); err == nil {
		for _, c := range conns {
			if c.Name == prefix {
				return true
			}
		}
	}
	return false
}

func (s *Server) requireRemoteWrite(w http.ResponseWriter, r *http.Request) bool {
	if s.callerCapabilities(r).Has(service.ScopeRemoteWrite) {
		return true
	}
	s.telemetry.recordAuthFailure("forbidden")
	writeRequestError(w, r, http.StatusForbidden, "forbidden: requires "+service.ScopeRemoteWrite+" scope")
	return false
}

func (s *Server) requireCallerScope(w http.ResponseWriter, r *http.Request, scope string) bool {
	id, _ := IdentityFromContext(r.Context())
	caps := s.callerCapabilities(r)
	if caps.Has(scope) {
		return true
	}
	s.telemetry.recordAuthFailure("forbidden")
	if s.readOnly || id.ReadOnly {
		writeRequestError(w, r, http.StatusForbidden, "server is running in read-only mode")
		return false
	}
	writeRequestError(w, r, http.StatusForbidden, "forbidden: requires "+scope+" scope")
	return false
}

func (s *Server) requireScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	return s.requireSameOrigin(s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if !s.requireCallerScope(w, r, scope) {
			return
		}
		if requestTargetsRemoteSession(r) && !s.requireRemoteWrite(w, r) {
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
	caps := s.caps
	if authed {
		caps = s.effectiveCapabilities(id)
	}
	readOnly := caps.ReadOnly()
	methods := s.auth.Methods()
	resp := map[string]any{
		"ok":                     true,
		"version":                build.Display(),
		"boot_id":                s.bootID,
		"read_only":              readOnly,
		"terminal_enabled":       caps.Has(service.ScopeSessionInteract) && !s.noTerminal && terminalSupported(),
		"relay_terminal_enabled": caps.Has(service.ScopeSessionInteract) && caps.Has(service.ScopeRemoteWrite) && !s.noTerminal && s.peerAuth != nil,
		"auth_required":          len(methods) > 0,
		"auth_methods":           methods,
		"authenticated":          authed,
		"can_logout":             len(methods) > 0 && authed && (id.Provider != "header" || s.logoutURL != ""),
	}
	if authed {
		resp["scopes"] = caps.Scopes()
		resp["identity"] = struct {
			Identity
			DraftScope string `json:"draft_scope"`
		}{id, s.loginScope(id)}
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
	caps := s.effectiveCapabilities(id)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"read_only": caps.ReadOnly(),
		"scopes":    caps.Scopes(),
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

func queryBool(q url.Values, key string) bool {
	v := q.Get(key)
	return v == "1" || v == "true"
}

func queryBoolFold(q url.Values, key string) bool {
	v := q.Get(key)
	return v == "1" || strings.EqualFold(v, "true")
}

func locationFromQuery(q url.Values) mux.Location {
	return mux.Location{
		Instance:  q.Get("instance"),
		SessionID: q.Get("session_id"),
		Session:   q.Get("session"),
		WindowID:  q.Get("window_id"),
		Window:    q.Get("window"),
	}
}

func handleRead(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		res, err := fn(r)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

func (s *Server) handleOK(notify bool, fn func(*http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(r); err != nil {
			writeServiceErr(w, err)
			return
		}
		if notify {
			s.svc.NotifyRefresh()
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}
}

func handleJSON[Req any](s *Server, status int, notify bool, fn func(*http.Request, Req) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var body Req
		if err := s.decodeJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		res, err := fn(r, body)
		if err != nil {
			writeServiceErr(w, err)
			return
		}
		if notify {
			s.svc.NotifyRefresh()
		}
		writeJSON(w, status, res)
	}
}

func handleJSONOK[Req any](s *Server, notify bool, fn func(*http.Request, Req) error) http.HandlerFunc {
	return handleJSON(s, http.StatusOK, notify, func(r *http.Request, body Req) (any, error) {
		return map[string]any{"ok": true}, fn(r, body)
	})
}

func (s *Server) registerStreamCtx(r *http.Request) (context.Context, context.CancelFunc, func()) {
	ctx, cancel := context.WithCancel(r.Context())
	unregister := func() {}
	if id, ok := IdentityFromContext(ctx); ok && id.SessionNonce != "" && s.cookies != nil {
		unregister = s.cookies.RegisterStream(id.SessionNonce, cancel)
	}
	return ctx, cancel, func() {
		unregister()
		cancel()
	}
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	opts := service.ListOptions{
		IncludeArchived: queryBool(q, "archived"),
		ClientHistory:   true,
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

func (s *Server) handleTurns(w http.ResponseWriter, r *http.Request) {
	id := requestSessionKey(r)
	q := r.URL.Query()
	if q.Has("after") {
		s.requireSameOrigin(s.handleHistoryPage)(w, r)
		return
	}
	if q.Has("cursor") {
		writeError(w, http.StatusBadRequest, "use after=0 or a history page cursor in after; cursor is for events")
		return
	}
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 30
	}
	tools := q.Get("tools")
	// Recent /turns (including SDK recent) requires exact local and peer Session
	// identity; unique prefixes never match, and verified launch aliases always
	// surface resolved_id atomically from the same read rather than echoing a
	// noncanonical ID as exact.
	turns, liveStatus, resolvedID, err := s.svc.ReadRecentTurns(r.Context(), id, service.TurnOptions{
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
	if resolvedID != "" && resolvedID != id {
		resp["resolved_id"] = resolvedID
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
	ctx, _, cleanup := s.registerStreamCtx(r)
	defer cleanup()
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

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	var opts service.ResumeOptions
	if r.Body != nil && r.ContentLength != 0 {
		if err := s.decodeJSON(r, &opts); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	opts.ID = requestSessionKey(r)
	if err := s.svc.Resume(actionContext(r), opts); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSend(w http.ResponseWriter, r *http.Request) {
	if !s.checkDraftScope(w, r) {
		return
	}
	var body struct {
		ResumeIfStopped bool            `json:"resume_if_stopped,omitempty"`
		RequestID       json.RawMessage `json:"request_id,omitempty"`
		RunID           json.RawMessage `json:"run_id,omitempty"`
		Text            string          `json:"text"`
		Enter           *bool           `json:"enter"`
		Interrupt       bool            `json:"interrupt"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeSendError(w, http.StatusBadRequest, "invalid_input", err.Error(), "rejected", "")
		return
	}
	var requestID, runID string
	if body.RequestID != nil && (json.Unmarshal(body.RequestID, &requestID) != nil || requestID == "") {
		writeSendError(w, http.StatusBadRequest, "invalid_input", "expected a send request_id", "rejected", "")
		return
	}
	if body.ResumeIfStopped && !s.callerCapabilities(r).Has(service.ScopeSessionLifecycle) {
		s.telemetry.recordAuthFailure("forbidden")
		writeSendError(w, http.StatusForbidden, "forbidden", "forbidden: requires "+service.ScopeSessionLifecycle+" scope", "rejected", requestID)
		return
	}
	key := requestSessionKey(r)
	enter := true
	if body.Enter != nil {
		enter = *body.Enter
	}
	if body.RunID != nil {
		// Do not turn a malformed legacy stage into a submit by default.
		if json.Unmarshal(body.RunID, &runID) != nil || runID == "" || body.Enter == nil && !body.Interrupt {
			writeSendError(w, http.StatusBadRequest, "invalid_input", "expected a managed run_id and explicit enter or interrupt", "rejected", requestID)
			return
		}
		if body.Enter == nil {
			enter = false
		}
	}
	// Staging writes to the shared prompt, even for legacy requests or
	// text accompanied by an interrupt. An interrupt alone isn't a draft.
	if !enter && body.Text != "" && !s.localTerminalEnabled() {
		writeSendError(w, http.StatusForbidden, "forbidden", "interactive terminal is disabled on this server", "rejected", requestID)
		return
	}
	replayed, err := s.svc.SendWithReceipt(actionContext(r), service.SendOptions{
		RunID:           runID,
		RequestID:       requestID,
		ResumeIfStopped: body.ResumeIfStopped,
		ID:              key,
		Text:            body.Text,
		Enter:           enter,
		Interrupt:       body.Interrupt,
	})
	if err != nil {
		if errors.Is(err, service.ErrForbidden) {
			s.telemetry.recordAuthFailure("forbidden")
		}
		code, msg := service.ClassifyServiceErr(err)
		delivery := "rejected"
		switch {
		case service.IsDeliveryUnknown(err):
			delivery = "unknown"
		case errors.Is(err, mux.ErrTextStaged):
			delivery = "staged"
		}
		writeSendError(w, serviceErrStatus(err), code, msg, delivery, requestID)
		return
	}
	delivery := "submitted"
	if body.Interrupt && body.Text == "" {
		delivery = "interrupted"
	} else if !enter {
		delivery = "staged"
	}
	if !replayed {
		if delivery == "submitted" {
			s.notifyPrompt(key)
		}
		s.svc.NotifyRefresh()
	}
	receipt := map[string]any{"ok": true, "delivery": delivery}
	if requestID != "" {
		receipt["request_id"] = requestID
	}
	writeJSON(w, http.StatusOK, receipt)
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

func fromMuxLocation(loc mux.Location) locationPayload {
	return locationPayload{
		Instance:  loc.Instance,
		SessionID: loc.SessionID,
		Session:   loc.Session,
		WindowID:  loc.WindowID,
		Window:    loc.Window,
	}
}

func (s *Server) handleRunControl(w http.ResponseWriter, r *http.Request) {
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly {
		s.telemetry.recordAuthFailure("forbidden")
		writeRequestError(w, r, http.StatusForbidden, "server is running in read-only mode")
		return
	}
	var req service.RunControl
	if err := s.decodeJSON(r, &req); err != nil || req.SessionID != "" {
		writeError(w, http.StatusBadRequest, "expected a run control request for the addressed Session")
		return
	}
	var needScope string
	switch req.Action {
	case "stop":
		needScope = service.ScopeSessionLifecycle
	case "permissions":
		needScope = service.ScopeSessionInteract
	default:
		writeError(w, http.StatusBadRequest, "expected a run control action of stop or permissions")
		return
	}
	if !s.requireCallerScope(w, r, needScope) {
		return
	}
	if requestTargetsRemoteSession(r) && !s.requireRemoteWrite(w, r) {
		return
	}
	req.SessionID = requestSessionKey(r)
	if err := s.svc.ControlRun(actionContext(r), req); err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "run_id": req.RunID})
}

func (s *Server) handleMoveSession(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Destination    locationPayload `json:"destination"`
		RunID          string          `json:"run_id"`
		PreferenceOnly bool            `json:"preference_only"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.PreferenceOnly != (body.RunID != "") || body.PreferenceOnly && !body.Destination.toMux().IsTarget() {
		writeError(w, http.StatusBadRequest, "a managed preference requires a run and an attached concrete Location")
		return
	}
	placed, err := s.svc.MoveSessionAtRun(actionContext(r), requestSessionKey(r), body.Destination.toMux(), body.RunID)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "location": fromMuxLocation(placed)})
}

func (s *Server) handleLaunchSession(w http.ResponseWriter, r *http.Request) {
	var opts service.LaunchOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isRemoteHostName(opts.Host) && !s.requireRemoteWrite(w, r) {
		return
	}
	res, err := s.svc.Launch(actionContext(r), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleForkSession(w http.ResponseWriter, r *http.Request) {
	var opts service.ForkOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if isRemoteHostName(opts.DestHost) && !s.requireRemoteWrite(w, r) {
		return
	}
	opts.ID = requestSessionKey(r)
	res, err := s.svc.Fork(actionContext(r), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleTargetAction(w http.ResponseWriter, r *http.Request) {
	var opts service.TargetActionOptions
	if err := s.decodeJSON(r, &opts); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	scopes, validAction := service.TargetActionRequiredScopes(opts)
	if !validAction {
		writeError(w, http.StatusBadRequest, "unknown target action")
		return
	}
	for _, scope := range scopes {
		if !s.requireCallerScope(w, r, scope) {
			return
		}
	}
	if (strings.Contains(opts.SessionID, "/") || s.locationIsRemote(r.Context(), opts.Location.ToMux())) && !s.requireRemoteWrite(w, r) {
		return
	}
	res, err := s.svc.TargetAction(actionContext(r), opts)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleFocusLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Location locationPayload `json:"location"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	loc := body.Location.toMux()
	if s.locationIsRemote(r.Context(), loc) && !s.requireRemoteWrite(w, r) {
		return
	}
	paneID, err := s.svc.FocusLocation(r.Context(), loc)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pane_id": paneID})
}

func (s *Server) handleCreateLocation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host   string          `json:"host,omitempty"`
		Parent locationPayload `json:"parent"`
		Mux    string          `json:"mux"`
		Name   string          `json:"name"`
	}
	if err := s.decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.Host != "" && !validHostParam(body.Host) {
		writeError(w, http.StatusBadRequest, "invalid host")
		return
	}
	targetHost := strings.TrimSpace(body.Host)
	parent, ok := service.ApplyCreateLocationOwner(r.Context(), targetHost, body.Mux, body.Parent.toMux(), s.locationIsRemote)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid or conflicting Location owner")
		return
	}
	if (isRemoteHostName(targetHost) || (!strings.EqualFold(targetHost, "local") && s.locationIsRemote(r.Context(), parent))) && !s.requireRemoteWrite(w, r) {
		return
	}
	loc, err := s.svc.CreateLocationOnHost(r.Context(), targetHost, parent, body.Name)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	s.svc.NotifyRefresh()
	writeJSON(w, http.StatusCreated, fromMuxLocation(loc))
}

func (s *Server) handleLocationAction(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Host        string          `json:"host,omitempty"`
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
	if body.Host != "" && !validHostParam(body.Host) {
		writeError(w, http.StatusBadRequest, "invalid host")
		return
	}
	targetHost := strings.TrimSpace(body.Host)
	loc := body.Location.toMux()
	dest := body.Destination.toMux()
	if (isRemoteHostName(targetHost) || (!strings.EqualFold(targetHost, "local") && (s.locationIsRemote(r.Context(), loc) || s.locationIsRemote(r.Context(), dest)))) && !s.requireRemoteWrite(w, r) {
		return
	}
	if err := s.svc.ChangeLocationOnHost(r.Context(), targetHost, body.Scope, loc, body.Verb, body.Value, dest); err != nil {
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
	if err := dec.Decode(new(any)); err != io.EOF {
		return errors.New("expected a single JSON value")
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

// A send or query can be refused before its body is read. Keep its error
// envelope consistent without decoding unauthenticated input.
func writeRequestError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	code := "invalid_input"
	if status == http.StatusUnauthorized {
		code = "unauthorized"
	} else if status == http.StatusForbidden {
		code = "forbidden"
	}
	switch r.Pattern {
	case "POST /api/v1/sessions/{id}/send":
		writeSendError(w, status, code, msg, "rejected", "")
	case "POST /api/v1/query", "GET /api/v1/query/schema", "POST /api/v1/query/complete", "POST /api/v1/query/statements":
		writeAXQLError(w, status, code, msg, nil, nil)
	default:
		writeError(w, status, msg)
	}
}

func writeSendError(w http.ResponseWriter, status int, code, msg, delivery, requestID string) {
	if rec, ok := w.(*statusRecorder); ok {
		rec.errorCode = code
	}
	receipt := map[string]string{"error": msg, "code": code, "delivery": delivery}
	if requestID != "" {
		receipt["request_id"] = requestID
	}
	writeJSON(w, status, receipt)
}

func serviceErrStatus(err error) int {
	switch {
	case service.IsDeliveryUnknown(err), errors.Is(err, service.ErrRunChanged), errors.Is(err, mux.ErrTextStaged), errors.Is(err, mux.ErrThreadUnverified), errors.Is(err, mux.ErrSessionInUse):
		return http.StatusConflict
	case errors.Is(err, service.ErrForbidden), errors.Is(err, service.ErrAXQLReadOnly):
		return http.StatusForbidden
	case errors.Is(err, service.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, service.ErrInvalidInput), errors.Is(err, service.ErrAmbiguousID):
		return http.StatusBadRequest
	case errors.Is(err, service.ErrNoMux), errors.Is(err, service.ErrPeerUnavailable), errors.Is(err, service.ErrAXQLPeerUnavailable):
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeServiceErr(w http.ResponseWriter, err error) {
	code, msg := service.ClassifyServiceErr(err)
	if rec, ok := w.(*statusRecorder); ok {
		rec.errorCode = code
	}
	status := serviceErrStatus(err)
	if status == http.StatusConflict {
		writeJSON(w, status, map[string]string{"code": code, "error": msg})
		return
	}
	writeError(w, status, msg)
}
