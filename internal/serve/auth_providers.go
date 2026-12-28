package serve

import (
	"cmp"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/policy"
)

const (
	defaultSessionTTL     = 7 * 24 * time.Hour
	oauthStateCookieName  = "ax_oauth_state"
	oauthStateTTL         = 10 * time.Minute
	pbkdf2Algorithm       = "pbkdf2-sha256"
	pbkdf2DefaultIter     = 210000
	pbkdf2MinIter         = 10000
	pbkdf2MaxIter         = 5000000
	pbkdf2KeyLen          = 32
	pbkdf2SaltLen         = 16
	oidcMaxResponseBytes  = 1 << 20
	loginFailureLimit     = 10
	loginFailureWindow    = time.Minute
	loginMaxInFlightPerIP = 2
	loginLimiterMaxOwners = 4096
	jwksMinRefreshGap     = 10 * time.Second
)

var (
	// ErrTooManyAttempts indicates that a client IP hit the sign-in failure limit.
	ErrTooManyAttempts = errors.New("too many failed sign-in attempts; try again shortly")

	// Lazily computed dummy PBKDF2-SHA256 hash so ordinary CLI/TUI invocations
	// pay zero startup cost while unknown-username login requests still burn
	// equivalent PBKDF2 work.
	dummyPasswordHash = sync.OnceValue(func() string {
		salt := make([]byte, pbkdf2SaltLen)
		dk, _ := pbkdf2.Key(sha256.New, "dummy-password", salt, pbkdf2DefaultIter, pbkdf2KeyLen)
		return formatPBKDF2Hash(pbkdf2DefaultIter, salt, dk)
	})
)

func formatPBKDF2Hash(iter int, salt, dk []byte) string {
	return fmt.Sprintf("%s$%d$%s$%s", pbkdf2Algorithm, iter,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(dk))
}

func credentialFingerprint(kind, secret string) string {
	sum := sha256.Sum256([]byte(kind + ":" + secret))
	return hex.EncodeToString(sum[:8])
}

func setAuthCookie(w http.ResponseWriter, r *http.Request, proxy *ProxyPolicy, name, value, path string, maxAge int, sameSite http.SameSite) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAge,
		HttpOnly: true,
		SameSite: sameSite,
		Secure:   proxy.IsSecureRequest(r),
	})
}

