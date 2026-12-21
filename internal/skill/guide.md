# Using ax from an agent

AgentSwitch finds coding-agent Sessions across harnesses. Use the CLI directly, from any
working directory. Use `ax help` for syntax. Bare `ax`, `ax pick`, and `ax new`
open interactive interfaces; they aren't discovery calls.

## Start or reuse a Session

Before starting, resuming, or delegating work, check for `ax` and inspect the
live mux inventory. Environment variables can be stale. If sandbox restrictions
block the socket, retry with the required access. Delegate only when asked.

When `ax` and a supported mux are available, use `ax` in a visible Target unless
the user explicitly requests another method. This includes work in isolated
directories and jobs that return a final report. Direct harness launches,
print mode, and background processes can leave a transcript without a Target.

1. Match the requested live Session with `ax list --json` and the mux inventory.
   To delegate to it, use `ax send` with the verified Session ID, including on local Tern. Don't resume a second copy.
2. For an authorized new Session, use the requested Target. A Target is a tmux
   session and window, Tern or Zellij session and tab, or Herdr workspace (Desktop
   space) and tab. If only a parent is specified, create a child there. Prefer
   the existing harness parent when no destination was given. Verify native IDs.
3. Use the mux to place the interactive `ax <harness>` command in the intended
   directory without replacing the caller. For example, with a verified tmux
   parent ID and a new window, run
   `tmux new-window -d -P -F '#{window_id} #{pane_id}' -t "${parent_id}:" -c "$workdir" -- ax grok`.
   This preserves focus. Use native placement for other supported muxes.
4. Check the new pane and match its Session ID, harness, directory and live
   state in AgentSwitch before sending the task. If indexing requires an initial prompt,
   pass a short non-sensitive prompt to the interactive launch. Report the ID
   and Target. Use `ax read` to monitor through completion. If placement or
   identity can't be verified, report the blocker. Don't guess or start a duplicate.

## Find the right Session

- Start with `ax list --json`. Read the `sessions` array: match the full `id`,
  `harness`, `dir`, and `name` or `title`. Use `state` and `activity`, not the
  transcript timestamp, to check whether a Session is live. An indexed Session
  need not have a live pane. An empty list is not an error.
- For “this Session,” `AX_SESSION_ID`, when set, is a hint; verify it against
  the inventory. The most recent Session, the focused pane, and your own
  Session can all be different. Ask if more than one matches the request.
- Use `ax list --all --json` for archived history and `ax list --run NAME --json`
  for one group. Use `ax list --federated --json` when the request includes
  configured hosts. Keep remote IDs as `host/id`; don't strip the host prefix.
- `ax search "phrase" --json` searches local transcripts. For “what did it
  last report?”, use `ax read ID --limit 5 --format text` on the chosen Session.
  `ax preview ID` gives a summary. Keep reads small and report only what the
  request calls for. If a remote host is unavailable, don't substitute a local ID.

## Coordinate multiple Sessions

List live main Sessions (omit `--federated` for local only):

```sh
ax list --federated --json | jq '.sessions[] | select(.state == "live" and
  (.subagent | not) and (.id | test("(^|/)pane-") | not)) | {id,harness,dir,activity}'
```

Keep `pane-…` and `host/pane-…` rows separate. A terminal and a live Session
can represent the same work. Don't count the terminal as another worker.
Assign one writer per checkout; use separate worktrees for parallel edits.
Ask each Session for a commit or changed files, checks and results, and blockers.
Idle isn't proof of success. Check the reply against the assigned scope:

```sh
ax read ID --since N --limit 20 | jq -r '.turns[]? | select(.role == "user" or
  .role == "assistant") | select(.text != null) | "\(.role): \(.text[:1000])"'
```

Use the pre-send cursor for `N` (omit `--since N` for recent context). The
limit applies before filtering, so tool-heavy turns can hide a reply.

## When the ID starts with `pane-`

A `pane-…` ID identifies a live terminal, not a saved conversation. Run
`ax preview PANE_ID` with the full ID to check its Target and visible screen
without taking focus. The `Session:` header shows the linked ID, if known.
Match it to the intended live Session and Target on the same host. A live,
readable ID doesn't prove `ax send` can reach it. If `Session: not linked`
appears, recheck after the first turn. If still unlinked or mismatched, stop
and report the blocker. Don't guess by directory or title, manually tag the
pane, or send a probe. A conversation switch can change the link.

For Antigravity CLI (`agy`), the AgentSwitch harness name is `antigravity`. To start an
approved interactive Session with an initial prompt, use
`ax antigravity --prompt-interactive "short non-sensitive prompt"` in the
intended Target. `-p` means **print and exit**, not interactive. If a saved
Session is missing, check its database with `ax config stores`.

## Navigate or organize

- When the user wants to **go there**, use `ax attach ID` (or `ax attach host/ID`)
  from the user's interactive terminal. This can change focus, resume the harness,
  or take over that terminal. If you're running headless, give the user the
  attach command. Don't attach just to read progress.
- **Group without moving:** `ax tag ID --run release --add-label role=review`.
  To rename it, use `ax tag ID --name "Release review"`. Check the result with
  `ax list --run release --json`.
  `--run` here is a group name, not a worker launcher.
- **Move physically:** for example, in tmux `ax move ID --to release` moves the
  whole window, including sibling panes, to the destination tmux session.
  Confirm the intended scope first. Placement depends on the mux; report an
  unsupported move rather than closing or relaunching a Session to imitate it.
- `ax archive ID` hides a Session; `ax unarchive ID` restores it. Archiving is
  not stopping. Don't kill, force-archive, interrupt, or bypass harness approvals
  just to organize the list.

## Hand a task to an existing agent

1. Delegate only when asked. Identify the intended **live agent** Session and
   verify its harness, host, directory, and recent activity. Don't send to
   yourself, a guessed pane, or a Session waiting for unrelated user input.
2. Note the `cursor` from `ax read ID --limit 1` **before** sending. Feed a
   brief to `ax send ID --stdin` on standard input: the task, scope,
   constraints, and expected reply. This submits input through a supported
   multiplexer. If no reachable agent pane matches, stop and report that;
   don't spray the request across Sessions or start another agent silently.
3. A successful send means **delivered**, not **finished**. Read back with
   the bounded `ax read` above using that cursor, or wait with
   `ax read ID --since N --follow --timeout 30s`. Starting `--from-now` after
   sending can miss a fast reply. Check the assistant's turn, not just the
   echoed prompt. If no reply is visible, report “sent, awaiting reply.”
   Don't resend automatically.

Outside a mux, `ax <harness>` launches in the current terminal. It takes over
that terminal. AgentSwitch doesn't schedule jobs or retries.
