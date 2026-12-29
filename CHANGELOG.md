 # Changelog

## 0.11.1 - 2026-12-29

- **AXQL in Neovim:** Press `;` in the picker and type `SELECT upd` in Insert mode. The [worksheet](AXQL.md#editing-and-navigation) shows `updated_timestamp`, its type and a description without inserting it. `Tab` advances, `Ctrl-Y` accepts and `Ctrl-E` dismisses. No plugin or language server is required.
- **Rex:** `Enter` and `E` can again focus an existing tab in another [Rex session](README.md#use-superlogical-rex) on the same server. Enable Remote Control in the invoking app. If another app shares the destination, select the tab manually. AX won't switch the other app or open a duplicate.

## 0.11.0 - 2026-12-28

### Before upgrading

- Keep the previous binary and copies of your config and saved queries. Use the [v0.11.0 release archive](https://github.com/agentswitch-org/ax/releases/tag/v0.11.0), the standalone installer or the Homebrew `agentswitch-org/ax/ax` cask. Check `ax version --json`. See [installation and rollback](README.md#updates).
- Update agent hosts and restart their connectors before updating the gateway. Remote AXQL writes and transcript queries require matching schemas. If they differ, upgrade both ends and preview again. A successful inventory read doesn't prove compatibility.
- Installing `ax` doesn't restart running supervisors. Inspect with `ax supervisor status ID`. From another terminal, `ax supervisor upgrade ID --run-id RUN_ID` previews a restart of an idle, saved local Session. AX must verify that the harness's native resume command selects that exact Session. A custom command that continues the latest conversation doesn't qualify. Save drafts before confirming. If refused, [check the run and saved history](README.md#attach-and-detach) before a manual restart.
- Forks are strict by default. Only an explicit `allow_loss: true` in HTTP or MCP permits lossy conversion. If an older destination connector can't enforce a strict fork, AX refuses before writing. Upgrade that connector before retrying.

### AXQL migration and worksheet

- [Migrate pre-release SQL](AXQL.md#axql-schema-changes-no-aliases) in scripts, saved queries, drafts and presets. Every source now uses `id`, not `key`. Join `session_id` to `sessions.id` and `location_id` to `locations.id`. Peer Session IDs include `host/`, including in `UPDATE` predicates. There are no aliases or automatic rewrites. Response `keys`, `session_keys` and inventory `axql_key` are unchanged.
- [Review quoted `LIKE` and `ILIKE` patterns](AXQL.md#review-stored-like-patterns). `%` and `_` now match any length and one character respectively. Use `=` or explicit `ESCAPE` for literal matches. AX blocks ambiguous stored patterns, but pipes, inline SQL and API calls use the new rules immediately. Check matching IDs with a local `SELECT` before cleanup.
- AXQL runs read-only SQLite `SELECT` and `WITH` over authorized snapshots. Generic results are inspection-only. Press `;` in `ax pick` to open the worksheet. In results, `a` applies an eligible Session, Location or Host filter. Switching modes alone never runs SQL or applies a filter.
- [Choose an editor](AXQL.md#editing-and-navigation) under `[axql]`. The default `auto` looks for Neovim 0.10+, Vim, vi and nano, with `builtin` as fallback. Neovim loads your config. On Unix, Vim, vi and nano keep their own keys until you save and exit to review in AX. Saving never runs SQL.
- Review saved files with `ax query --list` and `ax query --edit NAME`. `ax query --saved NAME` runs one statement. Load a multi-statement file (8 KiB max) in the worksheet with `Ctrl-O` in Neovim or `builtin`. `Ctrl-R` or `Shift+Enter` runs the current statement or up to 32 selected statements in order. Each write needs separate confirmation. An error or cancellation stops the rest without undoing earlier writes.
- `J`/`K` move down/up between visible worksheet, results and detail panes without wrapping. Use Normal mode in `builtin` and Neovim, where these replace join and lookup in the AXQL buffer. From results, `Ctrl-D`/`Ctrl-U` scroll detail. Use `v` for a page rectangle, `V` for columns across all pages of the active `SELECT`, and `y` to copy (4 MiB max). On a pending write, `y` without a selection opens review.
- Build a picker with the [public API](API.md#query-with-axql) or [JavaScript SDK](internal/serve/ui/js/README.md). Match `locations.id` to inventory `axql_key` for display, not actions. Discover MCP permissions with `ax_query_schema` before using `ax_query`.

### Sessions and Locations
- In the terminal picker, `c` and `C` can start a fresh Session in a saved closed local Location. Choose the grey row in Locations or the **closed** entry in the destination list.
- Switching focus or clicking between attached terminals no longer changes the harness layout. Typing in another terminal still fits the shared grid to that terminal. Existing runs need an updated supervisor.
- All returns local and reachable results even when a peer is offline. Choose Host: local or pass `--local` to skip peers. Preview and confirm cleanup to archive stopped local Sessions only.
- `SELECT * FROM hosts` shows connection status and contact times. The local CLI and picker remember verified machines after disconnection or removal, starting with the first report recorded by this version. HTTP does not expose private machine history.
- Backup verification and restore now check the same record identity and contents. On macOS, OMP overwrite retains the old journal for recovery. Keep OMP closed and inspect both files before resuming.
- On macOS and Linux, AgentSwitch can keep a supported interactive harness running without a terminal. Use `ax attach ID` to join it here and `Ctrl+]` to detach. Terminals scroll independently but share input, the draft and one terminal size. Closing the last terminal doesn't stop the agent.
- Resume supported, stopped history with `ax attach ID` to start a managed run. AgentSwitch won't take over a running external terminal. Check `ax inspect ID --json` for the run and its capabilities before sending input.
- In the picker, `Enter` or `E` focuses an already-open pane or tab in the same client first, even from a fresh split. If the Session isn’t open there, use the calling split or open a new window or tab in the current workspace. In tmux, Tern and Rex popups, opening in a split requires a blank, idle prompt in a new zsh shell with [the shell integration](integrations/zsh/ax.zsh). A busy shell or unsent draft stays untouched. Use `ax attach ID` to join here explicitly.
- `L` reveals the Session's Location. For a managed Session, `M` chooses a preferred attached Location without moving the harness or any client.
- Live Locations now includes running workers by default in the terminal and desktop Web. Phones start on Live + subagents. Choose Top-level or Live top-level to hide workers. Filter by project or connection history under **Projects** or **Clients** in Locations.
- **Client** now labels the terminal type (tmux, Tern, Rex and others) in the picker and Web. Use `X` to filter or `b` to group by Client. Config keys `mux` and `muxes`, the `mux` group ID and the AXQL `mux` column are unchanged.
- Use `U` in the terminal picker or `Y` on Web to change supported approval modes. A required restart stops if the supervisor cannot verify that the run is idle and draft-free. Each client must rejoin the new run.
- Connect an editor to a running Session with `ax acp`, or use the JavaScript SDK for the v1 Session API. See [API.md](API.md) for prerequisites and examples.
- Direct local Tern panes can show native chat with an independent draft. Press `Ctrl+T` for the real terminal, then `Ctrl+]` to return. Set `tern_native_chat = false` to use the terminal only.
- Tern native chat refuses to switch Sessions or detach with an unsent draft. Send it or copy and clear it first. Program Resume registers a verified Session even while idle and keeps its viewer record on shutdown, not the draft.
- Select text and open links normally when the harness isn't using the mouse. `Ctrl-s w` toggles AX wheel capture in one terminal. `Shift-PageUp`, `Shift-PageDown` and `Shift-End` work without it.
- To restore mouse selection on an older run, detach with `Ctrl+]` and reconnect with the updated `ax attach ID`. No harness restart is needed. Clipboard requests go only to the active terminal.
- Background terminals wrap ordinary streamed text at their own width. Full-screen apps share one grid. Supported terminals can redisplay bounded inline Kitty and Sixel images on reconnect.
- Reconnect with the updated terminal client to combine fragmented synchronized redraws. Rendering can still vary by terminal and application.
- Native terminals can receive limited main-screen scrollback on attach or reconnect, and background viewers can follow new rows as they scroll offscreen. This requires an updated supervisor, not just a viewer reconnect. Tern native chat has separate transcript history.
- In Web, **Stage in PTY** and **Send** cannot overlap on the same Session, including while a send waits for uploads. If delivery is uncertain, check the PTY before choosing **Restore** manually.
- The JavaScript SDK rejects unsafe integers even in dynamic AXQL results. Use `CAST(value AS TEXT)` in SQL to preserve exact digits.

## 0.10.5 - 2026-12-22

- Choosing a remote Host in the terminal picker shows saved Sessions even without a live Target. Copy marked Session IDs in display order.
- Visit remote Sessions in verified local Tern SSH tabs, reopen exited connections and use a portable terminal type for SSH.

## 0.10.4 - 2026-12-22

- Live includes running harnesses, even when idle. The picker now shows the saved Session and its actual Target when AX can verify a restored OMP conversation. Updated reflects activity, not the age of the process.
- Archive a live Session or a pane-only row immediately with `D`, including marked selections. Restore it with `D` in Archived. Neither action stops the process. A replacement process in the same pane does not inherit the archive.
- Live and All hide delegated Sessions by default in the terminal and on Web and mobile. Use Live + subagents or All + subagents to include them, or Subagents to see just the workers. Needs you still includes worker requests.
- Use `ax new --detach --parent ID` for delegated work. AX adds an `ax.parent=ID` label unless `tag_delegates = false` is set under `[advanced]`. Ordinary launches are unchanged.
- Opening OMP history from a Tern pane link does less work before showing the conversation. AX checks the journal writer before and after reading it, and loads recent actions without scanning the whole journal when a shorter read suffices.

## 0.10.3 - 2026-12-22

- Web and mobile can reconnect restored OMP conversations to their saved
  Session name, UUID and live Target in Tern, tmux and Herdr. When the match
  is uncertain, AX keeps the entries separate. Reading a recovered Session
  does not grant permission to send input or control its terminal.
- New AX-launched OMP panes in Zellij can keep their Session identity across
  AX restarts. Older panes and manual launches lack the launch record needed
  to verify the match.
- Open a current Tern pane link to read the conversation. If the saved history
  cannot be verified, AX can show Tern's text surface instead of an empty chat.
  Bookmark the Session UUID for use across restarts.
- OMP chats refresh when the journal changes and show the current action and
  recent steps. Reconnecting or returning to the app no longer leaves an old
  request blocking new messages.
- Find Session backups in the README, `man ax` and the
  [backup guide](https://agentswitch.org/tutorials.html#back-up-and-restore-sessions).

## 0.10.2 - 2026-12-22

- Web and mobile fetch a fresh copy of the conversation if opening a Session
  returns blank or invalid history. A failed refresh keeps the messages
  already on screen. If nothing loads, tap **Retry** in the conversation.
- Returning to a chat after a disconnect restores missing messages without
  losing your draft or scroll position.

## 0.10.1 - 2026-12-22

- Restore AX-launched OMP Sessions to **Live** on desktop and mobile when
  Tern reopens them with the AX extension. AX verifies the running Session
  before routing input, including after you switch conversations.
- If Tern already reopened a Session before the update, restart that OMP
  process once to load the updated extension. Its history remains under **All**.

## 0.10.0 - 2026-12-21

- Back up Sessions from all seven built-in harnesses with `ax backup create`.
  Save `.axbak` files locally, over SFTP, or in S3-compatible storage. Use
  `--changed` for incremental backups and `ax backup verify` to check an archive.
- Press `W` in the picker to browse archives and preview Sessions. Web and
  mobile offer Session Backups on hosts with configured `[[backup]]` stores,
  not on stateless gateways.
- Restore selected Sessions or a whole archive. `ax backup restore --dry-run`
  previews conflicts. Restore skips existing Sessions by default and refuses
  to overwrite an active Session. Restore child Sessions with their parent.
- Preserve native history by default. Use `--include-media` for inline media
  over 10 MiB. Archives can contain sensitive Session data and are not
  encrypted by AX. Store them in a protected location.

## 0.9.5 - 2026-12-21

- Remove the Targets list and New Target action from Session settings.
  Locations and desktop tabs are unchanged.
- Switch between Chat and PTY from the mobile header or Session menu
  without losing your draft or scroll position. If a Session doesn't
  support Web PTY, the control explains why.
- Open the requested tmux window and pane over a Web relay even when
  another window is active on the desktop.
- Keep recorded request failures in Session history, previews and `ax read`
  across model changes and later replies, even when the harness saved no answer.

## 0.9.4 - 2026-12-21

- Restore cycling, Normal/Insert-mode searchable `cycleView` popups across
  both Session and Location pickers for Group (`b`), State (`t` / pill), Host
  (`m`), and Mux (`X`), with live preview isolation on `Ctrl-C` and smooth
  Tern hold-to-scroll `j`/`k` repeat inside popups.
- Allow Session picker grouping by any reasonable active column from the `\`
  column selector (`status`, `lifecycle`, `activity`, `effort`, `yolo`,
  `archived`, plus `host`, `dir`, `harness`, `win`/`location` as Target,
  `model`, `run`, `state`, and `tag:<k>`) across TUI, Web, and Mobile.
- Surface live non-agent mux panes (`proc-<24hex>`) in the TUI and Web/Mobile
  Session picker with subdued dark/light styling, `Enter` focus navigation
  (including guarded Tern viewers for tmux panes), Target grouping, agent
  action guards, and a persisted `p` (`Panes: on/off`) toggle, while keeping
  `ax list` and relay exports strictly agent-only.
- Automatically stage referenced Session media under macOS TCC-protected
  directories (`~/Documents`, `~/Desktop`, `~/Downloads`) into confined
  `session-media` storage from Pi/OMP turn extensions, `ax hook`, and
  `ax media sync [id]`, and preserve user-uploaded attachments referenced by
  active Sessions past upload retention limits.

## 0.9.3 - 2026-12-21

- Render Mermaid diagrams (` ```mermaid ` / `~~~mermaid`, including
  list-indented fences) offline across Web and Mobile desktop previews, Target
  streams, thinking docks, and expanded traces using a lazy-loaded vendored
  Mermaid v11 bundle with strict CSP and XSS sanitization.
- Match active dark, light, and custom `.toml` themes dynamically with live
  re-rendering on theme changes, flicker-free SVG caching across polls/SSE,
  graceful fallback for streaming/invalid fences, `Source`/`Diagram` toggle,
  and tap-to-expand lightbox zoom (`Fit` / `Actual size`) down to 320px mobile.

## 0.9.2 - 2026-12-21

- Discover Tern windows in `ax serve` and `ax connect` outside a Tern pane.
  Web and Mobile group Tern Targets across hosts and support Tern Location
  actions, Session placement, and conversation/snapshot previews without
  unsupported browser PTY attachment.
- Add `.` to reveal the opening Session, `y` to copy the selected Session or
  Target's live Session ID, `Y` to copy the origin Session ID, `ax current`
  (`--last`, `--yank`, `--json`), and native Tern (`Ctrl-S y`) and tmux copy
  shortcuts. Toggling permissions in the TUI picker moved from `Y` to `U` (Web
  retains `Y`).
- Reuse Tern tmux viewers across split panes, guard viewer attachment, and
  deduplicate duplicate views of the same tmux Session.
- Recognize versioned `omp` binaries (`omp-X.Y.Z`) during pre-save launch,
  discovery, and input delivery.
- Style the Tern AX popup as a centered modal overlay with dimmed backdrop over
  both single-pane and split tabs, and import tmux `which-key` pane-resize
  bindings (`Ctrl-S Space p r` `h/j/k/l`, `H/J/K/L`) alongside `Ctrl`/`Alt`
  arrow resizing.
- Support comma-separated and repeated `--host` flags on `ax update`, and
  enforce real portable-test and no-color-emoji checks in `make release-check`.

## 0.9.1 - 2026-12-21

- Deduplicate AX-managed `@ax_viewer` tmux viewer tabs from Tern Locations while
  preserving viewer tab reuse and resolving the `←` opening marker to the
  authoritative tmux Target.
- Link Tern tmux viewers to the single target window with `detach-on-destroy`
  so closing a tmux window exits its viewer cleanly instead of drifting onto
  another window.
- Allow Enter in Locations to focus any live non-Session Target (shells,
  editors, or non-agent processes), opening or reusing a Tern viewer when
  visiting a tmux Target from Tern.
- Open `ax` inside Tern as a native floating popup overlay on unsplit tabs (and
  as a full-size zoomed overlay on split tabs) instead of spawning a temporary
  tab in the tab bar, returning focus cleanly to the origin pane on close.
- Unwrap tmux 3.8 `floating_pane_flag` resize bindings so all four directions
  of `Ctrl+Arrow` and `Alt+Arrow` split resizing import into Tern, and
  automatically rebuild Tern's plugin keymap layer if a settings reload drops it.
- Preserve native Pi and OMP history across forks, verify fork identity, and
  enable verified Tern input delivery.

## 0.9.0 - 2026-12-21

- Add native Oh My Pi (`omp`) Session discovery, history, search, preview,
  follow, exact resume, verified live Target routing, and cross-harness
  forking (`F` / `ax fork --to omp`) preserving compacted context summaries.
- Add native Tern multiplexer integration (`tern`) on macOS with native
  Targets, AX shortcuts (`ax bindings launcher tern`), explicit hold-to-scroll
  `j/k` navigation in Sessions and Locations, and shared grouped tmux viewers.
- Add `ax update` for standalone macOS, Linux, and Windows releases, Homebrew
  cask delegation, and SSH host updates (`--host`, `--all-hosts`, `--all`,
  `--check`, `--rollback`, optional `--require-attestation`), with daily
  background update checks and notices in the TUI and Web Settings.
- Add inline generated media previews, thumbnails, lightbox navigation, and
  streaming on the Session owner, plus same-host local fork optimization and
  incremental relay history deltas.
- Redesign Web Settings, add direct Filter, Group, and Sort controls on mobile,
  keep the preview header and actions pinned above scrolling transcripts, group
  Locations by multiplexer backend across hosts, and support renaming remote
  Sessions from the TUI picker.
- Reorganize reference adapters under `adapters/` and multiplexer helper
  scripts under `integrations/`, and fix Pi launch ownership, tmux popup origin
  handling, TUI arrow alignment, and Windows test portability.

## 0.8.6 - 2026-12-19

- Load tool details on expansion or search. Keep conversation text visible
  during retries and distinguish tool groups that share a timestamp.
- Log canceled history reads separately from server errors.

## 0.8.5 - 2026-12-19

- Package the 0.8.4 mobile and Pi improvements for all release targets. Isolate
  the Linux process tests from unrelated runner processes and clock rounding.

## 0.8.4 - 2026-12-19

- Open linked conversations before the session list loads. Fetch archived sessions
  and Terminal on demand, and compress and cache versioned web assets.
- Keep recent messages, reading position and drafts on mobile. Recover stalled
  reads on return, reuse uncertain send receipts and reattach dropped terminals.
- Show saved Pi messages as Markdown with expandable tool activity. Keep terminal
  output in Terminal when a live Pi pane cannot be linked to a conversation.
- Use a consistent reading size, larger touch controls and simpler mobile sheets.
  Keep search scope, connection errors and failed launch selections visible.
- Keep the AgentSwitch version in the web and TUI headers. Show full model identifiers
  in mobile sessions and in the selected TUI preview.

## 0.8.3 - 2026-12-19

- Swipe a mobile Session and tap Archive or Unarchive to apply the action immediately.

## 0.8.2 - 2026-12-19

- Send a message to a stopped Session from the web or CLI to resume it. Concurrent
  retries share delivery receipts and reuse the same Target.
- Reconnect to the original Codex terminal in the picker. If the terminal is
  unavailable, send or queue chat through the verified local Codex thread.
- Track resumed Pi Sessions through their native active conversation and wait
  for the Pi editor before delivering the first message.
- Show Pi conversation text on the initial read. Load tool results in the
  expandable trace view.
- Swipe left on a mobile Session to archive or unarchive it.

## 0.8.1 - 2026-12-19

- Show runtime-confirmed local sessions in Live and select the opening tmux
  pane in legacy popups and linked windows.
- Route web input to the terminal that owns a Codex thread. A locked copy
  opened by resume no longer appears as a second live Session.
- Preserve send request IDs across uncertain responses. Report when a message
  reached the terminal but submission could not be confirmed.
- Show recent conversation text before loading tool details. Compress
  transcript responses and refresh again when new output arrives during a read.
- Show the configured Codex provider alongside the model in AgentSwitch. Record
  classified send failures in the Mac relay and gateway logs.
- Verify live pane, process and endpoint identity when sending, moving or
  restoring Sessions across tmux, Herdr and Zellij. Preserve restored Target
  bindings and let the operator select which Sessions to restore.

## 0.8.0 - 2026-12-17

- Add `ax restore` for post-resurrect Session recovery across CLI, TUI, and
  Web UI (`r` hotkey, `↺ Restore N sessions? (r)` toolbar/mobile banner, and
  `GET /api/v1/restore/plan` + `POST /api/v1/restore` +
  `POST /api/v1/restore/dismiss`), with automatic pane occupancy snapshots,
  dead-pane respawn and locked split/window restoration for tmux, locked
  inventory-checked Target placement for Herdr, session-ID launch markers
  preserving live shells, and `o` closed-history projection onto resurrected
  Targets.
- Add outbound `ax connect` peer relay (`relayagent` + `peerlink`) so machines
  behind NAT or without an inbound SSH port can join an `ax serve` gateway
  with session discovery, Pretty chat, file uploads, forking, YOLO controls,
  and live PTY on Unix peers (macOS/Linux/BSD; interactive PTY is not
  supported on Windows peers), plus a dedicated Connections tab in Settings.
- Redesign Mobile Web UI with reading-first typography, flush iOS keyboard
  composer pill and tightened idle safe-area spacing, collapsible Host
  location accordions with 1-tap Host clear pill, and full Mobile/Desktop/TUI
  feature parity (full State filters, full-text transcript search toggle, Sort,
  Multi-select batch mode, per-row Location and Session action sheets,
  Desktop Preview quick actions, Tag chips, Columns width/order controls, and
  gated Account sign-out).
- Replace tmux YOLO popup panes with in-place blinking skull status and top
  notifications, harden peer ownership isolation and remote launch routing,
  and allow stopping live adopted native pane sessions.

## 0.7.0 - 2026-12-16

- Add unified multi-harness execution traces, live status/queue dock,
  cross-host/harness/model Session forking (`F`), session URL slugs,
  drag-and-drop file attachments, and inline media previews with lightbox in
  AgentSwitch Web.
- Add external file-based Web theme profiles (`~/.config/ax/themes/*.toml`)
  with Settings theme selector, system-appearance auto-switching, random theme
  on reload, and built-in Dark, Light, Tokyo Night, Dracula, Alucard, Gruvbox
  Dark/Light, OG Steam, and Win95 presets.
- Add Prometheus metrics scrape endpoint for `ax serve`, 3-level structured
  `slog` server logging (`error`, `info`, `debug`), and CodeQL, `govulncheck`,
  and Trivy CI security scanning workflows.
- Batch tmux actions over a target control WebSocket, add smooth optimistic
  key-hold pane resizing, bind `Ctrl-s \` and `Ctrl-s -` splits, unify TUI and
  Web column state in `ui.json`, and add Group by Host in Locations.

## 0.6.2 - 2026-12-15

- Add full stateless `ax serve` gateway mode (`mux = "none"`) with 1-hop SSH
  peer forwarding for remote Session launch (`ax new --detach`), detached
  resume (`ax attach --detach`), YOLO toggle (`ax permissions`), rename/tag/
  archive, stop, and peer transcript search, while preserving persistent remote
  tmux ownership even when launching or attaching with `--yolo` / `--args`.
- Add persistent AgentSwitch node identity (`~/.local/state/ax/node-id` or `node_id` in
  `config.toml`) to automatically detect self-loops and deduplicate multi-path
  SSH aliases across arbitrary topologies with no central controller daemon.
- Add production `Dockerfile`, `.dockerignore`, multi-arch GHCR release
  publishing (`ghcr.io/agentswitch-org/ax` for `linux/amd64` and `linux/arm64`),
  Option 1 Kubernetes stateless gateway manifests (`examples/deploy/k8s/`), and
  Option 2 worker-hosted `systemd` + reverse-proxy examples
  (`examples/deploy/systemd/`).
- Separate global scope filters (`Host`, `Mux`) in the top bar from pane-local
  controls across TUI and Web: Locations gains an always-visible `/` filter and
  `b` grouping (`Mux` in TUI, `Host`/`Mux` in Web); Sessions gains a dedicated
  toolbar for unified 7-option `State` and 8-dimension + `tag:*` `Group`
  parity.
- Add double-click column-edge and Locations-divider auto-fit in both TUI and
  Web, fix Web text-selectability CSS selectors with selection-aware click
  guards, fix composite tmux `pane_id` streaming and early SSH attach, harden
  kill ownership checks against stale `@ax_session` tags, and add the `ax(1)`
  man page (`man/ax.1`) to `make install`, `.deb`/`.rpm`, archives, and
  Homebrew.

## 0.6.1 - 2026-12-15

- Resolve context-window pressure (`Ctx%` / `ctx_ratio`), cost, and reasoning
  effort for Antigravity (`agy`) effort-suffixed models (such as
  `gemini-4-neon-xhigh` and `gemini-4-hydrogen-high`), refresh the embedded
  `models.json` catalog, and overlay user state snapshots on top of embedded
  defaults so newly bundled models are always available.
- Share `view.ContextUsage` between TUI and `ax serve`, exposing resolved
  `ctx_window` and zero-percent context readings cleanly in AgentSwitch Web.
- Fix Windows PowerShell quoted `-EncodedCommand` test decoding and GoReleaser
  Homebrew cask `token` syntax.

## 0.6.0 - 2026-12-15

- Add `ax serve` with an authenticated, mobile-friendly Web UI, HTTP API, SSE
  updates, Pretty transcripts, host grouping, and live PTY access to Targets.
  Add `ax mcp` for stdio clients.
- Discover Locations across active multiplexers (`mux = "all"` or `muxes = [...]`)
  with a compact active-mux header switcher, collapsible Location trees, and
  direct peer Sessions in Live Locations. Route actions to the owning mux and
  reuse the latest remembered Target when restoring a Session.
- Unify unread attention dots and animated working spinners in a single status
  column across TUI and Web, add searchable `?` help, and acknowledge unread
  events on Session visit.
- Verify Codex pane ownership before attach, send, and kill; use harness-aware
  remote directory defaults; preserve literal arguments in `ax new` and working
  directories selected by external harness adapters.

## 0.5.0 - 2026-12-13

- Add an opt-in external adapter plugin protocol (JSON-RPC 2.0 over stdio, v1)
  for both coding-agent harnesses and multiplexers, configured via
  `[[adapter]]` entries in `config.toml` and documented in `ADAPTERS.md` with
  a zero-dependency reference plugin in `examples/ax-adapter-sample`.
- Add `ax adapter list`, `ax adapter probe`, and `ax adapter check` to inspect
  built-in and configured adapters and validate external plugin executables.
- Refactor built-in harnesses (`claude`, `codex`, `pi`, `opencode`, `grok`,
  `agy`) into vertical adapters behind a shared registry, decouple
  `internal/mux` from harness-specific detection, and register `muxkeys`
  backends cleanly.
- Auto-prune empty closed Locations on complete snapshots across tmux, Zellij,
  Herdr TUI, and Herdr Desktop while preserving live empty Locations and
  closed Locations with Session history.
- Add `make canary` CLI contract tests to detect upstream harness flag drift.
- Fix Windows escape-sequence timeout (40ms), tmux double-quoted path
  unescaping, and Windows CI path/clock handling.

## 0.4.0 - 2026-12-13

- Toggle YOLO permission mode (`Y`) on verified local Sessions directly from
  the picker across Codex, Claude Code, Pi, Grok, OpenCode, and agy. Live
  Codex threads update via the control socket; other harnesses stage safe
  relaunches and report diagnostics in the preview pane.
- Integrate Grok with session indexing, live process ownership, native
  permission and turn signals, and context window reporting.
- Track active OpenCode TUI conversations via a client-scoped v2 plugin and
  opt-in hook, reading ordered v1/v2 SQLite turns and following WAL updates
  live without reindexing.
- Link active `agy` conversations to verified AgentSwitch Targets via presence locks,
  show `agy` consistently in the picker and menus, and route direct `ax pi`
  launches to their active tmux Session across `/new`.
- Translate mux keybindings bidirectionally across tmux, Zellij, Herdr TUI,
  and Herdr Desktop.
- Select and forget closed Locations in batches (`v`/`V`/`x`) or clear unused
  closed Locations (`g` then `x`) with write-lock verification. Keep `tmux`
  window names literal when breaking panes out of split Targets.
- Speed up live discovery, indexing, search, and rendering: direct Codex
  `thread/read` lookups, incremental append-only transcript parsing, versioned
  index caching (`index-v22.json`), SQLite DB/WAL stamp caching, batched open
  file descriptor checks, parallel discovery and screen sampling, ASCII/CSI
  fast paths in fuzzy search and width calculation, DEC Mode 2026 synchronized
  frame output, 20ms Escape timeout, and offline remote host backoff.

## 0.3.0 - 2026-12-12

- Browse live and saved Sessions by Location in tmux, Zellij, Herdr TUI, and
  Herdr Desktop. The header marks where AgentSwitch opened while you browse elsewhere.
- Create a Session in an exact Target, including an empty one, or name a new
  Target before launching. Move Sessions to a Target in tmux or Herdr.
- From tmux, open a verified live Herdr Session with `hc attach` without
  restarting it. The tmux picker popup stays open on errors.
- Rename the selected Session without renaming its Target. Use the live Pi
  footer for model details when the transcript lacks them.
- Distinguish delegated subagents from manual forks and sort conversations by
  activity rather than incidental transcript updates.
- Inspect tmux shortcuts and apply supported bindings to Herdr. Optional
  Neovim and zsh helpers navigate between editor splits and Herdr panes.
- SSH attaches reconnect to an existing remote tmux pane. Stopped Sessions
  resume directly on the SSH terminal unless the remote explicitly sets
  `mux = "tmux"`. Failed remote launches in a mux keep their diagnostic visible.
- Use optional Vim filter modes in popups. `ax skill setup` installs discovery
  for coding agents; `ax skill show` prints the guide from the running binary.

## 0.2.2 - 2026-12-10

### Added

- Click action hints and popup controls, or cycle session state and grouping
  directly from the title bar.
- Drag column-header separators to resize, with a live guide and width readout.
- Preview styling distinguishes headings, quotes, lists, code, diffs, and tool
  output. Codex and Claude tool results now appear alongside pi tool output.

### Changed

- Clearer row selection and pane focus preserve harness colours. The compact
  header retains the build version, and hints stay on one row.
- One delayed startup spinner replaces duplicate loading indicators.
- Help scrolls in short panes and uses one column in narrow terminals.
- Respect `NO_COLOR` and select a light palette when indicated by `COLORFGBG`.

### Fixed

- Hidden columns retain their saved order through editing, resizing, and restart.
- Failed preference writes report an error instead of a save confirmation.

## 0.2.1 - 2026-12-09

### Added

- `[` / `]` narrow or widen the selected column; widths persist across launches.
- The column menu previews width, order, visibility, and reset changes in the
  background. Enter saves; Esc restores the original layout.

### Fixed

- Session conversion accepts literal LF and CR characters inside quoted JSON
  strings, preserving multiline messages and tool results. Recovery happens in
  memory and is reported in the conversion notes; source transcripts stay intact.
- Regression coverage includes CRLF records, Unicode, large messages, escaped
  quotes and backslashes, and rejection of other malformed or truncated records.

## 0.2.0 - 2026-12-09

### Changed

- Enter, `ax attach`, and `ax new` hand off to the native harness without an AgentSwitch
  terminal proxy. Use the original `ax` version to reconnect to legacy holders.
- Bundled harness commands are TOML data with literal argv templates. Native
  interactive defaults preserve model, approval, sandbox, and trust settings.
- New-session keys launch plain sessions. The default grouping is directory;
  coordinator, recipe, and supervised-worker commands are retired.
- Native launches claim the session atomically and track its process identity.
- Run/group streaming, fleet profiles and config sync/rollback, the network panel, and legacy
  proxy reconnection are retired. Per-session local and remote reads remain.
- Wire v9 removes coordinator-only fields and launch aliases.
- Remote attach supports host-qualified IDs, destination-shell quoting, and
  automatic SSH terminal allocation. Windows defaults to no multiplexer.

- Default columns are Harness, Session (name or title), Directory, and Last opened.
  Window appears last inside tmux; other columns remain selectable.

- Repaint only changed terminal rows. Spinner and status updates no longer clear
  and redraw the entire picker, reducing flicker and tmux output traffic.

- Parse independent transcripts with up to four workers. Warm scans still reuse
  unchanged entries, and store precedence stays deterministic.
- Source builds report embedded Go module/VCS identity instead of the hard-coded
  `v0.1.0-dev` label. Release builds include their source revision and build date.

- The picker header shows matching and total session counts, clearer archive
  visibility, and when filters were automatically broadened to reveal history.
- Hints stay on one row. Use h/l for columns, x to stop, t to choose state, and
  b to choose grouping. Each launch shows all sessions, including archived rows.
- Empty searches explain the current view, and fallback explanations stay visible
  while browsing. Existing layout and shortcuts are preserved.

### Added

- Native session conversion between Codex, Claude Code, pi, and Antigravity CLI
  with `ax convert`. Source sessions remain intact; unsupported content requires
  explicit loss acceptance. Tool history, native resume, and new-turn persistence
  are checked against the installed harnesses.

- Native tmux popup bindings inherit the active pane's directory. Release
  archives and Linux packages include the optional `ax.tmux` snippet. Terminal
  shortcut guidance covers tmux, iTerm2, and Windows Terminal.

- Mouse selection, double-click to open, group folding, column-header sorting,
  range selection, pane scrolling, and draggable explorer/preview dividers.
- `layout = "side-by-side"` places the explorer left of the preview. Stacked
  remains the default; `\` toggles layouts, with Ctrl-L as an alias. Divider sizes persist per layout.
  `mouse = false` disables capture. Narrow terminals fall back to stacked.

- `LAST OPENED` shows minutes, hours, or days since opening a session through ax
  on this machine. The preview includes its exact timestamp. Unknown history is
  shown as `?`; transcript activity remains in `AGE`.

- `ctrl-r` resets view filters and selections, includes archived sessions, and
  expands groups without changing grouping, sorting, or columns. Rebind with
  `[keys] reset_view`.

### Fixed

- Index and status refreshes use one picker snapshot; configuration reload errors
  preserve the current view and display the failure.
- Mounted stores retain their owning environment when resumed. OpenCode v2
  sessions are indexed alongside v1; custom databases keep separate previews
  and resume through the native private server.
- Unicode search highlighting preserves character boundaries.

- Default-store resume preserves the harness's normal configuration lookup;
  Claude no longer enters onboarding because `ax` injected its default store path.
- Editing a filter selects its best match and resets the viewport. Queued input
  is ranked in batches; long-title fuzzy scoring visits matching positions only.

- ANSI color sequences no longer consume column width or hide harness labels.
- Discover nested Pi sessions by header identity and resume their exact files.
  Automatic Codex discovery includes archived transcripts.

- Corrupt JSONL records no longer hide later Claude, Codex, or pi activity from
  the index, preview, search, and turn readers. Large records remain supported.
- WSL discovers stores with quoted/custom automount roots and Windows-form home
  overrides, and translates Windows working directories in env-selected stores.
- OpenCode sessions with unset model or usage fields remain visible.
- tmux focus, input, capture, retag, and closing target the selected pane. Split
  siblings keep their own tags and remain open. Concurrent multiline sends use
  separate paste buffers.

- Expanding completed runs, including through reset view, persists across picker
  opens. Help and footer shortcuts reflect effective custom bindings.

## 0.1.6 - 2026-10-13

### Changed

- Reuse fuzzy-scoring buffers, skip unchanged terminal frames, and reuse the
  initial local scan when remote hosts report. Picker loading no longer runs
  worker repair and retention maintenance.
- Transcript content searches and previews run off the input loop with bounded
  local concurrency. The fallback searcher reads lines and stops at its hit cap.
- Recent previews retain only the requested turns while parsing. Preview caching
  is bounded to 32 entries and 8 MiB of text, except for one oversized preview.
- Unchanged index refreshes track paths without copying the full parsed-session cache.

### Fixed

- Copying a built-in store path into config no longer disables relocation-env
  and WSL store discovery. Custom store paths still override auto-discovery.
- Recognized local Claude/Codex/pi file stores resume with their owning home; Claude
  transcript relocation stays in that store instead of the primary one.
- Index caching checks transcript size, format, and ID pattern as well as modification time,
  reapplies current store labels/path translation, and replaces its file atomically.
- Duplicate chats across local stores resolve to the primary copy. Deduplication
  no longer hides a different harness's session with the same ID.
- Windows WSL discovery decodes Unicode distro names, includes root's home, and
  enumerates only running distros to avoid starting stopped ones during navigation.
- Transcript text preserves all message text blocks. Search sidecars are replaced
  atomically and invalidated when the parser format changes.
- Ripgrep search results support Windows drive paths and filenames containing colons
  or newlines. Pending content searches still complete after committing the query.

### Known limitations

- Cross-OS resume requires a compatible harness runtime.

## 0.1.5 - 2026-09-08

### Added

- **Every launch carries an ax preamble.** A session started with
  `ax <harness> "TASK"`, `ax continue`, `ax restart`, or `ax coordinate` gets a
  short system-prompt block ahead of any `--behavior` text: it runs under ax,
  its session id and run, the common verbs, and a pointer to `ax help`. Codex
  and other harnesses with no system-prompt flag get it folded into the task.
  A launched session no longer has to be told what ax is before it can
  delegate, wait, recover, or message other sessions.
- `--max-auto-turns N` caps every automatic submission of a self-propelled
  session. `ax result` reports a cap's reason (`fail_reason` in JSON).

### Changed

- Automatic continuation now has a finite default budget: six submissions total
  and three consecutive turns without workspace progress. `--max-auto-turns`
  overrides the total. Error retries, worker wakeups, and lost-submit retries
  share that budget; the count is persisted before sending input.
- Progress tracks changed file contents, or the selected `--propel-watch`
  artifact. Worker turnover and unchanged-file touches no longer count.
- `ax coordinate` defaults to 250,000 run tokens and a 30-minute timeout, with
  explicit launch flags overriding both. Its bundled behavior is shorter and
  uses coherent deliverables, decision events, and bounded targeted repairs.

### Fixed

- A failed acceptance check cannot be overridden by a completion sentinel in a
  self-propelled run. Failed checks feed bounded evidence into the next prompt;
  `PROJECT-BLOCKED` stops instead of triggering another continuation.
- Self-propelled Claude Stop hooks no longer prematurely conclude a task or
  close its holder. Budget failures produce a failed result with `fail_reason`.
- Automatic retry settings survive remote launch forwarding, and a human wait
  or an acknowledged active turn cannot trigger a lost-submit retry.

## 0.1.4 - 2026-09-05

### Fixed

- **WSL store discovery is memoized once per process.** v0.1.3 resolved the
  cross-boundary stores per harness on every `config.Load`, spawning
  `wsl.exe -l -q` on Windows or walking `/mnt/*/Users` in WSL up to four times
  per load, and several times a second in the picker's reindex tick. Discovery
  now runs once behind `sync.Once`; a distro started later is seen on the next
  ax start.

## 0.1.3 - 2026-09-05

### Added

- **Multiple transcript stores per harness.** `glob` (and opencode's `db`)
  accept a list; the first entry is the primary store ax resumes from, the rest
  are indexed too. With no explicit `glob`, ax resolves a built-in harness's
  store from its relocation env var (`CLAUDE_CONFIG_DIR`, `CODEX_HOME`,
  `PI_CODING_AGENT_DIR`, `XDG_DATA_HOME`) when set.
- **WSL cross-boundary indexing.** Inside WSL, ax indexes the Windows-side
  stores (`/mnt/c/Users/*/.claude`, ...), so sessions started through a Windows
  CLI reached over interop are visible in the same list. Their harness cell
  carries a dimmed `·win` badge, and a recorded Windows working directory is
  translated to its mount path. A native-Windows ax discovers running distros'
  stores the same way (`·wsl`). Disable with `auto_stores = false`.
- **`ax config stores`**: a read-only view of every transcript store ax indexes
  per harness, with match counts and newest age, plus a warning when a harness
  binary resolves to the Windows install through WSL interop. Wire schema
  bumped to v8 (additive: the foreign-store badge).

## 0.1.0 - 2026-07-10

First public release.

ax is a daemonless session switchboard and control plane for command-line
coding agents. It reads the transcripts each agent harness already writes
(Claude Code, Codex, opencode, pi), lists every session in a unified terminal
picker, and resumes any session by running that harness's own resume command.
ax has no LLM of its own, no daemon, no accounts, and no telemetry.

### Added

- **Unified picker** across Claude Code, Codex, opencode, and pi: one
  searchable list with filtering, transcript content search, session grouping
  by project or run, sortable columns, a transcript preview, and a run-tree
  view for multi-agent work.
- **Session holding without a mux**: ax's own holder keeps harnesses alive
  when you detach (`ctrl-a d`), with `ax attach` to return. tmux and zellij
  backends supercharge this when present; none is required.
- **Shell verbs** to launch and drive sessions: `ax claude "task"`, `ax new`,
  `ax continue`, `ax restart`, `ax read`, `ax send`, `ax wait`, `ax result`,
  `ax tag`, `ax ask`, `ax reply`, `ax kill`, `ax search`, `ax runs`,
  `ax metrics`, `ax check`. One session can launch and steer others through
  these verbs.
- **Hard fences** on cost, tokens, fan-out, recursion depth, and time. Limits
  set at launch are enforced mechanically, cascade-killing a run when one
  trips.
- **Write fence**: `--write GLOB` confines a session's file writes to matching
  paths and denies mutating shell; `--no-write` allows no writes at all;
  `--no-subagents` denies in-process subagents. Fencing is fail-closed: a
  harness ax cannot fence refuses a fenced launch unless `--fence best-effort`
  opts into launching unfenced with a warning.
- **Compose chooser** (`c`, `C`, or `ctrl-n` in the picker): walk a launch
  through a harness, a mode of plain / behavior+prompt / recipe, and a
  directory. Behaviors are your instruction files (`--behavior PATH`,
  path-only, or `--behavior-text` inline); recipes are your flat scripts, run
  as tracked ax runs. ax ships no recipes, behaviors, prompts, or presets; it
  reads content you own via the `behaviors_dir` and `recipes_dir` config keys.
- **Remote host federation**: sessions from other machines fold into the same
  picker over SSH or any transport you configure, with no daemon and no open
  port. `ax config sync` pushes a portable settings profile to your hosts.
- **Self-propel** (experimental, pi and codex): `--self-propel` re-invokes a
  session that ends its turn with the task unfinished, so a one-burst local
  model keeps grinding until a done sentinel, an accept check, a human wait,
  or an idle cap stops it.
- **Windows native support**: the process backend runs each harness under a
  ConPTY confined to a kill-on-close job object and drives steering input over
  a per-session named pipe.
- Lifecycle hooks (`ax hook install`), notify integrations (bell, tmux, or any
  shell command), extensions (`ax-foo` on PATH becomes `ax foo`), retention
  and reaping controls, cost/token metrics with a Prometheus textfile export,
  and an offline mode.

### Known limitations

- Remote compose aborts with an explicit unsupported message instead of falling
  back to a plain remote launch. Choose local for composed behavior or recipe
  launches. For remote work, run `ax <harness> "task" --host H`, `ax new` on
  that host, or an explicit transport command.
- The write fence is hook-enforced for Claude Code only; codex, pi, and
  opencode refuse fenced launches unless `--fence best-effort`.
- `--self-propel` is new; expect rough edges outside the pi/codex local-model
  workflows it was built for.
