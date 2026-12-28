//go:build darwin || linux

package agentfeed

import (
	"strconv"
	"time"

	"github.com/agentswitch-org/ax/internal/broker"
)

// Never forward a raw provider body: it can contain prompts, tokens, or
// request headers. Only these locally composed descriptions leave the host.
var failures = map[string]string{
	"auth":     "Provider authentication failed. Check credentials and access.",
	"quota":    "Provider quota exhausted. Check billing or usage limits.",
	"rate":     "Provider rate limit reached. Retry later.",
	"context":  "Model context limit exceeded. Shorten or compact the conversation.",
	"network":  "Provider connection failed or timed out.",
	"overload": "Provider temporarily unavailable. Retry later.",
	"provider": "Provider request failed. Check the native Session for details.",
}

// Read fails closed on a switch, stale observation, unsupported peer or stall.
func Read(id, runID string) (Snapshot, bool) {
	e, ok := broker.ReadAgentEvent(id, runID)
	if !ok {
		return Snapshot{}, false
	}
	return Snapshot{
		SessionID: id, RunID: runID, Revision: strconv.FormatInt(e.Seq, 10), Time: time.UnixMilli(e.At).UTC(),
		Phase: e.Phase, Text: e.Text, Tool: e.Tool, Error: failures[e.Error],
	}, true
}

// ClaudeHook only recognizes native top-level lifecycle signals from AX's
// existing opt-in Claude hook. Never substitute the launch ID after /new.
func ClaudeHook(id, event, activity string) func() {
	switch {
	case event == "UserPromptSubmit" && activity == "working":
		return broker.PublishClaudeHook(id, "working")
	case event == "Stop" && activity == "stop":
		return broker.PublishClaudeHook(id, "idle")
	case event == "Notification" && activity == "input":
		return broker.PublishClaudeHook(id, "waiting")
	}
	return nil
}
