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
	"github.com/agentswitch-org/ax/internal/broker"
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

type pendingBuffer[T any] struct {
	meta      T
	declared  int64
	updatedAt time.Time
	buf       bytes.Buffer
}

type bufferStore[T any] struct {
	mu           sync.Mutex
	items        map[string]*pendingBuffer[T]
	maxCount     int
	maxBytes     int64
	label        string
	sizeLabel    string
	plural       string
	mismatchText string
}

func newBufferStore[T any](maxCount int, maxBytes int64, label, sizeLabel, plural, mismatchText string) *bufferStore[T] {
	return &bufferStore[T]{
		items:        map[string]*pendingBuffer[T]{},
		maxCount:     maxCount,
		maxBytes:     maxBytes,
		label:        label,
		sizeLabel:    sizeLabel,
		plural:       plural,
		mismatchText: mismatchText,
	}
}

func (s *bufferStore[T]) begin(meta T, size int64) (string, error) {
	if size <= 0 || size > s.maxBytes {
		return "", invalidInputErr(fmt.Sprintf("%s size out of bounds (max %d MiB)", s.sizeLabel, s.maxBytes>>20))
	}
	now := time.Now()
	s.sweep(now)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.items) >= s.maxCount {
		return "", invalidInputErr("too many concurrent " + s.plural)
	}
	id := randHex(12)
	s.items[id] = &pendingBuffer[T]{meta: meta, declared: size, updatedAt: now}
	return id, nil
}

