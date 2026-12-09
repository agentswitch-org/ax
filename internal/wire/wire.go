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
	Hostname      string      `json:"hostname"`
	GeneratedAt   time.Time   `json:"generated_at"`
	Sessions      []Session   `json:"sessions"`
	Capability    *Capability `json:"capability,omitempty"`
}

type Capability struct {
	AxVersion   string   `json:"ax_version,omitempty"`
	WireVersion int      `json:"wire_version,omitempty"`
	Harnesses   []string `json:"harnesses,omitempty"`
	OS          string   `json:"os,omitempty"`
	Shell       string   `json:"shell,omitempty"`
	Mux         string   `json:"mux,omitempty"`
	Headless    bool     `json:"headless,omitempty"`
}

type Session struct {
	session.Details
	state.Runtime
	Lifecycle  string    `json:"lifecycle,omitempty"`
	Ephemeral  bool      `json:"ephemeral,omitempty"`
	IdleSince  time.Time `json:"idle_since,omitempty,omitzero"`
	LastOpened time.Time `json:"last_opened,omitempty,omitzero"`
}
