package serve

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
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
	keys := slices.Sorted(maps.Keys(named))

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
	var peerConn *peerlink.Conn
	peerConn = peerlink.NewConn(ws, peerlink.Handlers{
		PingEvery: s.pingEvery,
		OnReport: func(msg peerlink.ReportMsg) {
			s.svc.ApplyRelayReport(assignedName, peerConn, msg.Report)
		},
		OnTurnsChanged: func(id string) {
			s.svc.RelayTurnsChanged(assignedName, peerConn, id)
		},
	})

	unregister, err := peerConn.Welcome(peerlink.WelcomeMsg{
		Proto:         peerlink.ProtoVersion,
		Name:          assignedName,
		ServerNodeID:  s.svc.LocalNodeID(),
		ServerVersion: build.Version,
	}, func() (func(), error) {
		return s.svc.ActivateRelayPeer(assignedName, hello.NodeID, pinned, peerConn, hello.Capability)
	})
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

func (s *Server) serveRelayPTYWebSocket(w http.ResponseWriter, r *http.Request, plan service.TerminalPlan) {
	cols := parseRelayUint16Param(r, "cols", 120, 20, 400)
	rows := parseRelayUint16Param(r, "rows", 36, 5, 200)

	ws := s.openPlannedTerminal(w, r, &plan)
	if ws == nil {
		return
	}
	defer ws.close()
	ctx, conn, writer := ws.ctx, ws.conn, ws.writer
	stream, err := s.svc.OpenRelayPTY(ctx, plan, cols, rows)
	if err != nil {
		_ = writer.errMsg(err.Error())
		return
	}
	defer stream.Close()

	// Managed connectors acknowledge only after the generation-pinned
	// broker connection succeeds. Legacy connectors send no ready frame.
	var ready atomic.Bool
	ready.Store(plan.RunID == "")
	if ready.Load() && writer.text(terminalMeta(plan, cols, rows)) != nil {
		return
	}

	// Never forward even an eager client's input to a legacy connector
	// which has not acknowledged the pinned run.
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		defer stream.Close()
		conn.SetReadLimit(1 << 20)
		for {
			ev, rErr := readTerminalInput(conn)
			if rErr != nil || !ready.Load() {
				return
			}
			if ev.Cols != 0 {
				if err := stream.Resize(ev.Cols, ev.Rows); err != nil {
					return
				}
			} else if err := stream.Write(ev.Data); err != nil {
				return
			}
		}
	}()

	for ev := range stream.Events() {
		if ev.Ready {
			if plan.RunID == "" {
				_ = writer.errMsg("select the current managed Session and run")
				break
			}
			if !ready.Load() {
				ready.Store(true)
				if writer.text(terminalMeta(plan, cols, rows)) != nil {
					break
				}
			}
		}
		if len(ev.Data) > 0 {
			if !ready.Load() {
				_ = writer.errMsg("peer did not confirm managed terminal")
				break
			}
			stream.ConsumeBytes(len(ev.Data))
			if err := writer.write(websocket.BinaryMessage, ev.Data); err != nil {
				ws.stop()
				<-readDone
				return
			}
		}
		if ev.Closed {
			if ev.Error != "" {
				_ = writer.errMsg(ev.Error)
			} else {
				_ = writer.exit(ev.ExitCode)
			}
			break
		}
	}
	ws.stop()
	<-readDone
}
