package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/agentswitch-org/ax/internal/app"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/policy"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/update"
	"golang.org/x/term"
)

func newServeHTTPServer(ctx context.Context, h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
}

func runServeCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			serveUsage(stdout)
			return 0
		case "hash-password":
			return runServeHashPassword(args[1:], os.Stdin, stdout, stderr)
		}
	}
	fail := func(code int, format string, a ...any) int {
		fmt.Fprintf(stderr, "ax serve: "+format+"\n", a...)
		return code
	}

	cfg, err := config.Load()
	if err != nil {
		return fail(1, "load config: %v", err)
	}
	if err := cfg.Server.Validate(); err != nil {
		return fail(2, "invalid [server] config: %v", err)
	}
	sc := cfg.Server

	listenAddr := cmp.Or(sc.Listen, "127.0.0.1:7742")
	metricsListenAddr := sc.MetricsListen
	unixPath := ""
	if sc.Unix != "" {
		unixPath = config.ExpandHome(sc.Unix)
	}
	logLevelRaw := cmp.Or(sc.LogLevel, os.Getenv("AX_LOG_LEVEL"))
	token, tokenFromEnv := "", false
	if sc.TokenAuthOn() {
		token = os.Getenv("AX_SERVE_TOKEN")
		tokenFromEnv = strings.TrimSpace(token) != ""
	}
	peerSharedToken := strings.TrimSpace(sc.PeerToken)
	if peerSharedToken == "" && sc.PeerTokenEnv != "" {
		peerSharedToken = strings.TrimSpace(os.Getenv(sc.PeerTokenEnv))
	}
	if peerSharedToken == "" && len(sc.Peers) == 0 {
		peerSharedToken = strings.TrimSpace(os.Getenv("AX_PEER_TOKEN"))
	}
	readOnly, noTerminal, allowRemote, enableUI := sc.ReadOnly, sc.NoTerminal, sc.AllowRemote, !sc.NoUI
	pollEvery := 1500 * time.Millisecond
	if d, ok := parsePositiveDuration(sc.Poll); ok {
		pollEvery = d
	}
	publicURL := sc.PublicURL
	trustedProxies := append([]string(nil), sc.TrustedProxies...)
	trustedOrigins := append([]string(nil), sc.TrustedOrigins...)
	var cliScopes []string
	cliTokenSet, cliListenSet, cliUnixSet, cliScopesSet := false, false, false, false

	if code, done := parseCLI(cliSpec{
		name: "ax serve",
		values: []valueFlag{
			fnFlag("--listen", func(v string) { listenAddr, cliListenSet = v, true }),
			fnFlag("--metrics-listen", func(v string) { metricsListenAddr = strings.TrimSpace(v) }),
			strFlag("--log-level", &logLevelRaw),
			fnFlag("--unix", func(v string) { unixPath, cliUnixSet = config.ExpandHome(v), true }),
			fnFlag("--token", func(v string) { token, cliTokenSet, tokenFromEnv = v, strings.TrimSpace(v) != "", false }),
			fnFlag("--peer-token", func(v string) { peerSharedToken = strings.TrimSpace(v) }),
			fnFlag("--public-url", func(v string) { publicURL = strings.TrimRight(strings.TrimSpace(v), "/") }),
			fnFlag("--scopes", func(v string) {
				cliScopesSet = true
				for part := range strings.SplitSeq(v, ",") {
					cliScopes = append(cliScopes, part)
				}
			}),
			appendFlag("--trusted-proxy", &trustedProxies),
			appendFlag("--trusted-origin", &trustedOrigins),
			durationFlag("--poll", "--poll duration", &pollEvery),
		},
		bools: map[string]func(){
			"--read-only":    setBool(&readOnly),
			"--no-terminal":  setBool(&noTerminal),
			"--allow-remote": setBool(&allowRemote),
			"--no-ui":        func() { enableUI = false },
		},
		help:        serveUsage,
		helpWord:    true,
		usageOnErr:  true,
		unknownWord: "argument",
	}, args, stdout, stderr); done {
		return code
	}
	if cliListenSet && !cliUnixSet {
		unixPath = ""
	}

	scopes := append([]string(nil), sc.Scopes...)
	if cliScopesSet {
		scopes = cliScopes
	}
	parsedScopes, err := policy.ParseScopes(scopes)
	if err != nil {
		return fail(2, "invalid --scopes: %v", err)
	}
	serverCaps, err := policy.FromScopes(parsedScopes, readOnly)
	if err != nil {
		return fail(2, "invalid --scopes: %v", err)
	}

	logLevel, err := serve.ParseLogLevel(logLevelRaw)
	if err != nil {
		return fail(2, "%v", err)
	}
	if unixPath == "" && !serve.IsLoopbackAddr(listenAddr) && !allowRemote {
		return fail(2, "refusing to bind non-loopback address %q without --allow-remote (or server.allow_remote = true)", listenAddr)
	}
	if metricsListenAddr != "" {
		if unixPath == "" && metricsListenAddr == listenAddr {
			return fail(2, "--metrics-listen %q must differ from --listen", metricsListenAddr)
		}
		if !serve.IsLoopbackAddr(metricsListenAddr) && !allowRemote {
			return fail(2, "refusing to bind non-loopback metrics address %q without --allow-remote (or server.allow_remote = true)", metricsListenAddr)
		}
	}

	proxyPolicy, err := serve.NewProxyPolicy(trustedProxies, publicURL, trustedOrigins)
	if err != nil {
		return fail(2, "%v", err)
	}
	sessionKey, err := serve.LoadOrCreateSessionKey()
	if err != nil {
		return fail(1, "%v", err)
	}
	cookies := serve.NewSessionCookies(sessionKey, proxyPolicy, 0)
	if err := cookies.SetRevokedFile(serve.DefaultRevokedFile()); err != nil {
		return fail(1, "%v", err)
	}

	var (
		providers  []serve.Authenticator
		authLabels []string
		oidcAuth   *serve.OIDCAuthenticator
	)
	if sc.SSO.HasHeader() {
		hdrAuth, err := serve.NewTrustedHeaderAuthenticator(serve.TrustedHeaderConfig{
			Header: sc.SSO.Header, Label: sc.SSO.Label, LoginURL: sc.SSO.LoginURL,
			AllowedUsers: sc.SSO.AllowedUsers, ReadOnlyUsers: sc.SSO.ReadOnlyUsers,
			UserScopes: sc.SSO.UserScopes, Proxy: proxyPolicy,
		})
		if err != nil {
			return fail(2, "%v", err)
		}
		providers = append(providers, hdrAuth)
		authLabels = append(authLabels, fmt.Sprintf("header(%s)", sc.SSO.Header))
	}
	if sc.SSO.HasOIDC() {
		oidcAuth, err = serve.NewOIDCAuthenticator(serve.OIDCConfig{
			Label: sc.SSO.Label, IssuerURL: sc.SSO.IssuerURL, AuthorizeURL: sc.SSO.AuthorizeURL,
			TokenURL: sc.SSO.TokenURL, UserInfoURL: sc.SSO.UserInfoURL, ClientID: sc.SSO.ClientID,
			ClientSecret: sc.SSO.ClientSecret, ClientSecretEnv: sc.SSO.ClientSecretEnv, CallbackURL: sc.SSO.CallbackURL,
			Scopes: sc.SSO.Scopes, AllowedUsers: sc.SSO.AllowedUsers, ReadOnlyUsers: sc.SSO.ReadOnlyUsers,
			UserScopes: sc.SSO.UserScopes, Proxy: proxyPolicy, Cookies: cookies,
		})
		if err != nil {
			return fail(2, "%v", err)
		}
		providers = append(providers, oidcAuth)
		authLabels = append(authLabels, "oidc")
	}
	if len(sc.Users) > 0 {
		users := make([]serve.PasswordUser, len(sc.Users))
		for i, u := range sc.Users {
			users[i] = serve.PasswordUser{Username: u.Username, PasswordHash: u.PasswordHash, ReadOnly: u.ReadOnly, Scopes: u.Scopes}
		}
		pwAuth, err := serve.NewPasswordAuthenticator(users, cookies)
		if err != nil {
			return fail(2, "%v", err)
		}
		providers = append(providers, pwAuth)
		authLabels = append(authLabels, fmt.Sprintf("password(%d)", len(users)))
	}
	tokenEnabled := sc.TokenAuthOn() || cliTokenSet
	if tokenEnabled {
		if strings.TrimSpace(token) == "" {
			token, err = serve.LoadOrCreateToken()
			if err != nil {
				return fail(1, "%v", err)
			}
		}
		tokAuth, err := serve.NewTokenAuthenticatorWithCookies(token, cookies, proxyPolicy)
		if err != nil {
			return fail(1, "%v", err)
		}
		providers = append(providers, tokAuth)
		authLabels = append(authLabels, "token")
	}
	if len(providers) == 0 {
		return fail(2, "server.token_auth = false requires at least one [[server.user]] or [server.sso] provider")
	}

	namedPeers := map[string]string{}
	for _, p := range sc.Peers {
		tok := strings.TrimSpace(p.Token)
		if tok == "" && p.TokenEnv != "" {
			tok = strings.TrimSpace(os.Getenv(p.TokenEnv))
		}
		if tok == "" {
			return fail(2, "server.peer %q has empty token (set token or env %s)", p.Name, p.TokenEnv)
		}
		namedPeers[p.Name] = tok
	}
	var reservedPeerSecrets []string
	if tokenEnabled && strings.TrimSpace(token) != "" {
		reservedPeerSecrets = append(reservedPeerSecrets, token)
	}
	peerAuth, err := serve.NewPeerAuthenticator(peerSharedToken, namedPeers, reservedPeerSecrets...)
	if err != nil {
		return fail(2, "invalid peer relay auth: %v", err)
	}

	svc := service.New(service.Options{PollInterval: pollEvery, SetPermissions: app.SetSessionPermissions})
	handler, err := serve.New(serve.Options{
		Service: svc, Auth: serve.NewChainAuthenticator(providers...), PeerAuth: peerAuth,
		Cookies: cookies, Proxy: proxyPolicy, OIDC: oidcAuth, LogoutURL: sc.SSO.LogoutURL,
		ReadOnly: readOnly, Scopes: parsedScopes, NoTerminal: noTerminal, EnableUI: enableUI, LogLevel: logLevel, LogWriter: stderr,
	})
	if err != nil {
		return fail(1, "%v", err)
	}

	var ln net.Listener
	if unixPath != "" {
		if err := os.MkdirAll(filepath.Dir(unixPath), 0o700); err != nil {
			return fail(1, "%v", err)
		}
		if err := prepareUnixSocketPath(unixPath); err != nil {
			return fail(1, "%v", err)
		}
		ln, err = net.Listen("unix", unixPath)
		if err != nil {
			return fail(1, "listen unix %s: %v", unixPath, err)
		}
		_ = os.Chmod(unixPath, 0o600)
		defer os.Remove(unixPath)
	} else {
		ln, err = net.Listen("tcp", listenAddr)
		if err != nil {
			return fail(1, "listen %s: %v", listenAddr, err)
		}
	}
	defer ln.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	update.StartLoop(ctx, cfg)

	var (
		metricsLn  net.Listener
		metricsSrv *http.Server
	)
	if metricsListenAddr != "" {
		metricsLn, err = net.Listen("tcp", metricsListenAddr)
		if err != nil {
			return fail(1, "listen metrics %s: %v", metricsListenAddr, err)
		}
		defer metricsLn.Close()
		metricsSrv = newServeHTTPServer(ctx, handler.MetricsHandler())
	}
	httpSrv := newServeHTTPServer(ctx, handler)

	shutDone := make(chan struct{})
	go func() {
		defer close(shutDone)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		if metricsSrv != nil {
			_ = metricsSrv.Shutdown(shutCtx)
		}
	}()

	modeLabel := "read-write"
	if serverCaps.ReadOnly() {
		modeLabel = "read-only"
	} else if len(parsedScopes) > 0 {
		modeLabel = "scopes:" + strings.Join(serverCaps.Scopes(), ",")
	}
	if unixPath != "" {
		fmt.Fprintf(stdout, "ax serve listening on unix://%s (%s, auth: %s, log_level: %s)\n", unixPath, modeLabel, strings.Join(authLabels, "+"), logLevel.String())
	} else {
		fmt.Fprintf(stdout, "ax serve listening on http://%s (%s, auth: %s, log_level: %s)\n", ln.Addr().String(), modeLabel, strings.Join(authLabels, "+"), logLevel.String())
		urls := reachableServeURLs(ln.Addr().String(), publicURL)
		if enableUI {
			for _, base := range urls {
				if tokenEnabled && len(providers) == 1 && !tokenFromEnv {
					fmt.Fprintf(stdout, "Open in browser: %s/?token=%s\n", base, token)
				} else {
					fmt.Fprintf(stdout, "Open in browser: %s/\n", base)
				}
			}
		}
		if oidcAuth != nil {
			cb := sc.SSO.CallbackURL
			if cb == "" && len(urls) > 0 {
				cb = urls[0] + "/api/v1/auth/callback"
			}
			if cb != "" {
				fmt.Fprintf(stdout, "OIDC callback URL: %s\n", cb)
			}
		}
	}
	if metricsLn != nil {
		fmt.Fprintf(stdout, "Prometheus metrics listening on http://%s/metrics\n", metricsLn.Addr().String())
	}
	if tokenEnabled {
		if tokenFromEnv {
			fmt.Fprintln(stdout, "Bearer token: (configured via AX_SERVE_TOKEN)")
		} else if len(providers) == 1 {
			fmt.Fprintf(stdout, "Bearer token: %s\n", token)
		}
	}

	if metricsSrv != nil {
		go func() {
			if err := metricsSrv.Serve(metricsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				fmt.Fprintf(stderr, "ax serve metrics: %v\n", err)
			}
		}()
	}

	serveErr := httpSrv.Serve(ln)
	stop()
	<-shutDone
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		return fail(1, "%v", serveErr)
	}
	return 0
}

