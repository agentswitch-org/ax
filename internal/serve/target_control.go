package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
	"github.com/gorilla/websocket"
)

type targetControlReq struct {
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
		lay, err := s.svc.TargetAction(rctx, *req.Action)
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
	id, _ := IdentityFromContext(r.Context())
	if s.readOnly || id.ReadOnly {
		writeError(w, http.StatusForbidden, "server is running in read-only mode")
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
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	unregister := s.cookies.RegisterStream(id.SessionNonce, cancel)
	defer unregister()
	context.AfterFunc(ctx, func() { _ = conn.Close() })
	if ctx.Err() != nil {
		return
	}

	pingEvery := s.pingEvery
	if pingEvery <= 0 {
		pingEvery = 25 * time.Second
	}
	readTimeout := pingEvery * 3
	if readTimeout < 75*time.Second {
		readTimeout = 75 * time.Second
	}
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	isWriteAuthorized := func() bool {
		if s.readOnly {
			return false
		}
		cur, ok := s.authenticate(r)
		if !ok || cur.ReadOnly {
			return false
		}
		return true
	}

	var writeMu sync.Mutex
	writeJSONMsg := func(v any) error {
		data, mErr := json.Marshal(v)
		if mErr != nil {
			return mErr
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.TextMessage, data)
	}
	writeControlPing := func() error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return conn.WriteMessage(websocket.PingMessage, nil)
	}

	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !isWriteAuthorized() || writeControlPing() != nil {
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
		if !isWriteAuthorized() {
			_ = writeJSONMsg(targetControlResp{OK: false, Error: "authentication expired"})
			return
		}
		resp := s.dispatchTargetControlMessage(ctx, data)
		if writeJSONMsg(resp) != nil {
			return
		}
	}
}
