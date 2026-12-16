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

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/agentswitch-org/ax/internal/wire"
	"github.com/gorilla/websocket"
)

const (
	maxPendingUploads = 16
	maxOpenMedia      = 16
	reportHeartbeat   = 10 * time.Second
)

type Options struct {
	ServerURL    string
	Name         string
	Token        string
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
	buf       bytes.Buffer
}

type openMedia struct {
	file   *service.MediaFile
	reader io.Reader
}

type Agent struct {
	opts    Options
	wsURL   string
	name    string
	tlsCfg  *tls.Config
	log     io.Writer
	uploads map[string]*pendingUpload
	media   map[string]*openMedia
	stateMu sync.Mutex
	ptys    *ptyManager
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
		return "", fmt.Errorf("invalid server URL %q", raw)
	}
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
		opts:    opts,
		wsURL:   wsURL,
		name:    name,
		tlsCfg:  tlsCfg,
		log:     logOut,
		uploads: map[string]*pendingUpload{},
		media:   map[string]*openMedia{},
		ptys:    newPTYManager(),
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

func (a *Agent) runOnce(ctx context.Context) (bool, error) {
	dialer := a.opts.Dialer
	if dialer == nil {
		dialer = &websocket.Dialer{
			Proxy:            http.ProxyFromEnvironment,
			HandshakeTimeout: 15 * time.Second,
			TLSClientConfig:  a.tlsCfg,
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

	helloCap := wire.Capability{
		AxVersion:   build.Version,
		WireVersion: wire.SchemaVersion,
		OS:          runtime.GOOS,
	}
	hostname, _ := os.Hostname()
	helloRaw, err := json.Marshal(peerlink.HelloMsg{
		Proto:      peerlink.ProtoVersion,
		Name:       a.name,
		NodeID:     a.opts.Service.LocalNodeID(),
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
	fmt.Fprintf(a.log, "ax connect: connected to %s as host %q\n", a.wsURL, welcome.Name)

	go func() {
		rctx, rcancel := context.WithTimeout(sessCtx, 15*time.Second)
		defer rcancel()
		if rep, rErr := a.opts.Service.BuildLocalReport(rctx); rErr == nil {
			_ = conn.SendReport(rep)
		}
	}()

	go a.pushReportsLoop(sessCtx, conn)

	err = conn.Run(sessCtx)
	return true, err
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
		case _, ok := <-evCh:
			if !ok {
				return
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
	a.stateMu.Lock()
	a.uploads = map[string]*pendingUpload{}
	for k, om := range a.media {
		if om != nil && om.file != nil {
			_ = om.file.Close()
		}
		delete(a.media, k)
	}
	a.stateMu.Unlock()
}

func rpcErr(err error) error {
	if err == nil {
		return nil
	}
	code, msg := service.ClassifyServiceErr(err)
	return &peerlink.RPCError{Code: code, Message: msg}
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
		turns, ls, err := svc.TurnsWithStatus(ctx, req.SessionID, req.Limit, req.IncludeTools)
		if err != nil {
			return nil, rpcErr(err)
		}
		resolved := svc.CanonicalSessionKey(req.SessionID)
		if resolved == req.SessionID || strings.Contains(resolved, "/") {
			resolved = ""
		}
		return peerlink.TurnsRes{Turns: turns, LiveStatus: ls, ResolvedID: resolved}, nil

	case peerlink.MethodSend:
		var req peerlink.SendReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		return nil, rpcErr(svc.Send(ctx, service.SendOptions{
			ID:        req.SessionID,
			Text:      req.Text,
			Enter:     req.Enter,
			Interrupt: req.Interrupt,
		}))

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
			Dir:      res.Dir,
			PaneID:   res.PaneID,
			Location: outLoc,
		}, nil

	case peerlink.MethodResume:
		var req peerlink.ResumeReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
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
		return nil, rpcErr(svc.Kill(ctx, req.SessionID))

	case peerlink.MethodSetMeta:
		var req peerlink.SetMetaReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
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

	case peerlink.MethodExportIR:
		var req peerlink.ExportIRReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		conv, err := svc.ExportForkIRLocal(ctx, req.SessionID)
		if err != nil {
			return nil, rpcErr(err)
		}
		return peerlink.ExportIRRes{Conversation: conv}, nil

	case peerlink.MethodImportIR:
		var req peerlink.ImportIRReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		res, err := svc.ImportForkIRLocal(ctx, req)
		return res, rpcErr(err)

	case peerlink.MethodUploadBegin:
		var req peerlink.UploadBeginReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		if req.Size <= 0 || req.Size > service.MaxAttachmentBytes {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("attachment size out of bounds (max %d MiB)", service.MaxAttachmentBytes>>20)}
		}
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
		}
		a.stateMu.Unlock()
		return peerlink.UploadBeginRes{UploadID: id}, nil

	case peerlink.MethodUploadChunk:
		var req peerlink.UploadChunkReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		a.stateMu.Lock()
		up, ok := a.uploads[req.UploadID]
		if !ok {
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeNotFound, Message: "unknown upload id"}
		}
		if int64(up.buf.Len()+len(req.Data)) > service.MaxAttachmentBytes {
			delete(a.uploads, req.UploadID)
			a.stateMu.Unlock()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: fmt.Sprintf("upload exceeds %d MiB limit", service.MaxAttachmentBytes>>20)}
		}
		_, _ = up.buf.Write(req.Data)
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

	case peerlink.MethodMediaOpen:
		var req peerlink.MediaOpenReq
		if err := json.Unmarshal(payload, &req); err != nil {
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: err.Error()}
		}
		mf, err := svc.OpenSessionMediaWithOptions(ctx, req.SessionID, req.Path, service.MediaOpenOptions{
			MetaOnly:   req.MetaOnly,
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
		buf := make([]byte, peerlink.TransferChunkCap)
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
		a.stateMu.Lock()
		if len(a.media) >= maxOpenMedia {
			a.stateMu.Unlock()
			_ = mf.Close()
			return nil, &peerlink.RPCError{Code: peerlink.ErrCodeInvalidInput, Message: "too many concurrent media streams"}
		}
		hid := randHex(12)
		a.media[hid] = &openMedia{file: mf, reader: rdr}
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
		buf := make([]byte, limit)
		n, rErr := io.ReadFull(om.reader, buf)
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
	if ok && om != nil && om.file != nil {
		_ = om.file.Close()
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
