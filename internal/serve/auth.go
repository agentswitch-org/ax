package serve

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

type identityContextKey struct{}

// ErrInvalidCredentials indicates rejected login credentials.
var ErrInvalidCredentials = errors.New("invalid credentials")

// ErrUnsupportedAuthMethod indicates an unknown or disabled authentication method.
var ErrUnsupportedAuthMethod = errors.New("unsupported authentication method")

// Identity describes the authenticated principal attached to a request context.
// Future providers (password, trusted reverse-proxy headers, OAuth2/OIDC) can
// populate Subject, Provider, and per-principal ReadOnly enforcement without
// changing Server handlers or middleware.
type Identity struct {
	Subject      string   `json:"subject"`
	Provider     string   `json:"provider"`
	ReadOnly     bool     `json:"read_only,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	SessionNonce string   `json:"-"`
}

// IdentityFromContext returns the authenticated Identity stored on ctx, if any.
func IdentityFromContext(ctx context.Context) (Identity, bool) {
	id, ok := ctx.Value(identityContextKey{}).(Identity)
	return id, ok
}

func withIdentity(ctx context.Context, id Identity) context.Context {
	return context.WithValue(ctx, identityContextKey{}, id)
}

// AuthMethod advertises a login mechanism to clients via GET /api/v1/health so
// the web splash screen can render the active sign-in method(s) dynamically.
type AuthMethod struct {
	Type     string `json:"type"`                // "token" | "password" | "header" | "oauth2"
	Label    string `json:"label"`               // human-readable label
	LoginURL string `json:"login_url,omitempty"` // redirect entry point for OAuth2 / OIDC flows
}

// AuthCredentials carries login input submitted to POST /api/v1/auth.
type AuthCredentials struct {
	Method   string `json:"method,omitempty"`
	Token    string `json:"token,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
}

// Authenticator is the pluggable authentication boundary for ax serve.
// Implementations may verify bearer/session tokens, username+password stores,
// trusted proxy headers (e.g. Tailscale, Authelia, Cloudflare Access), or
// OAuth2/OIDC sessions.
type Authenticator interface {
	Methods() []AuthMethod
	Authenticate(r *http.Request) (Identity, bool)
	Login(w http.ResponseWriter, r *http.Request, creds AuthCredentials) (Identity, error)
	Logout(w http.ResponseWriter, r *http.Request) error
	// HandleQueryLogin optionally exchanges a one-shot URL query credential
	// (such as JupyterLab-style /?token=...) for a session cookie and redirects
	// cleanly to strip the secret from the address bar.
	HandleQueryLogin(w http.ResponseWriter, r *http.Request) bool
}

// TokenAuthenticator validates a shared bearer secret and issues revocable
// HMAC-derived browser session cookies (never placing the raw bearer secret in
// browser cookies).
type TokenAuthenticator struct {
	token   string
	cookies *SessionCookies
}

// NewTokenAuthenticator creates the default local token authenticator.
func NewTokenAuthenticator(token string) (*TokenAuthenticator, error) {
	return NewTokenAuthenticatorWithCookies(token, nil, nil)
}

// NewTokenAuthenticatorWithCookies creates a token authenticator backed by the
// given SessionCookies signer and ProxyPolicy (defaulting to a token-derived
// HMAC key and loopback proxy policy when nil).
func NewTokenAuthenticatorWithCookies(token string, cookies *SessionCookies, proxy *ProxyPolicy) (*TokenAuthenticator, error) {
	tok := strings.TrimSpace(token)
	if tok == "" {
		return nil, errors.New("serve: non-empty bearer token is required")
	}
	if cookies == nil {
		mac := hmac.New(sha256.New, []byte(tok))
		mac.Write([]byte("ax-token-cookie-key-v2"))
		cookies = NewSessionCookies(mac.Sum(nil), proxy, 0)
	}
	return &TokenAuthenticator{token: tok, cookies: cookies}, nil
}

func (a *TokenAuthenticator) Methods() []AuthMethod {
	return []AuthMethod{{Type: "token", Label: "Access token"}}
}

func (a *TokenAuthenticator) valid(candidate string) bool {
	if candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(a.token)) == 1
}

func (a *TokenAuthenticator) fingerprint() string {
	return credentialFingerprint("tok", a.token)
}

func (a *TokenAuthenticator) Authenticate(r *http.Request) (Identity, bool) {
	if hdr := r.Header.Get("Authorization"); hdr != "" {
		if tok, ok := strings.CutPrefix(hdr, "Bearer "); ok && a.valid(strings.TrimSpace(tok)) {
			return Identity{Subject: "local", Provider: "token"}, true
		}
	}
	if id, fp, ok := a.cookies.AuthenticateWithMeta(r); ok && id.Provider == "token" {
		if subtle.ConstantTimeCompare([]byte(fp), []byte(a.fingerprint())) == 1 {
			return id, true
		}
	}
	return Identity{}, false
}

