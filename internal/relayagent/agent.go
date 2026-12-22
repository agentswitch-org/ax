package relayagent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/axlog"
	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/convert"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

const (
	maxPendingUploads   = 16
	maxOpenMedia        = 16
	maxPendingIR        = 8
	maxForkIRTransfer   = 64 << 20
	transferIdleTimeout = 2 * time.Minute
	reportHeartbeat     = 10 * time.Second
)

type Options struct {
	ServerURL    string
	Name         string
	Token        string
	TokenEnv     string
	CAFile       string
	InsecureHTTP bool
	PollInterval time.Duration
	Service      *service.Service
	Log          io.Writer
	Dialer       *websocket.Dialer
}

type pendingUpload struct {
	sessionID string
	name      string
	mime      string
	declared  int64
	updatedAt time.Time
	buf       bytes.Buffer
}

type openMedia struct {
	mu        sync.Mutex
	file      *service.MediaFile
	reader    io.Reader
	closed    bool
	updatedAt time.Time
}

type openExportIR struct {
	mu        sync.Mutex
	data      []byte
	offset    int
	closed    bool
	updatedAt time.Time
}

type pendingImportIR struct {
	req       peerlink.ImportIRBeginReq
	updatedAt time.Time
	buf       bytes.Buffer
}

type Agent struct {
	opts      Options
	wsURL     string
	name      string
	tlsCfg    *tls.Config
	log       io.Writer
	uploads   map[string]*pendingUpload
	media     map[string]*openMedia
	exportsIR map[string]*openExportIR
	importsIR map[string]*pendingImportIR
	stateMu   sync.Mutex
	ptys      *ptyManager
}

func BuildWebSocketURL(raw string, insecureHTTP bool) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("server URL is required")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return "", errors.New("invalid server URL")
	}
	u.User = nil
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		host := u.Hostname()
		isLoopback := strings.EqualFold(host, "localhost")
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			isLoopback = true
		}
		if !isLoopback && !insecureHTTP {
			return "", fmt.Errorf("refusing unencrypted ws:// connection to non-loopback host %q (use https:// or pass --insecure-http)", host)
		}
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
	u.RawQuery = ""
	u.Fragment = ""
	basePath := strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(basePath, "/api/v1/peers/connect") {
		u.Path = basePath + "/api/v1/peers/connect"
	}
	return u.String(), nil
}

func New(opts Options) (*Agent, error) {
	if opts.Service == nil {
		return nil, errors.New("service is required")
	}
	if strings.TrimSpace(opts.Token) == "" {
		return nil, errors.New("peer token is required")
	}
	wsURL, err := BuildWebSocketURL(opts.ServerURL, opts.InsecureHTTP)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		if hn, hErr := os.Hostname(); hErr == nil {
			name = strings.Split(strings.TrimSpace(hn), ".")[0]
		}
	}
	if !peerlink.ValidPeerName(name) {
		return nil, fmt.Errorf("invalid peer host name %q", name)
	}
	var tlsCfg *tls.Config
	if strings.HasPrefix(wsURL, "wss://") {
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if strings.TrimSpace(opts.CAFile) != "" {
			pemBytes, rErr := os.ReadFile(opts.CAFile)
			if rErr != nil {
				return nil, fmt.Errorf("read --ca-file: %w", rErr)
			}
			if !pool.AppendCertsFromPEM(pemBytes) {
				return nil, fmt.Errorf("no valid PEM certificates in %s", opts.CAFile)
			}
		}
		tlsCfg = &tls.Config{
			MinVersion: tls.VersionTLS12,
			RootCAs:    pool,
		}
	}
	logOut := opts.Log
	if logOut == nil {
		logOut = io.Discard
	}
	return &Agent{
		opts:      opts,
		wsURL:     wsURL,
		name:      name,
		tlsCfg:    tlsCfg,
		log:       logOut,
		uploads:   map[string]*pendingUpload{},
		media:     map[string]*openMedia{},
		exportsIR: map[string]*openExportIR{},
		importsIR: map[string]*pendingImportIR{},
		ptys:      newPTYManager(opts.TokenEnv),
	}, nil
}

