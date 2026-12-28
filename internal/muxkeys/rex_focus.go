package muxkeys

import (
	"encoding/json"
	"os"
	"strings"
)

// Rex 1.0.1 auto-closes a finished terminal onto the last tiled block, not
// necessarily the one that opened the layer. Move focus before exit, but
// only while this process still owns the focused picker. A successful visit,
// a moved block, or a client focus change must not be undone.
const rexRestoreFocus = `
local a = rex.args
if rex.block_id ~= a.picker or rex.session_id ~= a.session then return end
local p = rex.call("block.method", {session_id=a.session, block_id=a.picker, method="process"})
if not p or not p.child or p.child.pid ~= a.pid then return end
local view = rex.session.view{}
if not view or view.active_window_id ~= a.window then return end
for _, w in ipairs(view.windows) do
    if w.window_id == a.window and w.focused_block_id == a.picker then
        local picker, origin = false, false
        for _, layer in ipairs(w.layers) do
            for _, block in ipairs(layer.blocks) do
                if block.block_id == a.picker and layer.kind == "floating" then picker = true end
                if block.block_id == a.origin and layer.state ~= "minimized" then origin = true end
            end
        end
        if picker and origin then
            assert(rex.session.focus_block{block_id=a.origin})
        end
    end
end`

// RestoreRexOrigin is deferred by the CLI for a picker launched by Rex.
func RestoreRexOrigin() {
	picker, origin := os.Getenv("REX_BLOCK"), os.Getenv("AX_REX_ORIGIN")
	if !strings.HasPrefix(picker, "block:") || !strings.HasPrefix(origin, "block:") || picker == origin || os.Getenv("REX_SERVER") == "" {
		return
	}
	args, _ := json.Marshal(map[string]any{
		"picker": picker, "origin": origin, "pid": os.Getpid(),
		"session": os.Getenv("AX_REX_ORIGIN_SESSION"), "window": os.Getenv("AX_REX_ORIGIN_WINDOW"),
	})
	// A closed window or disconnected server is a normal cancellation race.
	_, _ = rexRun("do", "-s", picker, "-b", picker, "-e", rexRestoreFocus, "--args", string(args))
}
