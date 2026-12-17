package serve

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
)

func TestQueryTokenLoginSetsCookieAndRedirectsCleanURL(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	tok := "jupyter-style-secret-token-1234567890"
	srv, err := New(Options{Service: svc, Token: tok, EnableUI: true})
	if err != nil {
		t.Fatal(err)
	}

	// Valid /?token=... redirects 303 to / (stripping token from URL) and sets HttpOnly cookie.
	req := httptest.NewRequest(http.MethodGet, "/?token="+tok, nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/" {
		t.Fatalf("GET /?token=valid = %d location=%q, want 303 /", rec.Code, rec.Header().Get("Location"))
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 || cookies[0].Name != authCookieName || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	if strings.Contains(cookies[0].Value, tok) {
		t.Fatalf("browser session cookie must not contain the raw bearer token")
	}

	// Cookie returned from query login authenticates /api/v1/health.
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hReq.AddCookie(cookies[0])
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, hReq)
	var health map[string]any
	if err := json.Unmarshal(hRec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if authed, _ := health["authenticated"].(bool); !authed {
		t.Fatalf("expected authenticated=true after /?token= login, got %+v", health)
	}

	// Logout revokes the browser cookie server-side.
	outReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	outReq.AddCookie(cookies[0])
	outRec := httptest.NewRecorder()
	srv.ServeHTTP(outRec, outReq)
	if outRec.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/logout = %d, want 200", outRec.Code)
	}
	afterReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	afterReq.AddCookie(cookies[0])
	afterRec := httptest.NewRecorder()
	srv.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked cookie GET /api/v1/sessions = %d, want 401", afterRec.Code)
	}

	// UI shell sends strict CSP blocking inline scripts.
	uiRec := httptest.NewRecorder()
	srv.ServeHTTP(uiRec, httptest.NewRequest(http.MethodGet, "/", nil))
	csp := uiRec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("missing strict script-src CSP on /: %q", csp)
	}

	// Invalid /?token=bad serves the normal login splash without setting a cookie.
	badReq := httptest.NewRequest(http.MethodGet, "/?token=wrong", nil)
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusOK || len(badRec.Result().Cookies()) != 0 {
		t.Fatalf("GET /?token=wrong = %d cookies=%d, want 200 and no cookies", badRec.Code, len(badRec.Result().Cookies()))
	}
}

type testTrustedHeaderAuth struct {
	header string
}

func (a testTrustedHeaderAuth) Methods() []AuthMethod {
	return []AuthMethod{{Type: "header", Label: "Trusted proxy header"}}
}

func (a testTrustedHeaderAuth) Authenticate(r *http.Request) (Identity, bool) {
	user := strings.TrimSpace(r.Header.Get(a.header))
	if user == "" {
		return Identity{}, false
	}
	return Identity{Subject: user, Provider: "header", ReadOnly: user == "viewer@example.com"}, true
}

func (a testTrustedHeaderAuth) Login(http.ResponseWriter, *http.Request, AuthCredentials) (Identity, error) {
	return Identity{}, ErrUnsupportedAuthMethod
}

func (a testTrustedHeaderAuth) Logout(http.ResponseWriter, *http.Request) error { return nil }
func (a testTrustedHeaderAuth) HandleQueryLogin(http.ResponseWriter, *http.Request) bool {
	return false
}

