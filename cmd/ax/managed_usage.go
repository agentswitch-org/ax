package main

import "fmt"

func managedUsage() {
	fmt.Print(`
Managed Sessions (macOS and Linux)
  New interactive launches and stopped resumes run independently of viewers.
  ax attach ID            always stay inline here, even inside a Client or split
                          use HOST/ID for SSH
  Enter or E (popup/pick) focus an already-open verified pane or tab in this
                          client first, even from a split; never duplicate or
                          affect another client. Reuse can cross reachable
                          parents in this client (never outside scope):
                            tmux: unattached, ungrouped, unlinked ordinary
                              sessions on same server (verified sole client)
                            Tern: other projects in the same Tern window
                            Rex: other sessions on same server for the verified
                              app (no other app attached; needs Remote Control)
                            Herdr/Zellij: other workspaces/spaces or unattached
                              sessions in the same local instance
  If unopened here (calling parent is default for creation):
    verified split        exact calling pane: popup uses idle zsh handoff via
                          integrations/zsh/ax.zsh in tmux/Tern/Rex (no drafts
                          lost; new zsh shell; AX_SPLIT_HANDOFF=0 off; falls
                          back to new window/tab if busy/non-zsh/unhooked);
                          direct ax/ax pick joins inline in supported splits
    unsplit / floating    new window or tab in calling parent (tmux session,
                          Tern project/session, Rex folder/session), including
                          supported stopped local history
  SSH visits              direct SSH only; managed reuse needs updated hosts
                          and supervisor (older runs: ax attach HOST/ID inline);
                          Zellij and external direct pickers omit peer reuse
  Batch, background (O) and noninteractive focus skip or refuse live managed
  Sessions; explicit destinations (--target, c/C on Location, M stopped, restore)
  use that destination instead of caller split/parent placement.
  Ctrl-s a (in viewer)    separate from Client shortcut: switches only this
                          viewer inline to another live local managed Session
                          (Ctrl-C cancels; native Client shortcuts may win first)
  Ctrl-s w (in viewer)    toggle per-terminal AX wheel capture (off by default
                          for native selection/links; yields to harness mouse
                          tracking on live foreground)
  Ctrl-s Ctrl-s           send one Ctrl-s to the harness
  Shift-PgUp/Dn           scroll here (up to 2,000 rows); Shift-End returns live
  Ctrl+]                  detach just this viewer
  Tern native rich chat   direct local Tern panes verify TSP capabilities and
                          open native rich chat by default (independent view &
                          local composer draft; zero shared PTY sizing impact;
                          guarded submit by ID/run/sequence/readiness; never
                          emits TSP to the shared PTY). Press Ctrl+T (or click
                          Terminal) for approvals, slash/shell commands, or raw
                          TUI; Ctrl+] returns from Terminal or detaches chat.
                          Opt out: tern_native_chat = false, TERN_TSP=0, or
                          AX_TERN_NATIVE_CHAT=0 (automatic plain PTY fallback
                          for unsupported, remote/SSH, or nested panes).
  Single PTY & sizing     AX owns one PTY per run; focused reporting terminal
                          (DEC ?1004; tmux needs focus-events on) or typing
                          gets native fit. Background terminals wrap streamed
                          text independently; positioned TUIs stay left-aligned.
                          Only the live foreground mirrors harness mouse mode.
                          All clients share the PTY, input and unsent prompt.
  ax kill ID              stop the Session for all viewers
  ax list --json          includes detached Sessions and live Location keys
  Upgrading? No automatic restart. Reattaching keeps the old supervisor, and
  existing shells keep old hooks (open a new zsh shell for ax.zsh). Inspect
  local supervisors with ax supervisor status [--json], preview an idle
  Session's cold-resume upgrade with ax supervisor upgrade ID --run-id RUN_ID,
  and re-run with --confirm TOKEN to apply (existing viewers disconnect and
  must reattach with ax attach ID). For legacy supervisors or whenever safety
  cannot be proved, finish the turn, copy drafts, confirm resumable history
  and quit normally (Ctrl+] detaches, not quits). Verify stopped in
  ax list --all --json, run ax attach ID once, and confirm managed: true and
  new run_id via ax inspect ID --json. Use one full Session ID, not pane- or
  proc- references.
  For missing/duplicate history, check ax config stores. Without a terminal,
  use ax attach --detach ID or ax new --detach --dir DIR HARNESS.
  One-shot commands like print stay direct.
  Stopped OMP Sessions require a clear lease from the configured resume command.
  Bare omp checks PATH, then ~/.local/bin, then Tern's bundled OMP on Mac.
`)
}
