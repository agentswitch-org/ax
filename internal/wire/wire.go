package wire

import (
	"github.com/agentswitch-org/ax/internal/session"
	"github.com/agentswitch-org/ax/internal/state"
	"time"
)

const SchemaVersion = 9

const MinSchemaVersion = 1

// AXQLSchemaVersion is independent of inventory compatibility. Version 2
// uses canonical, host-qualified SQL identities for reads and writes.
const AXQLSchemaVersion = 2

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
	AxVersion       string   `json:"ax_version,omitempty"`
	WireVersion     int      `json:"wire_version,omitempty"`
	Harnesses       []string `json:"harnesses,omitempty"`
	OS              string   `json:"os,omitempty"`
	Shell           string   `json:"shell,omitempty"`
	Mux             string   `json:"mux,omitempty"`
	Headless        bool     `json:"headless,omitempty"`
	LocalFork       bool     `json:"local_fork,omitempty"`
	StrictFork      bool     `json:"strict_fork,omitempty"`
	AgentFeed       bool     `json:"agent_feed,omitempty"`
	StageDraft      bool     `json:"stage_draft,omitempty"`
	TernLocations   bool     `json:"tern_locations,omitempty"`
	RexLocations    bool     `json:"rex_locations,omitempty"`
	RemoteLocations bool     `json:"remote_locations,omitempty"`
	RemoteAXQL      bool     `json:"remote_axql,omitempty"`
	AXQLSchema      int      `json:"axql_schema,omitempty"`
	PeerScopes      []string `json:"peer_scopes,omitempty"`
}

type Session struct {
	session.Details
	state.Runtime
	Managed         bool      `json:"managed,omitempty"`
	ManagedLaunchID string    `json:"managed_launch_id,omitempty"`
	ObservedOnly    bool      `json:"observed_only,omitempty"`
	LocationKeys    []string  `json:"location_keys,omitempty"`
	Format          string    `json:"format,omitempty"`
	Lifecycle       string    `json:"lifecycle,omitempty"`
	Ephemeral       bool      `json:"ephemeral,omitempty"`
	IdleSince       time.Time `json:"idle_since,omitzero"`
	LastOpened      time.Time `json:"last_opened,omitzero"`
	// ViewPaneID is a native handle corroborated by this observation only.
	// Never use it to dispatch an action or populate a launch alias.
	ViewPaneID string `json:"view_pane_id,omitempty"`

	PreferredLocationKey string `json:"preferred_location_key,omitempty"`
	// Only in a one-hop popup probe. An empty array proves support; absence does not.
	PopupSources *[]string `json:"popup_sources,omitempty"`
}