func (a *TokenAuthenticator) Login(w http.ResponseWriter, r *http.Request, creds AuthCredentials) (Identity, error) {
	if creds.Method != "" && creds.Method != "token" {
		return Identity{}, ErrUnsupportedAuthMethod
	}
	if creds.Method == "" && strings.TrimSpace(creds.Token) == "" && strings.TrimSpace(creds.Username) != "" {
		return Identity{}, ErrUnsupportedAuthMethod
	}
	if !a.valid(strings.TrimSpace(creds.Token)) {
		return Identity{}, ErrInvalidCredentials
	}
	id := Identity{Subject: "local", Provider: "token"}
	a.cookies.IssueWithFingerprint(w, r, id, a.fingerprint())
	return id, nil
}

func (a *TokenAuthenticator) Logout(w http.ResponseWriter, r *http.Request) error {
	return a.cookies.Clear(w, r)
}

func safeRelativeReturnPath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || strings.ContainsAny(s, "\\\x00\r\n") {
		return "/"
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "" || u.Host != "" || u.Opaque != "" {
		return "/"
	}
	var destPath string
	switch {
	case u.Path == "/":
		destPath = "/"
	case u.Path == "/target":
		destPath = "/target"
	case strings.HasPrefix(u.Path, "/s/"):
		tail := strings.TrimPrefix(u.Path, "/s/")
		segs := strings.Split(tail, "/")
		if len(segs) == 0 || len(segs) > 4 {
			return "/"
		}
		clean := make([]string, 0, len(segs))
		for _, seg := range segs {
			if seg == "" || seg == "." || seg == ".." {
				return "/"
			}
			clean = append(clean, seg)
		}
		destPath = "/s/" + strings.Join(clean, "/")
	default:
		return "/"
	}
	q := u.Query()
	q.Del("token")
	dest := &url.URL{Path: destPath, RawQuery: q.Encode()}
	return dest.RequestURI()
}

func (a *TokenAuthenticator) HandleQueryLogin(w http.ResponseWriter, r *http.Request) bool {
	tok := strings.TrimSpace(r.URL.Query().Get("token"))
	if tok == "" || !a.valid(tok) {
		return false
	}
	a.cookies.IssueWithFingerprint(w, r, Identity{Subject: "local", Provider: "token"}, a.fingerprint())
	w.Header().Set("Cache-Control", "no-store")
	dest := safeRelativeReturnPath(r.URL.RequestURI())
	http.Redirect(w, r, dest, http.StatusSeeOther)
	return true
}

// ChainAuthenticator composes multiple authenticators in priority order (for
// example, trusted proxy header or OAuth2 alongside a fallback API token).
type ChainAuthenticator struct {
	providers []Authenticator
}

// NewChainAuthenticator returns a composite Authenticator trying providers in order.
func NewChainAuthenticator(providers ...Authenticator) *ChainAuthenticator {
	out := make([]Authenticator, 0, len(providers))
	for _, p := range providers {
		if p != nil {
			out = append(out, p)
		}
	}
	return &ChainAuthenticator{providers: out}
}

func (c *ChainAuthenticator) Methods() []AuthMethod {
	var all []AuthMethod
	for _, p := range c.providers {
		all = append(all, p.Methods()...)
	}
	return all
}

func (c *ChainAuthenticator) Authenticate(r *http.Request) (Identity, bool) {
	for _, p := range c.providers {
		if id, ok := p.Authenticate(r); ok {
			return id, true
		}
	}
	return Identity{}, false
}

func (c *ChainAuthenticator) Login(w http.ResponseWriter, r *http.Request, creds AuthCredentials) (Identity, error) {
	var lastErr error = ErrInvalidCredentials
	for _, p := range c.providers {
		id, err := p.Login(w, r, creds)
		if err == nil {
			return id, nil
		}
		if !errors.Is(err, ErrUnsupportedAuthMethod) {
			lastErr = err
		}
	}
	return Identity{}, lastErr
}

func (c *ChainAuthenticator) Logout(w http.ResponseWriter, r *http.Request) error {
	var firstErr error
	for _, p := range c.providers {
		if err := p.Logout(w, r); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (c *ChainAuthenticator) HandleQueryLogin(w http.ResponseWriter, r *http.Request) bool {
	for _, p := range c.providers {
		if p.HandleQueryLogin(w, r) {
			return true
		}
	}
	return false
}
