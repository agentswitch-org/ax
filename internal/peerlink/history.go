package peerlink

import "github.com/agentswitch-org/ax/internal/session"

// A distinct method prevents a legacy tail-only connector from silently
// interpreting a forward page request as a successful read of the newest N.
const MethodHistoryPage = "history_page"

type HistoryReq struct {
	SessionID string `json:"session_id"`
	Host      string `json:"host,omitempty"` // cursor namespace only, never a routing input
	After     string `json:"after"`
	Limit     int    `json:"limit"`
}

type HistoryPage struct {
	SessionID string         `json:"session_id"`
	Turns     []session.Turn `json:"turns"`
	Cursor    string         `json:"cursor"`
	More      bool           `json:"more"`
	Reset     bool           `json:"reset,omitempty"`
}