func (a *Agent) Run(ctx context.Context) error {
	backoff := time.Second
	const maxBackoff = 30 * time.Second
	for {
		if ctx.Err() != nil {
			return nil
		}
		connected, err := a.runOnce(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = time.Second
		}
		if err != nil {
			fmt.Fprintf(a.log, "ax connect: %v (reconnecting in %s)\n", err, backoff)
		}
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func loopbackVerifiedDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	baseDialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	conn, err := baseDialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	if tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr); ok && tcpAddr.IP != nil {
		if !tcpAddr.IP.IsLoopback() {
			_ = conn.Close()
			return nil, fmt.Errorf("refusing unencrypted ws:// connection to non-loopback address %s", tcpAddr.IP.String())
		}
	}
	return conn, nil
}

func (a *Agent) runOnce(ctx context.Context) (bool, error) {
	dialer := a.opts.Dialer
	if dialer == nil {
		dialer = &websocket.Dialer{
			Proxy:             http.ProxyFromEnvironment,
			HandshakeTimeout:  15 * time.Second,
			TLSClientConfig:   a.tlsCfg,
			EnableCompression: true,
		}
		if strings.HasPrefix(a.wsURL, "ws://") && !a.opts.InsecureHTTP {
			dialer.NetDialContext = loopbackVerifiedDialContext
		}
	}
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+strings.TrimSpace(a.opts.Token))
	ws, resp, err := dialer.DialContext(ctx, a.wsURL, hdr)
	if err != nil {
		if resp != nil {
			return false, fmt.Errorf("connect failed (HTTP %d): %w", resp.StatusCode, err)
		}
		return false, err
	}

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer a.cleanupSessionState()

	var conn *peerlink.Conn
	conn = peerlink.NewConn(ws, peerlink.Handlers{
		OnRPC: a.handleRPC,
		OnPTYOpen: func(pCtx context.Context, streamID uint64, req peerlink.PTYOpenReq) {
			a.ptys.open(pCtx, a.opts.Service, conn, streamID, req)
		},
		OnPTYData:   a.ptys.write,
		OnPTYResize: a.ptys.resize,
		OnPTYClose: func(streamID uint64, _ int, _ string) {
			a.ptys.close(streamID)
		},
	})
	defer func() { _ = conn.Close() }()

	localNodeID := strings.TrimSpace(a.opts.Service.LocalNodeID())
	if localNodeID == "" {
		return false, errors.New("local node identity unavailable")
	}
	helloCap := wire.Capability{
		AxVersion:   build.Version,
		WireVersion: wire.SchemaVersion,
		OS:          runtime.GOOS,
		LocalFork:   true,
	}
	hostname, _ := os.Hostname()
	helloRaw, err := json.Marshal(peerlink.HelloMsg{
		Proto:      peerlink.ProtoVersion,
		Name:       a.name,
		NodeID:     localNodeID,
		Hostname:   hostname,
		Capability: helloCap,
	})
	if err != nil {
		return false, err
	}
	if err := conn.SendFrame(peerlink.Frame{Type: peerlink.FrameHello, Payload: helloRaw}); err != nil {
		return false, err
	}

	_ = ws.SetReadDeadline(time.Now().Add(15 * time.Second))
	welcomeFrame, err := conn.ReadFrame()
	if err != nil {
		return false, fmt.Errorf("handshake failed: %w", err)
	}
	if welcomeFrame.Type != peerlink.FrameWelcome {
		return false, fmt.Errorf("unexpected handshake frame %q", welcomeFrame.Type)
	}
	var welcome peerlink.WelcomeMsg
	if err := json.Unmarshal(welcomeFrame.Payload, &welcome); err != nil {
		return false, fmt.Errorf("invalid welcome payload: %w", err)
	}
	if welcome.Proto != peerlink.ProtoVersion || !peerlink.ValidPeerName(welcome.Name) {
		return false, errors.New("incompatible server handshake response")
	}
	if strings.TrimSpace(welcome.ServerNodeID) == "" || strings.TrimSpace(welcome.ServerNodeID) == localNodeID {
		return false, errors.New("server rejected due to invalid or self-matching node identity")
	}
	fmt.Fprintf(a.log, "ax connect: connected to %s as host %q\n", a.wsURL, welcome.Name)

	// Subscribe sends an initial snapshot. A separate startup report would
	// duplicate the entire inventory and could arrive after a newer update.
	go a.pushReportsLoop(sessCtx, conn)
	go a.sweepIdleTransfersLoop(sessCtx)

	err = conn.Run(sessCtx)
	return true, err
}

