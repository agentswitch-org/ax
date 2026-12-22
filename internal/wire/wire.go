package wire

import (
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"time"
)

const SchemaVersion = 9

const MinSchemaVersion = 1

type Report struct {
	SchemaVersion int         `json:"schema_version"`
	NodeID        string      `json:"node_id,omitempty"`
	Hostname      string      `json:"hostname"`
	GeneratedAt   time.Time   `json:"generated_at"`
	ActiveMuxes   []string    `json:"active_muxes,omitempty"`
	Locations     []Location  `json:"locations,omitempty"`
	Sessions      []Session   `json:"sessions"`
	Capability    *Capability `json:"capability,omitempty"`
}

// Location describes a live local multiplexer Location or Target owned by the
// reporting peer node. Peer nodes only report their own local Locations — never
// Locations forwarded from other peers (strict 1-hop peer graph).
type Location struct {
	Mux         string   `json:"mux,omitempty"`
	Instance    string   `json:"instance,omitempty"`
	SessionID   string   `json:"session_id,omitempty"`
	Session     string   `json:"session,omitempty"`
	WindowID    string   `json:"window_id,omitempty"`
	Window      string   `json:"window,omitempty"`
	DisplayName string   `json:"display_name,omitempty"`
	DisplayPath string   `json:"display_path,omitempty"`
	ShellOnly   bool     `json:"shell_only,omitempty"`
	Agents      []string `json:"agents,omitempty"`
	Dirs        []string `json:"dirs,omitempty"`
}

type Capability struct {
	AxVersion     string   `json:"ax_version,omitempty"`
	WireVersion   int      `json:"wire_version,omitempty"`
	Harnesses     []string `json:"harnesses,omitempty"`
	OS            string   `json:"os,omitempty"`
	Shell         string   `json:"shell,omitempty"`
	Mux           string   `json:"mux,omitempty"`
	Headless      bool     `json:"headless,omitempty"`
	LocalFork     bool     `json:"local_fork,omitempty"`
	TernLocations bool     `json:"tern_locations,omitempty"`
}

type Session struct {
	session.Details
	state.Runtime
	Format     string    `json:"format,omitempty"`
	Lifecycle  string    `json:"lifecycle,omitempty"`
	Ephemeral  bool      `json:"ephemeral,omitempty"`
	IdleSince  time.Time `json:"idle_since,omitzero"`
	LastOpened time.Time `json:"last_opened,omitzero"`
	// ViewPaneID is a native handle corroborated by this observation only.
	// Never use it to dispatch an action or populate a launch alias.
	ViewPaneID string `json:"view_pane_id,omitempty"`
}