func parseHTTPOrigin(clean string, allowPath bool) (origin string, ok bool) {
	u, err := url.Parse(clean)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (!allowPath && u.Path != "") {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

func loadOrCreateHexSecret(filename, label string, minBytes int, decodeHex bool) (string, []byte, error) {
	path := filepath.Join(axdir.State(""), filename)
	if b, err := os.ReadFile(path); err == nil {
		if tok := strings.TrimSpace(string(b)); len(tok) >= minBytes*2 {
			if !decodeHex {
				return tok, nil, nil
			}
			if raw, err := hex.DecodeString(tok); err == nil && len(raw) >= minBytes {
				return tok, raw, nil
			}
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("generate %s: %w", label, err)
	}
	tok := hex.EncodeToString(raw)
	if err := axdir.WriteFileAtomic(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", nil, fmt.Errorf("save %s: %w", label, err)
	}
	return tok, raw, nil
}

// ProxyPolicy controls when reverse-proxy headers (X-Forwarded-Proto,
// X-Forwarded-Host, X-Forwarded-For, and SSO trusted headers) are honored and
// which external origins pass same-origin checks.
type ProxyPolicy struct {
	trustedProxies  []netip.Prefix
	explicitProxies bool
	publicOrigin    string
	publicURL       string
	trustedOrigins  map[string]bool
}

// DefaultProxyPolicy trusts loopback proxies (127.0.0.1/32, ::1/128) and Unix
// sockets for X-Forwarded-* headers, while requiring explicit trusted_proxies
// before honoring identity headers in TrustedHeaderAuthenticator.
func DefaultProxyPolicy() *ProxyPolicy {
	p, _ := NewProxyPolicy(nil, "", nil)
	return p
}

func trimNonEmpty(items []string) []string {
	out := make([]string, 0, len(items))
	for _, raw := range items {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// NewProxyPolicy compiles CIDR/IP proxy allowlists and optional public/trusted
// origins. When trustedProxies is empty, only loopback (127.0.0.1/32, ::1/128)
// and Unix domain sockets are trusted for X-Forwarded-* metadata (and
// explicitProxies remains false so TrustedHeaderAuthenticator stays fail-closed).
func NewProxyPolicy(trustedProxies []string, publicURL string, trustedOrigins []string) (*ProxyPolicy, error) {
	rawProxies := trimNonEmpty(trustedProxies)
	explicit := len(rawProxies) > 0
	if !explicit {
		rawProxies = []string{"127.0.0.1/32", "::1/128"}
	}
	prefixes := make([]netip.Prefix, 0, len(rawProxies))
	for _, entry := range rawProxies {
		if pfx, err := netip.ParsePrefix(entry); err == nil {
			prefixes = append(prefixes, pfx)
			continue
		}
		if addr, err := netip.ParseAddr(entry); err == nil {
			addr = addr.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		return nil, fmt.Errorf("serve: invalid trusted proxy %q", entry)
	}
	p := &ProxyPolicy{
		trustedProxies:  prefixes,
		explicitProxies: explicit,
		trustedOrigins:  map[string]bool{},
	}
	if pu := strings.TrimRight(strings.TrimSpace(publicURL), "/"); pu != "" {
		origin, ok := parseHTTPOrigin(pu, true)
		if !ok {
			return nil, fmt.Errorf("serve: invalid public_url %q", publicURL)
		}
		p.publicURL, p.publicOrigin = pu, origin
	}
	for _, raw := range trustedOrigins {
		orig := strings.TrimRight(strings.TrimSpace(raw), "/")
		if orig == "" {
			continue
		}
		origin, ok := parseHTTPOrigin(orig, false)
		if !ok {
			return nil, fmt.Errorf("serve: invalid trusted_origin %q", raw)
		}
		p.trustedOrigins[origin] = true
	}
	return p, nil
}

// PublicURL returns the configured external base URL (without trailing slash), if any.
func (p *ProxyPolicy) PublicURL() string {
	if p == nil {
		return ""
	}
	return p.publicURL
}

// HasExplicitProxies reports whether trusted_proxies were configured explicitly.
func (p *ProxyPolicy) HasExplicitProxies() bool {
	return p != nil && p.explicitProxies
}

func parseRemoteAddrIP(remoteAddr string) (netip.Addr, bool) {
	if remoteAddr == "" || remoteAddr == "@" {
		return netip.Addr{}, false
	}
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr.Unmap(), true
}

func (p *ProxyPolicy) ipTrusted(addr netip.Addr) bool {
	if p == nil {
		return false
	}
	addr = addr.Unmap()
	for _, pfx := range p.trustedProxies {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// IsTrustedProxy reports whether r arrived over a mode-0600 Unix domain socket
// or from an IP inside trusted_proxies.
func (p *ProxyPolicy) IsTrustedProxy(r *http.Request) bool {
	if p == nil || r == nil {
		return false
	}
	if r.RemoteAddr == "@" {
		return true
	}
	addr, ok := parseRemoteAddrIP(r.RemoteAddr)
	if !ok {
		return false
	}
	return p.ipTrusted(addr)
}

func flattenedHeaderTokens(r *http.Request, name string) []string {
	var tokens []string
	for _, line := range r.Header.Values(name) {
		for _, part := range strings.Split(line, ",") {
			if tok := strings.TrimSpace(part); tok != "" {
				tokens = append(tokens, tok)
			}
		}
	}
	return tokens
}

// ClientIP returns the caller's IP address for rate limiting, walking all
// X-Forwarded-For header fields from right to left only when r came from a
// trusted proxy.
func (p *ProxyPolicy) ClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if p.IsTrustedProxy(r) {
		tokens := flattenedHeaderTokens(r, "X-Forwarded-For")
		if len(tokens) > 0 {
			for i := len(tokens) - 1; i >= 0; i-- {
				if addr, err := netip.ParseAddr(tokens[i]); err == nil {
					addr = addr.Unmap()
					if !p.ipTrusted(addr) {
						return addr.String()
					}
				}
			}
			for _, tok := range tokens {
				if addr, err := netip.ParseAddr(tok); err == nil {
					return addr.Unmap().String()
				}
			}
		}
	}
	if addr, ok := parseRemoteAddrIP(r.RemoteAddr); ok {
		return addr.String()
	}
	return r.RemoteAddr
}

// ExpectedScheme returns "https" or "http", honoring the rightmost
// X-Forwarded-Proto value only when r arrived from a trusted proxy.
func (p *ProxyPolicy) ExpectedScheme(r *http.Request) string {
	if r == nil {
		return "http"
	}
	if r.TLS != nil {
		return "https"
	}
	if p.IsTrustedProxy(r) {
		tokens := flattenedHeaderTokens(r, "X-Forwarded-Proto")
		for i := len(tokens) - 1; i >= 0; i-- {
			proto := strings.ToLower(tokens[i])
			if proto == "https" || proto == "http" {
				return proto
			}
		}
	}
	return "http"
}

// EffectiveHost returns the request's public Host, honoring the rightmost
// X-Forwarded-Host value only when r arrived from a trusted proxy.
func (p *ProxyPolicy) EffectiveHost(r *http.Request) string {
	if r == nil {
		return ""
	}
	if p.IsTrustedProxy(r) {
		tokens := flattenedHeaderTokens(r, "X-Forwarded-Host")
		if len(tokens) > 0 {
			return tokens[len(tokens)-1]
		}
	}
	return r.Host
}

// IsSecureRequest reports whether cookies set on r should carry Secure=true.
func (p *ProxyPolicy) IsSecureRequest(r *http.Request) bool {
	return p.ExpectedScheme(r) == "https"
}

// SameOrigin verifies CSRF Origin / Sec-Fetch-Site headers against direct host,
// trusted proxy forwarded headers, configured public_url, and trusted_origins.
func (p *ProxyPolicy) SameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
			return false
		}
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Host)
	normOrigin := scheme + "://" + host
	if p != nil {
		if p.publicOrigin != "" && normOrigin == p.publicOrigin {
			return true
		}
		if p.trustedOrigins[normOrigin] {
			return true
		}
	}
	expected := p.ExpectedScheme(r)
	if scheme == expected {
		if strings.EqualFold(host, r.Host) {
			return true
		}
		if eff := p.EffectiveHost(r); eff != "" && strings.EqualFold(host, eff) {
			return true
		}
	}
	return false
}

// LoadOrCreateSessionKey loads or creates a persistent 256-bit HMAC signing key
// for browser session cookies under AX's state directory (mode 0600).
func LoadOrCreateSessionKey() ([]byte, error) {
	_, raw, err := loadOrCreateHexSecret("serve-session-key", "serve session key", 32, true)
	return raw, err
}

// DefaultRevokedFile returns the state file used to persist revoked cookie
// nonces across server restarts.
func DefaultRevokedFile() string {
	return filepath.Join(axdir.State(""), "serve-revoked.json")
}

// SessionCookies issues, verifies, and revokes signed HttpOnly session cookies
// shared across token, password, and OIDC authenticators. Revoked nonces are
// persisted atomically to disk when revokedPath is configured, and active
// SSE/WebSocket streams registered for a session nonce are cancelled immediately
// on logout.
type SessionCookies struct {
	key         []byte
	proxy       *ProxyPolicy
	ttl         time.Duration
	now         func() time.Time
	revokedPath string

	mu      sync.RWMutex
	revoked map[string]int64 // nonce -> expiry unix seconds

	nextSID uint64
	streams map[string]map[uint64]context.CancelFunc // nonce -> streamID -> cancel
}

type sessionCookiePayload struct {
	Nonce       string   `json:"n"`
	Subject     string   `json:"s"`
	Provider    string   `json:"p"`
	ReadOnly    bool     `json:"r,omitempty"`
	Scopes      []string `json:"sc,omitempty"`
	Fingerprint string   `json:"f,omitempty"`
	Exp         int64    `json:"e"`
}

// NewSessionCookies constructs a cookie signer using key (or a fresh random key
// when empty) and proxy policy for Secure flag detection.
func NewSessionCookies(key []byte, proxy *ProxyPolicy, ttl time.Duration) *SessionCookies {
	k := append([]byte(nil), key...)
	if len(k) < 16 {
		k = make([]byte, 32)
		_, _ = rand.Read(k)
	}
	if proxy == nil {
		proxy = DefaultProxyPolicy()
	}
	if ttl <= 0 {
		ttl = defaultSessionTTL
	}
	return &SessionCookies{
		key:     k,
		proxy:   proxy,
		ttl:     ttl,
		now:     time.Now,
		revoked: map[string]int64{},
		streams: map[string]map[uint64]context.CancelFunc{},
	}
}

// SetRevokedFile enables durable persistence of revoked session cookie nonces
// across server restarts and loads any unexpired revocations from path.
func (sc *SessionCookies) SetRevokedFile(path string) error {
	if sc == nil {
		return errors.New("cookie manager unavailable")
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if path != "" {
		disk, err := readRevocations(path)
		if err != nil {
			return err
		}
		now := sc.now().Unix()
		for nonce, exp := range disk {
			if exp > now {
				sc.revoked[nonce] = exp
			}
		}
	}
	sc.revokedPath = path
	return nil
}

func readRevocations(path string) (map[string]int64, error) {
	disk := map[string]int64{}
	if err := axdir.ReadJSON(path, &disk); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read cookie revocations: %w", err)
	}
	if disk == nil {
		return nil, errors.New("invalid cookie revocation file")
	}
	return disk, nil
}

func pruneRevokedMap(m map[string]int64, now int64) {
	for k, exp := range m {
		if exp <= now {
			delete(m, k)
		}
	}
}

func (sc *SessionCookies) persistRevokedLocked() error {
	path := sc.revokedPath
	if path == "" {
		return nil
	}
	return axdir.WithLock(path+".lock", func() error {
		merged, err := readRevocations(path)
		if err != nil {
			return err
		}
		now := sc.now().Unix()
		pruneRevokedMap(merged, now)
		for k, exp := range sc.revoked {
			if exp > now {
				merged[k] = exp
			}
		}
		return axdir.WriteJSON(path, merged)
	})
}

// RegisterStream binds a long-lived SSE or WebSocket context cancel function to
// the authenticated session nonce so logout tears down active streams immediately.
func (sc *SessionCookies) RegisterStream(nonce string, cancel context.CancelFunc) func() {
	if sc == nil || nonce == "" || cancel == nil {
		return func() {}
	}
	sc.mu.Lock()
	if _, revoked := sc.revoked[nonce]; revoked {
		sc.mu.Unlock()
		cancel()
		return func() {}
	}
	sc.nextSID++
	sid := sc.nextSID
	if sc.streams[nonce] == nil {
		sc.streams[nonce] = map[uint64]context.CancelFunc{}
	}
	sc.streams[nonce][sid] = cancel
	sc.mu.Unlock()

	return func() {
		sc.mu.Lock()
		if m := sc.streams[nonce]; m != nil {
			delete(m, sid)
			if len(m) == 0 {
				delete(sc.streams, nonce)
			}
		}
		sc.mu.Unlock()
	}
}

func (sc *SessionCookies) sign(purpose, b64 string) string {
	mac := hmac.New(sha256.New, sc.key)
	mac.Write([]byte(purpose))
	mac.Write([]byte(":"))
	mac.Write([]byte(b64))
	return hex.EncodeToString(mac.Sum(nil))
}

// SignBlob produces an HMAC-authenticated base64url token for purpose.
func (sc *SessionCookies) SignBlob(purpose string, payload []byte) string {
	b64 := base64.RawURLEncoding.EncodeToString(payload)
	return b64 + "." + sc.sign(purpose, b64)
}

// VerifyBlob verifies a token produced by SignBlob and returns its raw payload.
func (sc *SessionCookies) VerifyBlob(purpose, token string) ([]byte, bool) {
	b64, sigHex, ok := strings.Cut(token, ".")
	if !ok || b64 == "" || len(sigHex) != 64 {
		return nil, false
	}
	expected := sc.sign(purpose, b64)
	if subtle.ConstantTimeCompare([]byte(sigHex), []byte(expected)) != 1 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(b64)
	if err != nil {
		return nil, false
	}
	return raw, true
}

func (sc *SessionCookies) encodeSession(id Identity, fingerprint string) string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	payload := sessionCookiePayload{
		Nonce:       hex.EncodeToString(raw[:]),
		Subject:     id.Subject,
		Provider:    id.Provider,
		ReadOnly:    id.ReadOnly,
		Scopes:      slices.Clone(id.Scopes),
		Fingerprint: fingerprint,
		Exp:         sc.now().Add(sc.ttl).Unix(),
	}
	b, _ := json.Marshal(payload)
	return "v2." + sc.SignBlob("ax-session-v2", b)
}

func (sc *SessionCookies) decodeSession(val string) (sessionCookiePayload, bool) {
	rest, ok := strings.CutPrefix(val, "v2.")
	if !ok {
		return sessionCookiePayload{}, false
	}
	raw, ok := sc.VerifyBlob("ax-session-v2", rest)
	if !ok {
		return sessionCookiePayload{}, false
	}
	var payload sessionCookiePayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return sessionCookiePayload{}, false
	}
	if len(payload.Nonce) < 16 || payload.Subject == "" || payload.Provider == "" {
		return sessionCookiePayload{}, false
	}
	if payload.Exp <= sc.now().Unix() {
		return sessionCookiePayload{}, false
	}
	sc.mu.RLock()
	_, isRevoked := sc.revoked[payload.Nonce]
	sc.mu.RUnlock()
	if isRevoked {
		return sessionCookiePayload{}, false
	}
	return payload, true
}

// Issue sets an HttpOnly, SameSite=Strict signed session cookie on w.
func (sc *SessionCookies) Issue(w http.ResponseWriter, r *http.Request, id Identity) {
	sc.IssueWithFingerprint(w, r, id, "")
}

// IssueWithFingerprint sets a signed session cookie bound to a credential
// fingerprint so rotating tokens or passwords immediately invalidates older cookies.
func (sc *SessionCookies) IssueWithFingerprint(w http.ResponseWriter, r *http.Request, id Identity, fingerprint string) {
	setAuthCookie(w, r, sc.proxy, authCookieName, sc.encodeSession(id, fingerprint), "/", int(sc.ttl.Seconds()), http.SameSiteStrictMode)
}

// Authenticate validates the ax_session cookie on r and returns its Identity.
func (sc *SessionCookies) Authenticate(r *http.Request) (Identity, bool) {
	id, _, ok := sc.AuthenticateWithMeta(r)
	return id, ok
}

// AuthenticateWithMeta validates the ax_session cookie on r and returns its
// Identity along with the credential fingerprint bound at login.
func (sc *SessionCookies) AuthenticateWithMeta(r *http.Request) (Identity, string, bool) {
	if sc == nil || r == nil {
		return Identity{}, "", false
	}
	c, err := r.Cookie(authCookieName)
	if err != nil {
		return Identity{}, "", false
	}
	p, ok := sc.decodeSession(c.Value)
	if !ok {
		return Identity{}, "", false
	}
	return Identity{
		Subject:      p.Subject,
		Provider:     p.Provider,
		ReadOnly:     p.ReadOnly,
		Scopes:       slices.Clone(p.Scopes),
		SessionNonce: p.Nonce,
	}, p.Fingerprint, true
}

// Clear revokes any valid ax_session cookie on r (persisting to disk if
// configured), cancels any active SSE/WebSocket streams bound to that cookie,
// and instructs the browser to delete it.
func (sc *SessionCookies) Clear(w http.ResponseWriter, r *http.Request) error {
	var persistErr error
	if r != nil {
		if c, err := r.Cookie(authCookieName); err == nil {
			if p, ok := sc.decodeSession(c.Value); ok {
				now := sc.now().Unix()
				sc.mu.Lock()
				pruneRevokedMap(sc.revoked, now)
				sc.revoked[p.Nonce] = p.Exp
				streams := sc.streams[p.Nonce]
				delete(sc.streams, p.Nonce)
				sc.mu.Unlock()
				for _, cancel := range streams {
					cancel()
				}
				sc.mu.Lock()
				persistErr = sc.persistRevokedLocked()
				sc.mu.Unlock()
			}
		}
	}
	setAuthCookie(w, r, sc.proxy, authCookieName, "", "/", -1, http.SameSiteStrictMode)
	return persistErr
}

// HashPassword generates a salted PBKDF2-HMAC-SHA256 hash formatted for
// `[[server.user]].password_hash`.
func HashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	salt := make([]byte, pbkdf2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, pbkdf2DefaultIter, pbkdf2KeyLen)
	if err != nil {
		return "", fmt.Errorf("derive password key: %w", err)
	}
	return formatPBKDF2Hash(pbkdf2DefaultIter, salt, dk), nil
}

// ValidatePasswordHash parses and validates a PBKDF2-SHA256 hash string at
// startup so malformed config entries fail fast instead of degrading verification.
func ValidatePasswordHash(encoded string) (iter int, salt, expected []byte, err error) {
	parts := strings.Split(strings.TrimSpace(encoded), "$")
	if len(parts) != 4 || parts[0] != pbkdf2Algorithm {
		return 0, nil, nil, errors.New("invalid password_hash algorithm (generate with `ax serve hash-password`)")
	}
	iter, err = strconv.Atoi(parts[1])
	if err != nil || iter < pbkdf2MinIter || iter > pbkdf2MaxIter {
		return 0, nil, nil, fmt.Errorf("invalid password_hash iteration count %q", parts[1])
	}
	salt, err = base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(salt) < 8 {
		return 0, nil, nil, errors.New("invalid password_hash salt")
	}
	expected, err = base64.RawStdEncoding.DecodeString(parts[3])
	if err != nil || len(expected) < 16 {
		return 0, nil, nil, errors.New("invalid password_hash digest")
	}
	return iter, salt, expected, nil
}

// VerifyPassword verifies a plaintext password against a pbkdf2-sha256 hash in
// constant time.
func VerifyPassword(password, encoded string) bool {
	iter, salt, expected, err := ValidatePasswordHash(encoded)
	if err != nil {
		return false
	}
	derived, err := pbkdf2.Key(sha256.New, password, salt, iter, len(expected))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

// PasswordUser configures one local account for PasswordAuthenticator.
type PasswordUser struct {
	Username     string
	PasswordHash string
	ReadOnly     bool
	Scopes       []string
}

// PasswordAuthenticator authenticates local users via PBKDF2-SHA256 password
// hashes and issues revocable signed session cookies bound to the user's
// current password hash fingerprint.
type PasswordAuthenticator struct {
	users   map[string]PasswordUser // lower(username) -> user
	cookies *SessionCookies
}

// NewPasswordAuthenticator validates users and returns a PasswordAuthenticator.
func NewPasswordAuthenticator(users []PasswordUser, cookies *SessionCookies) (*PasswordAuthenticator, error) {
	if len(users) == 0 {
		return nil, errors.New("serve: at least one user is required for password auth")
	}
	if cookies == nil {
		cookies = NewSessionCookies(nil, nil, 0)
	}
	index := make(map[string]PasswordUser, len(users))
	for _, u := range users {
		name := strings.TrimSpace(u.Username)
		hash := strings.TrimSpace(u.PasswordHash)
		if name == "" || hash == "" {
			return nil, errors.New("serve: password user requires username and password_hash")
		}
		if _, _, _, err := ValidatePasswordHash(hash); err != nil {
			return nil, fmt.Errorf("serve: user %q: %w", name, err)
		}
		parsedScopes, err := policy.ParseScopes(u.Scopes)
		if err != nil {
			return nil, fmt.Errorf("serve: user %q scopes: %w", name, err)
		}
		key := strings.ToLower(name)
		if _, dup := index[key]; dup {
			return nil, fmt.Errorf("serve: duplicate password user %q", name)
		}
		index[key] = PasswordUser{
			Username:     name,
			PasswordHash: hash,
			ReadOnly:     u.ReadOnly,
			Scopes:       parsedScopes,
		}
	}
	return &PasswordAuthenticator{users: index, cookies: cookies}, nil
}

func (a *PasswordAuthenticator) Methods() []AuthMethod {
	return []AuthMethod{{Type: "password", Label: "Username & password"}}
}

func (a *PasswordAuthenticator) Authenticate(r *http.Request) (Identity, bool) {
	id, fp, ok := a.cookies.AuthenticateWithMeta(r)
	if !ok || id.Provider != "password" {
		return Identity{}, false
	}
	u, exists := a.users[strings.ToLower(id.Subject)]
	if !exists {
		return Identity{}, false
	}
	if subtle.ConstantTimeCompare([]byte(fp), []byte(credentialFingerprint("pw", u.PasswordHash))) != 1 {
		return Identity{}, false
	}
	return Identity{
		Subject:      u.Username,
		Provider:     "password",
		ReadOnly:     u.ReadOnly,
		Scopes:       slices.Clone(u.Scopes),
		SessionNonce: id.SessionNonce,
	}, true
}

func (a *PasswordAuthenticator) Login(w http.ResponseWriter, r *http.Request, creds AuthCredentials) (Identity, error) {
	if creds.Method != "" && creds.Method != "password" {
		return Identity{}, ErrUnsupportedAuthMethod
	}
	if creds.Method == "" && strings.TrimSpace(creds.Username) == "" && strings.TrimSpace(creds.Token) != "" {
		return Identity{}, ErrUnsupportedAuthMethod
	}
	username := strings.TrimSpace(creds.Username)
	if username == "" || creds.Password == "" {
		return Identity{}, ErrInvalidCredentials
	}
	u, exists := a.users[strings.ToLower(username)]
	if !exists {
		_ = VerifyPassword(creds.Password, dummyPasswordHash())
		return Identity{}, ErrInvalidCredentials
	}
	if !VerifyPassword(creds.Password, u.PasswordHash) {
		return Identity{}, ErrInvalidCredentials
	}
	id := Identity{
		Subject:  u.Username,
		Provider: "password",
		ReadOnly: u.ReadOnly,
		Scopes:   slices.Clone(u.Scopes),
	}
	a.cookies.IssueWithFingerprint(w, r, id, credentialFingerprint("pw", u.PasswordHash))
	return id, nil
}

func (a *PasswordAuthenticator) Logout(w http.ResponseWriter, r *http.Request) error {
	return a.cookies.Clear(w, r)
}

func (a *PasswordAuthenticator) HandleQueryLogin(http.ResponseWriter, *http.Request) bool {
	return false
}

// TrustedHeaderConfig configures reverse-proxy header SSO (e.g. oauth2-proxy
// with Entra ID, Tailscale, Authelia, Cloudflare Access).
type TrustedHeaderConfig struct {
	Header        string
	Label         string
	LoginURL      string
	AllowedUsers  []string
	ReadOnlyUsers []string
	UserScopes    map[string][]string
	Proxy         *ProxyPolicy
}

type userACL struct {
	allowed    map[string]bool
	readOnly   map[string]bool
	userScopes map[string][]string
}

func newUserACL(allowed, readOnly []string, userScopes map[string][]string) (userACL, error) {
	acl := userACL{allowed: lowerSet(allowed), readOnly: lowerSet(readOnly)}
	if len(userScopes) > 0 {
		acl.userScopes = make(map[string][]string, len(userScopes))
		for _, rawUser := range slices.Sorted(maps.Keys(userScopes)) {
			user := strings.TrimSpace(rawUser)
			if user == "" {
				return userACL{}, errors.New("serve: sso user_scopes must not contain an empty user key")
			}
			lower := strings.ToLower(user)
			if _, dup := acl.userScopes[lower]; dup {
				return userACL{}, fmt.Errorf("serve: duplicate sso user_scopes entry for %q", user)
			}
			parsed, err := policy.ParseScopes(userScopes[rawUser])
			if err != nil {
				return userACL{}, fmt.Errorf("serve: sso user_scopes[%q]: %w", user, err)
			}
			acl.userScopes[lower] = parsed
		}
	}
	return acl, nil
}

func (a userACL) check(user string) (readOnly bool, scopes []string, ok bool) {
	lower := strings.ToLower(user)
	if len(a.allowed) > 0 && !a.allowed[lower] {
		return false, nil, false
	}
	return a.readOnly[lower], slices.Clone(a.userScopes[lower]), true
}

// TrustedHeaderAuthenticator authenticates requests carrying a reverse-proxy
// identity header exclusively when trusted_proxies were configured explicitly
// and RemoteAddr matches one of those CIDRs/IPs (or a mode-0600 Unix socket).
type TrustedHeaderAuthenticator struct {
	header   string
	label    string
	loginURL string
	acl      userACL
	proxy    *ProxyPolicy
}

// NewTrustedHeaderAuthenticator validates cfg and builds a proxy-header authenticator.
func NewTrustedHeaderAuthenticator(cfg TrustedHeaderConfig) (*TrustedHeaderAuthenticator, error) {
	hdr := strings.TrimSpace(cfg.Header)
	if hdr == "" {
		return nil, errors.New("serve: trusted header name is required")
	}
	if cfg.Proxy == nil || !cfg.Proxy.HasExplicitProxies() {
		return nil, errors.New("serve: trusted header SSO requires explicit trusted_proxies CIDRs/IPs")
	}
	label := strings.TrimSpace(cfg.Label)
	if label == "" {
		label = "SSO"
	}
	acl, err := newUserACL(cfg.AllowedUsers, cfg.ReadOnlyUsers, cfg.UserScopes)
	if err != nil {
		return nil, err
	}
	return &TrustedHeaderAuthenticator{
		header:   hdr,
		label:    label,
		loginURL: strings.TrimSpace(cfg.LoginURL),
		acl:      acl,
		proxy:    cfg.Proxy,
	}, nil
}

func (a *TrustedHeaderAuthenticator) Methods() []AuthMethod {
	if a.loginURL != "" {
		return []AuthMethod{{Type: "oauth2", Label: "Continue with " + a.label, LoginURL: a.loginURL}}
	}
	return []AuthMethod{{Type: "header", Label: a.label}}
}

func (a *TrustedHeaderAuthenticator) Authenticate(r *http.Request) (Identity, bool) {
	if !a.proxy.IsTrustedProxy(r) {
		return Identity{}, false
	}
	user := strings.TrimSpace(r.Header.Get(a.header))
	if user == "" {
		return Identity{}, false
	}
	ro, scopes, ok := a.acl.check(user)
	if !ok {
		return Identity{}, false
	}
	return Identity{Subject: user, Provider: "header", ReadOnly: ro, Scopes: scopes}, true
}

func (a *TrustedHeaderAuthenticator) Login(http.ResponseWriter, *http.Request, AuthCredentials) (Identity, error) {
	return Identity{}, ErrUnsupportedAuthMethod
}
func (a *TrustedHeaderAuthenticator) Logout(http.ResponseWriter, *http.Request) error { return nil }
func (a *TrustedHeaderAuthenticator) HandleQueryLogin(http.ResponseWriter, *http.Request) bool {
	return false
}

// OIDCConfig configures direct OAuth2 / OpenID Connect Authorization Code + PKCE
// login (for example Microsoft Entra ID, Authentik, Keycloak, Pocket ID, Okta).
type OIDCConfig struct {
	Label           string
	IssuerURL       string
	AuthorizeURL    string
	TokenURL        string
	UserInfoURL     string
	JWKSURL         string
	ClientID        string
	ClientSecret    string
	ClientSecretEnv string
	CallbackURL     string
	Scopes          []string
	AllowedUsers    []string
	ReadOnlyUsers   []string
	UserScopes      map[string][]string
	Proxy           *ProxyPolicy
	Cookies         *SessionCookies
	HTTPClient      *http.Client
}

type oidcEndpoints struct {
	Issuer       string `json:"issuer"`
	AuthorizeURL string `json:"authorization_endpoint"`
	TokenURL     string `json:"token_endpoint"`
	UserInfoURL  string `json:"userinfo_endpoint"`
	JWKSURL      string `json:"jwks_uri"`
}

type oidcStatePayload struct {
	State       string `json:"s"`
	Verifier    string `json:"v"`
	Nonce       string `json:"n"`
	RedirectURI string `json:"r"`
	Next        string `json:"x,omitempty"`
	Exp         int64  `json:"e"`
}

type jwkKey struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

// OIDCAuthenticator implements a zero-dependency Authorization Code + PKCE
// (S256) callback flow with JWS RS256/ES256 signature verification, strict
// issuer/audience/expiry/nonce checks, and revocable AX session cookies.
type OIDCAuthenticator struct {
	label        string
	issuerURL    string
	staticEP     oidcEndpoints
	clientID     string
	clientSecret string
	callbackURL  string
	scopes       []string
	acl          userACL
	proxy        *ProxyPolicy
	cookies      *SessionCookies
	httpClient   *http.Client

	mu            sync.RWMutex
	resolved      *oidcEndpoints
	jwksKeys      []jwkKey
	jwksFetchedAt time.Time
}

func isAllowedOIDCURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(h)
	return err == nil && addr.IsLoopback()
}

// NewOIDCAuthenticator validates cfg and builds an OIDC/OAuth2 PKCE authenticator.
func NewOIDCAuthenticator(cfg OIDCConfig) (*OIDCAuthenticator, error) {
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		return nil, errors.New("serve: OIDC client_id is required")
	}
	issuer := strings.TrimRight(strings.TrimSpace(cfg.IssuerURL), "/")
	authURL := strings.TrimSpace(cfg.AuthorizeURL)
	tokURL := strings.TrimSpace(cfg.TokenURL)
	uiURL := strings.TrimSpace(cfg.UserInfoURL)
	jwksURL := strings.TrimSpace(cfg.JWKSURL)
	if issuer == "" && (authURL == "" || tokURL == "") {
		return nil, errors.New("serve: OIDC requires issuer_url or both authorize_url and token_url")
	}
	for _, pair := range []struct{ name, val string }{
		{"issuer_url", issuer},
		{"authorize_url", authURL},
		{"token_url", tokURL},
		{"userinfo_url", uiURL},
		{"jwks_uri", jwksURL},
		{"callback_url", strings.TrimSpace(cfg.CallbackURL)},
	} {
		if pair.val != "" && !isAllowedOIDCURL(pair.val) {
			return nil, fmt.Errorf("serve: OIDC %s must use https:// (or loopback http://), got %q", pair.name, pair.val)
		}
	}
	secret := strings.TrimSpace(cfg.ClientSecret)
	if secret == "" && strings.TrimSpace(cfg.ClientSecretEnv) != "" {
		secret = strings.TrimSpace(os.Getenv(strings.TrimSpace(cfg.ClientSecretEnv)))
	}
	label := strings.TrimSpace(cfg.Label)
	if label == "" {
		label = "SSO"
	}
	scopes := trimNonEmpty(cfg.Scopes)
	if len(scopes) == 0 {
		scopes = []string{"openid", "profile", "email"}
	}
	proxy := cfg.Proxy
	if proxy == nil {
		proxy = DefaultProxyPolicy()
	}
	cookies := cfg.Cookies
	if cookies == nil {
		cookies = NewSessionCookies(nil, proxy, 0)
	}
	client := &http.Client{Timeout: 15 * time.Second}
	if cfg.HTTPClient != nil {
		c := *cfg.HTTPClient
		client = &c
	}
	if client.CheckRedirect == nil {
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	acl, err := newUserACL(cfg.AllowedUsers, cfg.ReadOnlyUsers, cfg.UserScopes)
	if err != nil {
		return nil, err
	}
	return &OIDCAuthenticator{
		label:     label,
		issuerURL: issuer,
		staticEP: oidcEndpoints{
			Issuer:       issuer,
			AuthorizeURL: authURL,
			TokenURL:     tokURL,
			UserInfoURL:  uiURL,
			JWKSURL:      jwksURL,
		},
		clientID:     clientID,
		clientSecret: secret,
		callbackURL:  strings.TrimSpace(cfg.CallbackURL),
		scopes:       scopes,
		acl:          acl,
		proxy:        proxy,
		cookies:      cookies,
		httpClient:   client,
	}, nil
}

func (a *OIDCAuthenticator) Methods() []AuthMethod {
	return []AuthMethod{{
		Type:     "oauth2",
		Label:    "Continue with " + a.label,
		LoginURL: "/api/v1/auth/sso/login",
	}}
}

func (a *OIDCAuthenticator) Authenticate(r *http.Request) (Identity, bool) {
	id, ok := a.cookies.Authenticate(r)
	if !ok || id.Provider != "oidc" {
		return Identity{}, false
	}
	ro, scopes, ok := a.acl.check(id.Subject)
	if !ok {
		return Identity{}, false
	}
	return Identity{Subject: id.Subject, Provider: "oidc", ReadOnly: ro, Scopes: scopes, SessionNonce: id.SessionNonce}, true
}

func (a *OIDCAuthenticator) Login(http.ResponseWriter, *http.Request, AuthCredentials) (Identity, error) {
	return Identity{}, ErrUnsupportedAuthMethod
}
func (a *OIDCAuthenticator) Logout(w http.ResponseWriter, r *http.Request) error {
	return a.cookies.Clear(w, r)
}
func (a *OIDCAuthenticator) HandleQueryLogin(http.ResponseWriter, *http.Request) bool { return false }

func (a *OIDCAuthenticator) resolveEndpoints(ctx context.Context) (oidcEndpoints, error) {
	a.mu.RLock()
	if a.resolved != nil {
		ep := *a.resolved
		a.mu.RUnlock()
		return ep, nil
	}
	a.mu.RUnlock()

	ep := a.staticEP
	if ep.AuthorizeURL == "" || ep.TokenURL == "" || (a.issuerURL != "" && ep.JWKSURL == "") {
		if a.issuerURL == "" {
			return oidcEndpoints{}, errors.New("OIDC endpoints not configured")
		}
		discURL := a.issuerURL + "/.well-known/openid-configuration"
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, discURL, nil)
		if err != nil {
			return oidcEndpoints{}, fmt.Errorf("build discovery request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := a.httpClient.Do(req)
		if err != nil {
			return oidcEndpoints{}, fmt.Errorf("OIDC discovery failed: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return oidcEndpoints{}, fmt.Errorf("OIDC discovery returned HTTP %d", resp.StatusCode)
		}
		var disc oidcEndpoints
		if err := json.NewDecoder(io.LimitReader(resp.Body, oidcMaxResponseBytes)).Decode(&disc); err != nil {
			return oidcEndpoints{}, fmt.Errorf("decode OIDC discovery: %w", err)
		}
		if discIssuer := strings.TrimRight(strings.TrimSpace(disc.Issuer), "/"); discIssuer != "" {
			if !issuerMatchesConfigured(a.issuerURL, discIssuer) {
				return oidcEndpoints{}, fmt.Errorf("OIDC discovery issuer %q does not match configured issuer %q", discIssuer, a.issuerURL)
			}
			ep.Issuer = discIssuer
		}
		for _, pair := range []struct {
			dst *string
			src string
		}{
			{&ep.AuthorizeURL, disc.AuthorizeURL},
			{&ep.TokenURL, disc.TokenURL},
			{&ep.UserInfoURL, disc.UserInfoURL},
			{&ep.JWKSURL, disc.JWKSURL},
		} {
			if *pair.dst == "" {
				*pair.dst = strings.TrimSpace(pair.src)
			}
		}
	}
	for _, pair := range []struct {
		name     string
		raw      string
		required bool
	}{
		{"authorization_endpoint", ep.AuthorizeURL, true},
		{"token_endpoint", ep.TokenURL, true},
		{"userinfo_endpoint", ep.UserInfoURL, false},
		{"jwks_uri", ep.JWKSURL, false},
	} {
		if pair.raw == "" {
			if pair.required {
				return oidcEndpoints{}, fmt.Errorf("OIDC discovery missing %s", pair.name)
			}
			continue
		}
		if !isAllowedOIDCURL(pair.raw) {
			return oidcEndpoints{}, fmt.Errorf("OIDC invalid %s %q", pair.name, pair.raw)
		}
	}
	a.mu.Lock()
	a.resolved = &ep
	a.mu.Unlock()
	return ep, nil
}

// issuerMatchesConfigured checks exact issuer equality, plus Entra ID's
// documented multi-tenant discovery template (`/{tenantid}/v2.0` when
// configured with `/common/v2.0`, `/organizations/v2.0`, or `/consumers/v2.0`).
func issuerMatchesConfigured(configured, discovered string) bool {
	c := strings.TrimRight(strings.TrimSpace(configured), "/")
	d := strings.TrimRight(strings.TrimSpace(discovered), "/")
	if c == d {
		return true
	}
	if strings.Contains(d, "{tenantid}") {
		for _, alias := range []string{"/common/", "/organizations/", "/consumers/"} {
			if strings.Contains(c, alias) {
				expected := strings.Replace(c, alias, "/{tenantid}/", 1)
				if expected == d {
					return true
				}
			}
		}
	}
	return false
}

func (a *OIDCAuthenticator) redirectURI(r *http.Request) (string, error) {
	if a.callbackURL != "" {
		return a.callbackURL, nil
	}
	if pu := a.proxy.PublicURL(); pu != "" {
		return pu + "/api/v1/auth/callback", nil
	}
	host := a.proxy.EffectiveHost(r)
	if !IsLoopbackAddr(host) {
		return "", errors.New("server.public_url or server.sso.callback_url is required for non-loopback OIDC")
	}
	return a.proxy.ExpectedScheme(r) + "://" + host + "/api/v1/auth/callback", nil
}

func randomBase64URL(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// HandleStart initiates the OAuth2/OIDC Authorization Code + PKCE flow
// (`GET /api/v1/auth/sso/login`).
func (a *OIDCAuthenticator) HandleStart(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ep, err := a.resolveEndpoints(r.Context())
	if err != nil {
		axlog.Printf("oidc start discovery: %v", err)
		writeError(w, http.StatusBadGateway, "SSO provider is unavailable")
		return
	}
	redir, err := a.redirectURI(r)
	if err != nil {
		axlog.Printf("oidc start redirect_uri: %v", err)
		writeError(w, http.StatusInternalServerError, "SSO callback URL is not configured")
		return
	}
	state := randomBase64URL(24)
	verifier := randomBase64URL(32)
	nonce := randomBase64URL(24)
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	stPayload, _ := json.Marshal(oidcStatePayload{
		State:       state,
		Verifier:    verifier,
		Nonce:       nonce,
		RedirectURI: redir,
		Next:        safeRelativeReturnPath(r.URL.Query().Get("next")),
		Exp:         time.Now().Add(oauthStateTTL).Unix(),
	})
	setAuthCookie(w, r, a.proxy, oauthStateCookieName, a.cookies.SignBlob("ax-oauth-state-v1", stPayload),
		"/api/v1/auth/callback", int(oauthStateTTL.Seconds()), http.SameSiteLaxMode)

	u, err := url.Parse(ep.AuthorizeURL)
	if err != nil {
		writeError(w, http.StatusBadGateway, "SSO provider is misconfigured")
		return
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", a.clientID)
	q.Set("redirect_uri", redir)
	q.Set("scope", strings.Join(a.scopes, " "))
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()

	http.Redirect(w, r, u.String(), http.StatusFound)
}

// HandleCallback completes the OAuth2/OIDC Authorization Code + PKCE callback
// (`GET /api/v1/auth/callback`), verifies state, JWS signature, claims, and
// user authorization, and issues a revocable SameSite=Strict ax_session cookie.
func (a *OIDCAuthenticator) HandleCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	setAuthCookie(w, r, a.proxy, oauthStateCookieName, "", "/api/v1/auth/callback", -1, http.SameSiteLaxMode)

	q := r.URL.Query()
	if idpErr := strings.TrimSpace(q.Get("error")); idpErr != "" {
		axlog.Printf("oidc callback rejected by idp: error=%q desc=%q", idpErr, q.Get("error_description"))
		writeError(w, http.StatusUnauthorized, "SSO authentication was denied by identity provider")
		return
	}
	code, state := strings.TrimSpace(q.Get("code")), strings.TrimSpace(q.Get("state"))
	if code == "" || state == "" {
		writeError(w, http.StatusBadRequest, "missing OAuth code or state")
		return
	}
	sc, err := r.Cookie(oauthStateCookieName)
	if err != nil {
		writeError(w, http.StatusBadRequest, "missing OAuth state cookie")
		return
	}
	rawState, ok := a.cookies.VerifyBlob("ax-oauth-state-v1", sc.Value)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid OAuth state cookie")
		return
	}
	var st oidcStatePayload
	if err := json.Unmarshal(rawState, &st); err != nil || st.Exp <= time.Now().Unix() {
		writeError(w, http.StatusBadRequest, "expired OAuth state")
		return
	}
	if subtle.ConstantTimeCompare([]byte(state), []byte(st.State)) != 1 {
		writeError(w, http.StatusBadRequest, "OAuth state mismatch")
		return
	}

	ep, err := a.resolveEndpoints(r.Context())
	if err != nil {
		axlog.Printf("oidc callback discovery: %v", err)
		writeError(w, http.StatusBadGateway, "SSO provider is unavailable")
		return
	}
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {st.RedirectURI},
		"client_id":     {a.clientID},
		"code_verifier": {st.Verifier},
	}
	if a.clientSecret != "" {
		form.Set("client_secret", a.clientSecret)
	}
	tokReq, err := http.NewRequestWithContext(r.Context(), http.MethodPost, ep.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		writeError(w, http.StatusBadGateway, "SSO token exchange failed")
		return
	}
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokReq.Header.Set("Accept", "application/json")
	tokResp, err := a.httpClient.Do(tokReq)
	if err != nil {
		axlog.Printf("oidc token exchange: %v", err)
		writeError(w, http.StatusBadGateway, "SSO token exchange failed")
		return
	}
	defer tokResp.Body.Close()
	if tokResp.StatusCode < 200 || tokResp.StatusCode >= 300 {
		axlog.Printf("oidc token endpoint status %d", tokResp.StatusCode)
		writeError(w, http.StatusUnauthorized, "SSO token exchange was rejected")
		return
	}
	var tokData struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	if err := json.NewDecoder(io.LimitReader(tokResp.Body, oidcMaxResponseBytes)).Decode(&tokData); err != nil {
		writeError(w, http.StatusBadGateway, "invalid SSO token response")
		return
	}

	subject, err := a.resolveSubject(r.Context(), ep, tokData.IDToken, tokData.AccessToken, st.Nonce)
	if err != nil {
		axlog.Printf("oidc verify subject: %v", err)
		writeError(w, http.StatusUnauthorized, "SSO identity verification failed")
		return
	}
	ro, scopes, ok := a.acl.check(subject)
	if !ok {
		writeError(w, http.StatusForbidden, "authenticated SSO user is not authorized")
		return
	}
	a.cookies.Issue(w, r, Identity{Subject: subject, Provider: "oidc", ReadOnly: ro, Scopes: scopes})
	http.Redirect(w, r, safeRelativeReturnPath(st.Next), http.StatusSeeOther)
}

func (a *OIDCAuthenticator) resolveSubject(ctx context.Context, ep oidcEndpoints, idToken, accessToken, expectedNonce string) (string, error) {
	var idTokenSub string
	if idToken != "" {
		claims, err := a.verifyIDToken(ctx, ep, idToken, expectedNonce)
		if err != nil {
			return "", err
		}
		idTokenSub = firstNonEmptyClaim(claims, "sub")
		if email := firstNonEmptyClaim(claims, "email", "preferred_username", "upn"); email != "" {
			return email, nil
		}
	}
	if ep.UserInfoURL != "" && accessToken != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, ep.UserInfoURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("Authorization", "Bearer "+accessToken)
		req.Header.Set("Accept", "application/json")
		resp, err := a.httpClient.Do(req)
		if err != nil {
			return "", fmt.Errorf("userinfo request failed: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("userinfo endpoint returned HTTP %d", resp.StatusCode)
		}
		var ui map[string]any
		if err := json.NewDecoder(io.LimitReader(resp.Body, oidcMaxResponseBytes)).Decode(&ui); err != nil {
			return "", fmt.Errorf("decode userinfo response: %w", err)
		}
		// OIDC Core §5.3.4: when an ID Token was issued, UserInfo sub MUST
		// match the ID Token sub to prevent token substitution.
		if idTokenSub != "" {
			uiSub := firstNonEmptyClaim(ui, "sub")
			if uiSub == "" || subtle.ConstantTimeCompare([]byte(uiSub), []byte(idTokenSub)) != 1 {
				return "", errors.New("OIDC userinfo sub does not match id_token sub")
			}
		}
		if subj := firstNonEmptyClaim(ui, "email", "preferred_username", "upn", "login", "sub"); subj != "" {
			return subj, nil
		}
	}
	if idTokenSub != "" {
		return idTokenSub, nil
	}
	return "", errors.New("OIDC provider returned no user identity claim")
}

func (a *OIDCAuthenticator) verifyIDToken(ctx context.Context, ep oidcEndpoints, jwt, expectedNonce string) (map[string]any, error) {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return nil, errors.New("malformed OIDC id_token")
	}
	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid OIDC id_token header encoding")
	}
	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return nil, errors.New("invalid OIDC id_token header JSON")
	}
	if ep.JWKSURL != "" {
		sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
		if err != nil {
			return nil, errors.New("invalid OIDC id_token signature encoding")
		}
		signingInput := []byte(parts[0] + "." + parts[1])
		if err := a.verifyJWSSignature(ctx, ep.JWKSURL, hdr.Alg, hdr.Kid, signingInput, sigBytes); err != nil {
			return nil, err
		}
	} else if a.issuerURL != "" {
		return nil, errors.New("OIDC discovery missing jwks_uri to verify id_token signature")
	}

	payBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid OIDC id_token payload encoding")
	}
	var claims map[string]any
	if err := json.Unmarshal(payBytes, &claims); err != nil {
		return nil, errors.New("invalid OIDC id_token JSON")
	}

	// Required OIDC Core §3.1.3.7 claims: iss, aud, exp, nonce.
	now := time.Now().Unix()
	exp, ok := claims["exp"].(float64)
	if !ok || int64(exp) < now-60 {
		return nil, errors.New("OIDC id_token missing or expired exp claim")
	}
	if nbf, ok := claims["nbf"].(float64); ok && int64(nbf) > now+60 {
		return nil, errors.New("OIDC id_token not yet valid")
	}
	if !claimMatchesAudience(claims["aud"], a.clientID) {
		return nil, errors.New("OIDC id_token missing or mismatched aud claim")
	}
	nonce, _ := claims["nonce"].(string)
	if nonce == "" || subtle.ConstantTimeCompare([]byte(nonce), []byte(expectedNonce)) != 1 {
		return nil, errors.New("OIDC id_token missing or mismatched nonce claim")
	}
	expectedIssuer := cmp.Or(ep.Issuer, a.issuerURL)
	if expectedIssuer != "" {
		iss := strings.TrimRight(strings.TrimSpace(firstNonEmptyClaim(claims, "iss")), "/")
		if iss == "" || !tokenIssuerMatches(expectedIssuer, iss, firstNonEmptyClaim(claims, "tid")) {
			return nil, fmt.Errorf("OIDC id_token issuer %q does not match expected %q", iss, expectedIssuer)
		}
	}
	return claims, nil
}

