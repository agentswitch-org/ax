// Package agentfeed reads ephemeral native progress from the local managed
// Session owner. Saved turns, not these lossy snapshots, are the history.
//
// AX_AGENT_FEED=0 at launch disables publication. Bundled OMP and Pi
// extensions and the local OpenCode v2 TUI plugin publish assistant, tool
// and provider progress. Installed Claude hookstate commands report only
// top-level lifecycle changes. All other sources rely on native history.
package agentfeed

import "time"

type Snapshot struct {
	SessionID string    `json:"session_id"`
	RunID     string    `json:"run_id"`
	Revision  string    `json:"revision"`
	Time      time.Time `json:"time"`
	Phase     string    `json:"phase"`
	Text      string    `json:"text,omitempty"`
	Tool      string    `json:"tool,omitempty"`
	Error     string    `json:"error,omitempty"`
}
