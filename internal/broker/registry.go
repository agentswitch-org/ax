package broker

import "time"

// ClientRecord is attribution, never a route or proof of ownership. PID is the
// local process at the last event (possibly a bridge), not a remote user's PID.
type ClientRecord struct {
	ClientOrigin
	PID       int  `json:"pid,omitempty"`
	Connected bool `json:"connected"`
}

// ClientEvent keeps the actor's Location and PID as they were at the event.
type ClientEvent struct {
	ClientOrigin
	PID   int       `json:"pid,omitempty"`
	Type  string    `json:"type"`
	At    time.Time `json:"at"`
	RunID string    `json:"run_id"`
}

type ClientRegistry struct {
	Creator            *ClientEvent   `json:"creator,omitempty"`
	ClientCount        int            `json:"client_count"`
	ConnectedCount     int            `json:"connected_count"`
	UnknownConnections int            `json:"unknown_connections,omitempty"`
	Clients            []ClientRecord `json:"clients"`
	LastVisit          *ClientEvent   `json:"last_visit,omitempty"`
	LastInteraction    *ClientEvent   `json:"last_interaction,omitempty"`
}