func TestCustomAuthenticatorAndChainReadOnlyRBAC(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	now := time.Now().UTC()
	svc := service.New(service.Options{
		LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		Mux:        mux.New("none"),
		IndexSessions: func(config.Config) []session.Session {
			return []session.Session{{Details: session.Details{ID: "s1", Harness: "claude", Last: now}}}
		},
	})
	tokAuth, err := NewTokenAuthenticator("fallback-token-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	chain := NewChainAuthenticator(testTrustedHeaderAuth{header: "X-Webauth-User"}, tokAuth)
	srv, err := New(Options{Service: svc, Auth: chain})
	if err != nil {
		t.Fatal(err)
	}

	// Trusted header authenticates as viewer (per-identity ReadOnly=true).
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hReq.Header.Set("X-Webauth-User", "viewer@example.com")
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, hReq)
	var health struct {
		Authenticated bool         `json:"authenticated"`
		ReadOnly      bool         `json:"read_only"`
		Identity      Identity     `json:"identity"`
		AuthMethods   []AuthMethod `json:"auth_methods"`
	}
	if err := json.Unmarshal(hRec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if !health.Authenticated || !health.ReadOnly || health.Identity.Subject != "viewer@example.com" || len(health.AuthMethods) != 2 {
		t.Fatalf("unexpected custom auth health: %+v", health)
	}

	// ReadOnly identity cannot mutate endpoints OR open interactive terminals on a writable server.
	mutReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/focus", nil)
	mutReq.Header.Set("X-Webauth-User", "viewer@example.com")
	mutRec := httptest.NewRecorder()
	srv.ServeHTTP(mutRec, mutReq)
	if mutRec.Code != http.StatusForbidden {
		t.Fatalf("read-only identity POST = %d, want 403", mutRec.Code)
	}
	for _, wsPath := range []string{
		"/api/v1/sessions/s1/terminal",
		"/api/v1/locations/terminal?session_id=$1&window_id=@1",
		"/api/v1/targets/pane-stream?session_id=$1&window_id=@1&pane_id=%1",
	} {
		wReq := httptest.NewRequest(http.MethodGet, wsPath, nil)
		wReq.Header.Set("X-Webauth-User", "viewer@example.com")
		wRec := httptest.NewRecorder()
		srv.ServeHTTP(wRec, wReq)
		if wRec.Code != http.StatusForbidden {
			t.Fatalf("read-only identity GET %s = %d, want 403", wsPath, wRec.Code)
		}
	}
}

func TestPasswordHashAuthRBACAndRateLimit(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	adminHash, err := HashPassword("s3cr3t-admin-pass")
	if err != nil {
		t.Fatal(err)
	}
	viewerHash, err := HashPassword("viewer-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("s3cr3t-admin-pass", adminHash) || VerifyPassword("wrong", adminHash) {
		t.Fatalf("PBKDF2 verify failed")
	}

	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy := DefaultProxyPolicy()
	cookies := NewSessionCookies(bytes.Repeat([]byte{0x42}, 32), proxy, time.Hour)
	pwAuth, err := NewPasswordAuthenticator([]PasswordUser{
		{Username: "alice", PasswordHash: adminHash, ReadOnly: false},
		{Username: "guest", PasswordHash: viewerHash, ReadOnly: true},
	}, cookies)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Service: svc, Auth: pwAuth, Proxy: proxy})
	if err != nil {
		t.Fatal(err)
	}

	// Viewer signs in via POST /api/v1/auth -> gets read_only=true cookie, denied on write & WS routes.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"method":"password","username":"guest","password":"viewer-pass-123"}`))
	loginRec := httptest.NewRecorder()
	srv.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("viewer login = %d body=%s", loginRec.Code, loginRec.Body.String())
	}
	viewerCookie := loginRec.Result().Cookies()[0]
	if !viewerCookie.HttpOnly || viewerCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected cookie attributes: %+v", viewerCookie)
	}

	// Viewer can read /api/v1/sessions.
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	getReq.AddCookie(viewerCookie)
	getRec := httptest.NewRecorder()
	srv.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("viewer GET /api/v1/sessions = %d, want 200", getRec.Code)
	}

	// Viewer is blocked on mutating and terminal routes.
	postReq := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/focus", nil)
	postReq.AddCookie(viewerCookie)
	postRec := httptest.NewRecorder()
	srv.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusForbidden {
		t.Fatalf("viewer POST focus = %d, want 403", postRec.Code)
	}
	wsReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions/s1/terminal", nil)
	wsReq.AddCookie(viewerCookie)
	wsRec := httptest.NewRecorder()
	srv.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusForbidden {
		t.Fatalf("viewer WS terminal = %d, want 403", wsRec.Code)
	}

	// Logout revokes viewer cookie immediately.
	outReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	outReq.AddCookie(viewerCookie)
	outRec := httptest.NewRecorder()
	srv.ServeHTTP(outRec, outReq)
	afterReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	afterReq.AddCookie(viewerCookie)
	afterRec := httptest.NewRecorder()
	srv.ServeHTTP(afterRec, afterReq)
	if afterRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked password cookie = %d, want 401", afterRec.Code)
	}

	// Repeated failed password logins trigger 429 rate limiting per client IP.
	for i := 0; i < loginFailureLimit; i++ {
		badReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"method":"password","username":"alice","password":"bad"}`))
		badReq.RemoteAddr = "198.51.100.9:5555"
		badRec := httptest.NewRecorder()
		srv.ServeHTTP(badRec, badReq)
		if badRec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d = %d, want 401", i, badRec.Code)
		}
	}
	limitedReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth", strings.NewReader(`{"method":"password","username":"alice","password":"s3cr3t-admin-pass"}`))
	limitedReq.RemoteAddr = "198.51.100.9:5555"
	limitedRec := httptest.NewRecorder()
	srv.ServeHTTP(limitedRec, limitedReq)
	if limitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited login = %d, want 429", limitedRec.Code)
	}
}

func TestTrustedHeaderProxyPolicyAndSpoofingBlocked(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32", "10.0.0.0/8"}, "https://ax.example.com", []string{"https://extra.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	hdrAuth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header:        "X-Auth-Request-Email",
		Label:         "Entra SSO",
		LoginURL:      "/oauth2/start?rd=/",
		AllowedUsers:  []string{"alice@example.com", "viewer@example.com"},
		ReadOnlyUsers: []string{"viewer@example.com"},
		Proxy:         proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Service: svc, Auth: hdrAuth, Proxy: proxy, LogoutURL: "/oauth2/sign_out"})
	if err != nil {
		t.Fatal(err)
	}

	// Untrusted direct caller CANNOT spoof X-Auth-Request-Email or X-Forwarded-Proto.
	spoofReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	spoofReq.RemoteAddr = "203.0.113.44:9000"
	spoofReq.Header.Set("X-Auth-Request-Email", "alice@example.com")
	spoofReq.Header.Set("X-Forwarded-Proto", "https")
	spoofRec := httptest.NewRecorder()
	srv.ServeHTTP(spoofRec, spoofReq)
	if spoofRec.Code != http.StatusUnauthorized {
		t.Fatalf("spoofed header from untrusted IP = %d, want 401", spoofRec.Code)
	}
	if proxy.ExpectedScheme(spoofReq) != "http" {
		t.Fatalf("untrusted X-Forwarded-Proto was honored")
	}

	// Trusted proxy IP (oauth2-proxy in 10.0.0.0/8) authenticates allowed user cleanly.
	okReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	okReq.RemoteAddr = "10.0.0.12:4180"
	okReq.Header.Set("X-Auth-Request-Email", "alice@example.com")
	okReq.Header.Set("X-Forwarded-Proto", "https")
	okReq.Header.Set("X-Forwarded-Host", "ax.example.com")
	okRec := httptest.NewRecorder()
	srv.ServeHTTP(okRec, okReq)
	var health struct {
		Authenticated bool         `json:"authenticated"`
		CanLogout     bool         `json:"can_logout"`
		ReadOnly      bool         `json:"read_only"`
		Identity      Identity     `json:"identity"`
		AuthMethods   []AuthMethod `json:"auth_methods"`
	}
	if err := json.Unmarshal(okRec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if !health.Authenticated || !health.CanLogout || health.ReadOnly || health.Identity.Subject != "alice@example.com" {
		t.Fatalf("unexpected trusted proxy health: %+v", health)
	}
	if len(health.AuthMethods) != 1 || health.AuthMethods[0].Type != "oauth2" || health.AuthMethods[0].LoginURL != "/oauth2/start?rd=/" {
		t.Fatalf("unexpected oauth2-proxy login_url method: %+v", health.AuthMethods)
	}

	// Disallowed user from trusted proxy is rejected.
	denyReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	denyReq.RemoteAddr = "10.0.0.12:4180"
	denyReq.Header.Set("X-Auth-Request-Email", "stranger@other.org")
	denyRec := httptest.NewRecorder()
	srv.ServeHTTP(denyRec, denyReq)
	if denyRec.Code != http.StatusUnauthorized {
		t.Fatalf("disallowed user = %d, want 401", denyRec.Code)
	}

	// Read-only user from trusted proxy is denied mutations, while public_url Origin passes sameOrigin.
	roMut := httptest.NewRequest(http.MethodPost, "/api/v1/sessions/s1/focus", nil)
	roMut.RemoteAddr = "10.0.0.12:4180"
	roMut.Header.Set("Origin", "https://ax.example.com")
	roMut.Header.Set("X-Auth-Request-Email", "viewer@example.com")
	roRec := httptest.NewRecorder()
	srv.ServeHTTP(roRec, roMut)
	if roRec.Code != http.StatusForbidden {
		t.Fatalf("read-only proxy user POST = %d, want 403", roRec.Code)
	}

	// Logout returns configured logout_url when Origin matches trusted_origins.
	outReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
	outReq.Header.Set("Origin", "https://extra.example.com")
	outRec := httptest.NewRecorder()
	srv.ServeHTTP(outRec, outReq)
	if outRec.Code != http.StatusOK || !strings.Contains(outRec.Body.String(), `"/oauth2/sign_out"`) {
		t.Fatalf("logout response = %d body=%s", outRec.Code, outRec.Body.String())
	}
}

func TestHealthCanLogoutTrustedHeaderWithoutLogoutURL(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy, err := NewProxyPolicy([]string{"10.0.0.0/8"}, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header:       "X-Auth-Request-Email",
		Label:        "SSO",
		AllowedUsers: []string{"alice@example.com"},
		Proxy:        proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{
		Service: svc,
		Auth:    auth,
		Proxy:   proxy,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	req.RemoteAddr = "10.0.0.12:4180"
	req.Header.Set("X-Auth-Request-Email", "alice@example.com")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	var health struct {
		Authenticated bool `json:"authenticated"`
		AuthRequired  bool `json:"auth_required"`
		CanLogout     bool `json:"can_logout"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if !health.Authenticated || !health.AuthRequired || health.CanLogout {
		t.Fatalf("expected can_logout=false without logout_url, got %+v", health)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func makeSignedTestJWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims map[string]any) string {
	t.Helper()
	hdrJSON, _ := json.Marshal(map[string]any{"alg": "RS256", "typ": "JWT", "kid": kid})
	hdr := base64.RawURLEncoding.EncodeToString(hdrJSON)
	body, _ := json.Marshal(claims)
	pay := base64.RawURLEncoding.EncodeToString(body)
	input := hdr + "." + pay
	sum := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, priv, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func testRSAJWKSJSON(pub *rsa.PublicKey, kid string) string {
	eb := big.NewInt(int64(pub.E)).Bytes()
	doc := map[string]any{
		"keys": []map[string]any{{
			"kty": "RSA",
			"use": "sig",
			"alg": "RS256",
			"kid": kid,
			"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
			"e":   base64.RawURLEncoding.EncodeToString(eb),
		}},
	}
	b, _ := json.Marshal(doc)
	return string(b)
}

func TestOIDCPKCECallbackFlow(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	otherPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwksBody := testRSAJWKSJSON(&priv.PublicKey, "k1")

	svc := service.New(service.Options{
		LoadConfig:    func() (config.Config, error) { return config.Default(), nil },
		Mux:           mux.New("none"),
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	proxy, err := NewProxyPolicy([]string{"127.0.0.1/32"}, "https://ax.example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	cookies := NewSessionCookies(bytes.Repeat([]byte{0x77}, 32), proxy, time.Hour)

	var (
		capturedChallenge string
		capturedNonce     string
		tokenSubject      = "alice@example.com"
		signKey           = priv
		tokenIssuer       = "https://idp.example.com/v2.0"
	)
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case "https://idp.example.com/v2.0/.well-known/openid-configuration":
				body := `{"issuer":"https://idp.example.com/v2.0","authorization_endpoint":"https://idp.example.com/oauth2/authorize","token_endpoint":"https://idp.example.com/oauth2/token","userinfo_endpoint":"https://idp.example.com/oidc/userinfo","jwks_uri":"https://idp.example.com/discovery/keys"}`
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			case "https://idp.example.com/discovery/keys":
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(jwksBody)), Header: make(http.Header)}, nil
			case "https://idp.example.com/oauth2/token":
				raw, _ := io.ReadAll(req.Body)
				vals, _ := url.ParseQuery(string(raw))
				if vals.Get("client_id") != "ax-client" || vals.Get("client_secret") != "top-secret" {
					return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
				}
				if vals.Get("redirect_uri") != "https://ax.example.com/api/v1/auth/callback" {
					t.Errorf("unexpected redirect_uri: %q", vals.Get("redirect_uri"))
				}
				sum := sha256.Sum256([]byte(vals.Get("code_verifier")))
				if base64.RawURLEncoding.EncodeToString(sum[:]) != capturedChallenge {
					return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)), Header: make(http.Header)}, nil
				}
				idTok := makeSignedTestJWT(t, signKey, "k1", map[string]any{
					"iss":   tokenIssuer,
					"sub":   "user-sub-1",
					"aud":   "ax-client",
					"nonce": capturedNonce,
					"email": tokenSubject,
					"exp":   time.Now().Add(time.Hour).Unix(),
				})
				respBody, _ := json.Marshal(map[string]any{"access_token": "acc-123", "id_token": idTok})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(respBody)), Header: make(http.Header)}, nil
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header)}, nil
			}
		}),
	}

	oidcAuth, err := NewOIDCAuthenticator(OIDCConfig{
		Label:         "Entra SSO",
		IssuerURL:     "https://idp.example.com/v2.0",
		ClientID:      "ax-client",
		ClientSecret:  "top-secret",
		AllowedUsers:  []string{"alice@example.com"},
		ReadOnlyUsers: []string{},
		Proxy:         proxy,
		Cookies:       cookies,
		HTTPClient:    mockClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(Options{Service: svc, Auth: oidcAuth, Cookies: cookies, Proxy: proxy, OIDC: oidcAuth})
	if err != nil {
		t.Fatal(err)
	}

	// Step 1: GET /api/v1/auth/sso/login redirects to IdP with PKCE challenge and sets Lax state cookie.
	startReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/sso/login", nil)
	startReq.RemoteAddr = "127.0.0.1:4444"
	startReq.Header.Set("X-Forwarded-Proto", "https")
	startRec := httptest.NewRecorder()
	srv.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusFound {
		t.Fatalf("GET /api/v1/auth/sso/login = %d body=%s", startRec.Code, startRec.Body.String())
	}
	loc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := loc.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("state") == "" || q.Get("nonce") == "" {
		t.Fatalf("missing PKCE/state/nonce params: %v", q)
	}
	capturedChallenge = q.Get("code_challenge")
	capturedNonce = q.Get("nonce")
	stateCookies := startRec.Result().Cookies()
	if len(stateCookies) != 1 || stateCookies[0].Name != oauthStateCookieName || stateCookies[0].SameSite != http.SameSiteLaxMode || !stateCookies[0].Secure {
		t.Fatalf("unexpected oauth state cookie: %+v", stateCookies)
	}

	// Bad state is rejected with 400.
	badCb := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback?code=abc&state=tampered", nil)
	badCb.AddCookie(stateCookies[0])
	badRec := httptest.NewRecorder()
	srv.ServeHTTP(badRec, badCb)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("tampered state callback = %d, want 400", badRec.Code)
	}

	// Step 2: Valid RS256-signed callback succeeds and issues Secure HttpOnly Strict ax_session cookie.
	cbReq := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback?code=good-code&state="+url.QueryEscape(q.Get("state")), nil)
	cbReq.RemoteAddr = "127.0.0.1:4444"
	cbReq.Header.Set("X-Forwarded-Proto", "https")
	cbReq.AddCookie(stateCookies[0])
	cbRec := httptest.NewRecorder()
	srv.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusSeeOther || cbRec.Header().Get("Location") != "/" {
		t.Fatalf("OIDC callback = %d loc=%q body=%s", cbRec.Code, cbRec.Header().Get("Location"), cbRec.Body.String())
	}
	var sessCookie *http.Cookie
	for _, c := range cbRec.Result().Cookies() {
		if c.Name == authCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || !sessCookie.HttpOnly || !sessCookie.Secure || sessCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected Secure HttpOnly Strict ax_session cookie, got %+v", sessCookie)
	}

	// Step 3: Issued OIDC session cookie authenticates /api/v1/health with email identity.
	hReq := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	hReq.AddCookie(sessCookie)
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, hReq)
	var health struct {
		Authenticated bool     `json:"authenticated"`
		Identity      Identity `json:"identity"`
	}
	if err := json.Unmarshal(hRec.Body.Bytes(), &health); err != nil {
		t.Fatal(err)
	}
	if !health.Authenticated || health.Identity.Subject != "alice@example.com" || health.Identity.Provider != "oidc" {
		t.Fatalf("unexpected OIDC health: %+v", health)
	}

	// Step 4: Forged JWT signature (signed with wrong key) is REJECTED with 401.
	signKey = otherPriv
	startRecForged := httptest.NewRecorder()
	srv.ServeHTTP(startRecForged, startReq)
	locForged, _ := url.Parse(startRecForged.Header().Get("Location"))
	capturedChallenge = locForged.Query().Get("code_challenge")
	capturedNonce = locForged.Query().Get("nonce")
	cbForged := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback?code=ok&state="+url.QueryEscape(locForged.Query().Get("state")), nil)
	cbForged.AddCookie(startRecForged.Result().Cookies()[0])
	cbForgedRec := httptest.NewRecorder()
	srv.ServeHTTP(cbForgedRec, cbForged)
	if cbForgedRec.Code != http.StatusUnauthorized {
		t.Fatalf("forged JWT signature callback = %d, want 401", cbForgedRec.Code)
	}
	signKey = priv

	// Step 5: Disallowed user gets 403 on callback.
	tokenSubject = "intruder@evil.org"
	startRec2 := httptest.NewRecorder()
	srv.ServeHTTP(startRec2, startReq)
	loc2, _ := url.Parse(startRec2.Header().Get("Location"))
	capturedChallenge = loc2.Query().Get("code_challenge")
	capturedNonce = loc2.Query().Get("nonce")
	cbReq2 := httptest.NewRequest(http.MethodGet, "/api/v1/auth/callback?code=ok&state="+url.QueryEscape(loc2.Query().Get("state")), nil)
	cbReq2.AddCookie(startRec2.Result().Cookies()[0])
	cbRec2 := httptest.NewRecorder()
	srv.ServeHTTP(cbRec2, cbReq2)
	if cbRec2.Code != http.StatusForbidden {
		t.Fatalf("disallowed OIDC user callback = %d, want 403", cbRec2.Code)
	}
}

