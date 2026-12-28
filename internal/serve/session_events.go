package serve

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/agentswitch-org/ax/internal/service"
)

func (s *Server) handleHistoryPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := 100
	if q.Has("limit") {
		limit, _ = strconv.Atoi(q.Get("limit"))
	}
	if len(q["after"]) != 1 || len(q["limit"]) > 1 || q.Has("cursor") || limit < 1 || limit > 500 || q.Get("after") == "" || len(q.Get("after")) > 100 {
		writeError(w, http.StatusBadRequest, "expected after=0 or a history page cursor and limit between 1 and 500")
		return
	}
	page, err := s.svc.ReadHistoryPage(r.Context(), requestSessionKey(r), q.Get("after"), limit)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	if page.Reset {
		writeJSON(w, http.StatusConflict, map[string]string{"code": "history_changed", "error": "history changed; restart at after=0"})
		return
	}
	s.writeCompressedJSON(w, r, page, false)
}

func (s *Server) sessionEventsHandler(streams *service.SessionStreams) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if len(q["cursor"]) > 1 || len(r.Header.Values("Last-Event-ID")) > 1 || q.Has("after") {
			writeError(w, http.StatusBadRequest, "expected one Session event cursor")
			return
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "text/event-stream")
			return
		}
		ctx, _, cleanup := s.registerStreamCtx(r)
		defer cleanup()
		if ctx.Err() != nil {
			writeError(w, http.StatusUnauthorized, "stream authorization expired")
			return
		}
		key := requestSessionKey(r)
		cursor := r.Header.Get("Last-Event-ID")
		if cursor == "" {
			cursor = q.Get("cursor")
		}
		ch, unsubscribe := streams.Subscribe(ctx, key)
		defer unsubscribe()
		var update service.SessionUpdate
		select {
		case <-ctx.Done():
			return
		case update = <-ch:
			if update.Err != nil {
				writeServiceErr(w, update.Err)
				return
			}
		}
		s.telemetry.streamOpen("sse")
		defer s.telemetry.streamClose("sse")
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("X-Accel-Buffering", "no")
		w.Header().Set("Cache-Control", "no-store, no-transform")
		writer := sessionEventWriter{w: w, ctrl: http.NewResponseController(w), cursor: cursor}
		ping := time.NewTicker(s.pingEvery)
		defer ping.Stop()
		for ctx.Err() == nil {
			if !writer.send(update) {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				if _, ok := s.authenticate(r); !ok {
					return
				}
				writer.deadline()
				if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil || writer.ctrl.Flush() != nil {
					return
				}
				_ = writer.ctrl.SetWriteDeadline(time.Time{})
			case update = <-ch:
				if update.Err != nil {
					writer.deadline()
					writer.event("reset", "", map[string]string{"session_id": key, "reason": "unavailable"})
					return
				}
			}
		}
	}
}

type sessionEventWriter struct {
	w      http.ResponseWriter
	ctrl   *http.ResponseController
	cursor string
	last   service.SessionUpdate
}

func (s *sessionEventWriter) deadline() {
	// Bound blocked writes independently of pings; ResponseController follows
	// the telemetry wrapper's Unwrap to the underlying HTTP connection.
	_ = s.ctrl.SetWriteDeadline(time.Now().Add(10 * time.Second))
}

func (s *sessionEventWriter) event(name, id string, value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	// Clear the browser's reconnect ID on reset. Status and live updates
	// never advance the durable history cursor.
	if id != "" || name == "reset" {
		if _, err := fmt.Fprintf(s.w, "id: %s\n", id); err != nil {
			return false
		}
	}
	_, err = fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data)
	return err == nil && s.ctrl.Flush() == nil
}

func (s *sessionEventWriter) send(u service.SessionUpdate) bool {
	if u == s.last {
		return true
	}
	s.deadline()
	defer s.ctrl.SetWriteDeadline(time.Time{})
	h := u.History
	if s.last.History != h {
		name := service.EventTurnsChanged
		if !h.Covers(s.cursor) {
			reset := map[string]string{"session_id": h.SessionID, "reason": "history_gap"}
			if h.RunID != "" {
				reset["run_id"] = h.RunID
			}
			if !s.event("reset", "", reset) {
				return false
			}
			name = service.EventSnapshot
		} else if s.last.History == nil {
			name = service.EventSnapshot
		}
		if !s.event(name, h.Cursor, h) {
			return false
		}
		s.cursor = h.Cursor
	}
	if u.Status != s.last.Status || s.last.Live != nil && u.Live == nil {
		if !s.event("status", "", u.Status) {
			return false
		}
	}
	if u.Live != nil && u.Live != s.last.Live && !s.event("live", "", u.Live) {
		return false
	}
	s.last = u
	return true
}
