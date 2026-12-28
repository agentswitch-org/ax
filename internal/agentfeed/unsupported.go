//go:build !darwin && !linux

package agentfeed

// Managed Sessions are unavailable on these platforms.
func Read(id, runID string) (Snapshot, bool)       { return Snapshot{}, false }
func ClaudeHook(id, event, activity string) func() { return nil }
