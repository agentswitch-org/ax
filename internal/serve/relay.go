package serve

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/build"
	"github.com/agentswitch-org/ax/internal/peerlink"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

type namedPeerCred struct {
	name   string
	digest [32]byte
}

type PeerAuthenticator struct {
	hasShared    bool
	sharedDigest [32]byte
	named        []namedPeerCred
}

func NewPeerAuthenticator(shared string, named map[string]string, reservedSecrets ...string) (*PeerAuthenticator, error) {
	s := strings.TrimSpace(shared)
	reserved := make(map[[32]byte]bool, len(reservedSecrets))
	for _, r := range reservedSecrets {
		if t := strings.TrimSpace(r); t != "" {
			reserved[sha256.Sum256([]byte(t))] = true
		}
	}

	seenDigests := map[[32]byte]string{}
	keys := make([]string, 0, len(named))
	for k := range named {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	creds := make([]namedPeerCred, 0, len(keys))
	seenNames := map[string]bool{}
	for _, k := range keys {
		nk := strings.TrimSpace(k)
		nv := strings.TrimSpace(named[k])
		if !peerlink.ValidPeerName(nk) {
			return nil, fmt.Errorf("invalid peer name %q", k)
		}
		if nv == "" {
			return nil, fmt.Errorf("peer %q has empty token", nk)
		}
		low := strings.ToLower(nk)
		if seenNames[low] {
			return nil, fmt.Errorf("duplicate peer name %q", nk)
		}
		seenNames[low] = true
		d := sha256.Sum256([]byte(nv))
		if reserved[d] {
			return nil, fmt.Errorf("peer %q token must not reuse server API token", nk)
		}
		if prev, dup := seenDigests[d]; dup {
			return nil, fmt.Errorf("peer %q token collides with peer %q", nk, prev)
		}
		seenDigests[d] = nk
		creds = append(creds, namedPeerCred{name: nk, digest: d})
	}

	var pa PeerAuthenticator
	pa.named = creds
	if s != "" {
		d := sha256.Sum256([]byte(s))
		if reserved[d] {
			return nil, fmt.Errorf("shared peer token must not reuse server API token")
		}
		if prev, dup := seenDigests[d]; dup {
			return nil, fmt.Errorf("shared peer token collides with named peer %q", prev)
		}
		pa.hasShared = true
		pa.sharedDigest = d
	}

	if !pa.hasShared && len(pa.named) == 0 {
		return nil, nil
	}
	return &pa, nil
}

func (a *PeerAuthenticator) AuthenticateRequest(r *http.Request) (pinnedName string, shared bool, ok bool) {
	if a == nil || r == nil {
		return "", false, false
	}
	hdr := r.Header.Get("Authorization")
	tok, hasBearer := strings.CutPrefix(hdr, "Bearer ")
	tok = strings.TrimSpace(tok)
	if !hasBearer || tok == "" {
		return "", false, false
	}
	got := sha256.Sum256([]byte(tok))
	matchedName := ""
	matchedNamed := false
	for _, c := range a.named {
		if subtle.ConstantTimeCompare(got[:], c.digest[:]) == 1 {
			matchedName = c.name
			matchedNamed = true
		}
	}
	matchedShared := false
	if a.hasShared && subtle.ConstantTimeCompare(got[:], a.sharedDigest[:]) == 1 {
		matchedShared = true
	}
	if matchedNamed {
		return matchedName, false, true
	}
	if matchedShared {
		return "", true, true
	}
	return "", false, false
}

func (a *PeerAuthenticator) IsNamed(name string) bool {
	if a == nil {
		return false
	}
	for _, c := range a.named {
		if strings.EqualFold(c.name, name) {
			return true
		}
	}
	return false
}

func (s *Server) isSecureOrLoopbackPeerRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.TLS != nil || r.RemoteAddr == "@" {
		return true
	}
	if s.proxy != nil && s.proxy.IsSecureRequest(r) {
		return true
	}
	if addr, ok := parseRemoteAddrIP(r.RemoteAddr); ok && addr.Unmap().IsLoopback() {
		return true
	}
	return false
}

