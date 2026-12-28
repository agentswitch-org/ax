package service

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
)

// ClientHistoryLimit bounds the list projection, not the full inspection.
const ClientHistoryLimit = 32

// The index replaces immutable histories on write. Pointer equality therefore
// detects changes for SSE without rescanning every client on each poll.
type clientHistory broker.ClientRegistry

func (s *Service) addClientHistory(snap *Snapshot, shared bool) {
	s.clientIndex.Refresh()
	for i := range snap.Sessions {
		row := &snap.Sessions[i]
		if row.Host != "" || row.NonAgent || row.ObservedOnly || row.Key != row.ID {
			continue
		}
		h := s.clientIndex.Lookup(row.Harness, row.ID)
		if h == nil {
			continue
		}
		if shared {
			// Target layouts can be served to peers from the undecorated cache.
			snap.Sessions = slices.Clone(snap.Sessions)
			shared = false
		}
		snap.Sessions[i].ClientHistory = (*clientHistory)(h)
	}
}

// Never include PIDs, native addresses, generations or stale connected flags.
func (h *clientHistory) MarshalJSON() ([]byte, error) {
	type client struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
	}
	type event struct {
		client
		At   time.Time `json:"at"`
		Type string    `json:"type"`
	}
	project := func(e *broker.ClientEvent) *event {
		if e == nil {
			return nil
		}
		return &event{client{e.Kind, e.ID}, e.At, e.Type}
	}
	records := h.Clients[max(0, len(h.Clients)-ClientHistoryLimit):]
	clients := make([]client, len(records))
	for i, record := range records {
		clients[i] = client{record.Kind, record.ID}
	}
	return json.Marshal(struct {
		Count           int      `json:"client_count"`
		Clients         []client `json:"clients"`
		Truncated       bool     `json:"truncated,omitempty"`
		LastVisit       *event   `json:"last_visit,omitempty"`
		LastInteraction *event   `json:"last_interaction,omitempty"`
	}{h.ClientCount, clients, len(records) < len(h.Clients), project(h.LastVisit), project(h.LastInteraction)})
}