func readPasswordPrompt(fd int, prompt string, stderr io.Writer) (string, error) {
	fmt.Fprint(stderr, prompt)
	raw, err := term.ReadPassword(fd)
	fmt.Fprintln(stderr)
	return string(raw), err
}

func runServeHashPassword(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	for _, a := range args {
		if isHelpArg(a) {
			fmt.Fprint(stdout, "ax serve hash-password: hash a password with PBKDF2-SHA256 for [[server.user]] in config.toml\n")
			return 0
		}
		fmt.Fprintf(stderr, "ax serve hash-password: unknown argument %q\n", a)
		return 2
	}

	fail := func(err error) int {
		fmt.Fprintf(stderr, "ax serve hash-password: %v\n", err)
		return 1
	}
	var password string
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fd := int(f.Fd())
		first, err := readPasswordPrompt(fd, "Password: ", stderr)
		if err != nil {
			return fail(err)
		}
		second, err := readPasswordPrompt(fd, "Confirm password: ", stderr)
		if err != nil {
			return fail(err)
		}
		if first != second {
			return fail(errors.New("passwords do not match"))
		}
		password = first
	} else {
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fail(err)
		}
		password = strings.TrimRight(line, "\r\n")
	}

	hash, err := serve.HashPassword(password)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintln(stdout, hash)
	return 0
}