func TestCookieRevocationPersistsAcrossRestartAndCredentialRotation(t *testing.T) {
	revPath := filepath.Join(t.TempDir(), "serve-revoked.json")
	key := bytes.Repeat([]byte{0x55}, 32)
	proxy := DefaultProxyPolicy()

	// 1. Revocation persists across restart & cancels registered active streams.
	c1 := NewSessionCookies(key, proxy, time.Hour)
	if err := c1.SetRevokedFile(revPath); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth", nil)
	c1.IssueWithFingerprint(rec, req, Identity{Subject: "alice", Provider: "password"}, credentialFingerprint("pw", "hash-v1"))
	cookie := rec.Result().Cookies()[0]

	authReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	authReq.AddCookie(cookie)
	id, ok := c1.Authenticate(authReq)
	if !ok || id.SessionNonce == "" {
		t.Fatalf("expected valid cookie with nonce")
	}
	var cancelled atomic.Bool
	unreg := c1.RegisterStream(id.SessionNonce, func() { cancelled.Store(true) })
	defer unreg()

	outRec := httptest.NewRecorder()
	if err := c1.Clear(outRec, authReq); err != nil {
		t.Fatal(err)
	}
	if !cancelled.Load() {
		t.Fatalf("logout did not cancel active stream bound to revoked cookie")
	}

	var rejected atomic.Bool
	remove := c1.RegisterStream(id.SessionNonce, func() { rejected.Store(true) })
	if !rejected.Load() {
		t.Fatal("stream registered after logout")
	}
	remove()

	// Brand-new SessionCookies after restart loads revPath and still rejects cookie.
	c2 := NewSessionCookies(key, proxy, time.Hour)
	if err := c2.SetRevokedFile(revPath); err != nil {
		t.Fatal(err)
	}
	if _, ok := c2.Authenticate(authReq); ok {
		t.Fatalf("revoked cookie became valid again after restart")
	}

	// 2. Rotating bearer token or password invalidates old cookies immediately.
	tokOld, _ := NewTokenAuthenticatorWithCookies("token-v1-secret", c2, proxy)
	loginRec := httptest.NewRecorder()
	if _, err := tokOld.Login(loginRec, req, AuthCredentials{Method: "token", Token: "token-v1-secret"}); err != nil {
		t.Fatal(err)
	}
	oldTokCookie := loginRec.Result().Cookies()[0]
	tokNew, _ := NewTokenAuthenticatorWithCookies("token-v2-rotated", c2, proxy)
	checkReq := httptest.NewRequest(http.MethodGet, "/api/v1/sessions", nil)
	checkReq.AddCookie(oldTokCookie)
	if _, ok := tokNew.Authenticate(checkReq); ok {
		t.Fatalf("cookie issued under old bearer token remained valid after token rotation")
	}

	// 3. TrustedHeaderAuthenticator rejects default (non-explicit) proxy policy.
	if _, err := NewTrustedHeaderAuthenticator(TrustedHeaderConfig{
		Header: "X-Auth-Request-Email",
		Proxy:  DefaultProxyPolicy(),
	}); err == nil {
		t.Fatalf("TrustedHeaderAuthenticator accepted implicit loopback default proxy policy")
	}
}

