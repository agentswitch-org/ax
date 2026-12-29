# AgentSwitch (`ax`)

**A Layer 3 session control plane for command-line coding agents.**

AgentSwitch works with your terminal Clients and coding-agent CLIs so you can discover, search, preview, resume, move, and convert conversations across every harness from one fast keyboard interface — locally, over SSH, or from a browser and phone.

[Website & Docs](https://agentswitch.org) · [User Guide](https://agentswitch.org/tutorials.html) · [Reference](https://agentswitch.org/manual.html) · [Releases](https://github.com/agentswitch-org/ax/releases) · [Changelog](CHANGELOG.md)

---

## Why AgentSwitch exists: the three layers

Most terminal agent setups mix three different jobs together. Keeping them separate lets you switch harnesses or Clients without losing your workflow or history:

| Layer | Examples | What it owns |
| --- | --- | --- |
| **Layer 3 — Control plane** | **AgentSwitch (`ax`)** | Cross-harness indexing, full-text search, Locations sidebar, live status & attention dots, YOLO permission toggling, history conversion, optional `ax serve` viewport & `ax mcp` |
| **Layer 2 — Clients & transport** | tmux, Zellij, Tern, Rex, Herdr TUI, Herdr Desktop, SSH, external Client plugins | Live panes, splits, windows/tabs, rendering, and remote connections |
| **Layer 1 — Agent harnesses** | Claude Code, Codex, pi, Oh My Pi, OpenCode, Grok Build TUI, Antigravity CLI, external plugins | The model loop, tools, auth, native TUI, and on-disk transcripts/databases |

On macOS and Linux, AgentSwitch keeps each [managed Session](#attach-and-detach) running on its original host. Start in tmux, attach from Zellij or a plain terminal, and come back from your phone. All three see the same native CLI. Only AgentSwitch owns the managed Session and PTY. Each **Client** (for example, tmux, Tern or Rex) controls its own panes and layout.

---

## Install

**macOS (Homebrew)**

```sh
brew install --cask agentswitch-org/ax/ax
```

**macOS & Linux (standalone installer)**

```sh
curl -fsSL https://agentswitch.org/install.sh | sh
```

**Windows (PowerShell)**

```powershell
irm https://agentswitch.org/install.ps1 | iex
```

Prebuilt archives (macOS, Linux, Windows for `amd64`/`arm64`) plus `.deb` and `.rpm` packages are attached to every [GitHub Release](https://github.com/agentswitch-org/ax/releases).

Standalone Unix installs go to `~/.local/bin` (`AX_INSTALL_DIR` overrides it; `AX_RELEASE_TAG` pins a tag). Homebrew prereleases use the `agentswitch-org/ax/ax-rc` cask.

Already running agents? Installing or updating AgentSwitch doesn't take over their terminals. [Save and restart each Session](#attach-and-detach) when it's safe to quit the original agent.

### Updates

Check `ax help` first. If it doesn't list `ax update`, use your original installer to get a release with update support. Older versions may treat an unknown command as an agent prompt.

```sh
ax version --json                  # How this copy was built and whether it can update itself
ax update --check                  # Compare with the latest stable GitHub release
ax update                          # Install a newer stable release (standalone or Homebrew)
ax update --host homelab --check   # Inspect one configured SSH host
ax update --all-hosts              # Update all configured SSH hosts
ax update --all                    # Update this computer and all configured SSH hosts
ax update --rollback               # Restore the previous local standalone binary
```

Self-update works on standalone macOS, Linux, and Windows releases (`amd64` or `arm64`) installed in a user-owned directory (`~/.local/bin/ax`, custom `AX_INSTALL_DIR`, or Windows `%LOCALAPPDATA%\ax\versions\`). On Homebrew cask installs (`agentswitch-org/ax/ax` or `ax-rc`), manual `ax update` delegates directly to `brew upgrade --cask`. For standalone and SSH installs, the caller downloads the archive, checks its size, GitHub SHA-256 digest and `checksums.txt`, and sends it over SSH when updating remote hosts. The destination verifies Go build metadata and runs the staged binary before replacing `ax` atomically. No `sudo`, agent restart, or remote GitHub access is needed. Use `--host NAME` or `--all-hosts` with `--rollback` to restore previous remote binaries. Rollback keeps automatic updates from reinstalling that release.

Use `--version vX.Y.Z` to select a stable release or set `AX_RELEASE_TAG`. Neither permits a downgrade. Add `--json` for scripts. Pass `--require-attestation` (or set `require_attestation = true`) to additionally verify GitHub workflow provenance via an authenticated `gh` CLI (`gh attestation verify`).

**Automatic updates are enabled by default for standalone release builds.** Opening the interactive picker or running `ax serve` checks in the background at most once per day (retrying after 1 hour on transient errors), installs newer stable standalone releases automatically, and surfaces update notices in the TUI and Web Settings → About. Package-managed releases (such as Homebrew) check daily for notices without running your package manager unattended. Source and `go install` builds never self-update. Put these top-level settings before any tables in `~/.config/ax/config.toml` to customize or disable automatic updates:

```toml
auto_update = true                 # Set false to disable automatic local updates
auto_update_hosts = ["homelab"]    # Opt in specific configured SSH hosts
require_attestation = false        # Set true to require `gh attestation verify`
```

See `ax log` for background update results. `offline = true` or `AX_OFFLINE` disables all network updates.

**Other installations:** use your system package manager for `.deb`/`.rpm` packages, or `go install github.com/agentswitch-org/ax/cmd/ax@latest` for Go installs. To track development, use `ax update --channel canary --check` to compare against `master`, then test and rebuild your checkout with `make build`. The updater never overwrites source builds or follows a symlink to update a managed executable.

### Teach your coding agents to use `ax`

Run once per machine as your user so Claude Code, Codex, pi, OpenCode, and Antigravity CLI know how to inspect and coordinate sessions with `ax`:

```sh
ax skill setup
```

`ax skill setup` writes a tiny stub pointing to `ax skill show` (embedded in the binary, so upgrades stay in sync automatically). Preview changes with `--dry-run`, inspect with `ax skill status --json`, or clean up with `ax skill remove`.

---

## Quick Start

```sh
ax                                # Open the interactive Session & Location view
ax new                            # Start a new native Session in a chosen directory & Location
ax new --detach --dir /path --host devbox codex  # Use a project directory on the SSH host
ax codex "fix the failing test"   # Launch a harness in this terminal
ax list --all                     # List local Sessions (add --federated for SSH hosts)
ax current --last --yank          # Print and copy the current Session ID, or the last opened one
ax search "rate limiter"          # Full-text search across saved transcripts
ax send --no-resume ID -- "status" # Never restart a stopped Session to deliver text
ax attach <id>                    # Join a managed Session here or resume saved history
ax attach <host>/<id>             # Attach to a Session on a configured SSH host
ax permissions <id> on            # Toggle YOLO mode locally or on a remote host
ax convert <id> --to pi           # Convert conversation history to another harness
ax backup browse                  # Open the Session Backup Explorer (W in the picker)
ax serve                          # Start the optional Web/Mobile companion & HTTP API
ax mcp                            # Expose AgentSwitch tools over Model Context Protocol (stdio)
ax acp <id>                       # ACP stdio agent command for an existing local managed run
```

---

## Core Workflows

### Attach and detach

Install the harness on the machine where you want it to run. On macOS and Linux, AgentSwitch starts interactive Sessions and resumes stopped ones under a supervisor or reports why it can't start them. This applies to built-in harnesses and configured interactive commands, including detached starts, the picker and Web. A supervisor for each Session owns the agent process and its terminal (PTY). It uses a private local socket. You don't need a Client, a global daemon or a listening network port.

1. Run `ax codex` in a project directory, or choose **New session** in the picker. Press `Ctrl+]` in the terminal to detach. The agent keeps running even after the last viewer leaves.
2. In another terminal under the same account, run `ax list --json` and pass its full `id` to `ax attach ID` (or `HOST/ID` over SSH). Explicit `ax attach` **always stays inline here**, even inside a Client or split.
3. Or press `Enter` / `E` on **one live managed Session** in a launcher popup or direct `ax` / `ax pick`. AgentSwitch **always focuses an already-open verified viewer in this client first** — even from a freshly split pane — without creating a duplicate or affecting another client. Reuse prefers the current pane/tab and calling parent, and can cross **reachable parents within the same client** where safe:
   - **tmux**: other unattached, ungrouped, unlinked ordinary sessions on the same server when the caller owns a verified sole attached client (never touches sessions with another client).
   - **Tern**: other projects (sessions) within the same Tern window.
   - **Rex**: other sessions on the same local server for the verified invoking app when no other app client is attached and **Remote Control** allows switching.
   - **Herdr / Zellij**: other workspaces/spaces (Herdr) or unattached sessions (Zellij) in the same local instance.
   - Outside that scope (another terminal, tmux server, Tern window, Rex app, shared session, or unverified peer), reuse does not apply.
4. **Only if unopened in this client** (the calling parent is the default for **creation**, not a reuse ceiling):
   - **Verified split** (2+ live tiled panes/blocks): uses the exact calling pane — tmux/Tern/Rex popups use [cooperative idle zsh handoff](#set-up-your-shell-and-start-a-session) (`integrations/zsh/ax.zsh`, no drafts lost, safe fallback to a new window/tab); direct `ax` / `ax pick` joins inline in supported tiled splits (including Herdr and Zellij).
   - **Unsplit** (or Herdr/Zellij floating popup): opens a new window or tab in the **calling parent** (tmux session, Tern project/session, Rex folder/session, Herdr workspace/space, Zellij session), including supported stopped local history in tmux, Tern and Rex (direct Herdr/Zellij splits resume inline).
   `Ctrl+]` detaches just this connection. If a filter hides the Session, try **All Locations**.

**What’s shared?** AgentSwitch owns one harness and one PTY per run on the host. Each client keeps its own view, scroll position and detach; all clients share the PTY, input stream, unsent native prompt and active terminal grid. Coordinate before typing.

**Separate controls.** Explicit `ax attach ID` stays inline here. Inside an already-attached viewer, `Ctrl-s a` is separate from the Client shortcut that opens the picker and switches only that viewer inline. Batch and background opens (`O`, or multi-select `Enter`) skip live managed Sessions; `ax attach --detach ID` leaves live runs alone; noninteractive focus refuses managed Sessions. Explicit destinations (`c` / `C` on a concrete or parent Location, `--target` / `--location-json`, `M` on stopped history, `r` / `ax restore`, `O` on a closed Location) use that destination instead of caller split/parent placement. Verified unmanaged panes retain native focus controls.

**Which Location is shown?** A managed Session can have several independent concrete Locations or none. Its identity stays stable across clients, and the first verified Location attachment sets the preference. Joining elsewhere, typing and scrolling don’t change it or move other clients. If the preferred attachment is gone or its Client is disabled, the terminal picker can show another verified Location or none. `L` (**Go to Location**) reveals the displayed Location without visiting it. `ax inspect ID --json` reports `location_keys` and, when verified, `preferred_location_key`. These are for discovery, not input or control.

To start without attaching your terminal, run `ax new --detach --dir "$PWD" --json codex`. If no Client is available, the agent runs headless. Leave out `--target` and `--location-json` in that case. Starting a shell or placing a viewer in a specific concrete Location requires a Client.

**Switch here (inside an attached viewer).** Separate from the Client shortcut that opens the picker, pressing `Ctrl-s` then `a` inside a managed terminal switches only this viewer inline to another live local managed Session on that host (`Ctrl-C` cancels). A native Client binding can intercept the chord first and open its own picker. AgentSwitch doesn't intercept shell input. Press `Ctrl-s` twice to send one literal `Ctrl-s` to the harness. Other suffixes and bracketed paste pass through.

**Scroll here and mouse handling.** AgentSwitch does not force mouse reporting by default, so plain drag selection, link clicks and native terminal or Client scrolling work normally whenever the harness isn't tracking mouse input (including on passive views, redraws, scrollback and attach). When a harness enables mouse tracking, only the live foreground viewer mirrors its exact mode and encoding (preserving TUI clicks, drags and application wheel with modifiers); passive views keep mouse tracking off so coordinates never misalign. Use `Shift-PageUp` / `Shift-PageDown` to browse this viewer's copy of up to 2,000 scrolled rows (plain selection and link clicks stay available in scrollback), and press `Shift-End`, scroll back down, enlarge until the snapshot fits, or type to return live. To use the mouse wheel to scroll AgentSwitch's per-client history on one terminal (for example in an alternate-screen harness or passive view), press `Ctrl-s` then `w` to toggle per-terminal AX wheel capture (off by default; yields to harness mouse tracking on live foreground, and pressing `Ctrl-s` then `w` again restores native selection and link clicks). Alternate-screen history ends when the app leaves that screen. A terminal or Client can reserve these gestures. Use `ax read ID` for saved turns.

**After updating, if you still can't select chat text**, detach the old terminal with `Ctrl+]` and run `ax attach ID` using the new binary. This restores normal selection even on older supervisors that forced wheel capture. It doesn't restart the harness. Each open terminal needs to reconnect separately. The `Ctrl-s w` toggle needs an updated supervisor. If tmux uses `Ctrl-s` as its prefix and binds `Ctrl-s` to `send-prefix`, press `Ctrl-s Ctrl-s w` to reach the toggle.

**Native terminal scrollback.** An updated supervisor can give a joining or reconnecting terminal a limited number of retained rows that scrolled off the main screen. Background terminals can also receive newly scrolled rows. Redrawing in place or switching to the alternate screen doesn't create main-screen history. Reconnecting a new viewer alone won't upgrade the supervisor. Tern native chat scrolls its own transcript, not these terminal rows.

**One shared PTY, stable focus.** Switching focus or clicking between terminals leaves the harness grid alone. Typing in another terminal fits the grid to that terminal. The active terminal's real resizes and font zoom still reach the harness. Joining, scrolling or resizing a background pane doesn't take over the size. Input and the prompt are shared. This behavior requires an updated supervisor, not just a new `ax attach` client.

Each terminal can wrap ordinary streamed text at its own width. A full-screen or cursor-positioned interface has one layout: a narrower pane can crop the right edge, and a wider one can have unused space. When a main-screen chat has scrolled, a taller terminal can show available earlier rows above the live conversation, keeping the prompt near the bottom. Alternate-screen applications keep their own layout.

**Native rich chat in Tern (TSP).** In a direct local Tern pane (not SSH, not nested inside tmux/screen/Zellij/Rex/Herdr), attaching or starting a managed Session (`ax claude`, `ax codex`, `ax omp`, `ax agy`, `ax new`, `ax attach ID`, or visiting from `ax pick`) runs a verified Tern Surface Protocol (TSP) capability handshake and opens Tern's native rich chat surface by default (`tern_native_chat = true`). AgentSwitch remains the sole harness owner on one PTY; simultaneous tmux, Rex, iTerm2, and Web clients keep their unmodified terminal views without resize interference or TSP bytes ever touching the shared PTY.

- **Rich turns & independent composer:** Renders Markdown turns, collapsible thinking blocks, tool cards, structured edit diffs, checklists, and live transcript/feed streaming where the harness exposes structured data, paired with a local docked composer (`Enter` sends, `Shift+Enter` inserts a newline, native Tern editing/undo supported). Your composer draft stays local until submit and never dirties another terminal's PTY draft.
- **Before switching or detaching:** Native chat refuses both while the composer contains text. This includes choosing another Session from Terminal's picker. Send the draft or copy it elsewhere and clear it first. `Ctrl+C` clears when idle or after the Session ends, but interrupts the harness while working. Drafts live only in this viewer and cannot survive shutdown.
- **Guarded submit & real-terminal escape hatch:** Submitting verifies the pinned Session ID, run ID, input sequence, PTY readiness, and absence of an unsent PTY draft or active prompt before delivering plain text (never double-sending). For native approvals, `/model`, `/new`, `!` shell escapes, or raw TUI interaction, press `Ctrl+T` (or click **Terminal**) to suspend rich chat and open the real PTY viewer inline; press `Ctrl+]` to return to rich chat with your local draft intact. `Ctrl-s a` switches inline to another live local managed Session, and `Ctrl+]` in rich chat detaches only this viewer.
- **Opt-outs, limits & recovery:** Set `tern_native_chat = false` in `config.toml`, or run `TERN_TSP=0 ax attach ID` / `AX_TERN_NATIVE_CHAT=0 ax attach ID` (`tern plain ax attach ID` also sets `TERN_TSP=0`) to use the plain PTY viewer. Unsupported terminals, remote SSH sessions, nested multiplexers, or TSP handshake/surface errors automatically fall back to the plain PTY viewer without interrupting the harness. History in the live surface is bounded to the newest turns (use `ax read ID` for older history); if a guarded send cannot be confirmed, AgentSwitch warns and blocks retries until you verify in Terminal (`Ctrl+T`). No Tern user settings are modified.

**After updating AX**, there is **no automatic restart**: reattaching keeps existing supervisors on their previous behavior until you upgrade them explicitly (`ax supervisor status` / `ax supervisor upgrade`) or save and restart the Session normally, and updated `integrations/zsh/ax.zsh` hooks take effect only in a new interactive zsh shell. Save unsent input and confirm resumable history before ending an old run.

**Who visited or typed?** On the agent host, use the full local Session ID: `ax inspect ID --json | jq .client_registry`. `client_count` counts distinct clients across runs; `connected_count` counts those attached now. With the current supervisor, only a successful terminal stream join sets `last_visit`. Only accepted input sets `last_interaction`. Focus, scrolling, resizing and preference changes set neither. Missing history means unknown, not zero. [Client history](API.md#client-history) is local metadata, not a lock or a way to control another client.

**If a viewer falls behind**, AgentSwitch buffers short bursts. It disconnects just that viewer if its output buffer fills or a local viewer write or input acknowledgement stalls for 15 seconds. An idle terminal doesn't time out. Check `ax list --json` and use `ax attach ID` for the same live Session. Check the prompt and recent output before typing again: the agent may have received your last input.

**After `/new` or `/resume`**, an attached terminal follows the running harness. A Web terminal disconnects when AgentSwitch detects a different Session or loses track of the current one. Check `ax list --json` and reopen the verified Session. If the ID is uncertain, don't start another copy or try to stop the agent using its previous ID.

**Stopping affects everyone.** Quit the harness normally or use `ax kill ID` to stop it. If the harness saved a resumable conversation, `ax attach ID` starts it again from history. A host reboot ends the process; saved history doesn't restore an in-flight turn.

**Permission restarts.** Before `ax permissions ID on|off`, finish work, confirm the Session is saved and idle, and copy any unsent draft. A managed restart requires a ready foreground terminal with no detected draft. Input from another client during preflight cancels the restart. If an older supervisor cannot check this, quit the harness normally and change permissions on the stopped Session instead.

A restart replaces the harness, not its terminals. Clients disconnect; AgentSwitch doesn’t reopen them or transfer them to a replacement run. Check the Session ID and new `run_id` with `ax inspect ID --json`. Each client must choose to rejoin with `ax attach ID` or reopen the Session PTY in Web. If the Session is stopped, attaching starts a new run from saved history.

**Prefer Location.** In Sessions, press `M` on a live local managed Session (**Prefer Location** in the picker and Web). Choose a concrete Location with a verified attachment to that same run. For several managed Sessions, only shared attached Locations qualify. Select unmanaged Sessions separately. Changing this preference doesn’t count as a visit, create a Location or client, move or focus a pane, or change any client.

To add a Location, including the first one for a headless run, open the desired terminal yourself and run `ax attach ID` there. Leave it attached. Enable the relevant Clients for discovery (for example `muxes = ["tmux", "tern", "rex"]`), refresh the list and press `M`. A parent, **New Location**, Project or entry under **Clients** isn’t an attachment.

From the CLI, `ax move ID --to tern::Review` works only if exactly one attached concrete Location matches the Tern session `Review`. In tmux, `--to review` normally matches `ax-review` (`mux_prefix = "off"` uses the literal name). For an exact match, copy `instance`, `session_id` and `window_id` from the attached Location in `ax list --json` into one JSON object and pass it as `ax move ID --location-json "$location"`. Check the run and Location keys with `ax inspect ID --json` if a match is missing, stale or ambiguous.

**Move to Location** still moves live unmanaged panes within their own Client. For a CLI batch use `ax move --tag team=review` or `ax move --run review`. The CLI skips stopped Sessions and exits nonzero on partial failure. In the picker, scroll **Move failed** with the arrow keys and press `Esc` to return without retrying. Only failed Sessions stay marked.

**Upgrading a managed Session.** Reattaching with a newer `ax` never replaces a running supervisor automatically, even after the last viewer detaches. On macOS and Linux, inspect running local supervisors and their version evidence (without guessing) using:

```sh
ax supervisor status               # Inspect all local managed supervisors (read-only)
ax supervisor status ID --json     # Inspect one exact full local Session ID
```

New supervisors report attested build metadata (`version`, `commit`, `protocol`, `binary_sha256`, `capabilities`; also surfaced as `supervisor` in `ax inspect ID --json`). Source `git describe` versions (such as `v0.10.5-478-g...`) sort after their base tag so downgrades to older tags are refused. Older supervisors that predate this metadata are reported explicitly as `unknown` and are never guessed or auto-killed. `ax supervisor status` is strictly read-only (never writes OMP `.check` files or exposes raw launch arguments such as system prompts or config paths; only safe redacted mode summaries are shown).

To upgrade an idle, saved, supported local Session (`claude`, `codex`, `opencode`, `grok`, `agy`, `omp`, `pi`) onto the installed `ax` binary while preserving verified launch arguments, permission modes, store environment, working directory, history and identity:

```sh
# 1. Run live preflight preview and obtain a token bound to run, input_seq, and history (stops nothing)
ax supervisor upgrade ID --run-id RUN_ID