func (a *Agent) sweepIdleTransfersLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.sweepExpiredTransfers(time.Now())
		}
	}
}

func (a *Agent) sweepExpiredTransfers(now time.Time) {
	var toClose []*openMedia
	a.stateMu.Lock()
	for id, up := range a.uploads {
		if now.Sub(up.updatedAt) > transferIdleTimeout {
			delete(a.uploads, id)
		}
	}
	for id, imp := range a.importsIR {
		if now.Sub(imp.updatedAt) > transferIdleTimeout {
			delete(a.importsIR, id)
		}
	}
	for id, exp := range a.exportsIR {
		exp.mu.Lock()
		stale := now.Sub(exp.updatedAt) > transferIdleTimeout
		if stale {
			exp.closed = true
			exp.data = nil
		}
		exp.mu.Unlock()
		if stale {
			delete(a.exportsIR, id)
		}
	}
	for id, om := range a.media {
		om.mu.Lock()
		stale := now.Sub(om.updatedAt) > transferIdleTimeout
		om.mu.Unlock()
		if stale {
			delete(a.media, id)
			toClose = append(toClose, om)
		}
	}
	a.stateMu.Unlock()
	for _, om := range toClose {
		om.close()
	}
}

func (a *Agent) pushReportsLoop(ctx context.Context, conn *peerlink.Conn) {
	evCh, unsub := a.opts.Service.Subscribe(ctx)
	defer unsub()

	heartbeat := time.NewTicker(reportHeartbeat)
	defer heartbeat.Stop()

	var debounce *time.Timer
	var debounceCh <-chan time.Time
	defer func() {
		if debounce != nil {
			debounce.Stop()
		}
	}()

	push := func() {
		rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		rep, err := a.opts.Service.BuildLocalReport(rctx)
		if err != nil {
			return
		}
		_ = conn.SendReport(rep)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-conn.Done():
			return
		case ev, ok := <-evCh:
			if !ok {
				return
			}
			if ev.Type == service.EventTurnsChanged {
				raw, _ := json.Marshal(ev.SessionID)
				_ = conn.SendFrame(peerlink.Frame{Type: peerlink.FrameTurnsChanged, Payload: raw})
				continue
			}
			if ev.Type == service.EventSnapshot && debounce == nil {
				push()
				continue
			}
			if debounce == nil {
				debounce = time.NewTimer(250 * time.Millisecond)
				debounceCh = debounce.C
			}
		case <-debounceCh:
			debounce = nil
			debounceCh = nil
			push()
		case <-heartbeat.C:
			push()
		}
	}
}

func (om *openMedia) close() {
	if om == nil {
		return
	}
	om.mu.Lock()
	if om.closed {
		om.mu.Unlock()
		return
	}
	om.closed = true
	f := om.file
	om.file = nil
	om.reader = nil
	om.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

func (a *Agent) cleanupSessionState() {
	a.ptys.closeAll()
	var toClose []*openMedia
	a.stateMu.Lock()
	a.uploads = map[string]*pendingUpload{}
	a.importsIR = map[string]*pendingImportIR{}
	for k, exp := range a.exportsIR {
		exp.mu.Lock()
		exp.closed = true
		exp.data = nil
		exp.mu.Unlock()
		delete(a.exportsIR, k)
	}
	for k, om := range a.media {
		delete(a.media, k)
		toClose = append(toClose, om)
	}
	a.stateMu.Unlock()
	for _, om := range toClose {
		om.close()
	}
}

func rpcErr(err error) error {
	if err == nil {
		return nil
	}
	code, msg := service.ClassifyServiceErr(err)
	return &peerlink.RPCError{Code: code, Message: msg}
}

func validateLocalSessionID(id string, allowEmpty bool) error {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		if allowEmpty {
			return nil
		}
		return &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "session id is required"}
	}
	if strings.Contains(trimmed, "/") {
		return &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "peer agent only accepts local session ids"}
	}
	return nil
}