func TestLogoutPersistenceErrorsRejectRevokedSSE(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	svc := service.New(service.Options{
		Mux: mux.New("none"), LoadConfig: func() (config.Config, error) { return config.Default(), nil },
		IndexSessions: func(config.Config) []session.Session { return nil },
	})
	ch, stop := svc.Subscribe(t.Context())
	defer stop()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatal("no initial snapshot")
	}
	for _, failure := range []string{"lock", "decode"} {
		t.Run(failure, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "revoked.json")
			cookies := NewSessionCookies(bytes.Repeat([]byte{1}, 32), DefaultProxyPolicy(), time.Hour)
			if err := cookies.SetRevokedFile(path); err != nil {
				t.Fatal(err)
			}
			srv, err := New(Options{Service: svc, Token: strings.Repeat("a", 32), Cookies: cookies})
			if err != nil {
				t.Fatal(err)
			}
			if failure == "lock" {
				err = os.Mkdir(path+".lock", 0700)
			} else {
				err = os.WriteFile(path, []byte("{"), 0600)
			}
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/logout", nil)
			rec := httptest.NewRecorder()
			cookies.Issue(rec, req, Identity{Subject: "fixture", Provider: "token"})
			req.AddCookie(rec.Result().Cookies()[0])
			id, ok := cookies.Authenticate(req)
			if !ok {
				t.Fatal("fixture cookie invalid")
			}
			out := httptest.NewRecorder()
			srv.ServeHTTP(out, req)
			if out.Code != http.StatusInternalServerError || strings.Contains(out.Body.String(), path) {
				t.Errorf("logout: %d %s", out.Code, out.Body.String())
			}
			if _, ok := cookies.Authenticate(req); ok {
				t.Error("cookie still valid in memory")
			}
			if failure == "decode" {
				if err := cookies.SetRevokedFile(path); err == nil {
					t.Error("accepted corrupt revocations at startup")
				}
				if data, err := os.ReadFile(path); err != nil || string(data) != "{" {
					t.Errorf("corrupt revocations overwritten: %q %v", data, err)
				}
			}
			stream := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
			srv.handleEvents(stream, r.WithContext(withIdentity(r.Context(), id)))
			if stream.Code != http.StatusUnauthorized || stream.Flushed || strings.Contains(stream.Body.String(), "event:") {
				t.Errorf("revoked stream: %d %s", stream.Code, stream.Body.String())
			}
		})
	}
}