func (s *bufferStore[T]) chunk(id string, data []byte) error {
	if len(data) > peerlink.TransferChunkCap {
		return invalidInputErr(s.label + " chunk exceeds limit")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[id]
	if !ok {
		return notFoundErr("unknown " + s.label + " id")
	}
	nextLen := int64(item.buf.Len()) + int64(len(data))
	if nextLen > item.declared || nextLen > s.maxBytes {
		delete(s.items, id)
		return invalidInputErr(s.label + " exceeds declared size")
	}
	_, _ = item.buf.Write(data)
	item.updatedAt = time.Now()
	return nil
}

func (s *bufferStore[T]) take(id string) (*pendingBuffer[T], error) {
	s.mu.Lock()
	item, ok := s.items[id]
	delete(s.items, id)
	s.mu.Unlock()
	if !ok {
		return nil, notFoundErr("unknown " + s.label + " id")
	}
	if int64(item.buf.Len()) != item.declared {
		return nil, invalidInputErr(s.mismatchText)
	}
	return item, nil
}

func (s *bufferStore[T]) abort(id string) {
	s.mu.Lock()
	delete(s.items, id)
	s.mu.Unlock()
}

func (s *bufferStore[T]) sweep(now time.Time) {
	s.mu.Lock()
	for id, item := range s.items {
		if now.Sub(item.updatedAt) > transferIdleTimeout {
			delete(s.items, id)
		}
	}
	s.mu.Unlock()
}

func (s *bufferStore[T]) clear() {
	s.mu.Lock()
	s.items = map[string]*pendingBuffer[T]{}
	s.mu.Unlock()
}

type openStream struct {
	mu        sync.Mutex
	reader    io.Reader
	closer    io.Closer
	closed    bool
	updatedAt time.Time
}

func (os *openStream) close() {
	if os == nil {
		return
	}
	os.mu.Lock()
	if os.closed {
		os.mu.Unlock()
		return
	}
	os.closed = true
	c := os.closer
	os.closer, os.reader = nil, nil
	os.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

type streamStore struct {
	mu       sync.Mutex
	items    map[string]*openStream
	maxCount int
	label    string
	plural   string
}

func newStreamStore(maxCount int, label, plural string) *streamStore {
	return &streamStore{items: map[string]*openStream{}, maxCount: maxCount, label: label, plural: plural}
}

func (s *streamStore) open(r io.Reader, closer io.Closer, firstChunk int) (data []byte, handleID string, eof bool, err error) {
	buf := make([]byte, firstChunk)
	n, rErr := io.ReadFull(r, buf)
	if rErr == io.EOF || rErr == io.ErrUnexpectedEOF {
		if closer != nil {
			_ = closer.Close()
		}
		return buf[:n], "", true, nil
	}
	if rErr != nil {
		if closer != nil {
			_ = closer.Close()
		}
		return nil, "", false, rpcErr(rErr)
	}
	now := time.Now()
	s.sweep(now)
	s.mu.Lock()
	if len(s.items) >= s.maxCount {
		s.mu.Unlock()
		if closer != nil {
			_ = closer.Close()
		}
		return nil, "", false, invalidInputErr("too many concurrent " + s.plural)
	}
	hid := randHex(12)
	s.items[hid] = &openStream{reader: r, closer: closer, updatedAt: now}
	s.mu.Unlock()
	return buf[:n], hid, false, nil
}

func (s *streamStore) read(id string, limit int) (data []byte, eof bool, err error) {
	s.mu.Lock()
	st, ok := s.items[id]
	s.mu.Unlock()
	if !ok {
		return nil, false, notFoundErr("unknown " + s.label + " handle")
	}
	st.mu.Lock()
	if st.closed || st.reader == nil {
		st.mu.Unlock()
		return nil, false, notFoundErr(s.label + " handle closed")
	}
	st.updatedAt = time.Now()
	buf := make([]byte, clampChunkLimit(limit))
	n, rErr := io.ReadFull(st.reader, buf)
	atEnd := rErr == io.EOF || rErr == io.ErrUnexpectedEOF
	if !atEnd && rErr == nil {
		if br, ok := st.reader.(*bytes.Reader); ok && br.Len() == 0 {
			atEnd = true
		}
	}
	st.mu.Unlock()
	if atEnd {
		s.close(id)
		return buf[:n], true, nil
	}
	if rErr != nil {
		s.close(id)
		return nil, false, rpcErr(rErr)
	}
	return buf[:n], false, nil
}

func (s *streamStore) close(id string) {
	s.mu.Lock()
	st := s.items[id]
	delete(s.items, id)
	s.mu.Unlock()
	st.close()
}

func (s *streamStore) sweep(now time.Time) {
	var expired []*openStream
	s.mu.Lock()
	for id, st := range s.items {
		st.mu.Lock()
		stale := now.Sub(st.updatedAt) > transferIdleTimeout
		st.mu.Unlock()
		if stale {
			delete(s.items, id)
			expired = append(expired, st)
		}
	}
	s.mu.Unlock()
	for _, st := range expired {
		st.close()
	}
}

func (s *streamStore) clear() {
	s.mu.Lock()
	all := s.items
	s.items = map[string]*openStream{}
	s.mu.Unlock()
	for _, st := range all {
		st.close()
	}
}

type Agent struct {
	opts      Options
	wsURL     string
	name      string
	tlsCfg    *tls.Config
	log       io.Writer
	uploads   *bufferStore[peerlink.UploadBeginReq]
	importsIR *bufferStore[peerlink.ImportIRBeginReq]
	media     *streamStore
	exportsIR *streamStore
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
		uploads:   newBufferStore[peerlink.UploadBeginReq](maxPendingUploads, service.MaxAttachmentBytes, "upload", "attachment", "uploads", "upload byte count does not match declared size"),
		importsIR: newBufferStore[peerlink.ImportIRBeginReq](maxPendingIR, maxForkIRTransfer, "fork transfer", "fork transfer", "fork imports", "fork transfer size mismatch"),
		media:     newStreamStore(maxOpenMedia, "media", "media streams"),
		exportsIR: newStreamStore(maxPendingIR, "export", "fork exports"),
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
	peerCaps, err := a.opts.Service.PeerPolicyCapabilities()
	if err != nil {
		return false, fmt.Errorf("invalid peer_policy: %w", err)
	}
	helloCap := wire.Capability{
		AxVersion:       build.Version,
		WireVersion:     wire.SchemaVersion,
		OS:              runtime.GOOS,
		LocalFork:       true,
		StrictFork:      true,
		AgentFeed:       broker.Available(),
		StageDraft:      broker.Available(),
		RemoteLocations: peerCaps.Has(service.ScopeLocationWrite),
		RemoteAXQL:      true,
		AXQLSchema:      wire.AXQLSchemaVersion,
		PeerScopes:      peerCaps.Scopes(),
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
	a.uploads.sweep(now)
	a.importsIR.sweep(now)
	a.exportsIR.sweep(now)
	a.media.sweep(now)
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

func (a *Agent) cleanupSessionState() {
	a.ptys.closeAll()
	a.uploads.clear()
	a.importsIR.clear()
	a.exportsIR.clear()
	a.media.clear()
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

func invalidInputErr(msg string) error {
	return &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: msg}
}

func notFoundErr(msg string) error {
	return &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: msg}
}

func decodeRPC[T any](payload json.RawMessage) (T, error) {
	var req T
	if err := json.Unmarshal(payload, &req); err != nil {
		return req, invalidInputErr(err.Error())
	}
	return req, nil
}

func rpcCall[Req any](fn func(*Agent, context.Context, Req) (any, error)) rpcHandler {
	return func(a *Agent, ctx context.Context, payload json.RawMessage) (any, error) {
		req, err := decodeRPC[Req](payload)
		if err != nil {
			return nil, err
		}
		return fn(a, ctx, req)
	}
}

func rpcSessionCall[Req any](sessionID func(Req) string, fn func(*Agent, context.Context, Req) (any, error)) rpcHandler {
	return rpcCall(func(a *Agent, ctx context.Context, req Req) (any, error) {
		if err := validateLocalSessionID(sessionID(req), false); err != nil {
			return nil, err
		}
		return fn(a, ctx, req)
	})
}

func toServiceLocation(loc *peerlink.TargetLocation) *service.TargetLocation {
	if loc == nil {
		return nil
	}
	v := service.TargetLocation(*loc)
	return &v
}

func toPeerLocation(loc *service.TargetLocation) *peerlink.TargetLocation {
	if loc == nil {
		return nil
	}
	v := peerlink.TargetLocation(*loc)
	return &v
}

func rpcIgnoreErr[Req any](fn func(*Agent, Req)) rpcHandler {
	return func(a *Agent, _ context.Context, payload json.RawMessage) (any, error) {
		if req, err := decodeRPC[Req](payload); err == nil {
			fn(a, req)
		}
		return nil, nil
	}
}

func clampChunkLimit(limit int) int {
	if limit <= 0 || limit > peerlink.TransferChunkCap {
		return peerlink.TransferChunkCap
	}
	return limit
}

func clampByteRange(start, end, size int64) (int64, int64, bool) {
	start = max(start, 0)
	if end < 0 || end >= size {
		end = size - 1
	}
	return start, end, start <= end && start < size
}

type rpcHandler func(*Agent, context.Context, json.RawMessage) (any, error)

var rpcDispatch = map[string]rpcHandler{
	peerlink.MethodReport: func(a *Agent, ctx context.Context, _ json.RawMessage) (any, error) {
		rep, err := a.opts.Service.BuildLocalReport(ctx)
		return rep, rpcErr(err)
	},
	peerlink.MethodAgentFeed: func(a *Agent, ctx context.Context, payload json.RawMessage) (any, error) {
		req, err := decodeRPC[peerlink.AgentFeedReq](payload)
		if err != nil {
			return nil, invalidInputErr("invalid feed request")
		}
		res, err := service.ReadLocalAgentFeed(ctx, req)
		return res, rpcErr(err)
	},
	peerlink.MethodTurns: rpcSessionCall(func(r peerlink.TurnsReq) string { return r.SessionID }, (*Agent).rpcTurns),
	peerlink.MethodStageDraft: func(a *Agent, ctx context.Context, payload json.RawMessage) (any, error) {
		opts, err := decodeRPC[service.SendOptions](payload)
		if err != nil || opts.RunID == "" || opts.Enter || opts.Interrupt {
			return nil, rpcErr(service.ErrInvalidInput)
		}
		if err := validateLocalSessionID(opts.ID, false); err != nil {
			return nil, err
		}
		return nil, rpcErr(a.opts.Service.Send(ctx, opts))
	},
	peerlink.MethodSend:         (*Agent).rpcSend,
	peerlink.MethodLocation:     rpcLocationHandler(peerlink.MethodLocation),
	peerlink.MethodTernLocation: rpcLocationHandler(peerlink.MethodTernLocation),
	peerlink.MethodRexLocation:  rpcLocationHandler(peerlink.MethodRexLocation),
	peerlink.MethodAXQL:         rpcCall((*Agent).rpcAXQL),
	peerlink.MethodLaunch:       rpcCall((*Agent).rpcLaunch),
	peerlink.MethodResume: rpcSessionCall(func(r peerlink.ResumeReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.ResumeReq) (any, error) {
		return nil, rpcErr(a.opts.Service.Resume(ctx, service.ResumeOptions{
			ID: req.SessionID, Model: req.Model, Yolo: req.Yolo, Args: req.Args, Target: req.Target,
			Location: toServiceLocation(req.Location), NoFocus: req.NoFocus, RestoreTarget: req.RestoreTarget,
		}))
	}),
	peerlink.MethodStartTerminal: rpcSessionCall(func(r service.TerminalStart) string { return r.SessionID }, func(a *Agent, ctx context.Context, req service.TerminalStart) (any, error) {
		started, err := a.opts.Service.StartTerminal(ctx, req)
		return started, rpcErr(err)
	}),
	peerlink.MethodControlRun: rpcSessionCall(func(r service.RunControl) string { return r.SessionID }, func(a *Agent, ctx context.Context, req service.RunControl) (any, error) {
		return nil, rpcErr(a.opts.Service.ControlRun(ctx, req))
	}),
	peerlink.MethodKill: rpcSessionCall(func(r peerlink.KillReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.KillReq) (any, error) {
		return nil, rpcErr(a.opts.Service.Kill(ctx, req.SessionID))
	}),
	peerlink.MethodSetMeta: rpcSessionCall(func(r peerlink.SetMetaReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.SetMetaReq) (any, error) {
		return nil, rpcErr(a.opts.Service.UpdateMeta(ctx, req.SessionID, service.MetaPatch{
			Name: req.Name, Group: req.Group, AddLabels: req.AddLabels, RemoveLabels: req.RemoveLabels, Archived: req.Archived,
		}))
	}),
	peerlink.MethodSetPermissions: rpcSessionCall(func(r peerlink.SetPermissionsReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.SetPermissionsReq) (any, error) {
		return nil, rpcErr(a.opts.Service.SetPermissions(ctx, req.SessionID, req.Mode))
	}),
	peerlink.MethodHistoryPage: rpcSessionCall(func(r peerlink.HistoryReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.HistoryReq) (any, error) {
		page, err := a.opts.Service.LocalHistoryPage(ctx, req)
		return page, rpcErr(err)
	}),
	peerlink.MethodSearch: rpcCall((*Agent).rpcSearch),
	peerlink.MethodCheck: func(a *Agent, ctx context.Context, _ json.RawMessage) (any, error) {
		res, err := a.opts.Service.CheckHost(ctx, "local")
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.CheckRes{
			NodeID: res.NodeID, OS: res.OS, Shell: res.Shell, Home: res.Home, Harnesses: res.Harnesses,
			RecentDirs: res.RecentDirs, RecentDirsByHarness: res.RecentDirsByHarness, RecentModelsByHarness: res.RecentModelsByHarness,
		}, nil
	},
	peerlink.MethodDirs: rpcCall(func(a *Agent, ctx context.Context, req peerlink.DirsReq) (any, error) {
		res, err := a.opts.Service.BrowseHostDirs(ctx, "local", req.Prefix)
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.DirsRes{Home: res.Home, Prefix: res.Prefix, Exists: res.Exists, Dirs: res.Dirs, RecentDirs: res.RecentDirs}, nil
	}),
	peerlink.MethodForkLocal: rpcSessionCall(func(r peerlink.ForkLocalReq) string { return r.SessionID }, (*Agent).rpcForkLocal),
	peerlink.MethodExportIR: rpcSessionCall(func(r peerlink.ExportIRReq) string { return r.SessionID }, func(a *Agent, ctx context.Context, req peerlink.ExportIRReq) (any, error) {
		conv, err := a.opts.Service.ExportForkIRLocal(ctx, req.SessionID, "")
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.ExportIRRes{Conversation: conv}, nil
	}),
	peerlink.MethodExportIRBegin: rpcSessionCall(func(r peerlink.ExportIRReq) string { return r.SessionID }, (*Agent).rpcExportIRBegin),
	peerlink.MethodExportIRChunk: rpcCall(func(a *Agent, _ context.Context, req peerlink.ExportIRChunkReq) (any, error) {
		data, eof, err := a.exportsIR.read(req.HandleID, req.Limit)
		return peerlink.ExportIRChunkRes{Data: data, EOF: eof}, err
	}),
	peerlink.MethodExportIRClose: rpcIgnoreErr(func(a *Agent, req peerlink.ExportIRCloseReq) { a.exportsIR.close(req.HandleID) }),
	peerlink.MethodImportIR: rpcCall(func(a *Agent, ctx context.Context, req peerlink.ImportIRReq) (any, error) {
		res, err := a.opts.Service.ImportForkIRLocal(ctx, req)
		return res, rpcErr(err)
	}),
	peerlink.MethodImportIRBegin: rpcCall(func(a *Agent, _ context.Context, req peerlink.ImportIRBeginReq) (any, error) {
		id, err := a.importsIR.begin(req, req.Size)
		return peerlink.ImportIRBeginRes{TransferID: id}, err
	}),
	peerlink.MethodImportIRChunk: rpcCall(func(a *Agent, _ context.Context, req peerlink.ImportIRChunkReq) (any, error) {
		return nil, a.importsIR.chunk(req.TransferID, req.Data)
	}),
	peerlink.MethodImportIRCommit: rpcCall((*Agent).rpcImportIRCommit),
	peerlink.MethodImportIRAbort:  rpcIgnoreErr(func(a *Agent, req peerlink.ImportIRAbortReq) { a.importsIR.abort(req.TransferID) }),
	peerlink.MethodUploadBegin:    rpcCall((*Agent).rpcUploadBegin),
	peerlink.MethodUploadChunk: rpcCall(func(a *Agent, _ context.Context, req peerlink.UploadChunkReq) (any, error) {
		return nil, a.uploads.chunk(req.UploadID, req.Data)
	}),
	peerlink.MethodUploadCommit: rpcCall((*Agent).rpcUploadCommit),
	peerlink.MethodUploadAbort:  rpcIgnoreErr(func(a *Agent, req peerlink.UploadAbortReq) { a.uploads.abort(req.UploadID) }),
	peerlink.MethodMediaOpen:    rpcSessionCall(func(r peerlink.MediaOpenReq) string { return r.SessionID }, (*Agent).rpcMediaOpen),
	peerlink.MethodMediaRead: rpcCall(func(a *Agent, _ context.Context, req peerlink.MediaReadReq) (any, error) {
		data, eof, err := a.media.read(req.HandleID, req.Limit)
		return peerlink.MediaReadRes{Data: data, EOF: eof}, err
	}),
	peerlink.MethodMediaClose: rpcIgnoreErr(func(a *Agent, req peerlink.MediaCloseReq) { a.media.close(req.HandleID) }),
}

func rpcLocationHandler(method string) rpcHandler {
	return rpcCall(func(a *Agent, ctx context.Context, req peerlink.LocationReq) (any, error) {
		res, err := a.opts.Service.LocalRelayLocation(ctx, method, req)
		return res, rpcErr(err)
	})
}

func (a *Agent) rpcAXQL(ctx context.Context, req peerlink.AXQLReq) (any, error) {
	res, err := a.opts.Service.LocalPeerAXQL(ctx, req)
	return res, rpcErr(err)
}

func (a *Agent) handleRPC(ctx context.Context, method string, payload json.RawMessage) (any, error) {
	handler, ok := rpcDispatch[method]
	if !ok {
		return nil, invalidInputErr(fmt.Sprintf("unknown rpc method %q", method))
	}
	if err := a.checkPeerPolicy(method, payload); err != nil {
		return nil, err
	}
	return handler(a, ctx, payload)
}

func checkPTYOpenPolicy(svc *service.Service, req peerlink.PTYOpenReq) error {
	if svc == nil {
		return errors.New("forbidden: service unavailable")
	}
	peerCaps, err := svc.PeerPolicyCapabilities()
	if err != nil {
		return fmt.Errorf("forbidden: invalid peer_policy: %v", err)
	}
	if !peerCaps.Has(service.ScopeSessionInteract) {
		return fmt.Errorf("forbidden: peer policy denies %s", service.ScopeSessionInteract)
	}
	if !req.AttachOnly && !peerCaps.Has(service.ScopeSessionLifecycle) {
		return fmt.Errorf("forbidden: peer policy denies %s", service.ScopeSessionLifecycle)
	}
	return nil
}

func checkPTYPlanPolicy(svc *service.Service, plan service.TerminalPlan) error {
	if !plan.NeedsTmuxResume && !plan.Options.Resume {
		return nil
	}
	if svc == nil {
		return errors.New("forbidden: service unavailable")
	}
	peerCaps, err := svc.PeerPolicyCapabilities()
	if err != nil {
		return fmt.Errorf("forbidden: invalid peer_policy: %v", err)
	}
	if !peerCaps.Has(service.ScopeSessionLifecycle) {
		return fmt.Errorf("forbidden: peer policy denies %s", service.ScopeSessionLifecycle)
	}
	return nil
}

func (a *Agent) checkPeerPolicy(method string, payload json.RawMessage) error {
	peerCaps, err := a.opts.Service.PeerPolicyCapabilities()
	if err != nil {
		return &peerlink.RPCError{
			Code:    peerlink.ErrCodeForbidden,
			Message: fmt.Sprintf("invalid peer_policy: %v", err),
		}
	}
	requireScope := func(scope string) error {
		if !peerCaps.Has(scope) {
			return &peerlink.RPCError{
				Code:    peerlink.ErrCodeForbidden,
				Message: fmt.Sprintf("peer policy denies %s (method %s)", scope, method),
			}
		}
		return nil
	}

	switch method {
	case peerlink.MethodSetMeta:
		return requireScope(service.ScopeMetadataWrite)
	case peerlink.MethodSend:
		if err := requireScope(service.ScopeSessionInteract); err != nil {
			return err
		}
		var probe struct {
			ResumeIfStopped bool `json:"resume_if_stopped"`
		}
		if err := json.Unmarshal(payload, &probe); err != nil {
			return invalidInputErr("invalid send request")
		}
		if probe.ResumeIfStopped {
			return requireScope(service.ScopeSessionLifecycle)
		}
		return nil
	case peerlink.MethodControlRun:
		var probe struct {
			SessionID string `json:"session_id"`
			Action    string `json:"action"`
		}
		if err := json.Unmarshal(payload, &probe); err != nil {
			if !peerCaps.Has(service.ScopeSessionInteract) && !peerCaps.Has(service.ScopeSessionLifecycle) {
				return requireScope(service.ScopeSessionLifecycle)
			}
			return invalidInputErr("invalid run control request")
		}
		switch probe.Action {
		case "stop":
			return requireScope(service.ScopeSessionLifecycle)
		case "permissions":
			return requireScope(service.ScopeSessionInteract)
		default:
			if !peerCaps.Has(service.ScopeSessionInteract) && !peerCaps.Has(service.ScopeSessionLifecycle) {
				return requireScope(service.ScopeSessionLifecycle)
			}
			if err := validateLocalSessionID(probe.SessionID, false); err != nil {
				return err
			}
			return invalidInputErr("unknown run control action")
		}
	case peerlink.MethodStageDraft, peerlink.MethodSetPermissions,
		peerlink.MethodUploadBegin, peerlink.MethodUploadChunk, peerlink.MethodUploadCommit:
		return requireScope(service.ScopeSessionInteract)
	case peerlink.MethodLaunch, peerlink.MethodResume, peerlink.MethodStartTerminal, peerlink.MethodKill,
		peerlink.MethodForkLocal, peerlink.MethodImportIR, peerlink.MethodImportIRBegin,
		peerlink.MethodImportIRChunk, peerlink.MethodImportIRCommit:
		return requireScope(service.ScopeSessionLifecycle)
	case peerlink.MethodTernLocation, peerlink.MethodRexLocation, peerlink.MethodLocation:
		var probe struct {
			Verb string `json:"verb"`
		}
		if err := json.Unmarshal(payload, &probe); err != nil {
			if !peerCaps.Has(service.ScopeLocationWrite) && !peerCaps.Has(service.ScopeSessionInteract) {
				return requireScope(service.ScopeLocationWrite)
			}
			return invalidInputErr("invalid location request")
		}
		verb := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(probe.Verb)), "native-")
		if verb == "focus" || verb == "focus-session" {
			return requireScope(service.ScopeSessionInteract)
		}
		return requireScope(service.ScopeLocationWrite)
	case peerlink.MethodAXQL:
		// MethodAXQL enforces peerCaps intersected with caller scopes inside
		// LocalPeerAXQL so SELECT remains allowed under read-only policy and
		// write denials return structured AXQLErrReadOnly payloads.
		return nil
	default:
		return requireScope(service.ScopeRead)
	}
}

func (a *Agent) rpcTurns(ctx context.Context, req peerlink.TurnsReq) (any, error) {
	turns, ls, resolved, err := a.opts.Service.ReadRecentTurns(ctx, req.SessionID, service.TurnOptions{
		Limit: req.Limit, IncludeTools: req.IncludeTools, IncludeStatus: !req.HistoryOnly, TraceSummary: req.TraceSummary,
		Watch: req.Watch,
	})
	if err != nil {
		return nil, rpcErr(err)
	}
	if strings.Contains(resolved, "/") {
		return nil, rpcErr(service.ErrNotFound)
	}
	res := peerlink.TurnsRes{Turns: turns, LiveStatus: ls, ResolvedID: resolved}
	res.OmitKnownPrefix(req.KnownTurns)
	return res, nil
}

func (a *Agent) rpcSend(ctx context.Context, payload json.RawMessage) (any, error) {
	type sendEnvelope struct {
		peerlink.SendReq
		RunID json.RawMessage `json:"run_id"`
	}
	req, err := decodeRPC[sendEnvelope](payload)
	if err != nil || req.RunID != nil {
		return nil, rpcErr(service.ErrInvalidInput)
	}
	if err := validateLocalSessionID(req.SessionID, false); err != nil {
		return nil, err
	}
	sendErr := a.opts.Service.Send(ctx, service.SendOptions{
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
}

func (a *Agent) rpcLaunch(ctx context.Context, req peerlink.LaunchReq) (any, error) {
	res, err := a.opts.Service.Launch(ctx, service.LaunchOptions{
		Harness: req.Harness, Dir: req.Dir, Model: req.Model, Yolo: req.Yolo, Args: req.Args,
		Target: req.Target, Location: toServiceLocation(req.Location), Focus: req.Focus,
	})
	if err != nil {
		return nil, rpcErr(err)
	}
	return peerlink.LaunchRes{
		ID: res.ID, Harness: res.Harness, Format: res.Format, Dir: res.Dir, PaneID: res.PaneID,
		ManagedLaunchID: res.ManagedLaunchID, ManagedRunID: res.ManagedRunID,
		Location: toPeerLocation(res.Location),
	}, nil
}

func (a *Agent) rpcSearch(ctx context.Context, req peerlink.SearchReq) (any, error) {
	hits, err := a.opts.Service.Search(ctx, req.Query, req.Limit)
	if err != nil {
		return nil, rpcErr(err)
	}
	out := make([]peerlink.SearchHit, 0, len(hits))
	for _, h := range hits {
		if h.Host != "" {
			continue
		}
		out = append(out, peerlink.SearchHit{
			ID: h.ID, Harness: h.Harness, Title: h.Title, Name: h.Name, Dir: h.Dir, Matches: h.Matches, Lines: h.Lines,
		})
	}
	return peerlink.SearchRes{Hits: out}, nil
}

func (a *Agent) exportForkIRBytes(ctx context.Context, sessionID, destHarness string) (convert.Conversation, []byte, error) {
	conv, err := a.opts.Service.ExportForkIRLocal(ctx, sessionID, destHarness)
	if err != nil {
		return convert.Conversation{}, nil, rpcErr(err)
	}
	// Keep the transfer limit even though no transcript crosses the link.
	raw, err := json.Marshal(conv)
	if err != nil {
		return convert.Conversation{}, nil, rpcErr(err)
	}
	if len(raw) > maxForkIRTransfer {
		return convert.Conversation{}, nil, invalidInputErr(fmt.Sprintf("transcript exceeds %d MiB fork limit", maxForkIRTransfer>>20))
	}
	return conv, raw, nil
}

func (a *Agent) rpcForkLocal(ctx context.Context, req peerlink.ForkLocalReq) (any, error) {
	conv, _, err := a.exportForkIRBytes(ctx, req.SessionID, req.Destination.Harness)
	if err != nil {
		return nil, err
	}
	res, err := a.opts.Service.ImportForkIRLocal(ctx, req.Destination.WithConversation(conv))
	return res, rpcErr(err)
}

func (a *Agent) rpcExportIRBegin(ctx context.Context, req peerlink.ExportIRReq) (any, error) {
	_, raw, err := a.exportForkIRBytes(ctx, req.SessionID, "")
	if err != nil {
		return nil, err
	}
	if len(raw) <= peerlink.TransferChunkCap {
		return peerlink.ExportIRBeginRes{Size: int64(len(raw)), Data: raw, EOF: true}, nil
	}
	data, hid, eof, err := a.exportsIR.open(bytes.NewReader(raw), nil, peerlink.TransferChunkCap)
	if err != nil {
		return nil, err
	}
	return peerlink.ExportIRBeginRes{HandleID: hid, Size: int64(len(raw)), Data: data, EOF: eof}, nil
}

func (a *Agent) rpcImportIRCommit(ctx context.Context, req peerlink.ImportIRCommitReq) (any, error) {
	imp, err := a.importsIR.take(req.TransferID)
	if err != nil {
		return nil, err
	}
	conv, err := decodeRPC[convert.Conversation](imp.buf.Bytes())
	if err != nil {
		return nil, err
	}
	res, err := a.opts.Service.ImportForkIRLocal(ctx, imp.meta.WithConversation(conv))
	return res, rpcErr(err)
}

func (a *Agent) rpcUploadBegin(_ context.Context, req peerlink.UploadBeginReq) (any, error) {
	if err := validateLocalSessionID(req.SessionID, true); err != nil {
		return nil, err
	}
	id, err := a.uploads.begin(req, req.Size)
	return peerlink.UploadBeginRes{UploadID: id}, err
}

func (a *Agent) rpcUploadCommit(ctx context.Context, req peerlink.UploadCommitReq) (any, error) {
	up, err := a.uploads.take(req.UploadID)
	if err != nil {
		return nil, err
	}
	saved, err := a.opts.Service.SaveSessionAttachments(ctx, up.meta.SessionID, []service.AttachmentUpload{{
		Name: up.meta.Name, MIME: up.meta.MIME, Data: up.buf.Bytes(),
	}})
	if err != nil {
		return nil, rpcErr(err)
	}
	if len(saved) == 0 {
		return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInternal, Message: "attachment not saved"}
	}
	return peerlink.AttachmentResult(saved[0]), nil
}

func (a *Agent) rpcMediaOpen(ctx context.Context, req peerlink.MediaOpenReq) (any, error) {
	mf, err := a.opts.Service.OpenSessionMediaWithOptions(ctx, req.SessionID, req.Path, service.MediaOpenOptions{
		MetaOnly: req.MetaOnly, Thumbnail: req.Thumbnail, HasRange: req.HasRange, RangeStart: req.RangeStart, RangeEnd: req.RangeEnd,
	})
	if err != nil {
		return nil, rpcErr(err)
	}
	res := peerlink.MediaOpenRes{
		Name: mf.Name, ContentType: mf.ContentType, Kind: mf.Kind, ModTime: mf.ModTime, Size: mf.Size,
	}
	if req.MetaOnly {
		_ = mf.Close()
		res.EOF = true
		return res, nil
	}
	rdr := mediaReaderForOpen(mf, req)
	if rdr == nil {
		_ = mf.Close()
		res.EOF = true
		return res, nil
	}
	chunkSize := peerlink.TransferChunkCap
	if req.Thumbnail || mf.Kind == "video" {
		chunkSize = peerlink.MediaChunkSize
	}
	res.Data, res.HandleID, res.EOF, err = a.media.open(rdr, mf, chunkSize)
	if err != nil {
		return nil, err
	}
	return res, nil
}

func mediaReaderForOpen(mf *service.MediaFile, req peerlink.MediaOpenReq) io.Reader {
	switch {
	case mf.Reader != nil:
		return mf.Reader
	case len(mf.Data) > 0:
		data := mf.Data
		if req.HasRange {
			start, end, ok := clampByteRange(req.RangeStart, req.RangeEnd, int64(len(data)))
			if !ok {
				data = nil
			} else {
				data = data[start : end+1]
			}
		}
		return bytes.NewReader(data)
	case mf.File != nil:
		if req.HasRange && mf.Size > 0 {
			start, end, ok := clampByteRange(req.RangeStart, req.RangeEnd, mf.Size)
			if !ok {
				return nil
			}
			return io.NewSectionReader(mf.File, start, end-start+1)
		}
		return mf.File
	default:
		return nil
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