// reachableServeURLs converts a bound listener address into human-usable base
// URLs, replacing wildcard binds (0.0.0.0 / [::]) with public_url and/or
// reachable Tailscale/LAN/loopback IPv4 addresses.
func reachableServeURLs(boundAddr, publicURL string) []string {
	var out []string
	if pu := strings.TrimRight(strings.TrimSpace(publicURL), "/"); pu != "" {
		out = append(out, pu)
	}
	host, port, err := net.SplitHostPort(boundAddr)
	if err != nil {
		if len(out) == 0 && boundAddr != "" {
			out = append(out, "http://"+boundAddr)
		}
		return out
	}
	if ip := net.ParseIP(strings.Trim(host, "[]")); ip != nil && ip.IsUnspecified() {
		var tailscaleAddrs, lanAddrs []string
		cgnat := netip.MustParsePrefix("100.64.0.0/10")
		if ifAddrs, err := net.InterfaceAddrs(); err == nil {
			for _, a := range ifAddrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok || ipNet.IP == nil || ipNet.IP.IsLoopback() {
					continue
				}
				v4 := ipNet.IP.To4()
				if v4 == nil {
					continue
				}
				addr, ok := netip.AddrFromSlice(v4)
				if !ok {
					continue
				}
				u := "http://" + net.JoinHostPort(v4.String(), port)
				if cgnat.Contains(addr) {
					tailscaleAddrs = append(tailscaleAddrs, u)
				} else if !v4.IsLinkLocalUnicast() {
					lanAddrs = append(lanAddrs, u)
				}
			}
		}
		out = append(out, tailscaleAddrs...)
		out = append(out, lanAddrs...)
		return append(out, "http://"+net.JoinHostPort("127.0.0.1", port))
	}
	return append(out, "http://"+boundAddr)
}

