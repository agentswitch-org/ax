package service

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
)

type axqlHost struct {
	hostContact
	Key        string `json:"key"`
	Status     string `json:"status"`
	Configured bool   `json:"configured"`
	RawAlias   string `json:"raw_alias,omitempty"`
}

func (r axqlHost) row() axql.Row {
	row := axql.Row{axql.HostFieldID: r.Key, axql.HostFieldName: r.Name, axql.HostFieldStatus: r.Status, axql.HostFieldConfigured: r.Configured}
	setOptTime(row, axql.HostFieldFirstSeen, r.First)
	setOptTime(row, axql.HostFieldLastSeen, r.Last)
	return row
}

// Only the owner's local clients can join the contact ledger. HTTP gets
// timestamps from the current verified peer cache, never from private history.
func (s *Service) axqlHostRows(req AXQLRequest, cfg config.Config, hosts []config.Host, peers axqlPeerData) ([]axqlHost, error) {
	var hist hostHistory
	if req.OwnerHistory {
		var err error
		hist, err = readHostHistory()
		if err != nil {
			return nil, fmt.Errorf("read host contact history: %w", err)
		}
	}
	out := make([]axqlHost, 0, len(hosts)+1)
	if req.Peer == "" {
		out = append(out, axqlHost{hostContact: hostContact{Name: "local"}, Key: "host:local", Status: "local", Configured: true})
	}
	if len(hosts) == 0 && len(hist.Machines) == 0 {
		return out, nil
	}
	self := hostMachineKey(axdir.LoadOrCreateNodeID(cfg.NodeID))
	seen := map[string]bool{self: true}
	// A current verified alias wins over a disconnected alias of the same node.
	for _, online := range []bool{true, false} {
		for _, h := range hosts {
			node, ready := peers.nodes[h.Name]
			if ready != online || strings.EqualFold(h.Name, "local") {
				continue
			}
			r := axqlHost{Key: hostDigest("alias", h.Name), Status: "never_seen", Configured: true, RawAlias: h.Name}
			var machine string
			if ready {
				if axdir.ValidNodeID(node) {
					machine = hostMachineKey(node)
					r.Status = "online"
					r.hostContact = peers.contacts[h.Name]
				} else {
					r.Status = "unverified"
				}
			} else {
				if req.OwnerHistory {
					machine = hist.Bindings[hostBindingKey(h)].Key
				}
				if machine != "" || peers.disconnected[h.Name] {
					r.Status = "disconnected"
				}
			}
			if machine != "" {
				if seen[machine] {
					continue
				}
				seen[machine] = true
				if req.OwnerHistory {
					r.Key = machine
					if contact, ok := hist.Machines[machine]; ok {
						r.First = contact.First
						if s.peerCacheManaged || contact.Last.After(r.Last) {
							r.Last = contact.Last
						}
					}
				}
			}
			r.Name = hostDisplayName(h.Name)
			out = append(out, r)
		}
	}
	if req.OwnerHistory && req.Peer == "" {
		for _, key := range slices.Sorted(maps.Keys(hist.Machines)) {
			if !seen[key] {
				contact := hist.Machines[key]
				contact.Name = hostDisplayName(contact.Name)
				out = append(out, axqlHost{hostContact: contact, Key: key, Status: "disconnected"})
			}
		}
	}
	return out, nil
}

// Only paged owner queries need a private cross-process snapshot. The signed
// cursor pins its nonce, expiry, scope and query-visible result hash.
func saveAXQLHostPage(id string, rows []axqlHost) error {
	dir := axqlStateDir("host-pages")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	cutoff := time.Now().Add(-AXQLCursorTTL)
	for _, entry := range entries {
		if name, ok := strings.CutSuffix(entry.Name(), ".json"); !ok || !validAXQLNonce(name) {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
	return axdir.WriteJSON(filepath.Join(dir, id+".json"), rows)
}