func tokenIssuerMatches(expected, actual, tid string) bool {
	if expected == actual {
		return true
	}
	if strings.Contains(expected, "{tenantid}") && isSafeTenantID(tid) {
		return strings.ReplaceAll(expected, "{tenantid}", tid) == actual
	}
	return false
}

func isSafeTenantID(tid string) bool {
	if tid == "" || len(tid) > 128 {
		return false
	}
	for _, r := range tid {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

func (a *OIDCAuthenticator) fetchJWKS(ctx context.Context, jwksURL string, force bool) ([]jwkKey, error) {
	a.mu.RLock()
	if !force && len(a.jwksKeys) > 0 {
		keys := a.jwksKeys
		a.mu.RUnlock()
		return keys, nil
	}
	if force && !a.jwksFetchedAt.IsZero() && time.Since(a.jwksFetchedAt) < jwksMinRefreshGap {
		keys := a.jwksKeys
		a.mu.RUnlock()
		return keys, nil
	}
	a.mu.RUnlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := a.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch JWKS failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("JWKS endpoint returned HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Keys []jwkKey `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, oidcMaxResponseBytes)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode JWKS: %w", err)
	}
	a.mu.Lock()
	a.jwksKeys = doc.Keys
	a.jwksFetchedAt = time.Now()
	a.mu.Unlock()
	return doc.Keys, nil
}

func (a *OIDCAuthenticator) verifyJWSSignature(ctx context.Context, jwksURL, alg, kid string, signingInput, sig []byte) error {
	keys, err := a.fetchJWKS(ctx, jwksURL, false)
	if err != nil {
		return err
	}
	if verifyWithJWKs(keys, alg, kid, signingInput, sig) {
		return nil
	}
	// Key rotation fallback: force refresh JWKS once and retry.
	keys, err = a.fetchJWKS(ctx, jwksURL, true)
	if err != nil {
		return err
	}
	if verifyWithJWKs(keys, alg, kid, signingInput, sig) {
		return nil
	}
	return errors.New("OIDC id_token signature verification failed")
}

func verifyWithJWKs(keys []jwkKey, alg, kid string, signingInput, sig []byte) bool {
	for _, k := range keys {
		if k.Use != "" && k.Use != "sig" {
			continue
		}
		if kid != "" && k.Kid != "" && k.Kid != kid {
			continue
		}
		if k.Alg != "" && k.Alg != alg {
			continue
		}
		if verifySingleJWK(k, alg, signingInput, sig) {
			return true
		}
	}
	return false
}

func verifySingleJWK(k jwkKey, alg string, signingInput, sig []byte) bool {
	switch alg {
	case "RS256", "RS384", "RS512":
		if k.Kty != "RSA" {
			return false
		}
		nb, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil || len(nb) == 0 {
			return false
		}
		eb, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil || len(eb) == 0 || len(eb) > 8 {
			return false
		}
		var e int
		for _, b := range eb {
			e = (e << 8) | int(b)
		}
		if e < 3 {
			return false
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: e}
		hAlg, hFn := jwsHash(alg)
		h := hFn()
		h.Write(signingInput)
		return rsa.VerifyPKCS1v15(pub, hAlg, h.Sum(nil), sig) == nil

	case "ES256", "ES384", "ES512":
		if k.Kty != "EC" {
			return false
		}
		curve, keyBytes := jwsECCurve(alg, k.Crv)
		if curve == nil || len(sig) != 2*keyBytes {
			return false
		}
		xb, err1 := base64.RawURLEncoding.DecodeString(k.X)
		yb, err2 := base64.RawURLEncoding.DecodeString(k.Y)
		if err1 != nil || err2 != nil || len(xb) == 0 || len(yb) == 0 {
			return false
		}
		pub := &ecdsa.PublicKey{Curve: curve, X: new(big.Int).SetBytes(xb), Y: new(big.Int).SetBytes(yb)}
		_, hFn := jwsHash(alg)
		h := hFn()
		h.Write(signingInput)
		return ecdsa.Verify(pub, h.Sum(nil), new(big.Int).SetBytes(sig[:keyBytes]), new(big.Int).SetBytes(sig[keyBytes:]))
	default:
		return false
	}
}

func jwsHash(alg string) (crypto.Hash, func() hash.Hash) {
	switch alg {
	case "RS256", "ES256":
		return crypto.SHA256, sha256.New
	case "RS384", "ES384":
		return crypto.SHA384, sha512.New384
	case "RS512", "ES512":
		return crypto.SHA512, sha512.New
	default:
		return 0, nil
	}
}

func jwsECCurve(alg, crv string) (elliptic.Curve, int) {
	switch {
	case alg == "ES256" && crv == "P-256":
		return elliptic.P256(), 32
	case alg == "ES384" && crv == "P-384":
		return elliptic.P384(), 48
	case alg == "ES512" && crv == "P-521":
		return elliptic.P521(), 66
	default:
		return nil, 0
	}
}

func claimMatchesAudience(aud any, clientID string) bool {
	if aud == nil || clientID == "" {
		return false
	}
	switch v := aud.(type) {
	case string:
		return v == clientID
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == clientID {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func firstNonEmptyClaim(claims map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := claims[k].(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

func lowerSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		if s := strings.ToLower(strings.TrimSpace(item)); s != "" {
			out[s] = true
		}
	}
	return out
}

type loginAttemptBucket struct {
	failures []time.Time
	inFlight int
	lastSeen time.Time
}

type loginRateLimiter struct {
	mu      sync.Mutex
	limit   int
	window  time.Duration
	now     func() time.Time
	buckets map[string]*loginAttemptBucket
}

func newLoginRateLimiter(limit int, window time.Duration) *loginRateLimiter {
	return &loginRateLimiter{
		limit:   limit,
		window:  window,
		now:     time.Now,
		buckets: map[string]*loginAttemptBucket{},
	}
}

func (b *loginAttemptBucket) prune(cutoff time.Time) {
	kept := b.failures[:0]
	for _, ts := range b.failures {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.failures = kept
}

// Acquire atomically checks the per-IP failure rate limit and in-flight
// concurrency cap, returning a release function that records whether the
// attempt succeeded or failed.
func (l *loginRateLimiter) Acquire(key string) (done func(failed bool), allowed bool) {
	if l == nil || key == "" {
		return func(bool) {}, true
	}
	now := l.now()
	cutoff := now.Add(-l.window)
	l.mu.Lock()
	defer l.mu.Unlock()

	b, ok := l.buckets[key]
	if ok {
		b.prune(cutoff)
		if len(b.failures) >= l.limit || b.inFlight >= loginMaxInFlightPerIP {
			return nil, false
		}
		b.inFlight++
		b.lastSeen = now
	} else {
		if len(l.buckets) >= loginLimiterMaxOwners {
			l.evictLocked(cutoff)
		}
		b = &loginAttemptBucket{inFlight: 1, lastSeen: now}
		l.buckets[key] = b
	}

	var once sync.Once
	return func(failed bool) {
		once.Do(func() {
			ts := l.now()
			l.mu.Lock()
			defer l.mu.Unlock()
			b.inFlight = max(0, b.inFlight-1)
			b.lastSeen = ts
			if failed {
				b.failures = append(b.failures, ts)
			} else {
				b.failures = nil
				if b.inFlight == 0 {
					delete(l.buckets, key)
				}
			}
		})
	}, true
}

func (l *loginRateLimiter) evictLocked(cutoff time.Time) {
	for k, b := range l.buckets {
		b.prune(cutoff)
		if len(b.failures) == 0 && b.inFlight == 0 {
			delete(l.buckets, k)
		}
	}
	// If still at capacity, evict the single oldest idle bucket (never wipe
	// active lockouts across all IPs).
	if len(l.buckets) >= loginLimiterMaxOwners {
		var (
			oldestKey string
			oldestAt  time.Time
		)
		for k, b := range l.buckets {
			if b.inFlight > 0 {
				continue
			}
			if oldestKey == "" || b.lastSeen.Before(oldestAt) {
				oldestKey = k
				oldestAt = b.lastSeen
			}
		}
		if oldestKey != "" {
			delete(l.buckets, oldestKey)
		}
	}
}