func prepareUnixSocketPath(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("stat unix socket %s: %w", path, err)
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("refusing to overwrite non-socket path %s", path)
	}
	if conn, err := net.DialTimeout("unix", path, 250*time.Millisecond); err == nil {
		_ = conn.Close()
		return fmt.Errorf("unix socket %s is already in use", path)
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove stale unix socket %s: %w", path, err)
	}
	return nil
}

func serveUsage(w io.Writer) {
	fmt.Fprint(w, `ax serve: start the optional local HTTP + SSE API and Web Companion UI

  ax serve [options]
  ax serve hash-password

Options:
  --listen ADDR           TCP address to bind (default 127.0.0.1:7742, or [server].listen)
  --metrics-listen ADDR   Optional private Prometheus /metrics TCP address (e.g. 127.0.0.1:9090)
  --unix PATH             Bind a mode-0600 Unix domain socket instead of TCP
  --log-level LEVEL       Server log level: error, info (default), or debug (or $AX_LOG_LEVEL)
  --token TOKEN           Bearer token (defaults to $AX_SERVE_TOKEN or ~/.local/state/ax/serve-token)
  --peer-token TOKEN      Shared bearer token for outbound ax connect peers (or $AX_PEER_TOKEN / [[server.peer]])
  --read-only             Disable all mutating API routes and UI controls
  --scopes SCOPES         Comma-separated or repeatable capability scopes (default [server].scopes or all;
                          valid: read, transcript:read, metadata:write, session:interact, session:lifecycle,
                          location:write, batch:write, remote:write, * / all)
  --no-terminal           Disable interactive browser PTY WebSocket attach
  --allow-remote          Allow binding a non-loopback address (e.g. Tailscale IP)
  --no-ui                 Serve /api/v1/* only without the embedded Web Companion UI
  --poll DURATION         Inventory diff interval (default 1.5s); local OMP chat can update sooner
  --public-url URL        External base URL behind a reverse proxy (e.g. https://ax.example.com)
  --trusted-proxy CIDR    IP/CIDR trusted for X-Forwarded-* and SSO proxy headers (repeatable)
  --trusted-origin ORIG   Additional allowed Origin header (repeatable)

Subcommands:
  hash-password           Generate a PBKDF2-SHA256 hash for [[server.user]] in config.toml

Locations includes Projects and Clients filters when available. In Session
actions, Project sets a local label (blank clears), Clients inspects history,
and Go to Target (L by default) reveals the preferred live Target.

Web uses a random, site-local ID for managed Session attribution. Check
ax inspect ID --json on the agent host. A client ID grants no access.
`)
}
