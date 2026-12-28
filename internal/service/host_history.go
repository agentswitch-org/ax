package service

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/agentswitch-org/ax/internal/axdir"
	"github.com/agentswitch-org/ax/internal/axql"
	"github.com/agentswitch-org/ax/internal/config"
	"github.com/agentswitch-org/ax/internal/wire"
)

// This ledger is evidence of past contacts, never a source of destinations.
// Neither the peer's node ID nor a command, credential or address is stored.
type hostHistory struct {
	Machines map[string]hostContact `json:"machines"`
	Bindings map[string]hostBinding `json:"bindings"`
}

type hostContact struct {
	Name  string    `json:"name"`
	First time.Time `json:"first_seen"`
	Last  time.Time `json:"last_seen"`
}

type hostBinding struct {
	Key string    `json:"key"`
	At  time.Time `json:"at"`
}

func hostDigest(parts ...string) string {
	return axql.OpaqueHostKey(parts...)
}

func hostMachineKey(id string) string { return hostDigest("machine", strings.TrimSpace(id)) }

// VerifiedAXQLHostKey correlates a current, accepted peer report with owner
// AXQL rows. It is never an address, and an alias cannot substitute for a node.
func VerifiedAXQLHostKey(node string) string {
	if !axdir.ValidNodeID(node) {
		return ""
	}
	return hostMachineKey(node)
}

func hostBindingKey(h config.Host) string {
	return hostDigest("binding", h.Name, sshTargetKey(h))
}

// Only display logical AX aliases. Never substitute a reported hostname.
func hostDisplayName(name string) string {
	if _, err := netip.ParseAddr(name); err == nil || len(name) > 128 || strings.ContainsAny(name, "@:/\\=.") || strings.IndexFunc(name, unicode.IsControl) >= 0 || strings.IndexFunc(name, unicode.IsSpace) >= 0 {
		return "peer"
	}
	return name
}

func readHostHistory() (hostHistory, error) {
	var hist hostHistory
	err := axdir.ReadJSON(axdir.StatePath("host-history.json"), &hist)
	if errors.Is(err, os.ErrNotExist) {
		return hostHistory{}, nil
	}
	return hist, err
}

// RecordHostReport records a successful, owner-validated one-hop report.
// Call only after transport, generation and identity checks, outside cache locks.
func RecordHostReport(cfg config.Config, h config.Host, rep wire.Report, at time.Time) error {
	node := strings.TrimSpace(rep.NodeID)
	if !ValidPeerReportVersion(rep) || !axdir.ValidNodeID(node) || h.Name == "" || strings.EqualFold(h.Name, "local") || at.IsZero() || node == axdir.LoadOrCreateNodeID(cfg.NodeID) {
		return nil
	}
	key, binding := hostMachineKey(node), hostBindingKey(h)
	name := hostDisplayName(h.Name)
	at = at.UTC()
	path := filepath.Join(axdir.State(), "host-history.json")
	return axdir.WithLock(path+".lock", func() error {
		hist, err := readHostHistory()
		if err != nil {
			return err
		}
		if hist.Machines == nil {
			hist.Machines = make(map[string]hostContact)
		}
		if hist.Bindings == nil {
			hist.Bindings = make(map[string]hostBinding)
		}
		old := hist.Machines[key]
		cur := old
		if cur.First.IsZero() || at.Before(cur.First) {
			cur.First = at
		}
		if at.After(cur.Last) || at.Equal(cur.Last) && name < cur.Name {
			cur.Last, cur.Name = at, name
		}
		prev := hist.Bindings[binding]
		if at.After(prev.At) {
			hist.Bindings[binding] = hostBinding{key, at}
		} else if old == cur {
			return nil
		}
		hist.Machines[key] = cur
		return axdir.WriteJSON(path, hist)
	})
}

// Do not write behind a shared picker cache: its owner records real contacts.
func (s *Service) recordSSHContact(cfg config.Config, h config.Host, rep wire.Report, at time.Time) {
	if s.peerCacheManaged || at.IsZero() {
		return
	}
	if current, ok := findConfiguredHost(cfg, h.Name); ok && current == h {
		_ = RecordHostReport(cfg, h, rep, at)
	}
}

// Called with the peer cache locked immediately after accepting a report.
// A new connection or identity always gets its own first observation.
func (e *peerSnapshot) contactDue(now time.Time) bool {
	if e.status != "online" || !axdir.ValidNodeID(e.nodeID) || now.Sub(e.recordedAt) < 30*time.Second {
		return false
	}
	e.recordedAt = now
	return true
}
