package main

import (
	"bufio"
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
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/serve"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/update"
	"golang.org/x/term"
)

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

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: load config: %v\n", err)
		return 1
	}
	if err := cfg.Server.Validate(); err != nil {
		fmt.Fprintf(stderr, "ax serve: invalid [server] config: %v\n", err)
		return 2
	}
	sc := cfg.Server

	listenAddr := "127.0.0.1:7742"
	if sc.Listen != "" {
		listenAddr = sc.Listen
	}
	metricsListenAddr := sc.MetricsListen
	unixPath := ""
	if sc.Unix != "" {
		unixPath = config.ExpandHome(sc.Unix)
	}
	logLevelRaw := os.Getenv("AX_LOG_LEVEL")
	if sc.LogLevel != "" {
		logLevelRaw = sc.LogLevel
	}
	token := ""
	tokenFromEnv := false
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
	cliTokenSet := false
	readOnly := sc.ReadOnly
	noTerminal := sc.NoTerminal
	allowRemote := sc.AllowRemote
	enableUI := !sc.NoUI
	pollEvery := 1500 * time.Millisecond
	if sc.Poll != "" {
		if d, err := time.ParseDuration(sc.Poll); err == nil && d > 0 {
			pollEvery = d
		}
	}
	publicURL := sc.PublicURL
	trustedProxies := append([]string(nil), sc.TrustedProxies...)
	trustedOrigins := append([]string(nil), sc.TrustedOrigins...)

	cliListenSet := false
	cliUnixSet := false

	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			serveUsage(stdout)
			return 0
		case arg == "--read-only":
			readOnly = true
		case arg == "--no-terminal":
			noTerminal = true
		case arg == "--allow-remote":
			allowRemote = true
		case arg == "--no-ui":
			enableUI = false
		case arg == "--listen" && i+1 < len(args):
			listenAddr = args[i+1]
			cliListenSet = true
			i++
		case strings.HasPrefix(arg, "--listen="):
			listenAddr = strings.TrimPrefix(arg, "--listen=")
			cliListenSet = true
		case arg == "--metrics-listen" && i+1 < len(args):
			metricsListenAddr = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--metrics-listen="):
			metricsListenAddr = strings.TrimSpace(strings.TrimPrefix(arg, "--metrics-listen="))
		case arg == "--log-level" && i+1 < len(args):
			logLevelRaw = args[i+1]
			i++
		case strings.HasPrefix(arg, "--log-level="):
			logLevelRaw = strings.TrimPrefix(arg, "--log-level=")
		case arg == "--unix" && i+1 < len(args):
			unixPath = config.ExpandHome(args[i+1])
			cliUnixSet = true
			i++
		case strings.HasPrefix(arg, "--unix="):
			unixPath = config.ExpandHome(strings.TrimPrefix(arg, "--unix="))
			cliUnixSet = true
		case arg == "--token" && i+1 < len(args):
			token = args[i+1]
			cliTokenSet = strings.TrimSpace(token) != ""
			tokenFromEnv = false
			i++
		case strings.HasPrefix(arg, "--token="):
			token = strings.TrimPrefix(arg, "--token=")
			cliTokenSet = strings.TrimSpace(token) != ""
			tokenFromEnv = false
		case arg == "--peer-token" && i+1 < len(args):
			peerSharedToken = strings.TrimSpace(args[i+1])
			i++
		case strings.HasPrefix(arg, "--peer-token="):
			peerSharedToken = strings.TrimSpace(strings.TrimPrefix(arg, "--peer-token="))
		case arg == "--public-url" && i+1 < len(args):
			publicURL = strings.TrimRight(strings.TrimSpace(args[i+1]), "/")
			i++
		case strings.HasPrefix(arg, "--public-url="):
			publicURL = strings.TrimRight(strings.TrimSpace(strings.TrimPrefix(arg, "--public-url=")), "/")
		case arg == "--trusted-proxy" && i+1 < len(args):
			trustedProxies = append(trustedProxies, args[i+1])
			i++
		case strings.HasPrefix(arg, "--trusted-proxy="):
			trustedProxies = append(trustedProxies, strings.TrimPrefix(arg, "--trusted-proxy="))
		case arg == "--trusted-origin" && i+1 < len(args):
			trustedOrigins = append(trustedOrigins, args[i+1])
			i++
		case strings.HasPrefix(arg, "--trusted-origin="):
			trustedOrigins = append(trustedOrigins, strings.TrimPrefix(arg, "--trusted-origin="))
		case arg == "--poll" && i+1 < len(args):
			d, err := time.ParseDuration(args[i+1])
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "ax serve: invalid --poll duration %q\n", args[i+1])
				return 2
			}
			pollEvery = d
			i++
		case strings.HasPrefix(arg, "--poll="):
			raw := strings.TrimPrefix(arg, "--poll=")
			d, err := time.ParseDuration(raw)
			if err != nil || d <= 0 {
				fmt.Fprintf(stderr, "ax serve: invalid --poll duration %q\n", raw)
				return 2
			}
			pollEvery = d
		default:
			fmt.Fprintf(stderr, "ax serve: unknown argument %q\n", arg)
			serveUsage(stderr)
			return 2
		}
	}
	if cliListenSet && !cliUnixSet {
		unixPath = ""
	}

	logLevel, err := serve.ParseLogLevel(logLevelRaw)
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 2
	}

	if unixPath == "" && !serve.IsLoopbackAddr(listenAddr) && !allowRemote {
		fmt.Fprintf(stderr, "ax serve: refusing to bind non-loopback address %q without --allow-remote (or server.allow_remote = true)\n", listenAddr)
		return 2
	}
	if metricsListenAddr != "" {
		if unixPath == "" && metricsListenAddr == listenAddr {
			fmt.Fprintf(stderr, "ax serve: --metrics-listen %q must differ from --listen\n", metricsListenAddr)
			return 2
		}
		if !serve.IsLoopbackAddr(metricsListenAddr) && !allowRemote {
			fmt.Fprintf(stderr, "ax serve: refusing to bind non-loopback metrics address %q without --allow-remote (or server.allow_remote = true)\n", metricsListenAddr)
			return 2
		}
	}

	proxyPolicy, err := serve.NewProxyPolicy(trustedProxies, publicURL, trustedOrigins)
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 2
	}
	sessionKey, err := serve.LoadOrCreateSessionKey()
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 1
	}
	cookies := serve.NewSessionCookies(sessionKey, proxyPolicy, 0)
	if err := cookies.SetRevokedFile(serve.DefaultRevokedFile()); err != nil {
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 1
	}

	var (
		providers  []serve.Authenticator
		authLabels []string
		oidcAuth   *serve.OIDCAuthenticator
	)

	if sc.SSO.HasHeader() {
		hdrAuth, err := serve.NewTrustedHeaderAuthenticator(serve.TrustedHeaderConfig{
			Header:        sc.SSO.Header,
			Label:         sc.SSO.Label,
			LoginURL:      sc.SSO.LoginURL,
			AllowedUsers:  sc.SSO.AllowedUsers,
			ReadOnlyUsers: sc.SSO.ReadOnlyUsers,
			Proxy:         proxyPolicy,
		})
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 2
		}
		providers = append(providers, hdrAuth)
		authLabels = append(authLabels, fmt.Sprintf("header(%s)", sc.SSO.Header))
	}

	if sc.SSO.HasOIDC() {
		oidcAuth, err = serve.NewOIDCAuthenticator(serve.OIDCConfig{
			Label:           sc.SSO.Label,
			IssuerURL:       sc.SSO.IssuerURL,
			AuthorizeURL:    sc.SSO.AuthorizeURL,
			TokenURL:        sc.SSO.TokenURL,
			UserInfoURL:     sc.SSO.UserInfoURL,
			ClientID:        sc.SSO.ClientID,
			ClientSecret:    sc.SSO.ClientSecret,
			ClientSecretEnv: sc.SSO.ClientSecretEnv,
			CallbackURL:     sc.SSO.CallbackURL,
			Scopes:          sc.SSO.Scopes,
			AllowedUsers:    sc.SSO.AllowedUsers,
			ReadOnlyUsers:   sc.SSO.ReadOnlyUsers,
			Proxy:           proxyPolicy,
			Cookies:         cookies,
		})
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 2
		}
		providers = append(providers, oidcAuth)
		authLabels = append(authLabels, "oidc")
	}

	if len(sc.Users) > 0 {
		users := make([]serve.PasswordUser, 0, len(sc.Users))
		for _, u := range sc.Users {
			users = append(users, serve.PasswordUser{
				Username:     u.Username,
				PasswordHash: u.PasswordHash,
				ReadOnly:     u.ReadOnly,
			})
		}
		pwAuth, err := serve.NewPasswordAuthenticator(users, cookies)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 2
		}
		providers = append(providers, pwAuth)
		authLabels = append(authLabels, fmt.Sprintf("password(%d)", len(users)))
	}

	tokenEnabled := sc.TokenAuthOn() || cliTokenSet
	if tokenEnabled {
		if strings.TrimSpace(token) == "" {
			token, err = serve.LoadOrCreateToken()
			if err != nil {
				fmt.Fprintf(stderr, "ax serve: %v\n", err)
				return 1
			}
		}
		tokAuth, err := serve.NewTokenAuthenticatorWithCookies(token, cookies, proxyPolicy)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 1
		}
		providers = append(providers, tokAuth)
		authLabels = append(authLabels, "token")
	}

	if len(providers) == 0 {
		fmt.Fprintln(stderr, "ax serve: server.token_auth = false requires at least one [[server.user]] or [server.sso] provider")
		return 2
	}

	namedPeers := map[string]string{}
	for _, p := range sc.Peers {
		tok := strings.TrimSpace(p.Token)
		if tok == "" && p.TokenEnv != "" {
			tok = strings.TrimSpace(os.Getenv(p.TokenEnv))
		}
		if tok == "" {
			fmt.Fprintf(stderr, "ax serve: server.peer %q has empty token (set token or env %s)\n", p.Name, p.TokenEnv)
			return 2
		}
		namedPeers[p.Name] = tok
	}
	var reservedPeerSecrets []string
	if tokenEnabled && strings.TrimSpace(token) != "" {
		reservedPeerSecrets = append(reservedPeerSecrets, token)
	}
	peerAuth, err := serve.NewPeerAuthenticator(peerSharedToken, namedPeers, reservedPeerSecrets...)
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: invalid peer relay auth: %v\n", err)
		return 2
	}

	svc := service.New(service.Options{
		PollInterval: pollEvery,
		SetPermissions: func(_ context.Context, cfg config.Config, m mux.Multiplexer, s session.Session, mode string) error {
			return app.SetSessionPermissions(cfg, m, s, mode)
		},
	})
	handler, err := serve.New(serve.Options{
		Service:    svc,
		Auth:       serve.NewChainAuthenticator(providers...),
		PeerAuth:   peerAuth,
		Cookies:    cookies,
		Proxy:      proxyPolicy,
		OIDC:       oidcAuth,
		LogoutURL:  sc.SSO.LogoutURL,
		ReadOnly:   readOnly,
		NoTerminal: noTerminal,
		EnableUI:   enableUI,
		LogLevel:   logLevel,
		LogWriter:  stderr,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 1
	}

	var ln net.Listener
	if unixPath != "" {
		if err := os.MkdirAll(filepath.Dir(unixPath), 0o700); err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 1
		}
		if err := prepareUnixSocketPath(unixPath); err != nil {
			fmt.Fprintf(stderr, "ax serve: %v\n", err)
			return 1
		}
		ln, err = net.Listen("unix", unixPath)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: listen unix %s: %v\n", unixPath, err)
			return 1
		}
		_ = os.Chmod(unixPath, 0o600)
		defer os.Remove(unixPath)
	} else {
		ln, err = net.Listen("tcp", listenAddr)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve: listen %s: %v\n", listenAddr, err)
			return 1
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
			fmt.Fprintf(stderr, "ax serve: listen metrics %s: %v\n", metricsListenAddr, err)
			return 1
		}
		defer metricsLn.Close()
		metricsSrv = &http.Server{
			Handler:           handler.MetricsHandler(),
			ReadHeaderTimeout: 10 * time.Second,
			BaseContext:       func(net.Listener) context.Context { return ctx },
		}
	}

	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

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
	if readOnly {
		modeLabel = "read-only"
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

	if err := httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		stop()
		<-shutDone
		fmt.Fprintf(stderr, "ax serve: %v\n", err)
		return 1
	}
	stop()
	<-shutDone
	return 0
}

