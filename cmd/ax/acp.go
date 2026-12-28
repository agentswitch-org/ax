package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/agentswitch-org/ax/internal/acp"
	"github.com/agentswitch-org/ax/internal/mux"
	"github.com/agentswitch-org/ax/internal/service"
)

func runACPCommand(args []string, in io.ReadCloser, out, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help") {
		fmt.Fprint(out, `ax acp <id>: narrow Agent Client Protocol v1 bridge over stdio

Supported ACP v1 subset only (not full ACP compatibility). Connects to one
existing live local managed Session without starting, resuming, or launching
harnesses or external servers.

Use ax inspect ID --json to choose a live local managed Session. Configure
an ACP client with command ax and arguments ["acp", "FULL_SESSION_ID"].
Use only with a trusted client: it can read history and submit shared input.

Supported methods: initialize, session/new, session/load (advertised only
when full history replay is verified), session/prompt, session/cancel.
Client cwd must match the canonical active Session project directory.
Forwarded MCP servers (non-empty mcpServers), setup overrides, prompt
overrides, non-empty _meta, and non-text or multi-block prompts are rejected.

Prompts must be single-line plain text (no newlines, control/format chars,
leading / or !, or trailing \). Leading/trailing spaces are trimmed before
sending so trace echoes match exactly. Sending requires a ready interactive
harness PTY with no existing draft, idle state, and no uncompleted concurrent
input. Answer native prompts and permissions in the native harness.

Completion requires a matching user echo, assistant text, and a fresh native
turn-end signal. session/cancel sends Ctrl-C only for the verified active
turn on the pinned run and reports cancelled only after confirmed turn
termination; refusal or uncertainty returns an explicit RPC error instead of
cancelled. Disconnect never interrupts. On any uncertain error, inspect and
read the Session before reconnecting; do not automatically retry the prompt.
`)
		return 0
	}
	if len(args) != 1 || !service.ValidDelegateParent(args[0]) {
		fmt.Fprintln(stderr, "usage: ax acp <full local Session ID>")
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	svc := service.New(service.Options{LocalOnly: true, Mux: mux.New("none")})
	if err := acp.Serve(ctx, svc, args[0], in, out); err != nil && ctx.Err() == nil {
		fmt.Fprintln(stderr, "ax acp:", err)
		return 1
	}
	return 0
}
