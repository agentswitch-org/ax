package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/caller"
	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

type targetControlReq struct {
	ClientID string                       `json:"client_id,omitempty"`
	ReqID    int64                        `json:"req_id"`
	Op       string                       `json:"op"`
	Action   *service.TargetActionOptions `json:"action,omitempty"`
	Location *service.TargetLocation      `json:"location,omitempty"`
}

type targetControlResp struct {
	ReqID  int64                 `json:"req_id"`
	OK     bool                  `json:"ok"`
	Layout *service.TargetLayout `json:"layout,omitempty"`
	Error  string                `json:"error,omitempty"`
}

func (s *Server) dispatchTargetControlMessage(ctx context.Context, raw []byte) targetControlResp {
	var req targetControlReq
	if err := json.Unmarshal(raw, &req); err != nil {
		return targetControlResp{OK: false, Error: "invalid control payload"}
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	switch req.Op {
	case "action":
		if req.Action == nil {
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: "missing action payload"}
		}
		caps, ok := service.CapabilitiesFromContext(rctx)
		if !ok {
			if id, idOK := IdentityFromContext(rctx); idOK {
				caps = s.effectiveCapabilities(id)
			} else {
				caps = s.caps
			}
		}
		scopes, validAction := service.TargetActionRequiredScopes(*req.Action)
		if !validAction {
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: "unknown target action"}
		}
		for _, scope := range scopes {
			if !caps.Has(scope) {
				s.telemetry.recordAuthFailure("forbidden")
				return targetControlResp{ReqID: req.ReqID, OK: false, Error: "forbidden: requires " + scope + " scope"}
			}
		}
		if (strings.Contains(req.Action.SessionID, "/") || s.locationIsRemote(rctx, req.Action.Location.ToMux())) && !caps.Has(service.ScopeRemoteWrite) {
			s.telemetry.recordAuthFailure("forbidden")
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: "forbidden: requires " + service.ScopeRemoteWrite + " scope"}
		}
		lay, err := s.svc.TargetAction(caller.HTTP(rctx, req.ClientID), *req.Action)
		if err != nil {
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: err.Error()}
		}
		return targetControlResp{ReqID: req.ReqID, OK: true, Layout: &lay}
	case "layout":
		if req.Location == nil {
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: "missing location payload"}
		}
		lay, err := s.svc.TargetLayout(rctx, req.Location.ToMux())
		if err != nil {
			return targetControlResp{ReqID: req.ReqID, OK: false, Error: err.Error()}
		}
		return targetControlResp{ReqID: req.ReqID, OK: true, Layout: &lay}
	default:
		return targetControlResp{ReqID: req.ReqID, OK: false, Error: "unknown control op"}
	}
}

func (s *Server) handleTargetControl(w http.ResponseWriter, r *http.Request) {
	caps := s.callerCapabilities(r)
	if !caps.Has(service.ScopeSessionInteract) {
		id, _ := IdentityFromContext(r.Context())
		if s.readOnly || id.ReadOnly {
			writeError(w, http.StatusForbidden, "server is running in read-only mode")
		} else {
			writeError(w, http.StatusForbidden, "forbidden: requires "+service.ScopeSessionInteract+" scope")
		}
		return
	}
	if !s.sameOrigin(r) {
		writeError(w, http.StatusForbidden, "cross-origin control request rejected")
		return
	}
	upgrader := websocket.Upgrader{
		ReadBufferSize:  4096,
		WriteBufferSize: 16384,
		CheckOrigin:     s.sameOrigin,
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(64 * 1024)
	ctx, cancel, cleanup := s.registerStreamCtx(r)
	defer cleanup()
	context.AfterFunc(ctx, func() { _ = conn.Close() })
	if ctx.Err() != nil {
		return
	}

	pingEvery := s.pingEvery
	if pingEvery <= 0 {
		pingEvery = 25 * time.Second
	}
	readTimeout := max(pingEvery*3, 75*time.Second)
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	authCaps := func() (Identity, service.Capabilities, bool) {
		if !s.caps.Has(service.ScopeSessionInteract) {
			return Identity{}, service.Capabilities{}, false
		}
		cur, ok := s.authenticate(r)
		if !ok {
			return Identity{}, service.Capabilities{}, false
		}
		curCaps := s.effectiveCapabilities(cur)
		if !curCaps.Has(service.ScopeSessionInteract) {
			return Identity{}, service.Capabilities{}, false
		}
		return cur, curCaps, true
	}
	writer := &frameWriter{conn: conn}

	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if _, _, ok := authCaps(); !ok || writer.write(websocket.PingMessage, nil) != nil {
					cancel()
					return
				}
			}
		}
	}()

	for {
		msgType, data, rErr := conn.ReadMessage()
		if rErr != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
		if msgType != websocket.TextMessage {
			continue
		}
		cur, curCaps, ok := authCaps()
		if !ok {
			_ = writer.text(targetControlResp{OK: false, Error: "authentication expired"})
			return
		}
		msgCtx := service.WithCapabilities(withIdentity(ctx, cur), curCaps)
		if writer.text(s.dispatchTargetControlMessage(msgCtx, data)) != nil {
			return
		}
	}
}