# 2. Execute the SIGTERM-only guarded stop and same-Session cold resume onto installed ax
ax supervisor upgrade ID --run-id RUN_ID --confirm TOKEN

# 3. Reattach terminals as needed (existing viewers disconnect during cold resume)
ax attach ID
```

**Limits and recovery.** `ax supervisor upgrade` operates only on local AX-managed supervisors. It requires one full Session ID and the pinned `--run-id`. Preview stops nothing. Any later input or saved transcript change invalidates the confirmation token.

AX must verify that the harness's native resume command selects the exact saved Session. A custom command that continues the most recent conversation could open a different Session, so AX refuses the upgrade before stopping the run. Check the resume configuration and saved identity before trying again.

Current supervisors send `SIGTERM` to the harness’s private process group. A guarded stop never escalates to `SIGKILL`. If the leader or another group member remains after three seconds, the upgrade launches no replacement. The supervisor retains the Session claim until the group exits. An ordinary explicit stop is a separate, potentially forceful action.

Older supervisors retain their own group cleanup behavior, which can kill remaining workers after the leader exits. Legacy OMP supervisors with `stop_omp_ready` can upgrade after confirmation only when identity, PTY readiness, held lease, live editor and queue, and launch arguments all check out. Their version is `unknown`; AgentSwitch makes no downgrade assumptions. Other legacy supervisors refuse rather than falling back to an unguarded stop.

Upgrades refuse active, waiting, pending-prompt, unverifiable OpenCode prompt, draft-bearing, unready, switched (`/new`), non-resumable, ambiguous, unmanaged, stale, self-hosted, `current` or `ahead` runs. Custom shells, unverifiable launch options and in-place permission mode divergence also block upgrade.

If refused or timed out, finish work, copy drafts and quit normally (`Ctrl+]` only detaches). If the leader has exited, let remaining workers finish. Check `ax supervisor status ID` and `ax list --all --json` before resuming once with `ax attach ID` or `ax attach --detach ID`. Verify the new `run_id` with `ax inspect ID --json`. On post-stop failure or uncertain acknowledgement, check `stopped_old` and `started_new`; AgentSwitch never retries blindly.

**Started elsewhere or with an older launcher?** AgentSwitch can visit verified native panes where supported, but can't take over a running terminal. For Claude Code, Codex, Pi, OMP, OpenCode, Grok and Antigravity CLI (`agy`):

1. On the original host and user account, match the harness, directory and full Session ID in `ax list --all --json`. Check `ax config stores` for missing or duplicate histories. A `pane-` or `proc-` reference isn't a saved ID.
2. Finish the turn, copy any unsent draft, confirm the harness saved resumable history and quit it normally in the original terminal. Check there even if the row looks dormant. A writer lock or `observed_only` report doesn't grant terminal access. If the writer is still active or uncertain, don't start another copy.
3. Run `ax attach ID` with **one** verified ID, or open the stopped row in the picker or Web. Check `ax inspect ID --json` for `managed: true` and a `run_id`. Later attaches join that run. The native ID, directory and transcript stay in place. Don't pass a native resume selector to `ax HARNESS`.

For Claude Code or OMP subagents, use the main conversation. For a moved OMP Session, use the destination copy. If no resumable history exists, keep the original terminal open.

Direct interactive commands need terminal input and output. Without a terminal, use `ax new --detach --dir DIR HARNESS` or `ax attach --detach ID`. Print and other noninteractive commands keep their normal behavior. Platforms without managed terminals, including Windows, retain native launch and focus behavior.

If `ax list --json` shows a separate `pane-` row, AgentSwitch couldn't link that foreground agent to a saved Session. A matching directory, title or start time isn't enough. If Pi and OMP use the same UUID, check the harness and Location on the live row rather than resuming a saved copy by ID. Select the live row to visit its Location. If AgentSwitch can't verify the owner before closing it, quit the agent in its original terminal.

#### Terminal protocol fidelity and limits

**Selecting text and opening links.** Leave AX wheel capture off for normal selection. The terminal decides how to open links. In tmux, the outer terminal must also support `hyperlinks`. AX preserves valid ASCII `http`, `https`, `file` and `mailto` OSC 8 links on redraw. A cropped pane or a program that positions each row separately can split a plain URL. Widen the pane before copying. Only the active terminal handles clipboard requests; clipboard access depends on the terminal and, in tmux, `set-clipboard`. AX never repeats a copy on reconnect.

Managed terminal viewers preserve safe terminal capabilities for the active foreground client while keeping passive views and local scrollback isolated:

- **Extended keyboard, keypad, and cursor style**: Kitty keyboard protocol stacks (separate main and alternate screen stacks, up to 16 entries per screen), `modifyOtherKeys` (`CSI > 4 ; Ps m`), application keypad (`DECKPAM`/`DECKPNM`), and cursor style (`DECSCUSR`) are tracked and restored across attach, picker round-trips (`Ctrl-s a`), catch-up redraws, promotion, and passive projections. Detach and reset clear both screen stacks and restore default cursor style.
- **Startup capability queries**: Safe, read-only startup probes emitted before the first physical viewer attaches (`DA1`/`DA2`/`DA3`, `XTVERSION`, `DSR`/`CPR`, `DECRQM`, `XTWINOPS`, Kitty `?u`, `modifyOtherKeys` `?4m`, `OSC 4`/`10`/`11`/`12` color queries, `DECRQSS`, `XTGETTCAP`, and small direct `a=q,t=d` Kitty graphics queries) are deduplicated and delivered once to the first physical responder within a 2-second startup window (up to 16 queries / 2 KiB). AgentSwitch does not fabricate capability replies; if the attaching terminal does not support a probed feature, it stays unanswered. Detached sessions that sit headless past the startup window or receive input before attach discard stale queries.
- **Focus reports**: In tmux, `set -g focus-events on` lets AX observe pane focus changes. A focus report is not a resize request. Harnesses can subscribe to focus notifications with `DEC ?1004`.
- **In-band resize (`DEC ?2048`)**: When a harness enables `DEC ?2048`, AgentSwitch mirrors `?2048h` only onto the live foreground responder and clears `?2048l` on demotion, passive views, and detach. `CSI 48;rows;cols;h_px;w_px t` notifications are classified strictly (including fragmented chunks) so they never steal PTY sizing from passive views, dirty readiness drafts, or advance `inputSeq`; only verified non-duplicate reports from the active primary reach the harness.
- **Safe metadata and status**: Validated window titles (`OSC 0`/`2`, up to 256 bytes without control characters) and `file://` working directories (`OSC 7`, up to 2 KiB) are mirrored and restored. Direct Rex and Tern viewers report verified built-in harness keys (`claude`, `codex`, `omp`, `opencode`, `pi`, `grok`, `agy`, falling back to `ax` for custom commands) in `OSC 7501` (`app=<key>:id=ax`) while keeping `OSC 7501` ownership and `OSC 7577` resume registration controlled by AgentSwitch. Clipboard writes/reads (`OSC 52`), desktop notifications (`OSC 9`/`99`/`777`), and iTerm2 file-display requests (`OSC 1337;File` / `MultipartFile`) are never replayed; iTerm2 file-display sequences remain stripped on all viewers.
- **Rich paste (`DEC ?5522` / `OSC 5522`)**: Automatic paste mode is enabled only on the live foreground terminal. AgentSwitch waits for a complete packet (up to 64 KiB of encoded data) before passing it to the harness. Switching the primary viewer, scrolling into history or detaching discards an unfinished packet. Malformed and oversized packets are discarded through their terminator. Return to the live terminal and paste again. Status replies don’t count as drafts.
- **Inline graphics**: The active terminal receives native Kitty and Sixel output live. On supported terminals, background and reconnecting clients can also display validated inline Kitty (`t=d`) and Sixel images still on screen (up to 512 KiB each, 1 MiB total). AX doesn't replay files, shared memory or animations. Cropped Sixels and images over the limit may be missing until the harness redraws. AX scrollback is text only.

### Set up your shell and start a Session