func (s *Server) handlePeerConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.peerAuth == nil {
		s.telemetry.recordAuthFailure("forbidden")
		writeError(w, http.StatusForbidden, "peer relay is not enabled on this server")
		return
	}
	if strings.TrimSpace(r.Header.Get("Origin")) != "" {
		s.telemetry.recordAuthFailure("forbidden")
		writeError(w, http.StatusForbidden, "browser origin rejected on peer relay endpoint")
		return
	}
	if !s.isSecureOrLoopbackPeerRequest(r) {
		s.telemetry.recordAuthFailure("forbidden")
		writeError(w, http.StatusForbidden, "peer relay requires TLS or loopback transport")
		return
	}

	limitKey := "peer:" + s.proxy.ClientIP(r)
	doneLimit, allowed := s.loginLimiter.Acquire(limitKey)
	if !allowed {
		s.telemetry.recordAuthFailure("rate_limited")
		writeError(w, http.StatusTooManyRequests, "too many failed peer authentication attempts")
		return
	}

	pinnedName, isShared, ok := s.peerAuth.AuthenticateRequest(r)
	if !ok {
		doneLimit(true)
		s.telemetry.recordAuthFailure("unauthorized")
		writeError(w, http.StatusUnauthorized, "peer authentication required")
		return
	}
	doneLimit(false)

	upgrader := websocket.Upgrader{
		ReadBufferSize:    8192,
		WriteBufferSize:   16384,
		EnableCompression: true,
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	handshakeConn := peerlink.NewConn(ws, peerlink.Handlers{
		PingEvery: s.pingEvery,
	})
	first, err := handshakeConn.ReadFrame()
	if err != nil || first.Type != peerlink.FrameHello {
		_ = ws.Close()
		return
	}
	var hello peerlink.HelloMsg
	if err := json.Unmarshal(first.Payload, &hello); err != nil || hello.Proto != peerlink.ProtoVersion {
		_ = ws.Close()
		return
	}
	hello.NodeID = strings.TrimSpace(hello.NodeID)
	if hello.NodeID == "" {
		_ = ws.Close()
		return
	}

	assignedName := pinnedName
	if assignedName == "" && isShared {
		cand := strings.TrimSpace(hello.Name)
		if !peerlink.ValidPeerName(cand) || s.peerAuth.IsNamed(cand) {
			_ = ws.Close()
			return
		}
		assignedName = cand
	}
	if !peerlink.ValidPeerName(assignedName) {
		_ = ws.Close()
		return
	}
	pinned := !isShared
	if err := s.svc.PrepareRelayPeer(assignedName, hello.NodeID, pinned); err != nil {
		_ = ws.Close()
		return
	}

	var peerConn *peerlink.Conn
	peerConn = peerlink.NewConn(ws, peerlink.Handlers{
		PingEvery: s.pingEvery,
		OnReport: func(msg peerlink.ReportMsg) {
			s.svc.ApplyRelayReport(assignedName, peerConn, msg.Report)
		},
	})

	welcomePayload, err := json.Marshal(peerlink.WelcomeMsg{
		Proto:         peerlink.ProtoVersion,
		Name:          assignedName,
		ServerNodeID:  s.svc.LocalNodeID(),
		ServerVersion: build.Version,
	})
	if err != nil {
		_ = peerConn.Close()
		return
	}
	if err := peerConn.SendFrame(peerlink.Frame{Type: peerlink.FrameWelcome, Payload: welcomePayload}); err != nil {
		_ = peerConn.Close()
		return
	}

	unregister, err := s.svc.ActivateRelayPeer(assignedName, hello.NodeID, pinned, peerConn, hello.Capability)
	if err != nil {
		_ = peerConn.Close()
		return
	}
	defer unregister()

	logHost := strings.ReplaceAll(strings.ReplaceAll(assignedName, "\n", ""), "\r", "")
	s.logger.Info("peer_connected", "host", logHost)
	defer s.logger.Info("peer_disconnected", "host", logHost)

	_ = peerConn.Run(r.Context())
}

type relayFrameWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *relayFrameWriter) write(kind int, data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return w.conn.WriteMessage(kind, data)
}

func (w *relayFrameWriter) text(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return w.write(websocket.TextMessage, data)
}

func (s *Server) serveRelayPTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	cols := parseRelayUint16Param(r, "cols", 120, 20, 400)
	rows := parseRelayUint16Param(r, "rows", 36, 5, 200)

	upgrader := websocket.Upgrader{
		ReadBufferSize:  8192,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	s.telemetry.streamOpen("terminal")
	s.logger.Debug("stream_open", "kind", "terminal")
	defer func() {
		s.telemetry.streamClose("terminal")
		s.logger.Debug("stream_close", "kind", "terminal")
	}()

	ctx := r.Context()
	writer := &relayFrameWriter{conn: conn}
	id, _ := IdentityFromContext(ctx)
	doneCh := make(chan struct{})
	var closeOnce sync.Once
	stop := func() {
		closeOnce.Do(func() {
			close(doneCh)
			_ = conn.Close()
		})
	}
	unregister := s.cookies.RegisterStream(id.SessionNonce, stop)
	defer func() {
		stop()
		unregister()
	}()

	go func() {
		ticker := time.NewTicker(s.pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				stop()
				return
			case <-doneCh:
				return
			case <-ticker.C:
				if _, ok := s.authenticate(r); !ok || writer.write(websocket.PingMessage, nil) != nil {
					stop()
					return
				}
			}
		}
	}()

	stream, err := s.svc.OpenRelayPTY(ctx, plan, cols, rows)
	if err != nil {
		_ = writer.text(map[string]any{"type": "error", "message": err.Error()})
		return
	}
	defer stream.Close()

	_ = writer.text(map[string]any{
		"type":    "meta",
		"label":   plan.Label,
		"harness": plan.Harness,
		"target":  plan.Target,
		"mode":    plan.Mode,
		"cols":    cols,
		"rows":    rows,
	})

	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		conn.SetReadLimit(1 << 20)
		for {
			mt, payload, rErr := conn.ReadMessage()
			if rErr != nil {
				stream.Close()
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				if len(payload) > 0 {
					if err := stream.Write(payload); err != nil {
						return
					}
				}
			case websocket.TextMessage:
				var msg struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}
				if json.Unmarshal(payload, &msg) == nil && msg.Type == "resize" {
					c := clampRelayUint16(msg.Cols, 20, 400)
					rw := clampRelayUint16(msg.Rows, 5, 200)
					_ = stream.Resize(c, rw)
				}
			}
		}
	}()

	for ev := range stream.Events() {
		if len(ev.Data) > 0 {
			stream.ConsumeBytes(len(ev.Data))
			if err := writer.write(websocket.BinaryMessage, ev.Data); err != nil {
				stop()
				<-readDone
				return
			}
		}
		if ev.Closed {
			if ev.Error != "" {
				_ = writer.text(map[string]any{"type": "error", "message": ev.Error})
			} else {
				_ = writer.text(map[string]any{"type": "exit", "code": ev.ExitCode})
			}
			stop()
			<-readDone
			return
		}
	}
	stop()
	<-readDone
}

func parseRelayUint16Param(r *http.Request, key string, def, lo, hi uint16) uint16 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return clampRelayUint16(v, lo, hi)
}

func clampRelayUint16(v int, lo, hi uint16) uint16 {
	if lo > hi {
		lo, hi = hi, lo
	}
	if v <= int(lo) {
		return lo
	}
	if v >= int(hi) {
		return hi
	}
	if v < 0 {
		return 0
	}
	if v > math.MaxUint16 {
		return math.MaxUint16
	}
	return uint16(v)
}