func runServeHashPassword(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			fmt.Fprint(stdout, "ax serve hash-password: hash a password with PBKDF2-SHA256 for [[server.user]] in config.toml\n")
			return 0
		}
		fmt.Fprintf(stderr, "ax serve hash-password: unknown argument %q\n", a)
		return 2
	}

	var password string
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		fmt.Fprint(stderr, "Password: ")
		first, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve hash-password: %v\n", err)
			return 1
		}
		fmt.Fprint(stderr, "Confirm password: ")
		second, err := term.ReadPassword(int(f.Fd()))
		fmt.Fprintln(stderr)
		if err != nil {
			fmt.Fprintf(stderr, "ax serve hash-password: %v\n", err)
			return 1
		}
		if string(first) != string(second) {
			fmt.Fprintln(stderr, "ax serve hash-password: passwords do not match")
			return 1
		}
		password = string(first)
	} else {
		line, err := bufio.NewReader(stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			fmt.Fprintf(stderr, "ax serve hash-password: %v\n", err)
			return 1
		}
		password = strings.TrimRight(line, "\r\n")
	}

	hash, err := serve.HashPassword(password)
	if err != nil {
		fmt.Fprintf(stderr, "ax serve hash-password: %v\n", err)
		return 1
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
	cleanHost := strings.Trim(host, "[]")
	ip := net.ParseIP(cleanHost)
	if ip != nil && ip.IsUnspecified() {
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
		out = append(out, "http://"+net.JoinHostPort("127.0.0.1", port))
		return out
	}
	out = append(out, "http://"+boundAddr)
	return out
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
	conn, err := net.DialTimeout("unix", path, 250*time.Millisecond)
	if err == nil {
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
  --no-terminal           Disable interactive browser PTY WebSocket attach
  --allow-remote          Allow binding a non-loopback address (e.g. Tailscale IP)
  --no-ui                 Serve /api/v1/* only without the embedded Web Companion UI
  --poll DURATION         Live SSE diff interval (default 1.5s)
  --public-url URL        External base URL behind a reverse proxy (e.g. https://ax.example.com)
  --trusted-proxy CIDR    IP/CIDR trusted for X-Forwarded-* and SSO proxy headers (repeatable)
  --trusted-origin ORIG   Additional allowed Origin header (repeatable)

Subcommands:
  hash-password           Generate a PBKDF2-SHA256 hash for [[server.user]] in config.toml
`)
}