[Install AgentSwitch](#install) and your harness on the host that will run the agent. Put both on `PATH`. You can start with `ax codex` in a project directory without changing your shell. To use bare commands instead, check that `command ax help` (PowerShell: `ax.exe help`) lists `--wrap`. Add the snippet for your shell **after** your existing definitions, then open a new terminal.

**macOS & Linux · zsh** — In `~/.zshrc`, source [`integrations/zsh/ax.zsh`](integrations/zsh/ax.zsh) from a matching checkout (replace `/path/to/ax`) and open a **new** interactive zsh shell:

```zsh
source "/path/to/ax/integrations/zsh/ax.zsh"
```

This wraps `claude`, `codex`, `omp`, `pi`, `agy`, `grok` and `opencode` and enables opt-in **cooperative idle-prompt split handoff** for tmux, Tern and Rex popups (`AX_SPLIT_HANDOFF=0` before sourcing disables handoff while keeping wrappers; skipped in Zellij/Herdr). Requires interactive zsh with `zle`, standard zsh socket/system/files modules and `ax` on `PATH`. Over a private per-user Unix socket (`/tmp/ax-sh-...`), it accepts fixed AX-only actions only while `zle` is idle at a blank prompt (no draft, running command, jobs, search or region). **No drafts are lost:** busy prompts, non-zsh shells (Bash, fish, PowerShell) or unhooked splits fall back safely to a new window/tab in the calling parent. On a post-commit failure (such as a changed split), AgentSwitch fails closed without retrying — inspect the split first.

The examples below wrap only `codex`; repeat with the command name replaced for each harness you want. All three skip existing aliases and functions and leave `ax` alone.

**Linux · Bash** — In `~/.bashrc`:

```bash
if [[ $- == *i* && $(type -t codex) == file ]]; then
  function codex { command ax --wrap codex "$@"; }
fi
```

**Windows · PowerShell** — In `$PROFILE`:

```powershell
if (-not (Get-Command codex -CommandType Alias,Function,Cmdlet -ErrorAction Ignore)) {
    function codex {
        if ($MyInvocation.ExpectingInput) { $input | ax.exe --wrap codex @args }
        else { ax.exe --wrap codex @args }
    }
}
```

Native Windows keeps native launch and focus behavior: no local supervisor or `Ctrl+]` detach. For managed Sessions in WSL, install the Linux builds of **both** tools inside the distribution and use the Bash setup there. Run `ax` there too, not `ax.exe`.

**Start** with `codex` in your project, or run `ax pick` and press `c` for **New session** (`ax new` also works with an empty list). Optionally bind a terminal shortcut to `ax pick`; in Tern on macOS, `ax bindings launcher tern` installs the `Ctrl-s` then `a` launcher. For Web, run `ax serve` on the agent host, open the printed private URL with write access, choose **New**, select the harness and directory, then **Launch**. The picker and Web don't need shell functions.

**Verify** on macOS or Linux, including WSL: in another terminal on the same host, match the harness and directory in `ax list --json`. Run `ax inspect ID --json` with the full Session ID. Look for `state: "live"`, `managed: true` and a nonempty `run_id`. After `Ctrl+]` detaches a terminal viewer, inspect again for the same run. A live pane alone doesn't prove supervision.

Use a full local Session ID from `ax list --all --json` with `claude --resume ID`, `codex resume ID`, `omp --resume ID`, `pi --session ID`, `agy --conversation ID`, `grok --resume ID` or `opencode --session ID`. The wrapper checks the harness and uses `ax attach ID`. Pi and OMP also accept a unique ID prefix or indexed transcript path. OMP `--restore` reopens history via `--resume`; it doesn't restart interrupted work. Extra arguments apply to stopped Sessions, not a running agent. The wrapper adds no permission flags.

`--continue` (or `codex resume --last`) requires a single non-archived main Session for that harness in the current directory. On ambiguity, use the picker or verify the full ID and run `ax attach ID`. Utilities, one-shots and redirected input or output run natively. To bypass a wrapper, use `command pi -r` in zsh/Bash or the harness executable's full path in PowerShell. Remove the snippet and open a fresh shell to disable it.

### Script a Session without a Client

Use `ax list --federated --json` to match the host, harness and directory. Set `KEY` to the full live Session ID (`host/ID` for a peer). A Session can be live without accepting input. After `/new`, a restart or an ownership change, inspect the current ID again. Don't send to a stale Location or launch another copy.

From a tool running **inside** an agent, `ax current --json` reports the verified origin even without an attached terminal pane. Require `source:"origin"` and `live:true`. If the origin is missing or ambiguous, stop. A last-opened Session, inherited ID or focused viewer may belong to another conversation.

```sh
ax inspect "${KEY:?set KEY}" --json
ax read "$KEY" --limit 5 --format text
```

When `capabilities.send` is true and the agent is ready, save the cursor with `ax read "$KEY"` before sending once. Read back with `ax read "$KEY" --since N` using that cursor and no tail limit. An echo isn't a reply. See [scripted launch, send, recovery and stop](API.md#script-a-session) and the [authenticated HTTP examples](API.md#connect-and-choose-a-session).

`ax respond` answers a [verified one-time permission request](API.md#answer-a-permission-request), not an ordinary chat question. This is off by default and requires an opted-in local managed OpenCode v2 Session. When unavailable, use the original harness. Never infer approval from a waiting indicator.

### Oh My Pi (`omp`)

**Approvals (OMP 19.8.6).** AgentSwitch leaves OMP's own policy alone unless you select a mode. For an explicitly guarded start use `ax new --detach --dir "$PWD" omp -- --approval-mode=always-ask`. Only for trusted work, `ax new --detach --dir "$PWD" --yolo omp` or `ax attach ID --yolo` on stopped history requests `--approval-mode=yolo`. The YOLO badge recognizes that flag, `--approval-mode yolo` and `--auto-approve`. It reports launch flags, not settings inherited from a profile; no badge doesn't guarantee prompts.

Use `ax permissions ID off` for `--approval-mode=always-ask`, or toggle with `U` in the picker or `Y` on Web. A live change restarts the same saved, idle, AgentSwitch-managed Session on macOS or Linux. Finish queued work and save drafts first. If AgentSwitch can't verify the editor, writer or launch options (including a positional prompt), save and quit OMP normally, then resume the stopped Session. Reconnect detached viewers with `ax attach ID`.

Run `ax omp` or choose **omp** in **New session**. AgentSwitch reads `~/.omp/agent/sessions`, the active `OMP_PROFILE`, and `PI_CODING_AGENT_DIR` separately from Pi. Use `ax search`, `ax preview <id>` and `ax read <id> --follow` for saved history. For a stopped Session, `ax attach <id>` resumes the exact JSONL file after checking `omp session lease`; moved copies and child Sessions are not resumed.

On macOS and Linux, managed resumes check the lease with the same executable and saved store used to start OMP. For bare `omp`, AgentSwitch checks `PATH`, then `~/.local/bin/omp`, then on Mac `~/Library/Application Support/Tern/omp/bin/omp`. To pin a build, set `resume_argv = ["/absolute/path/to/omp", "--resume", "{transcript}"]` in the `[[harness]]` entry with `name = "omp"`. A missing explicit path, held lease or inconclusive check stops the resume.

On Unix, AgentSwitch loads a per-launch extension without editing omp settings. After `/new`, use the new ID from `ax list --json`. A managed Session doesn't need an attached Location for `ax send <id>`. For an unmanaged pane, sending requires a fresh report from the foreground omp process in a verified concrete Location. A bare `omp`, `--no-tools`, or a Client without foreground identity cannot provide this route. Attach a stopped Session explicitly before sending.

**OMP Web chat (v0.10.3):** Bookmark the Session UUID link, not the temporary `pane-` link. In **Live**, AgentSwitch can reconnect a saved Session under its UUID when the current foreground process and journal uniquely identify its concrete Location, even if the extension cannot confirm input. Ambiguous matches stay separate. This read-only recovery grants no sending, PTY access or other control. With the host or connector and gateway updated, chat refreshes faster and labels current and recent actions more clearly. It does not stream terminal bytes.

In Zellij, start OMP in a new pane through AgentSwitch to keep its identity across restarts. This requires both the original launch record and a current report from OMP. Older panes and manual launches in a shell do not have that record.

On macOS and Linux, `ax omp list` starts a managed conversation with `list` as the prompt. Managed OMP uses its text interface instead of a Tern-only surface so every viewer can see and edit the same prompt. After a Tern daemon restart, check `ax inspect ID --json`. If the Session is still managed, `ax attach ID` reconnects to the same run. A saved viewer cannot join a replacement run.

Tern can also reopen a native chat with `omp --restore FILE`, dropping the original wrapper. Even if Tern retained the AgentSwitch extension, that terminal belongs to Tern. Don't start another copy. Finish the turn, quit OMP there and confirm it stopped. Then `ax attach ID` starts a new managed run from the saved file with `--resume`, not `--restore`.

After updating `ax`, run `ax list --json` from the installed copy to refresh an existing extension before reopening. Omp 19.8.9 does not reload extension hooks with `/reload`; a process that already reopened with the old extension needs a fresh restart.

### Interactive TUI & Locations

Run `ax` (or press `Ctrl-s` then `a` inside your Client) to open the interactive interface.

The terminal picker normally opens on **Live Locations** with **State → All + subagents**. The Location limits the list to live Sessions, including idle agents and workers tagged `ax.parent`. Archived Sessions stay hidden. Press `H` then `g` for **All Locations** to include saved history. Switching between these rows starts at the top of the current sort. With **Updated** descending, the most recent activity comes first within each group.

- **Sessions** are agent conversations (live or saved). Live non-agent panes (shells, editors, tools) also appear in subdued styling in the interactive picker and Web UI so you can see and focus everything occupying a Location (`p` toggles showing/hiding them, or opens the Panes preset chooser when custom `[[picker.panes]]` are configured; they are never treated as agent Sessions or listed by `ax list`). A **concrete Location** is a window or tab in a Client (`session / window` in tmux or Rex, `space / tab` in Herdr Desktop, `workspace / tab` in Herdr TUI, `session / tab` in Tern or Zellij) backed by verified native IDs; a **parent Location** (session, space, or workspace) groups children and is never a concrete address by itself.
- **Locations sidebar** (`H` to focus, `B` to hide/show, `/` or `i` to filter Locations, `b` to group by Host, Client, or custom Location preset, `f` for Location State and Filters, `Space` to collapse/expand parents) filters Sessions by concrete Location, parent Location, or closed history (`o` toggles closed history).
- **Global Scope vs. Pane Controls**: the top bar scopes BOTH panes by **Host** and **Client** (`m` / `X`), while the Sessions toolbar controls **State** (`t`), **Group** (`b`, including `Host`, `Directory`, `Harness`, `Location`, `Client`, `Model`, `Run`, `State`, `Tag:<k>`, and custom multi-field groups), **Panes** (`p`), and active **Filters** (`f`). When **Top-level** or **Live top-level** hides delegated or native subagents in the active Location/Host scope, the Sessions toolbar shows a dim count (for example, `2 subagents hidden (t)`) that you can click or change with `t`; when none are hidden, the bar stays uncluttered.
- **Unified status & attention**: animated braille spinner (`⠋⠙⠹…`) for working Sessions, red dot for unread input/auth requests, yellow dot for unread completions or failures. Visiting a Session acknowledges the dot without answering the harness prompt.
- **Full mouse & keyboard support**: click or drag-select rows, drag dividers and column edges, double-click any column edge or sidebar divider to auto-fit to content, click scope/toolbar controls, or drive everything from Vim keys. Press `?` (with `/` search) for the live key map, or run `man ax` for the reference manual.

| Keys | Action |
| --- | --- |
| `j` / `k`, arrows | Move cursor (`g` / `G` jump to top/bottom, `d` / `u` half-page) |
| `Enter` | Focus an already-open verified viewer across reachable parents in this client first (even from a split); else use the calling split pane or open a new window/tab in the calling parent; also visits native Locations or resumes history |
| `i`, `I`, `/` | Filter all columns, filter selected column, search transcripts (or filter Locations when Locations is focused) |
| `c`, `C` | New Session (or New Session with custom flags) |
| `E` | Join like `Enter`; use configured flags for a stopped resume |
| `H`, `B`, `Space` | Focus Locations, toggle sidebar, collapse/expand parent |
| `L` | **Go to Location**: reveal the highlighted Session's Location in Locations without visiting it (Web: preferred live Location only) |
| `M` | **Prefer Location** for a live local managed Session; otherwise **Move to Location** |
| `.` / `Y` | Reveal / copy the origin Session ID, falling back to the last opened Session |
| `y` | Copy selected Session IDs, or one ID from the highlighted Session or concrete Location |
| `U` | Toggle YOLO permission mode on verified local or remote peer Sessions |
| `t`, `b`, `m`, `X` | Cycle State, Group-by, Machine/Host, or Client filter |
| `f` | Open **Filters & Presets** (`AXQL views` opens named `[[picker.view]]` tables; in AXQL results, `f` switches views and adjusts Host/State/Filter/Group controls; `c` clears active filters) |
| `h` / `l`, `s`, `\`, `\|` | Select column, sort, configure columns, toggle stacked/side-by-side |
| `o`, `O` | Toggle closed history; reopen a stopped Session's saved Location in the background |
| `p` | Toggle live non-agent panes (or choose a Panes preset when `[[picker.panes]]` is configured) |
| `R` | Rename the focused Session on its own host, including a configured remote host |
| `v`, `V`, `T`, `D`, `x` | Visual range, mark row, tag local Sessions, archive or unarchive, close selection |
| `;` | Switch between AX and the [AXQL worksheet](#agentswitch-query-language-axql). In results, `a` applies a filter and `e` toggles the editor. |
| `W` | Open the [Backup Explorer](#session-backups) |
| `?`, `q` | Searchable help menu; quit |

**Group without moving.** In Sessions, highlight or mark local Sessions and press `T`, then `p`. Enter `lab:software` to set the `project=lab:software` tag. Press `Esc` to leave tags. Use `b` → **Project** to group Sessions, or `H` → **Projects** → `lab:software` → `Enter` to see live and saved members together. To clear the tag, use `T`, `p`, `Ctrl-U`, `Enter`. `p` outside the tag editor still toggles non-agent panes.

**Find a Session by connection history.** In `H` → **Clients**, select a client kind and short ID. The preview shows the distinct client count and last recorded visit and activity. This uses local managed Session history, including disconnected clients, not current connections or ownership. No peer lookup is made. Both sections appear only with matching data, even without a Client. They filter only: choose a real concrete Location for placement. Press `H`, `g` to return to All Locations.

**Location controls.** You can browse a concrete Location containing a managed client, but AgentSwitch refuses native focus, rename, move, reorder, swap or close actions that would act on that client’s Location. This includes renaming or closing a parent containing it. Use the Session to join, or manage your own terminal directly in the Client. Creating an empty Location is separate from attaching.

**Go to Location.** Highlight a Session in the terminal picker and press `L`. AgentSwitch opens the sidebar, expands the path and focuses the exact row shown in the Location column, even if other Sessions are marked. It keeps the Session search and never switches Client focus or acknowledges an unread dot. Press `l` to return to Sessions. If the Location is missing, ambiguous or outside the current Host or Client scope, AgentSwitch leaves the selection alone. Check `m` and `X`, or use `H` to browse. Controls are unchanged; to rebind, keep the existing config key `go_to_target = ["a"]` under `[keys]` in `~/.config/ax/config.toml`.

**Copy a range in the terminal picker.** In Sessions or Locations (`H`), press `v`, then tap or hold `j` / `J` to extend down or `k` / `K` to extend up. Reverse direction to shrink the range or cross the starting row. Both endpoints count: `vjjy` copies three Session rows. Outside visual mode, `J` / `K` still scroll the Sessions preview. Press `v` again to mark a range, or `V` to mark individual rows and advance. `Esc` cancels the selection.

Press `y` to copy distinct IDs from top to bottom. Separately marked Sessions hidden by a filter or collapsed group come after visible rows, in Session sort order. Remote IDs include `host/`. Headers, non-agent panes and unverified pane handles contribute no IDs. In Locations, a selection includes all live agent Sessions at each selected concrete Location, not the children of a parent or filter. Without a selection, `y` on a concrete Location prefers the origin Session, then the most recently opened live Session.

AgentSwitch uses the system clipboard or a terminal that accepts OSC 52. If there are no IDs to copy or the clipboard write fails, the selection stays active for retry. The default is one ID per line. For comma-separated IDs without spaces or a trailing comma, set `yank_separator = "comma"` at the top level of `~/.config/ax/config.toml`.

To copy without opening the picker, use `Ctrl-s` then `y` in Tern (or **AgentSwitch: Copy Session ID** in the command palette), or prefix then `y` with `integrations/tmux/ax.tmux`. After updating AX, regenerate the Tern launcher with `ax bindings launcher tern`. Tern uses the last opened Session only at a verified shell prompt. If focus changes or the origin is uncertain, refocus the source and copy again.

**Start fresh in a closed Location.** Press `H` for Locations and `o` if closed rows are hidden. Highlight a saved local window or tab and press `c` (`C` for custom flags). You can also select a row marked **closed** in **Create in which Location?** Choose the harness and directory, for example `agy` and `~`. AX recreates the saved path on launch without resuming the previous Session. Select a parent instead to name a new child. Cancel before launch to leave the Location closed. If the Client can't verify the destination or another window has taken its name, refresh and choose a live destination explicitly.

**Close a selection in the terminal picker.** Press `H` for Locations. Select a tab or mark several with `v` or `V`, then press `x` and confirm. AgentSwitch closes the selected live terminals and forgets their Location history, even when closed Locations are hidden. Selecting a parent includes all its tabs. `D` hides Locations in this picker without closing terminals. Peer Locations are hide-only. With history shown, `g` then `x` still forgets only unused closed Locations.

In Sessions, `x` asks before stopping verified live Sessions and archiving the selection. It never stops a journal-only observation, an unverified pane or a non-agent tool. Use `D` to archive without stopping. Neither shortcut deletes transcripts.

Confirmed rows disappear immediately. If the Client is offline, the Location changed or an operation fails, AgentSwitch keeps the row hidden here and reports what it couldn't verify. **Hidden does not mean stopped.** `Ctrl-R` or reopening the picker restores locally hidden rows. Successful archives stay in **State → Archived**.

#### Programmable Picker Controls & Named Views (`[picker]`)

Without `[picker]` in `~/.config/ax/config.toml`, the terminal picker keeps its default behavior unchanged. To customize native Session, Location tree, Panes, Hosts, and named read-only `SELECT` view controls with AXQL, configure `[picker]` (see the [AXQL Picker Controls & Named Views reference](AXQL.md#programmable-picker-controls)):

- **Discovery**: press `f` (in Sessions or Locations, or click `Filters: ↻ …` on the toolbar) to open **Filters & Presets** (`Space`/`Enter` toggles, `c`/`x` clears active filters, `Esc`/`q` closes), and choose **AXQL views** to open built-in or custom `[[picker.view]]` tables in the shared grid without disturbing any AXQL draft. While viewing AXQL results, press `f` again for **AXQL View Controls** (switch views, change Host scope, apply compatible entity State/Panes/Filter/Group presets, clear refinements with `c`, or return to Sessions). `t` cycles Session States (and still creates an empty Location in Locations focus), `b` cycles Session or Location Groups, and `p` toggles non-agent panes (upgrading to a preset chooser when `[[picker.panes]]` or `default_panes` is configured).
- **Composition & scope**: active filters sharing the same `set` combine with **OR**; distinct sets and unset filters combine with **AND**, and **AND** with the active State plus global **Host** (`m`), **Client** (`X`), and **Location** scopes. Fresh named-view activation starts from the picker's active **Host** filter so switching views never silently broadens past it; override Host scope explicitly via `f` in results.
- **Grouping semantics**: `[[picker.group]]` uses ordered scalar projection keys (`by = [...]`) to create foldable headers (`dim1 / dim2`) without collapsing detail rows (never `GROUP BY` aggregates; unavailable on already-aggregated named views). In Sessions, **Needs you** alerts still surface when a group is folded. In the Location tree, concrete Locations partition into each child's own section while preserving parent ancestry.
- **Hosts presets & named views (`[[picker.view]]`)**: built-in named views cover **Live Sessions** (`sessions_live`), **Needs You** (`sessions_needs_you`), **Live Locations** (`locations_live`), and **Hosts** (`hosts_overview`), and you can add or override `[[picker.view]]` entries (single read-only `SELECT` queries) or set `default_view` for startup. `hosts` / `host_summary` views support `target = "hosts"` states (`all`, `online`, `configured`), filters (`online`, `disconnected`, `configured`), and groups (`none`, `status`, `configured`), including custom host defaults. Applying a Session-owning named view as a live filter (`a`) is disabled while a **Client** scope (`X`), view State/Filter refinement (`f`), or `panes` source is active (so refresh never drops Client scope); clear that scope and reopen the view (or clear view refinements with `c`), or press `Enter` directly.
- **Saved queries vs. named views**: load a saved `queries/*.axql` worksheet with `o` in results. `ax query --saved NAME` accepts only a single statement. Each `[[picker.view]]` is one read-only `SELECT`. Open it with `f` → **AXQL views** or `default_view` without touching your draft.
- **Transcript & Panes boundaries**: `[[picker.panes]]` and `panes`-rooted `[[picker.view]]` queries read picker-local live non-agent panes (normalized executable basename only — never command arguments, never exposed on `ax query`, HTTP, or MCP, never treated as agent Sessions) and are locked to **local** host scope. Transcript-backed `[[picker.view]]` queries (`messages` or `session_activity`) read **local** or **one explicit peer** (never **All hosts**), never auto-run on startup (even as `default_view`), run only on explicit `f` → **AXQL views** activation via the authorized AXQL service, and disallow per-view filter/state/group overlays.
- **Defaults, limits & safety**: `[picker]` supports `default_state`, `default_group`, `default_panes`, `default_location_state`, `default_location_group`, `default_filters`, and `default_view`, plus overriding or disabling built-in IDs (`enabled = false`). Non-transcript presets evaluate read-only in memory and obey AXQL expression limits and `[axql].max_result_rows`. Invalid expressions fail closed with an explicit notice instead of broadening.
- **Recovery**: press `f` then `c` to clear active filters or view refinements, `Esc` or `q` from named-view results to return to native Sessions, `Enter` on a concrete Location to reveal Sessions hidden by active filters or custom State, `Ctrl-R` to reset native filters/state to enabled defaults (even if built-in `top_level` or `all` is disabled), or start cleanly with `AX_CONFIG=/dev/null ax` while fixing `config.toml`.

```toml
[picker]
default_group = "host_harness"
default_location_group = "host_mux"
default_panes = "editors"
default_view = "hosts_overview"

[[picker.state]]
id = "claude_live"
label = "Claude Live"
where = "live = true AND harness = 'claude'"
include_panes = true

[[picker.filter]]
id = "claude"
label = "Claude"
set = "agent"
where = "harness = 'claude'"

[[picker.filter]]
id = "codex"
label = "Codex"
set = "agent"
where = "harness = 'codex'"

[[picker.group]]
id = "host_harness"
label = "Host + Harness"
by = ["COALESCE(host, 'local')", "harness"]

[[picker.group]]
id = "host_mux"
label = "Host + Client"
target = "locations"
by = ["COALESCE(host, 'local')", "mux"]

[[picker.filter]]
id = "online_only"
label = "Online Hosts"
target = "hosts"
where = "status IN ('local', 'online')"

[[picker.panes]]
id = "editors"
label = "Editors"
where = "process IN ('nvim', 'vim')"

[[picker.view]]
id = "active_fleet"
label = "Active Fleet"
query = "SELECT name, status, live_session_count, location_count FROM host_summary WHERE live_session_count > 0 ORDER BY live_session_count DESC, name ASC"
```

### AgentSwitch Query Language (AXQL)

**AX** is the default picker. It shows your Session columns, grouping, status indicators and transcript preview. **AXQL** uses the same grid but shows exactly the columns and aliases you requested, even for `SELECT *`.

Press `;` from Sessions or Locations, or click **AXQL** in the header. Check the editor name above the grid. In Neovim or `builtin`, the worksheet opens in `INSERT`. `Enter` starts a new line. Run `SELECT description FROM sessions WHERE live;` with `Shift+Enter` or `Ctrl-R`. In Vim, vi or nano, save and exit back to AX first.

- **Inspect**: press `;` in results or click **AX** to go back without applying anything. Switch again to return to your worksheet. To change the shortcut, set `query = [":"]` under `[keys]` in `config.toml`.
- **Use the matches**: press `a` in results to bring the matching Sessions into AX with your usual columns and keys. A Location query filters the tree, keeping ancestors for context. A Host query limits both lists. No window opens just because you applied a filter.
- **Get out**: click the active filter or press `Esc` in AX to restore the earlier view. `DISTINCT`, grouped results and totals stay in AXQL. See [result filters](AXQL.md#applying-results-to-ax) for identity and paging rules.

**Inline editors.** In `config.toml`, `[axql] editor = "auto"` (default) looks for `nvim`, `vim`, `vi`, then `nano`. Set any one of those names to request it explicitly, or choose `"builtin"`. AX checks `PATH`, mise shims and standard install directories for each name before moving on. If startup fails, the worksheet shows why and opens `builtin`. Check the picker's `PATH` and the editor's startup config.

**Neovim.** AX starts `nvim` (0.10+) only when you open the worksheet. Your normal config, plugins and keymaps load above the AX grid and preview. Type `SELECT upd` to see `updated_timestamp`, its type and description in Neovim's completion menu. Nothing is selected until you press `Tab` or `Ctrl-N` for the next suggestion or `Ctrl-P` for the previous one. `Ctrl-Y` accepts and `Ctrl-E` dismisses. Neovim and `builtin` highlight AXQL and accept multiline paste without running it.

**Vim, vi and nano.** On Unix these run inline and keep their own keys. In Vim or vi, press `i` to type, then `Esc` and `:wq` to return. In nano (including macOS Pico), press `Ctrl-O`, `Enter`, `Ctrl-X`. AX reads only the saved file. Review it in `builtin`, move to the statement you want, then press `Ctrl-R` to run or `i` in Normal mode to reopen the editor. [Workflow and limits](AXQL.md#editing-and-navigation).

AXQL runs read-only SQLite `SELECT` statements over authorized AX snapshots. No separate SQLite installation is needed. Use `WITH`, joins, subqueries, `UNION`, windows, `CASE` and JSON. AXQL adds `ILIKE`, bare patterns, UTC durations, `AGO` and `QUALIFY`. You cannot open arbitrary files, attach databases or run raw SQL writes. AX actions still require a preview and separate confirmation.

```sh
ax query --local "WITH active AS (SELECT harness FROM sessions WHERE live) SELECT DISTINCT harness FROM active"
```

A result with `entity: "query"` (including this CTE) is for inspection only, even if a column looks like a Session ID. In JSON, `column_types` can include `unknown`: inspect each cell, including `null`. For a Session you can visit, query `sessions` directly. Try this to find Sessions last updated more than 72 hours ago:

```sql
SELECT id, description, location, updated_timestamp
FROM sessions
WHERE updated_timestamp < CURRENT_DATETIME()-3
ORDER BY updated_timestamp DESC
```

Try `SELECT DISTINCT harness FROM sessions;` to list each harness once. These rows are summaries, not Sessions you can open.

`Shift+Enter` or `Ctrl-R` runs the statement at the cursor. To run just a selection, press `Esc`, select with `v` or `V`, then run. AX executes up to 32 selected statements in order and moves focus to results. Press `Tab` there to return to the editor. In Neovim Normal mode `Tab` focuses existing results; `Esc`, `;` and `q` retain their Neovim meanings.

**Drafts and named queries.** In Neovim `:w` saves only the private draft, `:wq` saves and closes, `:q` refuses unsaved changes and `:q!` discards changes since opening or the last write. In Neovim or `builtin`, `Ctrl-S` saves a named query and `Ctrl-O` loads one. Save or discard modified text before loading. Leaving through AX results keeps the draft in `$XDG_STATE_HOME/ax/axql-draft.json` (default `~/.local/state/ax/axql-draft.json`, mode `0600`). Reopening never runs it.

**Move between panes.** `J` moves down through the visible worksheet, results and detail preview. `K` moves up. Neither wraps. In the built-in editor and Neovim, use Normal mode. In Neovim these keys replace join and lookup only in the AXQL buffer. Vim, vi and nano keep their own keys until exit. From results use `Ctrl-D`/`Ctrl-U` to scroll the preview, not `J`/`K`.

**Copy from results.** `h`/`j`/`k`/`l` move by cell, `0`/`$` go to the first/last column and `g`/`G` to the first/last data row on this page. `v` selects a rectangle on this page. `V` selects a whole column across all pages of the active `SELECT`; extend with `h`/`l`. SQL and AXQL row limits still apply, with a 4 MiB copy cap. `y` copies the cell or selection with tabs between columns and newlines between rows. `Esc` clears the selection. On a pending write, `y` without a selection opens review; with a selection it only copies.

**Copy from detail.** Move through rendered text with `hjkl`, `0`/`$` (line ends) and `g`/`G` (top/bottom). Select characters with `v` or lines with `V`, copy with `y`, or clear with `Esc`.

Use `d`/`u` for half-page steps, `|` for stacked or side-by-side detail and `B`/`H` for Locations. Switch ordered result sets with `{` and `}`, page within the active result with `[` and `]` (`p`/`n`, `PgUp`/`PgDn`), return to the full draft with `i`, `/` or `Tab`, refresh only the active result with `r` (`Shift+Enter`/`Ctrl-R`), save only the active SQL with `s` and open a saved query with `o` (`Ctrl-S`/`Ctrl-O` in the editor). Press `Esc` or `q` (or `Ctrl-C`) from results to back out to native Sessions, restoring your cursor, marks, filter, grouping, sorting, columns, and native preview. While projected AXQL results are active, native Session mutation, mark, sort, and drag actions are disabled.

A batch pauses at each write preview. Clear any selection, press `y` to open the confirmation, then select **yes** and press `Enter` to approve just that statement. Cancelling or an error stops the queue without undoing earlier changes. On a verified Session row, `Enter` or double-click visits only that Session. A single click selects the row.

**Preview behavior and caveats.** Non-aggregated Session-owning results (`sessions`, `session_locations`, `session_activity`, and joins on `sessions`) with an authorized local or peer `session_keys[i]` lazily load the same live or transcript preview as the native picker (reusing the shared preview cache) and fall back safely to row detail when unavailable. Selected `messages` rows with an authorized local saved Session and verified canonical `msg:<hex>` key lazily load exact message content from that single local Session (never guessing a different message, never overfetching, and never pulling unauthorized remote history), falling back to row detail for remote, observed-only, rotated, or non-canonical rows. Non-Session tables/views, aggregates, and `UPDATE`/`CREATE` mutation previews always display sanitized, bounded row detail (including partial-failure details). On very small terminals such as `40x12`, the stacked preview auto-hides while the inline editor is open so the editor, headers, and rows stay readable; press `e` in results to hide the editor and inspect results with the preview pane.

**External editor.** In `builtin`, `Ctrl-X` opens a private copy in `VISUAL`, `EDITOR`, or the first available of `nvim`, `vim`, `vi`, `nano`. Save and exit to return without running. See [editing the worksheet externally](AXQL.md#editing-the-worksheet-externally).

`ax query` accepts one statement per invocation, including with `--saved NAME`, `-f FILE` or stdin. Use `--all-pages` to export the entire result rather than one page. `ax query --edit NAME` uses the external editor to save `queries/NAME.axql` in the AX configuration directory. For a script (8 KiB max), load it with `Ctrl-O` in Neovim or `builtin`, review it and select the statements to run. To automate it, submit each statement separately and stop on failure.

By default, non-transcript `ax query` includes local matches and reachable authorized peers (`messages` and `session_activity`, including joins touching either, stay local unless `--host <peer>` targets one upgraded peer). Offline peers contribute no Sessions, attachments, or Locations, and summary view counts (`location_occupancy`, `host_summary`) reflect only visible rows in scope. Use `--local` to skip peer requests, or `--host <peer>` (and SQL `ON '<host>'` for `CREATE LOCATION` / `UPDATE`) to target a single configured Relay or SSH peer. Repeat `--local` or `--host` with `--cursor` or `--confirm`.

To list machines even after they disconnect, query the read-only [`hosts` table](AXQL.md#hosts-read-only) or [`host_summary` view](AXQL.md#host_summary-read-only-view). The local CLI and picker retain verified contacts from when AX began recording them, including removed hosts. Earlier registrations alone are not proof of contact. `--local` shows just this machine.

```sh
ax query --local 'SELECT id, harness, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATE()-3 LIMIT 10;'
ax query --host devbox 'SELECT id, status, location FROM sessions WHERE live = true LIMIT 20;'
ax query 'SELECT name, status, session_count, live_session_count, location_count FROM host_summary ORDER BY name;'
ax query "SELECT id, mux, path, session_count, pane_count, shell_only FROM location_occupancy WHERE live AND kind = 'concrete' ORDER BY session_count DESC;"
ax query --edit stale
ax query --list
ax query --saved stale --format json
ax query -f report.axql --format csv --all-pages
echo "SELECT id, path, kind FROM locations WHERE live" | ax query --json
```

**Find a lost conversation or coordinator's last prompts.** Open `;` in the picker or pass a statement to `ax query --local`. To see the most recently active Sessions without reading their transcripts:

```sql
SELECT id, name, harness, updated_timestamp, labels, location
FROM sessions ORDER BY updated_timestamp DESC LIMIT 18;
```

Activity can be an agent reply. To see the last prompt in each Session, ordered by when it was sent, query [`session_activity`](AXQL.md#session_activity-read-only-view) or rank [`messages`](AXQL.md#messages) with `ROW_NUMBER()` and `QUALIFY` (both require `transcript:read` on scoped clients):

```sql
SELECT id, name, last_user_timestamp, last_user_message, last_user_origin, last_user_sender_session_id
FROM session_activity WHERE last_user_timestamp IS NOT NULL
ORDER BY last_user_timestamp DESC LIMIT 20;

SELECT s.id, s.name, m.timestamp, m.seq, m.origin, m.content
FROM messages AS m
INNER JOIN sessions AS s ON m.session_id = s.id
WHERE m.role = 'user'
QUALIFY ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC) = 1
ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC LIMIT 20;
```

**Joined Locations, detached Sessions, and aggregates:**

```sql
-- All verified live attachments across Clients
SELECT s.id, s.harness, l.mux, l.path, sl.preferred, sl.representative
FROM sessions AS s
INNER JOIN session_locations AS sl ON s.id = sl.session_id
INNER JOIN locations AS l ON sl.location_id = l.id
WHERE s.live = true
ORDER BY s.id ASC, l.path ASC LIMIT 50;

-- Live detached Sessions (zero live attachments)
SELECT s.id, s.harness, s.activity, s.updated_timestamp
FROM sessions AS s
LEFT JOIN session_locations AS sl ON s.id = sl.session_id
WHERE s.live = true AND sl.id IS NULL
ORDER BY s.updated_timestamp DESC LIMIT 20;

-- Aggregate summary by harness (AVG returns float; display-only, not actionable)
SELECT harness, COUNT(*) AS sessions, AVG(context_pct) AS avg_ctx_pct, MAX_BY(id, updated_timestamp) AS latest_id
FROM sessions WHERE live = true
GROUP BY harness ORDER BY sessions DESC;
```

A `user` turn can come from another agent. Add `AND origin = 'human'` to a message search only if you want to exclude unverified origins, including many older messages. The local owner can query history. Scoped clients need `transcript:read` whenever a query touches `messages` or `session_activity` (including via a `JOIN`). Treat results as private, untrusted text.

**Find delegated Sessions.** Use the Coordinator ID from `ax current --json` in the Coordinator, not a worker's ID. Replace `FULL_ID` below. `parent_id` is the harness's native subagent relationship. `ax new --parent` records a separate `ax.parent` label; untagged launches won't match.

```sql
SELECT id, description, created_timestamp
FROM sessions WHERE labels LIKE %ax.parent=FULL_ID%
ORDER BY created_timestamp DESC;
```

Each AXQL source has one `id`. Session IDs stay unchanged locally and include `host/` on peer reads. Join `messages.session_id` and `session_locations.session_id` to `sessions.id`; join `session_locations.location_id`, `sessions.location_id` and `sessions.preferred_location_id` to `locations.id`. The views `session_activity`, `location_occupancy` and `host_summary` use the same `id` as `sessions`, `locations` and `hosts`, respectively.

Replace `key` with `id` and update foreign keys in saved SQL, drafts, presets and scripts. AX does not rewrite them or provide aliases. Keep response `keys`, `session_keys` and inventory `axql_key` unchanged. See [AXQL migration](AXQL.md#axql-schema-changes-no-aliases). Use the same host-qualified ID for a remote `UPDATE` as for `SELECT`: `UPDATE sessions SET group='x' ON 'box' WHERE id='box/peer-stop-1'`. A filter alone never routes a write. Check the preview before confirming. Remote writes and transcript queries require matching AXQL schemas on the gateway and peer; upgrade both before retrying.

**Before reusing saved SQL**, [review `LIKE` and `ILIKE`](AXQL.md#review-stored-like-patterns). In `LOWER(description) LIKE '%release%'`, `%` now matches any length of text; `_` matches one character. Use `name = 'a_b'` for an exact match or `name LIKE 'a!_%' ESCAPE '!'` for a literal underscore followed by any suffix. AX blocks ambiguous patterns in saved queries, files, old drafts and enabled picker presets. Use `ax query --list` and `ax query --edit NAME`. Fix the pattern or prefix intentionally reviewed SQL with `/* ax:sqlite */` and save again. Check scripts and API requests separately. Always preview cleanup against exact IDs.

**Place the five oldest Sessions in a new Location.** Start in a supported local Client. Choose **Host: local** in the worksheet or use `ax query --local` with one statement at a time. Inspect the selection first, including archived Sessions:

```sql
SELECT id, description, status, location, created_timestamp
FROM sessions ORDER BY created_timestamp ASC LIMIT 5;

CREATE LOCATION 'axql_test';

UPDATE sessions SET location = 'axql_test'
ORDER BY created_timestamp ASC LIMIT 5;
```

Creation and placement require **separate approvals**. The first creates a parent Location in the Client. The second can start harnesses: a stopped Session resumes in its own child concrete Location. Review the destination and each action before confirming. A live managed Session can only prefer an existing attachment there. If the name already exists, inspect it rather than creating it again. After a failure, check the actual Locations before planning any remaining work. See [Location placement](AXQL.md#location-placement).

**Remove an AX record.** For routine cleanup, prefer archiving. To remove an exact local entry, first select its ID with `ax query --local "SELECT id, description FROM sessions WHERE NOT live"`. Then preview `DELETE FROM sessions WHERE id = 'EXACT_ID';` in AXQL. Only stopped saved Sessions or unused closed concrete Locations are eligible. Check the preview before confirming. [AXQL deletion](AXQL.md#removing-local-ax-records) never kills a process, deletes native transcripts or closes a Client window.

**Preview a cleanup** of stopped, unarchived Sessions last updated over 24 hours ago:

```sh
query="UPDATE sessions SET status = 'archived' WHERE NOT live AND NOT archived AND updated_timestamp < CURRENT_DATETIME()-1"
ax query --json "$query"
```

Review the rows. In the picker, press `y` and confirm. On the CLI, pass the returned `confirm` value to `ax query --confirm TOKEN "$query"` with the same statement. A confirmation is single-use. If the selection changes, preview it again. Only verified, stopped local Sessions are eligible (or stopped saved Sessions on the targeted peer with `ON '<host>'` / `--host`). For those Sessions `closed` also means archive: neither action stops a process, closes a Location or deletes a transcript.

**Batch-edit metadata or target a remote peer.** `UPDATE sessions SET name = ..., group = ..., labels = ..., archived = ... WHERE ...` edits saved Session metadata without stopping harnesses or touching transcripts (`NULL` clears `name`, `group`, or `labels`; `WHERE` is required; `ORDER BY`/`LIMIT` and mixing with `status` or `location` are disallowed; responses report `unchanged` alongside `total`). To run `CREATE LOCATION` or `UPDATE` on a configured 1-hop Relay or SSH peer, append `ON '<host>'` in SQL or pass `--host <peer>` (for example, `ax query "UPDATE sessions SET group = 'release' ON 'devbox' WHERE harness = 'codex'"`). Remote writes require `remote:write`, honor the receiving peer's `[peer_policy]` intersected with caller scopes, and pin previews to the peer's verified `node_id` via an `axqlr1.` confirmation envelope. Row limits default to 5,000 (`SELECT`), 500 (`UPDATE`), and 20 (placement) and are configurable under `[axql]` in `config.toml` (ceilings 100,000 / 10,000 / 500).

See the [AXQL reference](AXQL.md) for fields, functions, metadata updates, remote targeting, UTC arithmetic and limits, and the [HTTP API](API.md#query-with-axql) for schema discovery, completion, worksheet ranges and execution.

**Build your own picker.** Start with the [read-only inventory example](examples/query-inventory.mjs) and the [JavaScript SDK](internal/serve/ui/js/README.md), or use the authenticated HTTP API directly. The terminal UI is optional. AX supplies typed rows, stable identities and the caller's capabilities. Match an AXQL Location ID to the inventory's `axql_key` for display. Re-inspect a Session by host and ID before acting; a row key is not authorization. `ax skill show` includes CLI, HTTP and MCP workflows for agents.

### Live Sessions, archive and delegated work

**Live** means a harness is running, including when it is idle. A live **concrete Location** can be empty or contain only a shell. **Updated** tracks activity, not process uptime or your last visit. Where AgentSwitch can verify the running OMP writer and its journal, the picker and `ax list` show the saved Session instead of a second pane row. A display match does not authorize terminal control.

In `ax list --all --json`, `pane-…` identifies a foreground agent without a confirmed Session ID. A managed process that loses its conversation identity appears as `proc-run-…` until a fresh report arrives. Neither reference is a resumable Session ID. `observed_only: true` marks a read-only observation, including a verified journal match (`view_pane_id`). Check `ax inspect ID --json` for current capabilities before sending input.

Press `D` in Sessions or choose **Archive Session** on mobile to hide the selected rows immediately. This works for live agents without saved history, too. It does not stop the agent, close its Location or delete history. To undo, choose **State → Archived** with `t` and press `D` again (mobile: **Unarchive Session**). A pane-only archive applies to that running owner, not a future Session. The CLI still requires `ax archive --force ID` for a live Session.

Choose **Top-level** or **Live top-level** in State (`t`) to hide harness subagents and delegated workers. The toolbar counts hidden workers in the current scope (for example, `2 subagents hidden (t)`). Choose **All + subagents**, **Live + subagents**, or **Subagents** to include them or view only children. **Needs you** still includes worker alerts. Use **Tag:ax.parent** grouping to see which coordinator launched each worker. `ax list --all --json` includes workers regardless of picker filters.

To inspect a hidden worker directly without changing State, press `i` (all-column filter) and enter its exact Session ID or an unambiguous 8+ character ID prefix — for example, `eb93a23f` (or `devbox/eb93a23f` for a configured SSH peer). Press `Enter` to keep the filter on the revealed row, or `Esc` to clear it. Ambiguous prefixes, shorter prefixes, single-column (`I`) filters, and transcript (`/`) search do not reveal hidden workers, and ID reveal never bypasses active Location, Host, Client, Group, Live, status-pin, or Archive filters.

For a delegated launch, set `PARENT` to the coordinator's verified full Session ID, not a Location or pane handle:

```sh
ax new --detach --parent "$PARENT" --dir "$PWD" --json omp
```

AgentSwitch adds the `ax.parent` label to the worker. Omit `--parent` for ordinary launches. To opt out, set `tag_delegates = false` under `[advanced]` in `config.toml`. For SSH, update both hosts; either host can opt out. If the launch succeeds but labeling fails, verify the returned worker, then run `ax tag ID --add-label "ax.parent=$PARENT"` instead of launching again. Remove the label with `ax tag ID --rm-label ax.parent`.

### YOLO Permissions & Context Usage

- Press `U` in the picker (`Y` in the browser) on a highlighted local or remote peer Session, or run `ax permissions <id> on|off`, to toggle permission bypass (`☠︎` in the YOLO column). Codex can update in place via its control socket. A managed restart disconnects clients and starts the replacement detached. Copy drafts first.
- A restart needs one readable saved history, the working directory and a verified resume command. If more than one store claims the ID, check `ax config stores` on the agent host and select the correct store before retrying. Exact history reads also refuse ambiguous IDs.
- For Claude Code, Codex or OpenCode running under Node, AX checks the script file against the configured launch or resume command before trusting flags or restarting. A matching script name alone isn't enough.
- Set `yolo_icon = "nerd"` in `~/.config/ax/config.toml` for a larger full-height monochrome Nerd Font skull (`"skull"`, `"plain"`, or any literal monochrome glyph also work).
- **Ctx%** shows context window usage; press `\` to enable **Ctx ratio** (`21K/128K`), **Cost**, **Last opened**, or custom tag columns.

### Browser & Mobile Viewport (`ax serve`)

**New and resumed Sessions.** When a harness such as Codex assigns its own ID, Web follows the first verified assignment for that launch and checks the new ID before enabling input. A later conversation switch doesn't take your workspace or draft with it. If another client starts a stopped Session before your PTY request completes, refresh and reopen the verified run. Update the owning host and connector before using this with a peer.

**Unmanaged tmux terminals.** A whole-window stream closes if panes are added or removed. A managed client joining a streamed pane also ends access through that pane or window. Reopen the updated concrete Location or choose the managed Session's own PTY.

For browser access, including an installed mobile Web app over WireGuard or Tailscale, run:

```sh
ax serve                                   # http://127.0.0.1:7742
ax serve --read-only                       # Inspect, search, and stream SSE without mutations
ax serve --scopes "read,metadata:write,session:interact"
ax serve --listen 0.0.0.0:7742 --allow-remote
```

- **Find a running worker**: desktop Web normally opens on **Live Locations** with **State → All + subagents**. Phones start on **Live + subagents**. Both include running harness subagents and Sessions tagged `ax.parent`. To hide them, choose **Top-level** or **Live top-level**. If a Session is still missing, check Host, Client and Location, then try **Archived**. The Web version comes from `ax serve`, not the connected worker's CLI.
- **Phone search**: tap **Search** in Sessions or **Filter** in the Locations drawer. In landscape, the keyboard can temporarily hide grouping and filter controls to make room for matches. Dismiss the keyboard to see those controls again without clearing your search.
- **Projects and Clients** appear under **Locations** (the drawer on phones) when there are matching Sessions. These are filters, not concrete Locations. Choose **Project** in the preview or Session actions to set `lab:software` on a saved local Session, or submit a blank name to clear it. Requires write access. Names are case-sensitive.
- **Clients** in Session actions shows distinct local clients, last visit and last accepted interaction. Reopen for current connected counts and separate native viewer counts when available. The sidebar uses [saved history](API.md#client-history), up to 32 client IDs per Session, never peer connections. Missing data means unknown.
- **Go to Location** (`L` in Sessions unless rebound via `go_to_target`) reveals a managed Session's exact preferred live Location without focusing the host or recording a visit. Check Host and Client filters if it is out of scope. A missing preference never selects another viewer.
- **Session view**: read the transcript in **Pretty** or chat. With write permission and terminal access enabled, press `t` or choose **PTY** on your phone to join a managed Session, even with no attached Location. Closing the view or stopping `ax serve` leaves the agent running. Reconnect to the same Session after a disconnect.
- **Live chat**: follow saved turns and any progress, tools, input requests or provider errors the harness reports. A terminal capture is not an assistant reply. If Web can't verify managed input, choose **Retry** in the workspace banner. This checks the same Session again without submitting your draft. After a disconnect, check the prompt and saved turns before resending. Sending to a live Session doesn't request a resume if its owner disappears. Sending to stopped history can request a resume, except for OMP: use `ax attach ID` first.
- **Stop and permissions**: for a live managed Session, Web acts only on the run you selected. A replacement run or an older gateway or peer can cause a refusal. Refresh, check the run and select it again. [Run controls](API.md#start-send-and-stop) require write access.
- **Client attribution**: on the agent host, `ax inspect ID --json` can distinguish [managed Session clients](API.md#client-attribution). Web uses a random ID saved in site storage. Clearing that storage creates a new identity on the next visit. Client IDs cannot identify a person or grant access.
- **Observation only**: you can read saved history but can't control the process. Where permitted, you can still edit drafts and metadata or use **Fork** to create an independent Session from saved history.
- **Unsent text**: the chat draft is separate from the native prompt. Clients signed in as the same user on the same server can share draft text for that Session, not attachment selections. Resolve competing edits before sending. Staging text without Enter changes the real prompt for everyone.
- **Stage in PTY** and **Send** cannot overlap on the same Session, including during queued uploads. If delivery is uncertain, inspect the PTY before choosing **Restore** manually. Don't resend text already in the prompt or conversation.
- **Location view**: for unmanaged terminals, tmux offers a raw terminal, local Rex an interactive **Live screen**, and Tern read-only snapshots. For a managed Session, use **Session → PTY**, not **Focus on host** or a native pane stream. You can inspect the layout, but can’t control another client’s pane or change a layout containing it.
- **Remote peer Sessions**: launch, resume, search, read transcripts, send prompts, interrupt, toggle YOLO, rename, tag, archive, stop, and open live SSH PTYs for Sessions on configured `[[host]]` peers directly from the browser. SSH stop addresses the Session ID without atomically checking the run ID. If the outcome is unclear, inspect the peer before considering another stop.
- **Two self-hosted deployment patterns**:
  - **Option 1 — Stateless Docker / Kubernetes gateway** ([`examples/deploy/k8s/`](examples/deploy/k8s/)): run `ghcr.io/agentswitch-org/ax` (or build from [`Dockerfile`](Dockerfile)) with `mux = "none"` to expose a mobile PWA entry point over WireGuard, Cloudflare Access, or `oauth2-proxy` + Entra ID without running any Sessions inside Docker.
  - **Option 2 — Worker-hosted `ax serve` + reverse proxy** ([`examples/deploy/systemd/`](examples/deploy/systemd/)): run `ax serve` natively on a worker VM under systemd and proxy to it from Kubernetes (`EndpointSlice`), Caddy, or NGINX — preserving direct local tmux splits on the worker while still federating peer hosts over SSH.
- **Authentication & capability scopes**: bearer token (`~/.local/state/ax/serve-token`, mode `0600`), local PBKDF2-SHA256 password accounts (`ax serve hash-password`), reverse-proxy trusted headers (`oauth2-proxy` + Entra ID / Tailscale), or direct OIDC Authorization Code + PKCE (`[server.sso]`). Restrict permissions with `--scopes` / `[server].scopes` (server ceiling), `[[server.user]].scopes`, and `[server.sso].user_scopes` across the canonical scopes (`read`, `transcript:read`, `metadata:write`, `session:interact`, `session:lifecycle`, `location:write`, `batch:write`, `remote:write`, or `"*"` / `"all"`). Effective `"scopes"` are returned on `/api/v1/health`, `/api/v1/auth`, and `/api/v1/contract`. Peer mutations also require `remote:write` and honor the receiving peer's `[peer_policy]`. See [Capability scopes](API.md#capability-scopes).

#### Show work in progress

Open a live local OMP Session in **Pretty** to follow saved turns without waiting for the Sessions list to refresh. This works with `ax serve --read-only` and doesn't require a shorter `--poll` interval. After a disconnect, check the latest saved turns before resending.

New supported managed runs report live progress by default. Pi, Oh My Pi and OpenCode v2 can show visible assistant text, tool names and provider failures through their native extensions. With `ax hook install claude`, Claude Code can report activity and waiting, not partial text. To opt out for a launch, use `AX_AGENT_FEED=0 ax omp`, for example. Saved conversation updates still work. See [setup, limits and recovery](API.md#native-live-updates) for local, SSH and relay Sessions. Live progress never grants permission to respond.

#### Diagrams and media in Web and Mobile

In a Session preview or **Pretty** chat, fenced `mermaid` blocks render as diagrams. Choose **Source** to inspect the text, **Diagram** to switch back, or **Expand** for a larger view and **Copy source**. Incomplete or invalid diagrams stay readable as text.

Tap an image thumbnail or a video, audio or PDF link to open the viewer. Use **Actual size** and **Fit** for images, **Prev** and **Next** to browse, and **Done** to return. External media loads only when you select its link.

If an original is unavailable, check the file and folder permissions on the Session’s host. For files in `~/Documents`, `~/Desktop` or `~/Downloads` on a Mac, run `ax media sync <id>` on that Mac in a terminal with folder access. This stages copies of eligible files referenced in recent turns. Choose **Retry** in the viewer.

### Multiple Clients and shortcut translation

**Client** is the terminal type, such as tmux, Tern or Rex. **Clients** under Locations is [connection history](#interactive-tui--locations), including visits from disconnected viewers. Only AgentSwitch owns a managed Session.

- Set `mux = "all"` to discover all active local Clients or use `muxes = ["tmux", "herdr-app", "zellij"]` to choose which to include. With multiple Clients, press `X` or select **Client** in the header to filter both lists. Choose **All** to clear the filter. Use `b` to group by **Client**. The config keys `mux` and `muxes`, group ID `mux` and AXQL column `mux` have not changed.
- Press `P` (**Client keybindings**) in the destination picker or run `ax bindings status FROM TO` to preview shortcuts before `ax bindings apply FROM TO`. See [Rex](#use-superlogical-rex) and [Tern](#try-tern-on-macos) for examples.

### Remote Hosts over SSH & Topology Identity

**Upgrade order:** Update `ax` on the agent hosts and restart any connectors on the new version before updating the gateway (`ax serve`). An older peer can list a live Session without identifying its exact concrete Location. In that case Web can show the Session but refuse Send, Interrupt or a writable terminal. Refresh and check `ax inspect HOST/ID --json` for the requested capability before trying the action.

Install `ax` on remote machines and register SSH aliases in `~/.config/ax/config.toml`:

```toml
[[host]]
name = "devbox"
transport = "ssh devbox"
shell = "posix"
```

- Every AgentSwitch node maintains a persistent unique `node_id` (`~/.local/state/ax/node-id`, or `node_id = "..."` in `config.toml`), so arbitrary mesh, hub-and-spoke, or multi-alias SSH graphs automatically detect self-loops and deduplicate aliases pointing at the same machine — no central controller daemon required.
- Both the interactive TUI and `ax serve` merge direct 1-hop peers automatically.
- **Browse saved Sessions in the TUI:** press `m` in either list, select `devbox` and press `Enter`. `Esc` on the Host list cancels. Choosing a peer switches to **All Locations** and clears the Client and Location filters, keeping State and your Session search. No remote tmux or live Location is required. The Host count includes hidden Sessions. From Locations, press `Enter` to focus Sessions, then `t` for **Archived** or **All + subagents**. Choose `m` → **All** to see other hosts again.
- With Locations grouped by **Host** (`b`), select a peer to see its Sessions even if it has no Locations. Only rows with children fold. Select a concrete Location to narrow the list. Peer Locations are read-only: return to **Host → local** to create a Location (`t`) or forget unused local history (`x` on All Locations with closed history shown).
- `ax new` verifies remote connectivity and browses directories on the target machine before launching.
- Use `ax list --federated --json` and `ax attach devbox/ID` for a configured SSH peer. This joins here over SSH, pinned to the selected host, node, Session and run. The agent survives SSH disconnects without remote tmux.
- For a live managed peer Session (`devbox/ID`), popup and direct `ax` / `ax pick` follow the same [reuse-first and calling-pane/parent rules](#attach-and-detach) using a direct SSH transport (`transport = "ssh ..."` without relative paths or `raw_argv`). Managed reuse checks what each SSH connection currently shows (including after `Ctrl-s a`) and requires both hosts and the Session supervisor updated; for older runs, join inline with `ax attach devbox/ID`. Direct Zellij and external Client pickers omit peer reuse. Stopped direct SSH in tmux/Tern/Rex popups can also use idle `ax.zsh` split handoff with fallback. Inspect any split or new tab before retrying on an unconfirmed error.

### Session Backups

Since v0.10.0, `ax backup` saves local Session history from all seven built-in harnesses, including archived Sessions. It does **not** copy project files or running processes. Backups are manual. **AgentSwitch does not encrypt `.axbak` files**: transcripts, tool output and native history can contain secrets. Choose private storage and keep a protected copy off the machine.

```sh
ax backup create --to ~/ax-backups
ax backup list --from ~/ax-backups
```

Replace `FILE.axbak` with the listed filename and `ID` with a Session ID from `inspect`. Use a trusted archive. Listing reads the manifest, not the transcripts. `verify` checks every record's SHA-256, Session identity and summary against that manifest. Preview and restore check the records they read. These checks detect mismatches, not a forged archive. Stop if creation reports omissions or verification fails.

```sh
ax backup verify FILE.axbak --from ~/ax-backups
ax backup inspect FILE.axbak --from ~/ax-backups --json
ax backup restore FILE.axbak --from ~/ax-backups --session ID --dry-run
```

Review the destination, skips and errors before removing `--dry-run`. Existing IDs are skipped by default. Use `--on-conflict fork` to keep both copies. Restore linked children with their parent.

Restore keeps compatible IDs. When the destination requires a different format, such as a UUID for Pi or OMP instead of an OpenCode `ses_` ID, AgentSwitch assigns a new ID. If the original ID already exists, choose `--on-conflict fork` for a separate copy. Use `--json` on the actual restore to get the full `restored_id`; a dry run doesn't reserve new IDs.

Stop the Session before using `--on-conflict overwrite`. AgentSwitch refuses to replace a Session still claimed by a running agent, even if it temporarily disappears from the live list. For OMP, AgentSwitch also checks the journal for writers even when `omp` is not on `PATH`, including Sessions opened in Tern. If it cannot verify that the journal is idle, use `fork` instead.

**OMP on macOS:** keep native clients closed until restore finishes. Overwrite requires an atomic exchange at the same journal path. To move an existing Session or use a store without atomic exchange, choose `--on-conflict fork`. After an exchange, AgentSwitch keeps the displaced file beside the journal as `*.jsonl.ax-old-*`. This is the previous journal on success or the attempted replacement after a successful rollback. Check the CLI result (`items[].recovery_path` with `--json`) and compare both files for late writes before resuming. Keep both until you've recovered any missing history. Recovery files contain unencrypted transcripts and aren't removed automatically.

- **Terminal:** press `W` or run `ax backup browse ~/ax-backups`. In the file list, `v` verifies and `Enter` opens an archive. In the Session list, `p` previews; **`Enter` restores**.
- **Desktop Web:** click **Session Backups** next to Settings or press `W`. **Mobile:** from the Sessions list, open **View and Settings** (`…`) → **Session Backups**.
- **Missing in the browser?** Add a named `[[backup]]` on the `ax serve` host, not an SSH peer. Stateless gateways (`mux = "none"`) hide backups and cannot restore locally. Read-only users can browse and verify, not create or restore.

A restore can save some Sessions and fail on others. Check the results before retrying, especially with `fork`. Web updates the Session list after a write. In the picker, close the Backup Explorer to see the refreshed list. If a configured backup location changes while you browse, reopen the explorer before restoring.

See the [backup reference](https://agentswitch.org/manual.html#session-backups) for configuration, SFTP and S3, incremental backups, media limits and recovery options.

### Session Conversion

Convert a conversation's active branch (messages, tool calls, and results) into another harness's native store without modifying the original:

```sh
ax convert <id> --to claude
ax convert <id> --to codex --dir ~/src/other-repo --json
ax fork <id> --to omp              # Open a new Oh My Pi Session and keep the original
```

Supports Claude Code, Codex, Pi, Oh My Pi (`omp`), OpenCode, Grok and Antigravity CLI. Conversions and forks get a new ID in the destination format. Pi and OMP share a v3 history format. When forking between them, AgentSwitch copies the active branch into a new Session without rewriting messages, tool calls, usage, or compactions. The destination harness decides which entries to use as context. Other formats use portable conversion. Unsupported artifacts (such as encrypted reasoning blocks) stop conversion unless you pass `--allow-loss`.

Forks are strict by default. `ax fork` refuses a lossy conversion; `--no-launch` only skips launching the copy. In the [HTTP API](API.md#discover-the-contract) and MCP `ax_fork_session`, omitting `allow_loss` or setting it to `false` keeps this protection. Only `true` permits conversion loss. If an older destination connector cannot enforce a strict fork, AX refuses before writing a copy. Upgrade that connector before retrying.

### Connect an editor to a running Session (`ax acp`)

For a trusted Agent Client Protocol v1 editor, run `ax list --json` and `ax inspect ID --json` first. Choose the full ID of a **live, local, managed** Session under the same account. Check its directory, harness and run. Configure the editor's stdio command as `ax` with arguments `["acp", "ID"]`, substituting the actual ID. Use an absolute project directory and no forwarded MCP servers. No `ax serve` required.

**New** connects to that conversation; **Load** replays saved history. Neither starts an agent. Use one writer at a time. The bridge needs saved native history and a fresh turn-end signal to confirm a reply. Cancellation can interrupt work for everyone; closing the connection leaves the agent running. See [the `acpx` example, editor setup and recovery](API.md#connect-an-acp-editor).

### Watch a Session with the JavaScript SDK

Start `ax serve --read-only --no-ui`. In another private shell, use `ax list --json` to choose a local Session and set `ID` to its full ID. From the repository root with Node.js 22+ and npm, run the [read-only example](examples/session-watch.mjs) against the default listener and token file:

```bash
(
  set -e
  set +x
  work=$(mktemp -d)
  printf 'Example directory: %s\n' "$work"
  npm pack ./internal/serve/ui/js --pack-destination "$work"
  mkdir "$work/examples"
  cp examples/session-watch.mjs "$work/examples/"
  cd "$work"
  npm install --prefix . --ignore-scripts --no-audit --no-fund ./*.tgz
  AX_URL=http://127.0.0.1:7742 AX_TOKEN="$(cat "${XDG_STATE_HOME:-$HOME/.local/state}/ax/serve-token")" \
    node examples/session-watch.mjs local "${ID:?set ID}" --once
)
```

This installs `@agentswitch/sdk` from a local tarball and reads up to 20 recent turns. Replace `local` with a configured peer name and keep the ID unqualified. Omit `--once` to follow events or poll, refreshing recent turns after a gap. Ctrl-C stops only the watcher. Treat output as private. Keep the temporary directory for the [SDK examples](API.md#javascript-sdk) or remove it when finished.

### MCP Server (`ax mcp`)

Expose AgentSwitch directly to MCP-compatible clients over stdio JSON-RPC 2.0 (`2024-11-05`) with capability scopes (`[mcp]` in `config.toml`, overridden by `--scopes` or `--read-only`):

```sh
ax mcp                                                   # All scopes (or [mcp] config)
ax mcp --read-only                                       # Inspection & SELECT tools only
ax mcp --scopes "read,metadata:write,batch:write"        # Custom comma-separated or repeatable scopes
```

Tools are advertised and enforced according to the server's effective scopes:

| Scope | MCP tools |
| --- | --- |
| `read` | `ax_list_sessions`, `ax_query_schema`, `ax_query` (`SELECT`), `ax_search_transcripts`, `ax_inspect_session`, `ax_read_turns`, `ax_list_locations`, `ax_list_adapters`, `ax_metrics` |
| `session:interact` | `ax_focus_session` (unmanaged panes only), `ax_send_message`, `ax_respond` (opted-in local OpenCode v2) |
| `metadata:write` | `ax_update_metadata` |
| `session:lifecycle` | `ax_launch_session`, `ax_resume_session`, `ax_move_session`, `ax_fork_session`, `ax_kill_session` |
| `location:write` | `ax_create_location`, `ax_change_location` |
| `batch:write` + domain scope | Preview + `confirm` for `CREATE LOCATION` (`location:write`), `UPDATE` (`metadata:write` or `session:lifecycle`) and local `DELETE` (`metadata:write` for Sessions, `location:write` for Locations) via `ax_query` |
| `remote:write` | Required alongside the action's scope for any peer mutation (remote Session key, `host`, remote Location, or remote AXQL `host` / `ON '<host>'`); receiving peers also enforce `[peer_policy]` |

Call `ax_query_schema` with `{}` to inspect the caller's authorized AXQL entities, fields, `[axql]` row bounds, `support.scopes`, and writable actions. `ax_query` accepts `query` plus optional `host`, `local_only`, `page_size` (default 100, max 500), `cursor`, and (when authorized for writes) `confirm`:

```json
{"query":"SELECT id, status FROM sessions ORDER BY id LIMIT 10","local_only":true}
```

Location keys and instances are opaque; `hosts` excludes the owner's private contact history. For `SELECT` paging, repeat the exact query and scope with `next_cursor` as `cursor`; if stale, restart without `cursor`. For authorized AXQL writes, preview first (`applied: 0`), review the exact targets, and re-run once with the returned single-use `confirm` token (bound to the MCP server session and active scopes).

Use `ax_inspect_session` with the full `id` before sending. `ax_focus_session` refuses managed Sessions; join from the intended terminal with `ax attach ID`. Conversation SSE and draft sync use HTTP, not MCP.

---

## Supported Harnesses & Clients

| Category | Built-in support | Extensibility |
| --- | --- | --- |
| **Harnesses (Layer 1)** | Claude Code, Codex, pi, Oh My Pi (`omp`), OpenCode (v1 & v2 SQLite), Grok Build TUI, Antigravity CLI (`agy`) | Custom `[[harness]]` entries or JSON-RPC stdio plugins (`[[adapter]]`) |
| **Clients (Layer 2)** | tmux (3.2+), Zellij (0.46+), Tern (local macOS), [Superlogical Rex](#use-superlogical-rex) (local), Herdr TUI, Herdr Desktop, SSH (`[[host]]`) | External Client plugins (`[[adapter]]`), including WezTerm & desktop WM examples |

---

## Configuration & Shortcuts

Everything works out of the box with zero configuration. Copy [config.example.toml](config.example.toml) to `~/.config/ax/config.toml` to customize:

| Setting | Purpose |
| --- | --- |
| `layout = "side-by-side"` | Explorer left, preview right (default `"stacked"`) |
| `default_location = "live"` | Initial terminal picker and desktop Web view: `"live"` includes running workers; `"all"` opens on Top-level with saved history. A restored terminal Location takes precedence. Phones start on Live + subagents. |
| `yank_separator = "comma"` | Top-level terminal picker setting: separate copied IDs with a comma, no spaces or trailing separator (default `"newline"`) |
| `default_harness = "codex"` | Enables `ax "prompt"` shorthand |
| `mux = "all"` | Auto-discover and aggregate all active local Clients (`"auto"`, `"tmux"`, `"tern"`, `"rex"`, `"zellij"`, `"herdr"`, `"herdr-app"`, `"none"`) |
| `muxes = ["tmux", "herdr-app"]` | Explicit list of local Clients to aggregate |
| `mux_group = "team"` | Group by a Session label key: `team=review` uses `review`. Unset, `"off"` or a missing label leaves the Session ungrouped. New Sessions can derive `project` from the Git repository or directory. Local forks use the source labels for placement without copying them. |
| `mux_close_on_exit = true` | Close panes created by AgentSwitch when a harness exits (default returns to a shell) |
| `yolo_icon = "nerd"` | Monochrome YOLO badge preset (`"nerd"`, `"skull"`, `"plain"`, or literal glyph) |
| `popup_vim = false` | Disable Vim modes in filterable popups |
| `node_id = "my-workstation"` | Optional explicit node UUID/ID for SSH mesh self-loop and alias deduplication |
| `offline = true` | Disable model catalog downloads and network updates |
| `[[backup]]` | Name a backup directory or URI with `name` and `uri`; required for Web and mobile backups |
| `[axql]` | Worksheet `editor` (`auto`, `nvim`, `vim`, `vi`, `nano`, `builtin`); bounded AXQL row limits: `max_result_rows` (default `5000`, ceiling `100000`), `max_update_rows` (`500` / `10000`), `max_placement_rows` (`20` / `500`) |
| `[picker]` | Read-only programmable terminal picker defaults, native presets (`[[picker.state]]`, `[[picker.filter]]`, `[[picker.group]]`, `[[picker.panes]]`), and named `SELECT` views (`[[picker.view]]`, `default_view`) |
| `[mcp]` | Default capability policy for `ax mcp`: `read_only` and `scopes` (overridden by CLI flags) |
| `[peer_policy]` | Inbound capability policy enforced on Relay and SSH peer requests: `read_only`, `scopes`, and `allow_remote_locations` (default `true`) |
| `[server]` / `[[server.user]]` / `[server.sso]` | Listener, password accounts, trusted proxy headers, OIDC PKCE (`[server.sso].scopes` is OIDC scopes), and AX capability scopes (`[server].scopes`, `[[server.user]].scopes`, `[server.sso].user_scopes`) |

### Use Superlogical Rex

Start [Rex](https://www.superlogical.com/rex/docs/automate/cli) and run `ax` in a local Rex terminal. The built-in adapter uses the stock `rex` CLI and a running server on a local Unix socket owned by your account (Rex 1.0.1). On macOS, AgentSwitch can find the CLI in the standard Rex Server app bundle even outside Rex without a `PATH` entry. It does not start a server or follow Rex connections to other machines. Set `mux = "rex"` for Rex alone, `mux = "all"` for all active Clients, or `muxes = ["rex", "tmux"]` for just those two.

```sh
rex --autostart=false whoami --json  # in Rex: check the server and calling block
ax                                   # open the picker
ax bindings launcher rex             # optional: install the native picker shortcut
```

If Rex is missing from Locations, run `ax adapter probe rex` or `ax adapter check --json rex`. Both check whether AgentSwitch can read the local Rex inventory without launching anything.

Press `H` for **Locations**. A Rex session groups windows (tabs). Select a window and press `c` to start a Session in that exact concrete Location, or press `c` on the Rex session to start in a new window there. **New Location** asks for the session then window name. `Enter` shows the window's Sessions or focuses a shell-only window. In Locations, `t` creates an empty session from All/Live or a window under a live session. For Locations without managed clients, `R` renames, `M` offers window movement and reordering, and `x` closes. Closing a window ends **all** its blocks; closing a Rex session ends all its windows. In Sessions, `M` on a live local managed run only changes the preferred attached Location.

In Sessions, press `\` to enable **Location** if hidden. For a live Rex concrete Location, the column shows `session / window`, for example `Basin / Dock`. Filtering and sorting use the full path even when the column clips it. Identical live paths get matching `#1`, `#2` labels in the table and Locations. These numbers can change as windows open or close. Press `L` to reveal the exact window.

Press `Ctrl-s` then `a` for the floating picker (or run `ax` / `ax pick` in a Rex shell). On **one live managed Session**, `Enter` / `E` follows [reuse-first and calling-pane/parent placement](#attach-and-detach): it checks the invoking Rex folder (session) first, and can also reuse a verified tab in another Rex session on the same server when the invoking app is verified, no other app is attached there, and **Remote Control** allows switching. If the only matching tab is in a Rex session shared with another app, select it manually. AgentSwitch won’t switch the other app or open a duplicate. Unopened visits default to the calling split pane or a new tab in the calling Rex session. `Ctrl+]` detaches that connection; to force an inline connection here, run `ax attach ID`.

The launcher needs a live source window and Rex enabled in AgentSwitch. It can focus the destination tab on the server without **Remote Control**. If the app still shows the previous tab, select the destination manually. If the source, run or focus cannot be verified, check the tabs and `ax inspect ID --json` before trying again. AgentSwitch doesn't retry or attach inside the layer.

Automatic switching for an explicit launch or native focus requires Rex **Remote Control** (off by default, under **Settings > General > Client Info** on Mac). Refresh older shortcuts with `ax bindings launcher rex` so AgentSwitch can identify the invoking app. Detached launches don't switch tabs. If an explicit launch loses picker focus before creation, reopen the picker in the intended window.

After **New session** (`c` or `C`), **Viewer created** means the Session is running even though Rex couldn't switch. Press `q` and select the displayed session / window manually. `Esc` returns to the picker. `Enter` in this message doesn't repeat the launch. If launch wasn't confirmed, inspect the Location and `ax list --json` before starting another Session.

A concrete Rex Location uses the local server and full `session:UUID` and `window:UUID` IDs. A `block:UUID` identifies a pane, not the agent. Use `ax list --json` to find the live Session ID for `ax attach ID`, `ax preview ID` or `ax send ID -- TEXT`. If ownership changes, check the current Session and any unsent draft before retrying. A closed Location cannot be restored by label. Resume the saved Session in a live window.

**Viewer status and restore.** Open a live local managed Session in a Rex terminal. The viewer reports activity (OSC 7501) and clears its status on detach (`Ctrl+]`). With Program Resume support (OSC 7577) and a matching [Rex trust rule](API.md#restore-a-rex-viewer), Rex can reopen the viewer after a Rex Server restart. AgentSwitch doesn't install a rule. Only the same Session and run can reconnect. If the viewer doesn't return, use `ax list --json` and `ax inspect ID --json` to check what survived before opening it again. A host reboot ends the run.

**Visit from another Client.** A [managed visit](#attach-and-detach) joins the same run without switching to another Client. Use `ax attach ID` from a shell to work in that pane.

**Continue a native conversation in another Client.** A saved journal can identify OMP in Tern without giving AgentSwitch control of its terminal. While OMP is running, `Enter` in Tern focuses that verified concrete Location. In Rex it shows instructions only. Nothing is queued. Save and exit OMP in Tern, then refresh the Rex picker. In **All Locations**, select the same stopped Session ID and press `Enter` again. AgentSwitch resumes that conversation as a new managed run in Rex. You can then press `Enter` on the live Session in Tern to join the same run.

With multiple Clients enabled, a foreground New session or `Enter` on one stopped local Session prefers the calling Client if it is active and enabled. A `mux_group` label such as `team=review` selects `review` within that Client. An explicit concrete Location or a qualified group such as `tern::review` takes precedence over the caller. A remembered filter in another Client does not. Background opens and remote Sessions keep their own placement rules.

**Watch instead.** On macOS with `mux = "all"` or `muxes = ["rex", "tern"]`, run `ax read --watch-tern ID` in Rex with the full local UUID of a journal-only Tern OMP Session. This explicitly opens or reuses a **read-only** Rex window showing the last 24 conversation messages and new saved messages (up to 8 KiB each), not tool output or the terminal screen. `Ctrl-C` closes the observer without stopping OMP. If the writer or Session changes, observation stops. Verify the ID before watching again.

**Visit tmux from Rex.** With `mux = "all"` or `muxes = ["rex", "tmux"]`, open `ax` in Rex and press `Enter` on a live local tmux Session. For a managed Session you get a viewer in Rex. For a verified unmanaged Session, AgentSwitch opens or reuses a private view of just that tmux window. Close the viewer to leave the original agent running.

If the floating picker can't find `tmux` on `PATH`, AgentSwitch checks `~/.local/bin/tmux` and a single installed version of tmux under mise. The picker doesn't run the project's mise shim or start a tmux server. If several versions are installed and the Location is missing, run `ax` in a Rex shell with the intended `tmux` on `PATH`.

**Visit a direct SSH peer.** Configure `[[host]]` with `transport = "ssh devbox"` and install `ax` on the peer. `Enter` / `E` on `devbox/ID` follows the [SSH managed reuse and placement rules](#remote-hosts-over-ssh--topology-identity); the agent stays on the peer. For an explicit inline visit, run `ax attach devbox/ID`.

**Transfer shortcuts.** Preview a source and destination before applying. For example, with configured or recorded tmux bindings:

```sh
ax bindings status tmux rex
ax bindings apply tmux rex
```

Use `zellij`, `herdr` (TUI), `herdr-app` (Desktop) or `tern` (macOS) instead of `tmux` for those sources. Reverse the names to export supported Rex shortcuts, for example `ax bindings status rex tern`. AgentSwitch updates a marked block in the running server's `init.lua`. Keep custom bindings outside that block. After manual changes, run `rex config check` before `rex config reload` on the server host.

Test the mappings shown in your preview. With tmux's `last-pane`, focus two panes in one Rex window, then press your prefix and `;` twice. Focus should switch back and forth without leaving the window. With `Ctrl-h/j/k/l` navigation and prefix then `Alt-Left` resize, check that focus moves between panes and the divider moves left. Rex resizes by percentage, not cells.

In the Rex app, the stock tmux shortcuts for rename (`$`, `,`, `T`), moving a pane to a new tab (`!`), opening a floating pane (`*`) and sending the primary prefix (`send-prefix`) use native actions. Reapply the transfer to update older mappings. **Review partial shortcuts first:** `x` and `&` use Rex's close actions, not tmux's confirmation prompt. `Alt-n/p` cycle all tabs, not just alerts, and `PageUp` enters copy mode without paging up. Arbitrary Lua, tmux command strings and per-client overrides don't transfer.

**Web and iPhone.** Run `ax serve` on the Rex host. For a managed Session use chat or its **PTY**. For unmanaged panes, group **Locations** by **Client**, choose a Rex window and use **Live screen**. Rex 1.0.1 supplies VT screen frames, not a raw PTY byte stream. Layout controls require a window without managed clients. `--read-only` and `--no-terminal` disable interactive terminals.

With terminal access enabled on a relay, open a live AgentSwitch Session for its interactive screen. Layout controls require a local concrete Location. AgentSwitch can't cycle preset layouts, swap Rex windows atomically or restart a dead shell in place. Open a new split for a fresh shell.

### Try Tern on macOS

Run `ax` in a **local Tern terminal**, outside tmux. AgentSwitch uses the stock Tern CLI (tested with 1.0.1). Automatic detection and `mux = "all"` include the calling Tern window. Use `mux = "tern"` for Tern alone. A Tern session groups concrete Locations; each tab is a concrete Location. Terminal blocks can show Session viewers. Selecting a parent filters; launching there creates a tab. Launching in a selected tab splits it.

Direct managed viewers in Tern (`TERM_PROGRAM=tern`) report [OSC 7501 status](API.md#restore-a-rex-viewer) automatically, without a token or AgentSwitch setting. Status alone doesn't enable restore. OSC 7577 needs a valid token from the terminal and a matching trust rule on the host.

Native chat registers the verified Session ID for Program Resume even if the agent stays idle. A hangup or shutdown (`SIGHUP` or `SIGTERM`) leaves the same-run restore record in place. Deliberately detaching with `Ctrl+]` in chat clears it. Restoring a viewer does not restore its composer text.

For Web and Mobile, `ax serve` and `ax connect` can discover a running local Tern daemon outside a terminal, including under launchd. With `mux = "all"`, group Locations by **Client** to see **Tern** alongside tmux across hosts. Select a live tab to launch, resume or fork there. A connected Mac can also create Tern Locations and focus, rename or close eligible Locations without managed clients. Closing a tab closes its blocks; closing a Tern session ends all its tabs. For terminal input, open a managed Session's **PTY** or use Tern on the Mac. A Tern screen snapshot is read-only.

**Open the picker.** Run `ax bindings launcher tern` for the launcher alone. Press `Ctrl-s` then `a`, or choose **AgentSwitch: Switch Session** in Tern’s command palette. **AgentSwitch: New Session** opens the creation flow. Both use a centered native floating pane over the current tab, even with splits. Invoking either again refocuses the open popup. If Tern cannot split or float the pane, the plugin opens a new tab instead. It remembers the source block in either case.

In the plugin-launched picker, hold `j` or `k` to move through Sessions or Locations. While selecting a range with `v`, you can also hold `Shift+j` or `Shift+k`. Release to stop. Tern sends hold events in both the popup and the fallback tab. Running `ax` yourself uses normal terminal key repeat.

**Import tmux shortcuts.** If AgentSwitch has recorded tmux bindings or can read your tmux configuration, use:

```sh
ax bindings status tmux tern  # preview recorded and configured shortcuts
ax bindings apply tmux tern   # install the plugin with translated shortcuts
```

Use your imported prefix instead of `Ctrl-s` if it differs. Keep the `ax` executable in place or reapply after moving it. Tern watches `~/Library/Application Support/Tern/plugins/agentswitch` (or `$TERN_CONFIG_DIR/plugins/agentswitch`). Installation leaves `settings.json` and tmux untouched.

**Resize a pane.** With two panes side by side, check for `C-s M-Left` → `resize_split:left` in the preview. After applying that binding, press `Ctrl-s` then `Option-Left` in Tern to move the divider left. Tern controls the step size. If you imported the tmux which-key creation menu on `Ctrl-s Space`, you can also press `Ctrl-s Space p r` then `h`, `j`, `k` or `l` for left, down, up or right. These sequences run directly, without a menu. The launcher alone adds no resize shortcuts.

Tern’s editor reserves `Ctrl-j` and `Ctrl-k`. For unprefixed pane navigation, run **AgentSwitch: Enable Ctrl-J/K navigation** from Tern’s command palette after importing. This adds terminal fallbacks to those two defaults in Tern settings, preserving editor actions and skipping existing overrides. To uninstall, run **AgentSwitch: Reset Ctrl-J/K navigation** first, then move the package outside `plugins`.

For continuous pane navigation with imported `Ctrl-h/j/k/l` bindings, keep `Ctrl` down as you hold the direction key. With matching prefix bindings, you can tap `s` first **without releasing Ctrl**. If you release Ctrl after the prefix, Tern 1.0.1 waits about half a second for repeats. A longer keyboard repeat delay sends the next letter to the program. Editor pass-through needs a running command reported by Tern.

Other supported imports include `Ctrl-s A` for New Session, splits, zoom and numbered tabs. Session and window trees use Tern’s switcher and tab peek. AgentSwitch does not translate the tmux command language, copy-mode tables or detach shortcut. [Tern keymap precedence](https://docs.stencil.so/tern/guides/commands.html#keymap-layering) can mask plugin shortcuts. Use `P` in AgentSwitch to test them; installation does not mark them passed.

To visit a managed Session, press `Enter` / `E` in the Tern popup or direct `ax` / `ax pick` — following [reuse-first and calling-pane/parent placement](#attach-and-detach) (reusing across projects in the same Tern window, and creating new tabs in the calling project) — or run `ax attach ID` to stay inline in the current block. Direct local Tern panes open AgentSwitch's [native TSP rich chat](#attach-and-detach) by default when capability verification succeeds (`Ctrl+T` switches inline to the raw PTY terminal; opt out with `tern_native_chat = false`, `TERN_TSP=0`, or `AX_TERN_NATIVE_CHAT=0`). For an unmanaged live tmux Session, use `mux = "all"` or `muxes = ["tern", "tmux"]`. Select the original tmux row and press `Enter`. AgentSwitch focuses a matching viewer in the current Tern window or opens a tab linked to just that tmux window. Both clients share input and the active split. Closing the tmux window exits the linked viewer instead of switching to another window. This is a visit, not **Move to Location**.

For a live managed Session on a [configured direct SSH peer](#remote-hosts-over-ssh--topology-identity), `Enter` / `E` uses the same Tern reuse-first and split/new-tab placement; run `ax attach devbox/ID` to force an inline join here. After a disconnect, verify the current run before joining again.

For an unmanaged live local Tern Session, `ax send ID -- TEXT`, `ax send --interrupt ID` and `ax kill ID` require a verified foreground owner. AgentSwitch checks again before submitting pasted text. Tern cannot make those checks atomic with delivery. If submission fails, check the draft before retrying. These native controls do not target parked blocks, remote hosts, other Tern windows or closed tabs by name. Cross-session moves to a parent go through a split before becoming a separate tab. If Tern interrupts a move, inspect the block before retrying.

### Bind `Ctrl-s a` in your Client

Native Client shortcuts open the picker over your work (separate from the viewer-only `Ctrl-s a` switch inside an already-attached viewer). Enable the calling Client in AX; `Enter` / `E` from both popups and direct `ax` / `ax pick` follows the [reuse-first and split/calling-parent rules](#attach-and-detach) (a matching title or preferred Location isn't enough; inspect the split/windows before retrying on any error). Source [`integrations/zsh/ax.zsh`](#set-up-your-shell-and-start-a-session) in a new zsh shell for cooperative popup split handoff in tmux, Tern and Rex. Run `ax attach ID` to always stay inline; `Ctrl+]` detaches just that connection.

- **tmux**: source [`integrations/tmux/ax.tmux`](integrations/tmux/ax.tmux) in `tmux.conf` (popup on `Ctrl-s a`). Use an ungrouped session with one attached client so switches never affect another client (cross-session reuse also skips any session with another client). Use `set-option -g focus-events on` to forward focus reports.
- **Tern**: run `ax bindings launcher tern` (see [Try Tern on macOS](#try-tern-on-macos)).
- **Rex**: run `ax bindings launcher rex` (see [Use Superlogical Rex](#use-superlogical-rex)).
- **Herdr TUI / Herdr Desktop**: run `ax bindings launcher herdr` or `ax bindings launcher herdr-app`. Floating popups are not tiled splits (unopened visits open a new tab in the calling workspace/space). In Herdr TUI **All Locations**, `Enter` on one stopped Session resumes it and switches to its tab; if switching fails, select the live Session and press `Enter`.
- **Zellij (0.46+)**: add to `keybinds` in `config.kdl` (floating panes are not tiled splits; local reuse checks the calling session and other unattached sessions; direct Zellij omits peer PID reuse):
  ```kdl
  keybinds {
      normal { bind "Ctrl s" { SwitchToMode "Tmux"; } }
      tmux {
          bind "a" {
              SwitchToMode "Normal"
              Run "ax" "pick" { floating true; close_on_exit true; }
          }
      }
  }
  ```
- **No Client**: bind your terminal's new-tab shortcut (iTerm2 Profile, Windows Terminal `newTab`) to `ax pick`.

For full configuration details, custom stores, `[server]` auth examples, and per-harness notes, see [config.example.toml](config.example.toml) and the [online reference](https://agentswitch.org/manual.html).

---

## Data & Privacy

- **Local-first, zero telemetry**: AgentSwitch has no account, cloud sync, or analytics. Remote commands run only over your configured `[[host]]` transports.
- **State directory**: metadata, last-opened timestamps, UI layout, and the local transcript search cache live under `$XDG_STATE_HOME/ax` (default `~/.local/state/ax`).
- **Chat drafts**: the gateway stores unsent text in its state directory under `drafts/`. Protect that directory like a transcript. Clients using the same bearer token share an identity. A read-only account can't fetch or overwrite drafts.
- **Clean removal**: delete the `ax` binary, `~/.config/ax`, `~/.local/state/ax`, and run `ax skill remove` (plus remove any opt-in hooks installed via `ax hook install`).

---

## Development

Requires the Go version specified in [go.mod](go.mod).

### Build & Test

```sh
git clone https://github.com/agentswitch-org/ax.git
cd ax

make build            # Build ./ax with version/commit ldflags
make install          # Install ./ax to ~/.local/bin/ax and ax(1) man page
make linux            # Cross-compile CGO_ENABLED=0 linux/amd64 binary
make check            # go vet, gofmt check, and go test -race ./...
make check-web        # Run the Web and JavaScript SDK tests with Node.js 22+
make release-check    # Include portability, harness, terminal, Web and SDK checks
make canary           # Verify upstream CLI flag contracts (AX_TEST_CANARY=1)
make dev              # Live-reload `ax serve` via air (.air.toml)
```

For repeated builds across worktrees on macOS or Linux, opt in per command with Python 3.9+:

```sh
python3 scripts/dev-cache.py make build
python3 scripts/dev-cache.py go test ./internal/mux/...
```

The wrapper appends `-trimpath` to `GOFLAGS` and shares a private `GOCACHE` across worktrees: `~/Library/Caches/ax-development/go-build` on macOS or `$XDG_CACHE_HOME/ax-development/go-build` on Linux (`~/.cache` by default). Reserve this directory for the wrapper. After the last wrapped command finishes, even on failure, it trims the oldest Go entries from over 8 GiB toward 6 GiB. This is not a hard disk limit during builds. Unwrapped commands and the Go module cache are unchanged.

Opt-in live tmux integration tests:

```sh
AX_TEST_TMUX=1 AX_TEST_BINARY="$PWD/ax" go test -count=1 ./internal/mux/...
```

### Architecture Overview

```text
cmd/ax/                  CLI entrypoint and command dispatch
internal/policy/         Unified canonical capability scopes shared across CLI, HTTP, MCP, peers, and service
internal/service/        Shared domain service: snapshots, SSE EventHub, launch/resume, remote peers, Locations
internal/serve/          HTTP/SSE/WebSocket server, auth/SSO providers, embedded Web UI (ui/js/, ui/app.css)
internal/mcp/            Model Context Protocol stdio JSON-RPC server
internal/finder/         Interactive TUI, Locations sidebar, inline AXQL workspace, shared grid, lazy preview, mouse handling
internal/mux/            Client adapters (tmux, Zellij, Tern, Rex, Herdr TUI, Herdr Desktop, composite, external)
internal/harness/        Built-in harness adapters, launch/resume planning, transcript & SQLite readers
internal/adopt/          Live process/pane reconciliation, footer sampling, ownership verification
internal/adapter/        External JSON-RPC 2.0 stdio adapter protocol host
internal/muxkeys/        Bidirectional Client keybinding IR and translators
adapters/                Reference plugins (ax-adapter-sample, ax-mux-wezterm, ax-mux-desktop)
integrations/            Shell and Client helpers (zsh/ax.zsh, tmux/ax.tmux, herdr/navigation.{lua,zsh})
examples/deploy/         Deployment manifests (Kubernetes gateway, systemd worker)
```

### HTTP / SSE API Summary (`/api/v1`)

The local picker uses the internal Go Session service without an HTTP daemon. Web and the [JavaScript SDK](API.md#javascript-sdk) use authenticated HTTP through `ax serve`. A Client shortcut that opens the picker doesn't need HTTP. `ax mcp` and `ax acp ID` use stdio.

For an editor or script, start with `ax serve --read-only --no-ui` and the [Session API examples](API.md). Use a bearer token (`serve-token`), signed cookie, trusted proxy or OIDC PKCE. Keep browser requests on the server's origin. Match the host and full ID, then inspect the current run and capabilities. A live Session can be observation-only (`"observed_only":true`). Neither a Location nor an absent flag grants control.

| Operation | Route |
| --- | --- |
| Health & auth | `GET /health`, `POST /auth`, `POST /auth/logout`, `GET /auth/sso/login`, `GET /auth/callback` (authenticated responses include effective `scopes`) |
| Sessions & Locations | `GET /sessions`, `GET /locations`, `GET /events` (SSE) |
| [AXQL](API.md#query-with-axql) | `GET /query/schema`, `POST /query/complete`, `POST /query/statements`, `POST /query` (optional `host` and `local_only`; scope-gated writes) |
| [v1 contract](API.md#discover-the-contract) | `GET /contract` (authenticated, including read-only; includes effective `scopes`) |
| Identity & capabilities | `GET /sessions/{id}/inspect` |
| History, live chat & search | `GET /sessions/{id}/turns`, `GET /sessions/{id}/events` (SSE), `GET /search` |
| Composer text | `GET /sessions/{id}/draft`, `PUT /sessions/{id}/draft` |
| Active prompt | `POST /sessions/{id}/respond` (only where supported; distinct from permission mode) |
| Location & pane controls | `GET /sessions/{id}/target`, `GET /targets/layout`, `POST /targets/action` |
| Session actions | `POST /sessions`, `POST /sessions/{id}/{resume,focus,send,visit,permissions,move,convert,fork,run-control}`, `PATCH/DELETE /sessions/{id}` |
| Location actions | `POST /locations`, `POST /locations/focus`, `POST /locations/action` (`POST /locations` and `/locations/action` accept optional `host` for Relay/SSH peers) |
| Interactive PTY WebSockets | `GET /sessions/{id}/terminal`, `GET /locations/terminal`, `GET /targets/pane-stream` |
| Hosts, adapters & metrics | `GET /hosts`, `GET /hosts/{host}/check`, `GET /hosts/{host}/dirs`, `GET /adapters`, `GET /metrics` |

Use `?host=local` or `?host=<peer-name>` with the full, unqualified ID on every Session route. Don't fall back to a local ID when a peer is offline. `GET /events` tracks inventory. The [Session stream](API.md#follow-one-conversation) replaces the displayed tail; after a gap, use `capabilities.history_pages` to decide whether to [rebuild from `after=0`](API.md#repair-a-gap) or show incomplete history.

For a [run-pinned HTTP send](API.md#pin-input-to-a-run), require `capabilities.run_input` and the specific action on a fresh local inspection. Pass its `run_id` with the text or interrupt. A `submitted` receipt reports dispatch, not a reply. If the run changed or delivery is unclear, check the prompt and saved history. Never drop the pin or resend automatically.

For a live managed Session with `capabilities.terminal` enabled, open its Session terminal with `managed=1` and the current `managed_run_id` as query parameters. Omit pane and Location selectors and resume options. This joins that run only, even without a Location. On a mismatch, refresh the Session before reconnecting.

### External Adapters

AgentSwitch supports opt-in external harness and Client plugins over stdio JSON-RPC 2.0. See [ADAPTERS.md](ADAPTERS.md) for the v1 specification and validate plugins with `ax adapter check`, `ax adapter list`, and `ax adapter probe`. Reference plugins live under [`adapters/`](adapters/).

---

Licensed under [MIT](LICENSE). Third-party license notices are in [THIRD-PARTY-NOTICES](THIRD-PARTY-NOTICES).