func (a *Agent) handleRPC(ctx context.Context, method string, payload json.RawMessage) (any, error) {
	svc := a.opts.Service
	switch method {
	case peerlink.MethodReport:
		rep, err := svc.BuildLocalReport(ctx)
		return rep, rpcErr(err)

	case peerlink.MethodTurns:
		var req peerlink.TurnsReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		turns, ls, err := svc.ReadTurnsWithOptions(ctx, req.SessionID, service.TurnOptions{
			Limit: req.Limit, IncludeTools: req.IncludeTools, IncludeStatus: !req.HistoryOnly, TraceSummary: req.TraceSummary,
			Watch: req.Watch,
		})
		if err != nil {
			return nil, rpcErr(err)
		}
		resolved := svc.CanonicalSessionKey(req.SessionID)
		if resolved == req.SessionID || strings.Contains(resolved, "/") {
			resolved = ""
		}
		res := peerlink.TurnsRes{Turns: turns, LiveStatus: ls, ResolvedID: resolved}
		res.OmitKnownPrefix(req.KnownTurns)
		return res, nil

	case peerlink.MethodSend:
		var req peerlink.SendReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		sendErr := svc.Send(ctx, service.SendOptions{
			ResumeIfStopped: req.ResumeIfStopped,
			RequestID:       req.RequestID,
			ID:              req.SessionID,
			Text:            req.Text,
			Enter:           req.Enter,
			Interrupt:       req.Interrupt,
		})
		if sendErr != nil {
			code, _ := service.ClassifyServiceErr(sendErr)
			axlog.Printf("relay send failed: reason=%s", code)
		}
		return nil, rpcErr(sendErr)

	case peerlink.MethodTernLocation:
		var req peerlink.TernLocationReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		res, err := svc.LocalTernLocation(ctx, req)
		return res, rpcErr(err)

	case peerlink.MethodLaunch:
		var req peerlink.LaunchReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		var loc *service.TargetLocation
		if req.Location != nil {
			loc = &service.TargetLocation{
				Instance:    req.Location.Instance,
				SessionID:   req.Location.SessionID,
				Session:     req.Location.Session,
				WindowID:    req.Location.WindowID,
				Window:      req.Location.Window,
				DisplayPath: req.Location.DisplayPath,
			}
		}
		res, err := svc.Launch(ctx, service.LaunchOptions{
			Harness:  req.Harness,
			Dir:      req.Dir,
			Model:    req.Model,
			Yolo:     req.Yolo,
			Args:     req.Args,
			Target:   req.Target,
			Location: loc,
			Focus:    req.Focus,
		})
		if err != nil {
			return nil, rpcErr(err)
		}
		var outLoc *peerlink.TargetLocation
		if res.Location != nil {
			outLoc = &peerlink.TargetLocation{
				Instance:    res.Location.Instance,
				SessionID:   res.Location.SessionID,
				Session:     res.Location.Session,
				WindowID:    res.Location.WindowID,
				Window:      res.Location.Window,
				DisplayPath: res.Location.DisplayPath,
			}
		}
		return peerlink.LaunchRes{
			ID:       res.ID,
			Harness:  res.Harness,
			Format:   res.Format,
			Dir:      res.Dir,
			PaneID:   res.PaneID,
			Location: outLoc,
		}, nil

	case peerlink.MethodResume:
		var req peerlink.ResumeReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		var loc *service.TargetLocation
		if req.Location != nil {
			loc = &service.TargetLocation{
				Instance:  req.Location.Instance,
				SessionID: req.Location.SessionID,
				Session:   req.Location.Session,
				WindowID:  req.Location.WindowID,
				Window:    req.Location.Window,
			}
		}
		return nil, rpcErr(svc.Resume(ctx, service.ResumeOptions{
			ID:            req.SessionID,
			Model:         req.Model,
			Yolo:          req.Yolo,
			Args:          req.Args,
			Target:        req.Target,
			Location:      loc,
			NoFocus:       req.NoFocus,
			RestoreTarget: req.RestoreTarget,
		}))

	case peerlink.MethodKill:
		var req peerlink.KillReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		return nil, rpcErr(svc.Kill(ctx, req.SessionID))

	case peerlink.MethodSetMeta:
		var req peerlink.SetMetaReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		return nil, rpcErr(svc.UpdateMeta(ctx, req.SessionID, service.MetaPatch{
			Name:         req.Name,
			Group:        req.Group,
			AddLabels:    req.AddLabels,
			RemoveLabels: req.RemoveLabels,
			Archived:     req.Archived,
		}))

	case peerlink.MethodSetPermissions:
		var req peerlink.SetPermissionsReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		return nil, rpcErr(svc.SetPermissions(ctx, req.SessionID, req.Mode))

	case peerlink.MethodSearch:
		var req peerlink.SearchReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		hits, err := svc.Search(ctx, req.Query, req.Limit)
		if err != nil {
			return nil, rpcErr(err)
		}
		out := make([]peerlink.SearchHit, 0, len(hits))
		for _, h := range hits {
			if h.Host != "" {
				continue
			}
			out = append(out, peerlink.SearchHit{
				ID:      h.ID,
				Harness: h.Harness,
				Title:   h.Title,
				Name:    h.Name,
				Dir:     h.Dir,
				Matches: h.Matches,
				Lines:   h.Lines,
			})
		}
		return peerlink.SearchRes{Hits: out}, nil

	case peerlink.MethodCheck:
		res, err := svc.CheckHost(ctx, "local")
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.CheckRes{
			NodeID:                res.NodeID,
			OS:                    res.OS,
			Shell:                 res.Shell,
			Home:                  res.Home,
			Harnesses:             res.Harnesses,
			RecentDirs:            res.RecentDirs,
			RecentDirsByHarness:   res.RecentDirsByHarness,
			RecentModelsByHarness: res.RecentModelsByHarness,
		}, nil

	case peerlink.MethodDirs:
		var req peerlink.DirsReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		res, err := svc.BrowseHostDirs(ctx, "local", req.Prefix)
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.DirsRes{
			Home:       res.Home,
			Prefix:     res.Prefix,
			Exists:     res.Exists,
			Dirs:       res.Dirs,
			RecentDirs: res.RecentDirs,
		}, nil

	case peerlink.MethodForkLocal:
		var req peerlink.ForkLocalReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		conv, err := svc.ExportForkIRLocal(ctx, req.SessionID, req.Destination.Harness)
		if err != nil {
			return nil, rpcErr(err)
		}
		// Keep the transfer limit even though no transcript crosses the link.
		raw, err := json.Marshal(conv)
		if err != nil {
			return nil, rpcErr(err)
		}
		if len(raw) > maxForkIRTransfer {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("transcript exceeds %d MiB fork limit", maxForkIRTransfer>>20)}
		}
		res, err := svc.ImportForkIRLocal(ctx, req.Destination.WithConversation(conv))
		return res, rpcErr(err)

	case peerlink.MethodExportIR:
		var req peerlink.ExportIRReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		conv, err := svc.ExportForkIRLocal(ctx, req.SessionID, "")
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.ExportIRRes{Conversation: conv}, nil

	case peerlink.MethodExportIRBegin:
		var req peerlink.ExportIRReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		conv, err := svc.ExportForkIRLocal(ctx, req.SessionID, "")
		if err != nil {
			return nil, rpcErr(err)
		}
		raw, err := json.Marshal(conv)
		if err != nil {
			return nil, rpcErr(err)
		}
		if len(raw) > maxForkIRTransfer {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("transcript exceeds %d MiB fork limit", maxForkIRTransfer>>20)}
		}
		if len(raw) <= peerlink.TransferChunkCap {
			return peerlink.ExportIRBeginRes{
				Size: int64(len(raw)),
				Data: raw,
				EOF:  true,
			}, nil
		}
		a.sweepExpiredTransfers(time.Now())
		a.stateMu.Lock()
		if len(a.exportsIR) >= maxPendingIR {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "too many concurrent fork exports"}
		}
		hid := randHex(12)
		a.exportsIR[hid] = &openExportIR{
			data:      raw,
			offset:    peerlink.TransferChunkCap,
			updatedAt: time.Now(),
		}
		a.stateMu.Unlock()
		return peerlink.ExportIRBeginRes{
			HandleID: hid,
			Size:     int64(len(raw)),
			Data:     raw[:peerlink.TransferChunkCap],
			EOF:      false,
		}, nil

	case peerlink.MethodExportIRChunk:
		var req peerlink.ExportIRChunkReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		limit := req.Limit
		if limit <= 0 || limit > peerlink.TransferChunkCap {
			limit = peerlink.TransferChunkCap
		}
		a.stateMu.Lock()
		exp, ok := a.exportsIR[req.HandleID]
		a.stateMu.Unlock()
		if !ok {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown export handle"}
		}
		exp.mu.Lock()
		if exp.closed {
			exp.mu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "export handle closed"}
		}
		exp.updatedAt = time.Now()
		if exp.offset >= len(exp.data) {
			exp.closed = true
			exp.data = nil
			exp.mu.Unlock()
			a.closeExportHandle(req.HandleID)
			return peerlink.ExportIRChunkRes{EOF: true}, nil
		}
		end := min(exp.offset+limit, len(exp.data))
		chunk := make([]byte, end-exp.offset)
		copy(chunk, exp.data[exp.offset:end])
		exp.offset = end
		eof := exp.offset >= len(exp.data)
		if eof {
			exp.closed = true
			exp.data = nil
		}
		exp.mu.Unlock()
		if eof {
			a.closeExportHandle(req.HandleID)
		}
		return peerlink.ExportIRChunkRes{Data: chunk, EOF: eof}, nil

	case peerlink.MethodExportIRClose:
		var req peerlink.ExportIRCloseReq
		if err := json.Unmarshal(payload, &req); err == nil {
			a.closeExportHandle(req.HandleID)
		}
		return nil, nil

	case peerlink.MethodImportIR:
		var req peerlink.ImportIRReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		res, err := svc.ImportForkIRLocal(ctx, req)
		return res, rpcErr(err)

	case peerlink.MethodImportIRBegin:
		var req peerlink.ImportIRBeginReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if req.Size <= 0 || req.Size > maxForkIRTransfer {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("fork transfer size out of bounds (max %d MiB)", maxForkIRTransfer>>20)}
		}
		a.sweepExpiredTransfers(time.Now())
		a.stateMu.Lock()
		if len(a.importsIR) >= maxPendingIR {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "too many concurrent fork imports"}
		}
		tid := randHex(12)
		a.importsIR[tid] = &pendingImportIR{req: req, updatedAt: time.Now()}
		a.stateMu.Unlock()
		return peerlink.ImportIRBeginRes{TransferID: tid}, nil

	case peerlink.MethodImportIRChunk:
		var req peerlink.ImportIRChunkReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if len(req.Data) > peerlink.TransferChunkCap {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "fork transfer chunk exceeds limit"}
		}
		a.stateMu.Lock()
		imp, ok := a.importsIR[req.TransferID]
		if !ok {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown fork transfer id"}
		}
		if int64(imp.buf.Len())+int64(len(req.Data)) > imp.req.Size || int64(imp.buf.Len())+int64(len(req.Data)) > maxForkIRTransfer {
			delete(a.importsIR, req.TransferID)
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "fork transfer exceeds declared size"}
		}
		_, _ = imp.buf.Write(req.Data)
		imp.updatedAt = time.Now()
		a.stateMu.Unlock()
		return nil, nil

	case peerlink.MethodImportIRCommit:
		var req peerlink.ImportIRCommitReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		a.stateMu.Lock()
		imp, ok := a.importsIR[req.TransferID]
		if ok {
			delete(a.importsIR, req.TransferID)
		}
		a.stateMu.Unlock()
		if !ok {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown fork transfer id"}
		}
		if int64(imp.buf.Len()) != imp.req.Size {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "fork transfer size mismatch"}
		}
		var conv convert.Conversation
		if err := json.Unmarshal(imp.buf.Bytes(), &conv); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		res, err := svc.ImportForkIRLocal(ctx, imp.req.WithConversation(conv))
		return res, rpcErr(err)

	case peerlink.MethodImportIRAbort:
		var req peerlink.ImportIRAbortReq
		if err := json.Unmarshal(payload, &req); err == nil {
			a.stateMu.Lock()
			delete(a.importsIR, req.TransferID)
			a.stateMu.Unlock()
		}
		return nil, nil

	case peerlink.MethodUploadBegin:
		var req peerlink.UploadBeginReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, true); err != nil {
			return nil, err
		}
		if req.Size <= 0 || req.Size > service.MaxAttachmentBytes {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("attachment size out of bounds (max %d MiB)", service.MaxAttachmentBytes>>20)}
		}
		a.sweepExpiredTransfers(time.Now())
		a.stateMu.Lock()
		if len(a.uploads) >= maxPendingUploads {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "too many concurrent uploads"}
		}
		id := randHex(12)
		a.uploads[id] = &pendingUpload{
			sessionID: req.SessionID,
			name:      req.Name,
			mime:      req.MIME,
			declared:  req.Size,
			updatedAt: time.Now(),
		}
		a.stateMu.Unlock()
		return peerlink.UploadBeginRes{UploadID: id}, nil

	case peerlink.MethodUploadChunk:
		var req peerlink.UploadChunkReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if len(req.Data) > peerlink.TransferChunkCap {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "upload chunk exceeds limit"}
		}
		a.stateMu.Lock()
		up, ok := a.uploads[req.UploadID]
		if !ok {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown upload id"}
		}
		if int64(up.buf.Len())+int64(len(req.Data)) > up.declared || int64(up.buf.Len())+int64(len(req.Data)) > service.MaxAttachmentBytes {
			delete(a.uploads, req.UploadID)
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "upload exceeds declared size"}
		}
		_, _ = up.buf.Write(req.Data)
		up.updatedAt = time.Now()
		a.stateMu.Unlock()
		return nil, nil

	case peerlink.MethodUploadCommit:
		var req peerlink.UploadCommitReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		a.stateMu.Lock()
		up, ok := a.uploads[req.UploadID]
		if ok {
			delete(a.uploads, req.UploadID)
		}
		a.stateMu.Unlock()
		if !ok {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown upload id"}
		}
		if int64(up.buf.Len()) != up.declared {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "upload byte count does not match declared size"}
		}
		saved, err := svc.SaveSessionAttachments(ctx, up.sessionID, []service.AttachmentUpload{{
			Name: up.name,
			MIME: up.mime,
			Data: up.buf.Bytes(),
		}})
		if err != nil {
			return nil, rpcErr(err)
		}
		if len(saved) == 0 {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInternal, Message: "attachment not saved"}
		}
		return peerlink.AttachmentResult{
			Path: saved[0].Path,
			Name: saved[0].Name,
			MIME: saved[0].MIME,
			Size: saved[0].Size,
			Kind: saved[0].Kind,
		}, nil

	case peerlink.MethodUploadAbort:
		var req peerlink.UploadAbortReq
		if err := json.Unmarshal(payload, &req); err == nil {
			a.stateMu.Lock()
			delete(a.uploads, req.UploadID)
			a.stateMu.Unlock()
		}
		return nil, nil

	case peerlink.MethodMediaOpen:
		var req peerlink.MediaOpenReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if err := validateLocalSessionID(req.SessionID, false); err != nil {
			return nil, err
		}
		mf, err := svc.OpenSessionMediaWithOptions(ctx, req.SessionID, req.Path, service.MediaOpenOptions{
			MetaOnly:   req.MetaOnly,
			Thumbnail:  req.Thumbnail,
			HasRange:   req.HasRange,
			RangeStart: req.RangeStart,
			RangeEnd:   req.RangeEnd,
		})
		if err != nil {
			return nil, rpcErr(err)
		}
		res := peerlink.MediaOpenRes{
			Name:        mf.Name,
			ContentType: mf.ContentType,
			Kind:        mf.Kind,
			ModTime:     mf.ModTime,
			Size:        mf.Size,
		}
		if req.MetaOnly {
			_ = mf.Close()
			res.EOF = true
			return res, nil
		}
		var rdr io.Reader
		if mf.Reader != nil {
			rdr = mf.Reader
		} else if len(mf.Data) > 0 {
			data := mf.Data
			if req.HasRange {
				start := max(req.RangeStart, 0)
				end := req.RangeEnd
				if end < 0 || end >= int64(len(data)) {
					end = int64(len(data)) - 1
				}
				if start > end || start >= int64(len(data)) {
					data = nil
				} else {
					data = data[start : end+1]
				}
			}
			rdr = bytes.NewReader(data)
		} else if mf.File != nil {
			if req.HasRange && mf.Size > 0 {
				start := max(req.RangeStart, 0)
				end := req.RangeEnd
				if end < 0 || end >= mf.Size {
					end = mf.Size - 1
				}
				if start > end || start >= mf.Size {
					_ = mf.Close()
					res.EOF = true
					return res, nil
				}
				rdr = io.NewSectionReader(mf.File, start, end-start+1)
			} else {
				rdr = mf.File
			}
		} else {
			_ = mf.Close()
			res.EOF = true
			return res, nil
		}
		chunkSize := peerlink.TransferChunkCap
		if req.Thumbnail || mf.Kind == "video" {
			chunkSize = peerlink.MediaChunkSize
		}
		buf := make([]byte, chunkSize)
		n, rErr := io.ReadFull(rdr, buf)
		if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
			res.Data = buf[:n]
			res.EOF = true
			_ = mf.Close()
			return res, nil
		}
		if rErr != nil {
			_ = mf.Close()
			return nil, rpcErr(rErr)
		}
		res.Data = buf[:n]
		a.sweepExpiredTransfers(time.Now())
		a.stateMu.Lock()
		if len(a.media) >= maxOpenMedia {
			a.stateMu.Unlock()
			_ = mf.Close()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "too many concurrent media streams"}
		}
		hid := randHex(12)
		a.media[hid] = &openMedia{file: mf, reader: rdr, updatedAt: time.Now()}
		a.stateMu.Unlock()
		res.HandleID = hid
		return res, nil

	case peerlink.MethodMediaRead:
		var req peerlink.MediaReadReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		limit := req.Limit
		if limit <= 0 || limit > peerlink.TransferChunkCap {
			limit = peerlink.TransferChunkCap
		}
		a.stateMu.Lock()
		om, ok := a.media[req.HandleID]
		a.stateMu.Unlock()
		if !ok {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown media handle"}
		}
		om.mu.Lock()
		if om.closed || om.reader == nil {
			om.mu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "media handle closed"}
		}
		om.updatedAt = time.Now()
		buf := make([]byte, limit)
		n, rErr := io.ReadFull(om.reader, buf)
		om.mu.Unlock()
		if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
			a.closeMediaHandle(req.HandleID)
			return peerlink.MediaReadRes{Data: buf[:n], EOF: true}, nil
		}
		if rErr != nil {
			a.closeMediaHandle(req.HandleID)
			return nil, rpcErr(rErr)
		}
		return peerlink.MediaReadRes{Data: buf[:n]}, nil

	case peerlink.MethodMediaClose:
		var req peerlink.MediaCloseReq
		if err := json.Unmarshal(payload, &req); err == nil {
			a.closeMediaHandle(req.HandleID)
		}
		return nil, nil

	default:
		return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("unknown rpc method %q", method)}
	}
}

func (a *Agent) closeMediaHandle(id string) {
	a.stateMu.Lock()
	om, ok := a.media[id]
	if ok {
		delete(a.media, id)
	}
	a.stateMu.Unlock()
	if ok {
		om.close()
	}
}

func (a *Agent) closeExportHandle(id string) {
	a.stateMu.Lock()
	exp, ok := a.exportsIR[id]
	if ok {
		delete(a.exportsIR, id)
	}
	a.stateMu.Unlock()
	if ok && exp != nil {
		exp.mu.Lock()
		exp.closed = true
		exp.data = nil
		exp.mu.Unlock()
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
