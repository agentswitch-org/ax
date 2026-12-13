package harness

import "github.com/agentswitch-org/ax/internal/adapter"

// genericAdapter handles user-configured declarative [[harness]] TOML profiles
// that do not require custom Go code or an external plugin process.
type genericAdapter struct{}

func (genericAdapter) Name() string   { return "generic" }
func (genericAdapter) Format() string { return "" }
func (genericAdapter) Capabilities() []adapter.Capability {
	return []adapter.Capability{adapter.CapDiscover, adapter.CapTurns, adapter.CapLaunch, adapter.CapResume}
}
