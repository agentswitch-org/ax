# AgentSwitch (`ax`)

**A Layer 3 session control plane for command-line coding agents.**

`ax` sits above your terminal multiplexer and coding-agent CLIs so you can discover, search, preview, resume, move, and convert conversations across every harness from one fast keyboard interface — locally, over SSH, or from a browser and phone.

[Website & Docs](https://agentswitch.org) · [User Guide](https://agentswitch.org/tutorials.html) · [Reference](https://agentswitch.org/manual.html) · [Releases](https://github.com/agentswitch-org/ax/releases) · [Changelog](CHANGELOG.md)

---

## Why `ax` exists: the three layers

Most terminal agent setups mix three different jobs together. Keeping them separate lets you switch harnesses or multiplexers without losing your workflow or history:

| Layer | Examples | What it owns |
| --- | --- | --- |
| **Layer 3 — Control plane** | **`ax` (AgentSwitch)** | Cross-harness indexing, full-text search, Locations sidebar, live status & attention dots, YOLO permission toggling, history conversion, optional `ax serve` viewport & `ax mcp` |
| **Layer 2 — Multiplexer & transport** | tmux, Zellij, Tern, Herdr TUI, Herdr Desktop, SSH, external mux plugins | Live panes, splits, windows/tabs, rendering, persistence, and remote connections |
| **Layer 1 — Agent harnesses** | Claude Code, Codex, pi, Oh My Pi, OpenCode, Grok Build TUI, Antigravity CLI, external plugins | The model loop, tools, auth, native TUI, and on-disk transcripts/databases |

`ax` runs your real harness CLIs directly instead of wrapping them in a proprietary editor or custom daemon. Ordinary `ax` commands run and exit immediately; your host multiplexer keeps every live agent running even if you close a terminal or browser tab.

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
ax new                            # Start a new native Session in a chosen directory & Target
ax new --detach --host devbox     # Launch a Session detached on a configured SSH host
ax codex "fix the failing test"   # Launch a harness directly in this terminal
ax list --all                     # List local Sessions (add --federated for SSH hosts)
ax current --last --yank          # Print and copy the current Session ID, or the last opened one
ax search "rate limiter"          # Full-text search across saved transcripts
ax attach <id>                    # Focus a live pane or resume a stopped Session
ax attach <host>/<id>             # Attach to a Session on a configured SSH host
ax permissions <id> on            # Toggle YOLO mode locally or on a remote host
ax convert <id> --to pi           # Convert conversation history to another harness
ax backup browse                  # Open the Session Backup Explorer (W in the picker)
ax serve                          # Start the optional Web/Mobile companion & HTTP API
ax mcp                            # Expose AgentSwitch tools over Model Context Protocol (stdio)
```

---

## Core Workflows

### Oh My Pi (`omp`)

Run `ax omp` or choose **omp** in **New session**. AgentSwitch reads `~/.omp/agent/sessions`, the active `OMP_PROFILE`, and `PI_CODING_AGENT_DIR` separately from Pi. Use `ax search`, `ax preview <id>` and `ax read <id> --follow` for saved history. `ax attach <id>` resumes the exact JSONL file after checking `omp session lease`; moved copies and child Sessions are not resumed.

On Unix, AgentSwitch loads a per-launch extension without editing omp settings. `ax send <id>` requires a fresh report from the foreground omp process in a verified Target. After `/new`, use the new ID from `ax list --json`. A bare `omp`, `--no-tools`, or a mux without foreground identity cannot provide this route. Attach a stopped Session explicitly before sending.

**OMP Web chat (v0.10.3):** Bookmark the Session UUID link, not the temporary `pane-` link. In **Live**, AgentSwitch can reconnect a saved Session under its UUID when the current foreground process and journal uniquely identify its Target, even if the extension cannot confirm input. Ambiguous matches stay separate. This read-only recovery grants no sending, PTY access or other control. With the host or connector and gateway updated, chat refreshes faster and labels current and recent actions more clearly. It does not stream terminal bytes.

In Zellij, start OMP in a new pane through AgentSwitch to keep its identity across restarts. This requires both the original launch record and a current report from OMP. Older panes and manual launches in a shell do not have that record.

Tern can reopen an omp Session launched through AgentSwitch after a daemon restart if it retains the AgentSwitch extension. After updating `ax`, run `ax list --json` from the installed copy to refresh an existing extension before reopening. Omp 19.8.9 does not reload extension hooks with `/reload`; a process that already reopened with the old extension needs a fresh restart. Do not attach a second copy.

### Interactive TUI & Locations

Run `ax` (or press `Ctrl-s` then `a` inside your mux) to open the interactive interface.

- **Sessions** are agent conversations (live or saved). Live non-agent mux panes (shells, editors, tools) also appear in subdued styling in the interactive picker and Web UI so you can see and focus everything occupying a Target (`p` toggles showing/hiding them; they are never treated as agent Sessions or listed by `ax list`). A **Target** is a concrete mux window or tab (`session / window` in tmux, `space / tab` in Herdr Desktop, `workspace / tab` in Herdr TUI, `session / tab` in Tern or Zellij).
- **Locations sidebar** (`H` to focus, `B` to hide/show, `/` or `i` to filter Locations, `b` to group by Host or Mux, `Space` to collapse/expand parents) filters Sessions by live Target, parent, or closed history (`o` toggles closed history).
- **Global Scope vs. Pane Controls**: the top bar scopes BOTH panes by **Host** and **Mux** (`m` / `X`), while the Sessions toolbar controls **State** (`t`) and **Group** (`b`, including `Host`, `Directory`, `Harness`, `Location`, `Model`, `Run`, `State`, and `Tag:<k>`).
- **Unified status & attention**: animated braille spinner (`⠋⠙⠹…`) for working Sessions, red dot for unread input/auth requests, yellow dot for unread completions or failures. Visiting a Session acknowledges the dot without answering the harness prompt.
- **Full mouse & keyboard support**: click or drag-select rows, drag dividers and column edges, double-click any column edge or sidebar divider to auto-fit to content, click scope/toolbar controls, or drive everything from Vim keys. Press `?` (with `/` search) for the live key map, or run `man ax` for the reference manual.

| Keys | Action |
| --- | --- |
| `j` / `k`, arrows | Move cursor (`g` / `G` jump to top/bottom, `d` / `u` half-page) |
| `Enter` | Open Target, focus live Session, or resume stopped Session |
| `i`, `I`, `/` | Filter all columns, filter selected column, search transcripts (or filter Locations when Locations is focused) |
| `c`, `C` | New Session (or New Session with custom flags) |
| `E` | Resume Session with custom flags |
| `H`, `B`, `Space` | Focus Locations, toggle sidebar, collapse/expand parent |
| `M` | Move selected Sessions to a Target (tmux / Herdr) |
| `.` / `Y` | Reveal / copy the origin Session ID, falling back to the last opened Session |
| `y` | Copy selected Session IDs, or one ID from the highlighted Session or Target |
| `U` | Toggle YOLO permission mode on verified local or remote peer Sessions |
| `t`, `b`, `m`, `X` | Cycle State, Group-by, Machine/Host, or Active Mux filter |
| `h` / `l`, `s`, `\`, `\|` | Select column, sort, configure columns, toggle stacked/side-by-side |
| `o`, `O` | Toggle closed history; restore a Session's latest Target |
| `p` | Show or hide live non-agent mux panes (shells, editors, tools) |
| `R` | Rename the focused Session on its own host, including a configured remote host |
| `v`, `V`, `T`, `D`, `x` | Visual range, mark row, tag local Sessions, archive or unarchive immediately, stop |
| `W` | Open the [Backup Explorer](#session-backups) |
| `?`, `q` | Searchable help menu; quit |

**Copy a range in the terminal picker.** In Sessions or Locations (`H`), press `v`, then tap or hold `j` / `J` to extend down or `k` / `K` to extend up. Reverse direction to shrink the range or cross the starting row. Both endpoints count: `vjjy` copies three Session rows. Outside visual mode, `J` / `K` still scroll the Sessions preview. Press `v` again to mark a range, or `V` to mark individual rows and advance. `Esc` cancels the selection.

Press `y` to copy distinct IDs from top to bottom. Separately marked Sessions hidden by a filter or collapsed group come after visible rows, in Session sort order. Remote IDs include `host/`. Headers, non-agent panes and unverified pane handles contribute no IDs. In Locations, a selection includes all live agent Sessions at each selected Target, not the children of a parent or filter. Without a selection, `y` on a Target prefers the origin Session, then the most recently opened live Session.

AgentSwitch uses the system clipboard or a terminal that accepts OSC 52. If there are no IDs to copy or the clipboard write fails, the selection stays active for retry. The default is one ID per line. For comma-separated IDs without spaces or a trailing comma, set `yank_separator = "comma"` at the top level of `~/.config/ax/config.toml`.

To copy without opening the picker, use `Ctrl-s` then `y` in Tern (or **AgentSwitch: Copy Session ID** in the command palette), or prefix then `y` with `integrations/tmux/ax.tmux`. Both fall back to the last opened Session when the current pane is a shell.

### Live Sessions, archive and delegated work

**Live** means a harness is running, including when it is idle. A live **Target** can be empty or contain only a shell. **Updated** tracks activity, not process uptime or your last visit. Where AgentSwitch can verify the running OMP writer and its journal, the picker and `ax list` show the saved Session instead of a second pane row. A display match does not authorize terminal control.

Press `D` in Sessions or choose **Archive Session** on mobile to hide the selected rows immediately. This works for live agents without saved history, too. It does not stop the agent, close its Target or delete history. To undo, choose **State → Archived** with `t` and press `D` again (mobile: **Unarchive Session**). A pane-only archive applies to that running owner, not a future Session. The CLI still requires `ax archive --force ID` for a live Session.

**All** and **Live** omit harness subagents and delegated workers. Choose **All + subagents**, **Live + subagents** or **Subagents** in State to include them or see just the children. **Needs you** still includes worker alerts. Use **Tag:ax.parent** grouping to see which coordinator launched each worker. `ax list --all --json` includes workers regardless of picker filters.

For a delegated launch, set `PARENT` to the coordinator's verified full Session ID, not a Target or pane handle:

```sh
ax new --detach --parent "$PARENT" --dir "$PWD" --json omp
```

AgentSwitch adds the `ax.parent` label to the worker. Omit `--parent` for ordinary launches. To opt out, set `tag_delegates = false` under `[advanced]` in `config.toml`. For SSH, update both hosts; either host can opt out. If the launch succeeds but labeling fails, verify the returned worker, then run `ax tag ID --add-label "ax.parent=$PARENT"` instead of launching again. Remove the label with `ax tag ID --rm-label ax.parent`.

### YOLO Permissions & Context Usage

- Press `U` in the picker (`Y` in the browser) on a highlighted local or remote peer Session, or run `ax permissions <id> on|off`, to toggle bypass/YOLO mode (marked with a centered monochrome `☠︎` in the YOLO column). Live Codex threads update in place over the control socket; restart-only harnesses safely stage a replacement at the verified Target.
- Set `yolo_icon = "nerd"` in `~/.config/ax/config.toml` for a larger full-height monochrome Nerd Font skull (`"skull"`, `"plain"`, or any literal monochrome glyph also work).
- **Ctx%** shows context window usage; press `\` to enable **Ctx ratio** (`21K/128K`), **Cost**, **Last opened**, or custom tag columns.

### Browser & Mobile Viewport (`ax serve`)

`ax` stays zero-daemon by default. When you want a browser dashboard, a mobile-friendly PWA over WireGuard/Tailscale, or a homelab entry point behind SSO, run:

```sh
ax serve                                   # http://127.0.0.1:7742
ax serve --read-only                       # Inspect, search, and stream SSE without mutations
ax serve --listen 0.0.0.0:7742 --allow-remote
```

- **Strictly Layer 3**: your host mux still owns every live process and split tree. Closing a browser tab never interrupts live work.
- **Pretty & PTY**: agent Sessions open in a formatted **Pretty** view (markdown, code blocks, clickable file links, composer, and `^C` interrupt); press `t` (or `Ctrl-s t`) to flip any pane into a live raw **PTY** stream (`xterm.js`). Tmux Targets render real split geometry with drag-to-resize seams and universal `Ctrl-s` chords.
- **Remote peer Sessions**: launch, resume, search, read transcripts, send prompts, interrupt, toggle YOLO, rename, tag, archive, stop, and open live SSH PTYs for Sessions on configured `[[host]]` peers directly from the browser.
- **Two self-hosted deployment patterns**:
  - **Option 1 — Stateless Docker / Kubernetes gateway** ([`examples/deploy/k8s/`](examples/deploy/k8s/)): run `ghcr.io/agentswitch-org/ax` (or build from [`Dockerfile`](Dockerfile)) with `mux = "none"` to expose a mobile PWA entry point over WireGuard, Cloudflare Access, or `oauth2-proxy` + Entra ID without running any Sessions inside Docker.
  - **Option 2 — Worker-hosted `ax serve` + reverse proxy** ([`examples/deploy/systemd/`](examples/deploy/systemd/)): run `ax serve` natively on a worker VM under systemd and proxy to it from Kubernetes (`EndpointSlice`), Caddy, or NGINX — preserving direct local tmux splits on the worker while still federating peer hosts over SSH.
- **Authentication**: bearer token (`~/.local/state/ax/serve-token`, mode `0600`), local PBKDF2-SHA256 password accounts (`ax serve hash-password`), reverse-proxy trusted headers (`oauth2-proxy` + Entra ID / Tailscale), or direct OIDC Authorization Code + PKCE (`[server.sso]`).

#### Diagrams and media in Web and Mobile

In a Session preview or **Pretty** chat, fenced `mermaid` blocks render as diagrams. Choose **Source** to inspect the text, **Diagram** to switch back, or **Expand** for a larger view and **Copy source**. Incomplete or invalid diagrams stay readable as text.

Tap an image thumbnail or a video, audio or PDF link to open the viewer. Use **Actual size** and **Fit** for images, **Prev** and **Next** to browse, and **Done** to return. External media loads only when you select its link.

If an original is unavailable, check the file and folder permissions on the Session’s host. For files in `~/Documents`, `~/Desktop` or `~/Downloads` on a Mac, run `ax media sync <id>` on that Mac in a terminal with folder access. This stages copies of eligible files referenced in recent turns. Choose **Retry** in the viewer.

### Multi-Mux Aggregation & Shortcut Translation

Run `ax` across multiple local multiplexers at once without losing muscle memory:

- Set `mux = "all"` (or `muxes = ["tmux", "herdr-app", "zellij"]`) to aggregate live Targets across every active multiplexer. Press `X` (or click the compact active-mux header badge) to filter by mux.
- Press `P` or run `ax bindings status` / `ax bindings apply tmux` to translate observed tmux shortcuts cleanly to Tern, Herdr TUI or Herdr Desktop.

### Remote Hosts over SSH & Topology Identity

Install `ax` on remote machines and register SSH aliases in `~/.config/ax/config.toml`:

```toml
[[host]]
name = "devbox"
transport = "ssh devbox"
shell = "posix"
```

- Every `ax` node maintains a persistent unique `node_id` (`~/.local/state/ax/node-id`, or `node_id = "..."` in `config.toml`), so arbitrary mesh, hub-and-spoke, or multi-alias SSH graphs automatically detect self-loops and deduplicate aliases pointing at the same machine — no central controller daemon required.
- Both the interactive TUI and `ax serve` merge direct 1-hop peers automatically.
- **Browse saved Sessions in the TUI:** press `m` in either list, select `devbox` and press `Enter`. `Esc` on the Host list cancels. Choosing a peer switches to **All Locations** and clears the Mux and Location filters, keeping State and your Session search. No remote tmux or live Target is required. The Host count includes hidden Sessions. From Locations, press `Enter` to focus Sessions, then `t` for **Archived** or **All + subagents**. Choose `m` → **All** to see other hosts again.
- With Locations grouped by **Host** (`b`), select a peer to see its Sessions even if it has no Targets. Only rows with children fold. Select a Target to narrow the list. Peer Locations are read-only: return to **Host → local** to create a Location (`t`) or forget unused local history (`x` on All Locations with closed history shown).
- `ax new` verifies remote connectivity and browses directories on the target machine before launching.
- Set `mux = "tmux"` in the **remote** host's config to keep resumed Sessions persistent across SSH disconnects; `ax attach devbox/<id>` reconnects to the exact remote pane and forwards viewport resizes cleanly.

### Session Backups

Since v0.10.0, `ax backup` saves local Session history from all seven built-in harnesses, including archived Sessions. It does **not** copy project files or running processes. Backups are manual. **AgentSwitch does not encrypt `.axbak` files**: transcripts, tool output and native history can contain secrets. Choose private storage and keep a protected copy off the machine.

```sh
ax backup create --to ~/ax-backups
ax backup list --from ~/ax-backups
```

Replace `FILE.axbak` with the listed filename and `ID` with a Session ID from `inspect`. Use a trusted archive. Stop if creation reports omissions or verification fails.

```sh
ax backup verify FILE.axbak --from ~/ax-backups
ax backup inspect FILE.axbak --from ~/ax-backups --json
ax backup restore FILE.axbak --from ~/ax-backups --session ID --dry-run
```

Review the destination, skips and errors before removing `--dry-run`. Existing IDs are skipped by default. Use `--on-conflict fork` to keep both copies. Restore linked children with their parent.

- **Terminal:** press `W` or run `ax backup browse ~/ax-backups`. In the file list, `v` verifies and `Enter` opens an archive. In the Session list, `p` previews; **`Enter` restores**.
- **Desktop Web:** click **Session Backups** next to Settings or press `W`. **Mobile:** from the Sessions list, open **View and Settings** (`…`) → **Session Backups**.
- **Missing in the browser?** Add a named `[[backup]]` on the `ax serve` host, not an SSH peer. Stateless gateways (`mux = "none"`) hide backups and cannot restore locally. Read-only users can browse and verify, not create or restore.

See the [backup reference](https://agentswitch.org/manual.html#session-backups) for configuration, SFTP and S3, incremental backups, media limits and recovery options.

### Session Conversion

Convert a conversation's active branch (messages, tool calls, and results) into another harness's native store without modifying the original:

```sh
ax convert <id> --to claude
ax convert <id> --to codex --dir ~/src/other-repo --json
ax fork <id> --to omp              # Open a new Oh My Pi Session and keep the original
```

Supports Claude Code, Codex, pi, Oh My Pi (`omp`), and Antigravity CLI. Pi and OMP share a v3 history format. When forking between them, AgentSwitch copies the active branch into a new Session without rewriting messages, tool calls, usage, or compactions. The destination harness decides which entries to use as context. Other formats use portable conversion. Unsupported artifacts (such as encrypted reasoning blocks) stop conversion unless you pass `--allow-loss`.

### MCP Server (`ax mcp`)

Expose AgentSwitch directly to MCP-compatible clients over stdio JSON-RPC 2.0 (`2024-11-05`):

```sh
ax mcp                # Read + focus, send, and metadata tools
ax mcp --read-only    # Inspection tools only
```

---

## Supported Harnesses & Multiplexers

| Category | Built-in support | Extensibility |
| --- | --- | --- |
| **Harnesses (Layer 1)** | Claude Code, Codex, pi, Oh My Pi (`omp`), OpenCode (v1 & v2 SQLite), Grok Build TUI, Antigravity CLI (`agy`) | Custom `[[harness]]` entries or JSON-RPC stdio plugins (`[[adapter]]`) |
| **Multiplexers (Layer 2)** | tmux (3.2+), Zellij (0.46+), Tern (local macOS), Herdr TUI, Herdr Desktop, SSH (`[[host]]`) | External mux plugins (`[[adapter]]`), including WezTerm & desktop WM examples |

---

## Configuration & Shortcuts

Everything works out of the box with zero configuration. Copy [config.example.toml](config.example.toml) to `~/.config/ax/config.toml` to customize:

| Setting | Purpose |
| --- | --- |
| `layout = "side-by-side"` | Explorer left, preview right (default `"stacked"`) |
| `default_location = "live"` | Startup Locations filter (`"live"` or `"all"`) |
| `yank_separator = "comma"` | Top-level terminal picker setting: separate copied IDs with a comma, no spaces or trailing separator (default `"newline"`) |
| `default_harness = "codex"` | Enables `ax "prompt"` shorthand |
| `mux = "all"` | Auto-discover and aggregate all active local multiplexers (`"auto"`, `"tmux"`, `"tern"`, `"zellij"`, `"herdr"`, `"herdr-app"`, `"none"`) |
| `muxes = ["tmux", "herdr-app"]` | Explicit list of local multiplexers to aggregate |
| `mux_close_on_exit = true` | Close panes created by `ax` when a harness exits (default returns to a shell) |
| `yolo_icon = "nerd"` | Monochrome YOLO badge preset (`"nerd"`, `"skull"`, `"plain"`, or literal glyph) |
| `popup_vim = false` | Disable Vim modes in filterable popups |
| `node_id = "my-workstation"` | Optional explicit node UUID/ID for SSH mesh self-loop and alias deduplication |
| `offline = true` | Disable model catalog downloads and network updates |
| `[[backup]]` | Name a backup directory or URI with `name` and `uri`; required for Web and mobile backups |
| `[server]` / `[server.sso]` | Defaults, password accounts, trusted proxy headers, or OIDC PKCE for `ax serve` |

### Try Tern on macOS

Run `ax` in a **local Tern terminal**, outside tmux. AgentSwitch uses the stock Tern CLI (tested with 1.0.1). Automatic detection and `mux = "all"` include the calling Tern window. Use `mux = "tern"` for Tern alone. A Tern session groups Targets; each tab is a Target. AgentSwitch Sessions run in terminal blocks. Selecting a parent filters; launching there creates a tab. Launching in a selected tab splits it.

For Web and Mobile, `ax serve` and `ax connect` can discover a running local Tern daemon outside a terminal, including under launchd. With `mux = "all"`, group Locations by **Mux** to see **Tern** alongside tmux across hosts. Select a live tab to launch, resume or fork there. A connected Mac can also focus, create, rename and close Tern Locations. Closing a tab closes its blocks; closing a Tern session ends all its tabs. The browser shows conversations and read-only screen snapshots, not an interactive Tern terminal. Answer terminal-only prompts in Tern.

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

To visit a live tmux Session from Tern, use `mux = "all"` or `muxes = ["tern", "tmux"]`. Select the Session’s original tmux row and press Enter, or run `ax attach ID`. AgentSwitch focuses a matching viewer in the current Tern window or opens a tab linked to just that tmux window. Both clients share input and the active split. Close the Tern tab to leave the Session running. Closing the tmux window exits the viewer instead of switching to another window. This is a visit, not **Move to target**.

To visit a remote Session, configure a `[[host]]` with a direct SSH transport (for example, `transport = "ssh devbox"`) and install `ax` on that host. In the local Tern picker, select one host-qualified Session and press Enter. AgentSwitch opens a dedicated tab for remote `ax attach`, also with `mux = "all"` or `muxes = ["tern", "tmux"]`. Only these SSH viewers use `TERM=xterm-256color`, so the server does not need Kitty terminfo.

The tab label includes the host and Session name, title or ID. You can rename it: Enter again focuses the same tab only while its SSH process, host, Session ID and endpoint still match. If the connection exits, press Enter on the Session to open a new viewer. The Session stays remote; this does not move it or restore a local split.

Use `ax send ID -- TEXT`, `ax send --interrupt ID`, or `ax kill ID` for a live local Tern Session. AgentSwitch checks the foreground owner before each action and again before submitting pasted text. Tern cannot make those checks atomic with delivery. If submission fails, check the draft before retrying. These commands do not target parked blocks, remote hosts, other Tern windows, or closed tabs by name. Cross-session moves to a parent go through a split before becoming a separate tab. If Tern interrupts a move, inspect the block before retrying.

### Bind `Ctrl-s a` in your multiplexer

- **tmux**: source [`integrations/tmux/ax.tmux`](integrations/tmux/ax.tmux) in your `tmux.conf` (opens `ax` in a popup on `Ctrl-s a`).
- **Tern**: run `ax bindings launcher tern` (see [Try Tern on macOS](#try-tern-on-macos)).
- **Herdr TUI / Herdr Desktop**: run `ax bindings launcher herdr` or `ax bindings launcher herdr-app`.
- **Zellij (0.46+)**: add to `keybinds` in `config.kdl`:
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
- **No multiplexer**: bind your terminal's new-tab shortcut (iTerm2 Profile, Windows Terminal `newTab`) to `ax pick`.

For full configuration details, custom stores, `[server]` auth examples, and per-harness notes, see [config.example.toml](config.example.toml) and the [online reference](https://agentswitch.org/manual.html).

---

## Data & Privacy

- **Local-first, zero telemetry**: `ax` has no account, cloud sync, or analytics. Remote commands run only over your configured `[[host]]` transports.
- **State directory**: metadata, last-opened timestamps, UI layout, and the local transcript search cache live under `$XDG_STATE_HOME/ax` (default `~/.local/state/ax`).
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
make canary           # Verify upstream CLI flag contracts (AX_TEST_CANARY=1)
make dev              # Live-reload `ax serve` via air (.air.toml)
```

Opt-in live tmux integration tests:

```sh
AX_TEST_TMUX=1 AX_TEST_BINARY="$PWD/ax" go test -count=1 ./internal/mux/...
```

### Architecture Overview

```text
cmd/ax/                  CLI entrypoint and command dispatch
internal/service/        Shared domain service: snapshots, SSE EventHub, launch/resume, remote peers, Targets
internal/serve/          HTTP/SSE/WebSocket server, auth/SSO providers, embedded Web UI (ui/js/, ui/app.css)
internal/mcp/            Model Context Protocol stdio JSON-RPC server
internal/finder/         Interactive TUI, Locations sidebar, preview, Vim popups, mouse handling
internal/mux/            Multiplexer adapters (tmux, Zellij, Tern, Herdr TUI, Herdr Desktop, composite, external)
internal/harness/        Built-in harness adapters, launch/resume planning, transcript & SQLite readers
internal/adopt/          Live process/pane reconciliation, footer sampling, ownership verification
internal/adapter/        External JSON-RPC 2.0 stdio adapter protocol host
internal/muxkeys/        Bidirectional multiplexer keybinding IR and translators
adapters/                Reference plugins (ax-adapter-sample, ax-mux-wezterm, ax-mux-desktop)
integrations/            Multiplexer helper scripts (tmux/ax.tmux, herdr/navigation.{lua,zsh})
examples/deploy/         Deployment manifests (Kubernetes gateway, systemd worker)
```

Read [AGENTS.md](AGENTS.md) before changing picker behavior, mux integrations, browser viewport invariants, or terminology.

### HTTP / SSE API Summary (`/api/v1`)

Authenticated via Bearer token (`serve-token`), signed cookie, trusted proxy header, or OIDC PKCE. Same-origin write checks protect mutations and WebSockets.

| Operation | Route |
| --- | --- |
| Health & auth | `GET /health`, `POST /auth`, `POST /auth/logout`, `GET /auth/sso/login`, `GET /auth/callback` |
| Sessions & Locations | `GET /sessions`, `GET /locations`, `GET /events` (SSE) |
| Transcripts & search | `GET /sessions/{id}/turns`, `GET /search` |
| Targets & pane controls | `GET /sessions/{id}/target`, `GET /targets/layout`, `POST /targets/action` |
| Session actions | `POST /sessions`, `POST /sessions/{id}/{resume,focus,send,visit,permissions,move,convert}`, `PATCH/DELETE /sessions/{id}` |
| Location actions | `POST /locations`, `POST /locations/focus`, `POST /locations/action` |
| Interactive PTY WebSockets | `GET /sessions/{id}/terminal`, `GET /locations/terminal`, `GET /targets/pane-stream` |
| Hosts, adapters & metrics | `GET /hosts`, `GET /hosts/{host}/check`, `GET /hosts/{host}/dirs`, `GET /adapters`, `GET /metrics` |

Use URL-encoded `host%2Fid` (or `?host=<name>`) to address direct peer Sessions.

### External Adapters

AgentSwitch supports opt-in external harness and multiplexer plugins over stdio JSON-RPC 2.0. See [ADAPTERS.md](ADAPTERS.md) for the v1 specification and validate plugins with `ax adapter check`, `ax adapter list`, and `ax adapter probe`. Reference plugins live under [`adapters/`](adapters/).

---

Licensed under [MIT](LICENSE). Third-party license notices are in [THIRD-PARTY-NOTICES](THIRD-PARTY-NOTICES).
