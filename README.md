# agentswitch (ax)

AX discovers, searches, previews, and resumes Claude Code, Codex, pi,
OpenCode, Grok Build TUI, and Antigravity CLI sessions. Custom harnesses and remote hosts are configurable.

AX hands the terminal to the selected harness. For persistent panes, run AX inside
tmux, Zellij, Herdr TUI, or Herdr Desktop. SSH handles remote connections.

## Install

macOS:

```sh
brew install --cask agentswitch-org/ax/ax
```

macOS or Linux standalone:

```sh
curl -fsSL https://agentswitch.org/install.sh | sh
```

Windows PowerShell:

```powershell
irm https://agentswitch.org/install.ps1 | iex
```

[Releases](https://github.com/agentswitch-org/ax/releases) include macOS, Linux,
and Windows builds for amd64 and arm64, plus Debian and RPM packages. In WSL,
use the Linux package matching `dpkg --print-architecture`:

```sh
sudo apt install ./ax_<version>_linux_<arch>.deb
```

Re-run the installer to update, or use `brew upgrade --cask agentswitch-org/ax/ax`.
Standalone Unix installs use `~/.local/bin`; add it to `PATH` if needed.
Windows installs use `%LOCALAPPDATA%\ax` and update the user `Path`.
`AX_INSTALL_DIR` overrides the Unix destination; `AX_RELEASE_TAG` pins a release.
Homebrew prereleases use the `agentswitch-org/ax/ax-rc` cask.

From source, with the Go version in [go.mod](go.mod):

```sh
git clone https://github.com/agentswitch-org/ax.git
cd ax
make install
```

### Teach your agents to use AX

After installing AX, run `ax skill setup` once as **your own user on each host**.
Then start a new agent session (or reload its skills). It can find the `ax` skill
from any repository, including when started outside AX. For example, ask:
“Which session was working on the release, and what did it last report?”

Setup writes a small `SKILL.md` under `~/.agents/skills/ax` for Codex, OpenCode,
and Pi, even if none are installed yet. It also sets up Claude Code under
`${CLAUDE_CONFIG_DIR:-~/.claude}/skills/ax` and Antigravity CLI under
`~/.gemini/antigravity-cli/skills/ax` when their config directory or executable
is present. Run setup again after adding a harness, or with `CLAUDE_CONFIG_DIR`
set for each Claude profile. Setup neither installs hooks nor changes permissions
in any harness. Other agents with shell access can run `ax skill show` directly.

`ax skill show` prints the guide embedded in **this** AX binary; upgrading AX
updates the guide without reinstalling the stub. `ax skill status --json` lists
paths and conflicts. Preview changes with `ax skill setup --dry-run` or
`ax skill remove --dry-run`. Setup never replaces a foreign or edited skill;
remove deletes only unchanged AX stubs. Run `ax skill remove` before uninstalling AX.

## Use

```sh
ax
ax list --all
ax list --federated --all
ax search "query"
ax attach <id>
ax attach <host>/<id>
ax convert <id> --to pi
ax new
ax codex "fix the failing test"
```

Enter focuses a known pane or resumes the selected session. Inside a supported multiplexer,
cold sessions open in native windows or tabs and return to a shell when the harness exits.
Outside a multiplexer, the harness takes over the current terminal.
Install each harness on the machine owning its sessions.
AX preserves the harness's approval, sandbox, model, and project-trust defaults.

A **Session** is an agent harness session. The **Location picker** designates its **Target**: a specific window or tab under a specific mux parent. A parent by itself is not a Target. Every pane-capable adapter (tmux, Zellij, Herdr TUI, and Herdr Desktop) must discover running Sessions regardless of where they were launched. Choose a Location, or use **State → In this mux** in Sessions, then select a Session and press Enter to focus its exact pane. An indexed transcript adds history and resume support. A Session discovered only through its live pane disappears from AX when it exits.

Discovery reads known and configured stores, including archived Codex transcripts
and nested pi sessions. It does not scan the entire filesystem. Run
`ax config stores` to inspect paths, counts, and newest transcripts.

## Convert sessions

`ax convert <id> --to <harness>` creates a native session for Codex, Claude Code,
pi, or Antigravity CLI. It translates the active conversation branch, including
text, tool calls and results, instead of generating a summary. The source stays
unchanged. The command prints the new ID; open it with `ax attach <new-id>`.

Use `--json` for the conversion report and `--dir <path>` to change the working
directory. Host-qualified IDs run conversion on that host. The destination uses
its first configured native store and its own runtime settings and tools.
Source token and cost accounting remains in the original session; converted
sessions report incomplete accounting instead of an invented total.

Unsupported content, including encrypted reasoning or images the destination
cannot represent, blocks conversion. Review the reported losses before using
`--allow-loss`. OpenCode conversion is not supported.

## Picker

**Locations** shows parents and their Targets. In tmux a Target is a session + window; in Zellij it is a session + tab. Herdr TUI uses a workspace + tab, and Herdr Desktop uses a space + tab. These are native mux names: a tmux or Zellij session is not an AX Session.
The header reads left to right: AX and mode, view controls, Session counts, then `← parent / target`. The arrow marks the Target that opened AX, both in the header and in Locations. It stays put while you browse; it is not a launch destination. On narrow terminals the version and mux name yield space first.
From tmux, Enter on a local Session still running in Herdr Desktop opens `hc attach` in tmux when the Session ID and live foreground process both match. This is a view of the original Session, not a migration. `Ctrl+\` detaches the viewer without stopping the harness.

The temporary tab that hosts the AX shortcut is not a location.
Click a Location to select it and filter the Session list. Moving the pointer over a row leaves the selection and focus unchanged. Press `H` to focus the sidebar from the keyboard.
Use the arrows to select, `g` for **All Locations**, `G` for the last visible location, and `i` to filter the sidebar. `/` searches Session transcripts in the selected Location. **Enter** in Locations shows the Sessions at that Location. If a live Target has no Sessions and contains only shell panes, Enter focuses that Target’s active pane instead. Press `c` there to create a Session. On other live Targets without Sessions, Enter still opens **New session**. Filtering Sessions out of the list does not turn Enter into a shortcut to the shell. **Enter** in Sessions opens the highlighted Session; **Esc** returns to Locations after clearing any active search or selection.
Press `c` (**New session**) in either picker. Use the highlighted Target, or choose **New Target**. In Herdr Desktop the two fields are space and tab. Enter an existing space name to reuse it, or a new name to create it. When you press `c` on a live space in Locations, AX asks only for the new tab name. In tmux, `c` on a live tmux session asks for a window name. Then type the tab name after the fixed space prefix, e.g. `Design / review`. The next menu shows **New session in Design / review**. Nothing is created until you launch. All Locations offers the same **New Target** form. The prompts use the mux’s own terms: space/tab in Herdr Desktop, workspace/tab in Herdr, session/window in tmux, and session/tab in Zellij. In Sessions, `c` reuses an explicitly selected live Target, otherwise the highlighted Session’s live Target. If neither is known, AX asks rather than assuming the origin. Outside a mux there is no Target step. For SSH hosts, choosing the host launches the remote setup in the selected Target; AX asks for the project
directory on the remote machine. If the remote command exits with an error, its terminal keeps the diagnostic on screen until you press Enter. The right arrow also returns to Sessions. `B` shows or hides
the sidebar. Drag its right edge to resize it, or press `[` and `]` while
Locations has focus. AX remembers the width. Press `z` to fit the names
and again to restore the previous width.
**All Locations** is the first row and includes saved sessions. **Live Locations**
comes next and is selected by default; it shows Sessions with a live pane in this mux and, when showing closed history, saved Sessions from its live Targets. In tmux this includes a foreground Muse client even without a transcript adapter: Enter returns to the running pane, but AX can’t resume it once it exits. A foreground SSH `ax attach` that matches the configured host and tagged Session ID is shown at its local Target, using the host’s harness name when its report arrives. **No Location**, at the bottom, shows sessions with no recorded window.

A red dot marks an unread request for input on the Session, its live Target, and its parent. Entering the Session clears the dot, not the prompt: its status can still say **needs you**. A new request lights the dot again. A yellow dot marks an unread stop or failure. Highlighting or previewing a row acknowledges neither. Attention never overrides the selected sort order. AX uses reported turn events from Codex, Claude, Pi, and Grok, as well as hooks and mux status. For a live Grok Session it follows `permission_requested` and `permission_resolved` in that Session’s `events.jsonl`. Another tool finishing doesn't answer the outstanding request. AX never grants or rejects it. A quiet terminal alone doesn’t earn a dot.

The model column follows Codex’s applied thread settings without waiting for another reply. For a live Codex or Pi Session, AX also checks the model in its visible footer. A recognized footer takes precedence over older indexed metadata, including on a verified SSH attach to Codex. If the footer is hidden or ambiguous, AX uses the reported model rather than guessing from conversation text.

When you reopen AX, Locations returns to the Target you selected if it’s still live in the same mux. Otherwise, AX uses `default_location`. Within that view, AX highlights the Session in the originating pane when visible (`←`), then falls back to the last highlighted Session or the most recently opened visible Session. Press `R` in Sessions to name that Session, not its Target.

In tmux, resuming a conversation returns to its recorded window. If the window
or its session closed, AX recreates it with its native name. If the window
survived, AX opens a pane alongside its existing terminals. When only the
working directory matches, choose a destination in **Resume in** or select
**New target** for the configured default.

AX remembers the indexed Sessions it opened or observed in each window. Closed
windows stay searchable. Moving a tmux window carries its history to its new Target instead of leaving a closed copy; a window linked in two tmux sessions still has two live addresses. Press `o` in either pane to show or hide closed history. In a Target or its parent, saved Sessions that are no longer running appear gray and remain selectable with Enter. **Live Locations** includes history only for Targets that still exist. **All Locations** remains the full Session library. State and archive filters still apply. AX remembers this preference. To create a location without starting an agent, press `t`. On **All Locations** or **Live Locations**, the hint names the parent it will create: a tmux or Zellij session, a Herdr workspace, or a Desktop space. On a parent or one of its children, the hint names the destination, e.g. `t new window in dev` or `t new tab in dev`. A child gets a sibling, not a split. Press `g` then `t` to create another parent.
In Locations, `s` reverses name order, `R` renames,
and `x` closes a live location or forgets a closed one after confirmation.

To forget several closed Locations, press `v` and extend the range with `j`/`k` or the arrows. Press `v` again to mark the range, or `V` to toggle a single mark and move down. Press `x` to review the count and confirm. A marked closed parent includes its Targets. If any selected Location is live, AX refuses the whole batch. `Esc` clears the selection.

To clear unused Locations, press `H` and make sure closed history is visible (`o` toggles it). With no marks, press `g` for **All Locations**, then `x` for **Forget unused**. AX shows the count before removing closed Locations with no recorded Sessions in this mux. It keeps live Locations, Targets with Session history, and their parents. Forgetting removes Location history only, not Session transcripts.

For a tmux window, `M` moves it to another session and `S` swaps it with
another window. For a Zellij or Herdr tab, `M` moves it left or right.

In tmux or Herdr, drag a Session onto a live Target in **Locations**. To move several Sessions together, mark them first and drag any marked row. The `→` shows where they’ll land. Scroll over Locations while dragging to reach more Targets, or press `Esc` to cancel. Drop on a parent to give each Session its own Target there. Closed locations and the **All Locations**, **Live Locations**, and **No Location** filters don’t accept drops.

With the keyboard, highlight a Session and press `M` (**Move to target**). Type to filter destinations, then press Enter. To move several Sessions, select a range with `v` and `j`/`k`, or mark individual rows with `V`, before pressing `M`. Pick an existing Target to place the Sessions together, choose **Separate target in** for individual Targets, or choose a new path. Both methods move a running terminal or resume a saved conversation. Zellij doesn’t support moving Sessions.
Press Enter on the conversation to focus it. If its tab closed, AX can restore the
remembered location. Keep the Desktop window open for placement and focus.

Press `?` for the complete key map; `ax help` documents the CLI.

| Keys | Action |
| --- | --- |
| `j` / `k`, arrows | Move |
| `i`, `I`, `/` | Filter all columns, filter selected column, search transcript text |
| `Enter` | Keep a typed search; press again to open the session |
| `c`, `C` | New session, or new session with configured arguments |
| `E` | Resume with configured arguments |
| `J` / `K`, `n` / `N` | Scroll preview, next / previous text match |
| `h` / `l`, `s`, `\` | Select column, sort, configure columns |
| `t`, `b` | Cycle Session state or grouping |
| `m` | Cycle machines |
| `X` | Cycle active multiplexer filter (when multiple multiplexers are active) |
| `M` | Move selected Sessions to a Target (tmux or Herdr). |
| `v`, `V` | Select a visual range; mark or unmark one row and advance |
| `T`, `D`, `x` | Tag, archive / unarchive, stop |
| `ctrl-r` | Clear filters and selection, include archived rows, expand groups |
| `\|` | Toggle stacked / side-by-side layout |
| `o`, `O` | Toggle closed history; reopen a Target for the selected Session |
| `q` | Quit |

The picker opens with **All** (top-level sessions, including manual forks and archived sessions; delegated subagents are hidden). Press `t` once to switch to **All + subagents**.

In Sessions, `t` (State) and `b` (Group) open a popup and switch to the next
choice. Repeat the key to cycle, then press `Esc` to keep the change and close.
To search instead, press `i`, type a filter, and press `Enter` to choose a match.
`Ctrl-C` restores the original view. AX remembers grouping across launches.
Filters apply to the current picker only. The hint bar uses one row and omits
lower-priority shortcuts when space is tight.
Claude subagent transcripts can be inspected here; resume them through their parent in Claude.
Click action hints to run them, or click the title-bar state and grouping to cycle them.

Click a row to preview it, double-click to open it, and drag across rows to
select a range. Ctrl-click toggles selection; Shift-click extends it. Click a
header to sort or a group to fold it. Scroll over either pane; Shift-scroll
moves horizontally. Drag the divider to resize. Click the preview to focus
arrow-key scrolling; `Esc` returns focus to the explorer.

Select a column with `h` / `l`, then use `[` / `]` to narrow or widen it. `z`
toggles auto-fit. Press `\` to edit columns. Type to search, use Up/Down to select, Space to toggle,
and Left/Right (or `[` / `]`) to reorder. `+` / `-` changes width; Ctrl-U clears
search and Ctrl-R resets defaults. The table previews changes immediately.
Enter saves; canceling restores the original layout. Saved changes persist.
You can also drag column-header separators to resize; release saves the width.

The picker honors `NO_COLOR` and uses `COLORFGBG`, when provided, to select its light palette.

Cost is hidden from default columns and summaries; enable it in the column menu.
The default columns are Harness, Session, Directory, Updated, and Ctx%; Target
appears last inside tmux or Zellij. Session uses its name, otherwise its title. Updated
shows conversation activity and sorts newest first. For a live-only Session, AX
uses the harness status or that terminal’s latest output. If no activity time is
available, `seen 5m` means AX observed the Session five minutes ago, not that it
produced output then. The optional Last opened column records AX opens and shows
`?` when unknown.

### Permissions and context

Press `Y` once on one highlighted local Session to enable YOLO; press `Y` again when the skull is shown to turn it off. There’s no mode menu, second thread picker, or confirmation. For a loaded Codex thread, AX updates that exact ID for subsequent turns without restarting Codex or answering a pending approval. Ordinary interactive Codex launches through AX request the native `thread-id` footer item so a bare client can be linked to its saved Session. An already-running client that does not report an ID is still focusable, but cannot safely change another thread’s settings. For restart-only harnesses, AX resumes the same saved conversation; if a native event reports a turn in progress it waits for the turn to finish. AX stages the replacement at the verified Target and rechecks the original pane, process birth token and conversation before stopping the old owner. An AX launch record is not required when Claude’s client registry, Grok’s active-session registry or Antigravity’s held presence lock verifies the foreground client. It refuses unverified owners, custom launch options it cannot preserve, and multi-Session Grok processes. For those, change permissions inside the harness (for example, Grok’s `/always-approve`), or exit it before using `Y`. AX does not type into approval dialogs or change global policy.

The built-ins use Grok always-approve / ask, Claude bypass / manual, Codex bypass / workspace-write with on-request approval, and Antigravity bypass / plan. Pi has no native approval gate: its rows show ☠︎ and `Y` explains why there’s no switch. This describes stock Pi, not an extension or an outer sandbox. Set `always_yolo = false` on a guarded Pi adapter. OpenCode can ask for approval and does not get a skull merely because AX has no built-in toggle. An adapter needs `resume_argv`, `skip_permissions`, and `guarded_permissions` to offer both choices. A bold, centered `☠︎` in the YOLO column marks a detected bypass. For a saved Codex thread without a verified process, it shows the last recorded setting, not whether the thread is running. A blank cell is not proof of sandboxing. Press `\` to show or resize the column.

**Larger YOLO skull in Nerd Font terminals:** Set `yolo_icon = "nerd"` in the top level of `~/.config/ax/config.toml` to render the full-height monochrome Nerd Font skull-and-crossbones (`U+EF0E`, ~80% larger than Menlo’s fallback `☠︎`, centered in the 3-cell column with zero custom font patching). Other presets are `"skull"` (`U+EE15`), `"plain"` (`☠︎`), or any literal monochrome glyph.

**Larger monochrome badge on macOS (without Nerd Font):** With the optional AX Badge terminal font, `large_skull_font = true` in the top level of the AX config renders the Menlo skull ~56% larger (tunable via `--scale`), centered cleanly across both even and odd column widths. To build it locally, run `tools/macos-badge-font.py` with Python as described in its docstring.

**Ctx%** (`ctx`) shows the latest context use as a whole percentage, such as `19%`. Press `\` to enable **Ctx ratio** (`ctx_ratio`) for tokens used versus the window size, such as `21K/128K`. You can show either column or both. Cells stay blank when the value is unknown or too wide to fit. Press `z` to fit the column.

AX rounds large counts to the nearest thousand. If Pi reports a live percentage and window size, AX estimates the used count in thousands from that pair. Otherwise it uses the reported token count and window size, falling back to a known model limit. For a private deployment, set `context_windows = { "my-model" = 32768 }` in its `[[harness]]` configuration.

## Configuration

Built-in harnesses work without a config file. Copy
[config.example.toml](config.example.toml) to `~/.config/ax/config.toml` to customize.

| Setting | Purpose |
| --- | --- |
| `layout = "side-by-side"` | Explorer left, preview right; default is `"stacked"` |
| `default_location = "live"` | Initial Locations row when there’s no selected Target to restore. Use `"all"` to include saved Sessions. |
| `mouse = false` | Disable mouse capture |
| `popup_vim = false` | Turn off Vim modes in filterable popups; type to filter and Esc cancels |
| `columns = ["harness", "name", "dir", "opened"]` | Set initial columns |
| `default_harness = "codex"` | Allow `ax "prompt"`; verbs and harness names take precedence |
| `auto_stores = false` | Use only configured transcript paths |
| `shell = "zsh -lic"` | Explicit shell environment for harness commands |
| `mux = "none"` | Disable multiplexer integration |
| `mux = "all"` | Auto-discover and aggregate all active local multiplexers (`X` cycles them) |
| `mux = "zellij"` | Select Zellij explicitly; detected automatically inside Zellij |
| `mux = "herdr-app"` | Select Herdr Desktop. AX auto-detects Desktop terminals and manages local spaces and tabs in the open window. Requires `herdr-app` and `hc` on PATH. Draft-only send (`--no-enter`) is unavailable. |
| `mux = "herdr"` | Select Herdr TUI explicitly; auto-detected inside Herdr TUI on Unix |
| `yolo_icon = "nerd"` | Monochrome YOLO glyph preset (`"nerd"`, `"skull"`, `"plain"`, or a literal monochrome glyph) |
| `mux_prefix = "off"` | Disable AX window prefixes |
| `mux_group = "project"` | Group native windows or tabs by project label |
| `mux_close_on_exit = true` | Close AX-created panes when the harness exits; default is shell return |
| `offline = true` | Block model catalog downloads; configured transports still work |

In tmux, AX names a new project group `ax-infra` for the project label `infra`.
Opening a named conversation uses its name for the window. An unnamed conversation
uses the directory and harness, such as `infra-codex`. Recovery uses the recorded
window name. An explicit `mux_prefix` applies to both generated group and window
names. Set it to `"off"` to disable both prefixes.

Layout toggles apply to the current invocation. Divider sizes persist separately
for each layout; small terminals fall back to stacked. `[keys]` overrides picker actions. `[[column]]`
entries accept `key`, `width`, and `visible`; the column dialog saves overrides
and can reset them to config defaults.

Filterable popups open with the list focused. Use `j`/`k` to move and `Enter` to choose. Press `i` or click the filter to edit it. Except in State and Group, you can also start typing on a fresh list; use `i` first if the text starts with a navigation key. In **INSERT**, `Esc` or `Tab` keeps the filter and highlighted row and returns to **NORMAL**. `Esc` on the list closes it without choosing the highlighted row. State and Group keep the last hotkey toggle. `Ctrl-C` cancels from either mode.

Cancel returns to the same picker view and selection. For example, `c` then `Esc` in Locations creates nothing and leaves Locations focused. In a name prompt or with `popup_vim = false`, `Esc` cancels immediately. With `popup_vim = false`, State and Group also open for typing without cycling.
In the directory chooser, `~` selects home and `~/` lists its directories. Over
SSH these paths refer to the remote user. An explicit `popup_vim` setting is
passed to remote `ax new` for that invocation; it does not edit the host config.

Harness overrides merge by name. For additional transcript stores:

```toml
[[harness]]
name = "claude"
glob = ["~/.claude/projects/*/*.jsonl", "~/.claude-work/projects/*/*.jsonl"]
```

`glob` and `db` accept one path or a list. The first store wins when
copies overlap. Automatic discovery honors `CLAUDE_CONFIG_DIR`, `CODEX_HOME`,
`PI_CODING_AGENT_DIR`, `GROK_HOME`, `XDG_DATA_HOME`, and `OPENCODE_DB`. Custom paths replace automatic
discovery for that harness. OpenCode v1 and v2 databases are supported. Recognized local stores resume with their owning
home environment. WSL also discovers mounted Windows stores; Windows discovers
running WSL distros. Cross-OS resume requires a compatible harness runtime.

`ax opencode` opens the OpenCode TUI. In v2, AX uses a local TUI plugin to
follow the selected conversation when you switch tabs. A blank tab has no
saved Session ID until the first prompt. Use `ax list --json` to find the
`ses_…` ID, `ax send ID "message"` to submit to the active tab in a verified
Target, and `ax read ID --follow --from-now` to follow replies. AX reads v1
and v2 turns directly from SQLite, including replies written while AX is closed.

For OpenCode launched outside AX, run `ax hook install opencode` and reopen
OpenCode. This also enables tracking if your own CLI plugin list or
`OPENCODE_CLI_CONFIG_CONTENT` prevents AX from loading its per-launch plugin.
The hook installs only `plugins/agentswitch-ax/tui.ts` under OpenCode's config
directory. Delete that file to remove it. The plugin reports the active Session
ID under AX's state directory, keyed by the TUI process, not the shared server.

Antigravity CLI reads `~/.gemini/antigravity-cli/conversation_summaries.db` and
its `brain/*/.system_generated/logs/transcript_full.jsonl` files. `ax antigravity`
starts `agy`; resume uses [`agy --conversation <id>`](https://antigravity.google/docs/cli/conversations/).
On macOS and Linux, when the mux reports the foreground process, AX checks
which conversation lock `agy` holds. This lets `ax send` follow the saved
Session even when several clients share a directory. If you have a `pane-…`
ID, use `ax preview PANE_ID` to see the Target, current Session ID and visible
screen without switching focus. Use the saved ID for `ax read` and `ax send`.

For a direct `ax pi` launch in tmux, AX loads a Pi extension for that process only. It reports the active Session ID to `$XDG_STATE_HOME/ax/pi-tui` (by default `~/.local/state/ax/pi-tui`). AX checks that report against the foreground process and its start time, so `ax send` can follow a Session switch without a manual pane tag. A missing or expired report can leave the pane unlinked. `ax pi --no-extensions` skips the extension.

For Grok Build TUI, `ax new grok` starts `grok --session-id <uuid>`. AX indexes `~/.grok/sessions/*/*/summary.json`, reads conversation text from `updates.jsonl`, and uses `grok --resume <uuid>` for stopped Sessions. In tmux, AX matches the foreground Grok process to `active_sessions.json` by PID and process start time. If Grok has several Sessions open in one process, AX won’t guess which one the pane shows. Grok transcript conversion is not supported.

Custom harnesses specify `name`, `format` (`claude`, `codex`, `pi`, `opencode`, `grok`, or `antigravity`),
`glob` or `db`, and native `resume_argv` / `launch_argv` arrays. `id_regex` can
extract an ID from filenames. Literal placeholders are `{id}`, `{transcript}`,
`{session}`, `{dir}`, `{model}`, and `{newid}`; `{session}` is the transcript path
for pi and the ID otherwise. `args` supplies flags for the picker's `C` / `E`
actions. Setting `resume` or `launch` replaces the corresponding inherited argv
array. If you set both forms explicitly, `resume_argv` or `launch_argv` takes
precedence. The optional `{isolation}` placeholder
uses `isolation_arg` when a session requires a private native server.

User commands run after the leader key (backtick):

```toml
[[bind]]
key = "e"
run = "${EDITOR:-vi} {transcript}"
```

Binding placeholders `{id}`, `{run}`, `{dir}`, `{transcript}`, and `{file}` are
shell-quoted. `file` is an optional fixed path on the binding.

## Remote hosts

Install AX on each host and configure an existing SSH alias:

```toml
[[host]]
name = "remote"
transport = "ssh remote"
shell = "posix"
```

The picker merges configured hosts. CLI listing is local unless
`--federated` is specified. Interactive SSH attaches request a terminal;
read operations do not. Set host `shell = "pwsh"` for a PowerShell SSH server,
`ax` for a nonstandard remote binary path, or `raw_argv = true` for transports
such as `docker exec` that pass arguments directly. `ax config status` checks
host compatibility.

Use `ax preview remote/ID` to read a remote conversation and `ax attach remote/ID`
(or Enter in the picker) to open it. By default on Unix, a stopped Session resumes
directly on the SSH terminal; your local Target is the only mux layer. If a remote
tmux pane already owns that Session, AX reconnects to the exact pane instead of
launching a second harness. It refuses ambiguous matches.

To keep resumed Sessions running across SSH disconnects, explicitly set
`mux = "tmux"` in the **remote** AX config. AX will create a remote tmux session
when needed. With `mux = "none"`, AX does not use remote tmux at all. These rules
apply to ordinary `attach`, not `ax new` or `--yolo` relaunches.

## Terminal shortcuts

The default mux shortcut is `Ctrl-s`, then `a`. In tmux, source [tmux/ax.tmux](tmux/ax.tmux). It opens the picker in a popup and adds `Ctrl-s` as a secondary prefix when that slot is free. If both prefixes are already assigned, choose which one should be `C-s`. Popups require tmux 3.2+.

Inside tmux 3.8, opening AX enables local counts of configured keyboard bindings for that client. AX stores the matched binding, action and count under `$XDG_STATE_HOME/ax/mux-bindings`. Ordinary pane input, paste and mouse events are excluded. `ax bindings status` shows how many configured bindings you have used. Add `herdr` or `herdr-app` to see mapping coverage and your verification results for that destination. Inside either destination, AX selects it automatically. Set `mux_binding_history = false` in AX config or press `P` in the picker to turn history off.

Run `ax bindings launcher herdr` for Herdr TUI or `ax bindings launcher herdr-app` for Herdr Desktop. From a terminal in that destination, press `Ctrl-s`, then `a`, then `P`, and choose **Apply keybindings from → tmux**. AX shows which observed bindings and configured previous/next-window keys it can translate. Confirm to install the supported actions. Reapplying replaces shortcuts AX installed for an earlier profile and preserves unrelated user shortcuts. The first change to an existing config creates a backup beside it.

Mapping coverage counts uses recorded by tmux. Opening a menu reveals its binding, but tmux does not tell AX which item you chose. These uses stay in the total with an unknown selection. Test individual destination gestures to record which behaviors you verified.

AX adapters target stock mux releases through their supported configuration, commands, and extension APIs. The host owns mux navigation. Herdr TUI uses its workspace navigation sidebar. Herdr Desktop supports the full creation chords `prefix Space s N` and `prefix Space w c` directly through `space.new` and `tab.new`. Desktop 0.1.21 has no keyboard cursor for its sidebar rows. Both targets list unsupported workflows in `ax bindings status`. **Test applied bindings** keeps confirmations per destination and workflow.

For Neovim, load [herdr/navigation.lua](herdr/navigation.lua) after your normal mappings. `Ctrl+h/j/k/l` move between editor splits first. At an edge, Neovim calls the active Herdr mux to focus the neighboring pane. In Herdr Desktop with zsh, source [herdr/navigation.zsh](herdr/navigation.zsh) in your interactive shell startup for the return trip from a shell prompt. These integrations require `ax` on PATH. Desktop 0.1.21 cannot dispatch a shortcut according to the foreground program, so AX reports the mux-level conditional binding as unsupported.

In Zellij 0.46+, include these two modes in the existing `keybinds` section of `config.kdl`:

```kdl
keybinds {
    normal {
        bind "Ctrl s" { SwitchToMode "Tmux"; }
    }
    tmux {
        bind "a" {
            SwitchToMode "Normal"
            Run "ax" "pick" { floating true; close_on_exit true; }
        }
    }
}
```

AX targets individual panes, including across Zellij sessions. Sending, stopping,
and previewing a session preserve other panes and focus. Moving an existing pane
between separate Zellij sessions is unsupported by Zellij's native CLI.
Attach an existing detached Zellij session before adding another tab; Zellij 0.46.1
can report a tab ID without creating that tab when no client is attached.

Without a multiplexer, configure your terminal's native new-tab or new-window shortcut
to run `ax pick`. In iTerm2, assign an AX profile to **New Tab with Profile**.
Windows Terminal's `newTab` action can run `ax.exe pick` or
`wsl.exe -d Debian --exec ax pick`. Use an absolute executable path if necessary.
AX does not intercept keys after handing off to the harness.

## HTTP API, Web Companion, and MCP Server

The CLI and picker run directly. Start `ax serve` for browser and HTTP access or `ax mcp` for an MCP client.

### `ax serve` (HTTP/SSE API + embedded Web UI)

```sh
ax serve                                 # http://127.0.0.1:7742 + embedded web UI
ax serve --read-only                     # browse, search, preview, SSE events only
ax serve --no-terminal                   # API/UI mutations without browser PTY attach
ax serve --unix ~/.local/state/ax/api.sock
ax serve --listen 0.0.0.0:7742 --allow-remote
```

`ax serve` listens on `127.0.0.1:7742` by default. Binding a non-loopback address
requires `--allow-remote` or `server.allow_remote = true`. Sign in with the bearer
token in `~/.local/state/ax/serve-token` (mode `0600`), a local password account,
a trusted proxy header, or OAuth2/OIDC with PKCE.

API routes under `/api/v1` require authentication with these exceptions.

- `GET /health` reports server capabilities and sign-in methods.
- `POST /auth` and `POST /auth/logout` enforce same-origin checks and work without
  a prior login. Logout revokes the signed browser cookie and cancels its active
  streams. A failure to save the revocation returns HTTP 500.
- With OIDC enabled, `GET /auth/sso/login` starts sign-in and
  `GET /auth/callback` handles the provider redirect.

Session and Location changes and interactive WebSockets require same-origin
write access. Read-only accounts and `--read-only` servers return HTTP 403 for
those operations. Configure the server in `~/.config/ax/config.toml`. CLI flags
override configuration.

```toml
[server]
listen = "127.0.0.1:7742"
public_url = "https://ax.example.com"
trusted_proxies = ["127.0.0.1/32", "::1/128"] # CIDRs/IPs trusted for X-Forwarded-* and SSO headers
token_auth = true                             # set false once password or SSO auth is configured

# Local username + PBKDF2-SHA256 password accounts (`ax serve hash-password`)
[[server.user]]
username = "noah"
password_hash = "pbkdf2-sha256$210000$..."
read_only = false

# Option A: Reverse-proxy SSO (e.g. oauth2-proxy + Microsoft Entra ID or Tailscale)
[server.sso]
label = "Entra SSO"
header = "X-Auth-Request-Email"
login_url = "/oauth2/start?rd=/"
logout_url = "/oauth2/sign_out"
allowed_users = ["noah@example.com"]
read_only_users = []

# Option B: Direct OIDC / OAuth2 Authorization Code + PKCE callback
# Register <public_url>/api/v1/auth/callback as your IdP redirect URI:
# [server.sso]
# label = "Entra SSO"
# issuer_url = "https://login.microsoftonline.com/<tenant-id>/v2.0"
# client_id = "<app-client-id>"
# client_secret_env = "AX_SSO_CLIENT_SECRET"
# allowed_users = ["noah@example.com"]
```

#### Sessions and Targets

Open `/` for the Web UI. Enter opens the selected Session in its Target.
Pretty shows transcript turns. AX labels raw terminal captures as `screen`.
PTY connects to a persistent mux. Closing the browser leaves the Session
running. Only tmux exposes live split geometry and pane controls. Other muxes
and peer Targets show a single Session without pane controls. A stopped Session
can be previewed before resuming it.

All paths below are relative to `/api/v1`.

| Operation | Route |
| --- | --- |
| List Sessions and Locations | `GET /sessions`, `GET /locations` |
| Read turns and search transcripts | `GET /sessions/{id}/turns`, `GET /search` |
| Stream changes | `GET /events` (SSE) |
| Inspect a Target | `GET /sessions/{id}/target`, `GET /targets/layout` |
| Acknowledge unread activity without answering a prompt | `POST /sessions/{id}/visit` |
| Launch or resume | `POST /sessions`, `POST /sessions/{id}/resume` |
| Focus, send, set permissions, move or convert | `POST /sessions/{id}/` followed by `focus`, `send`, `permissions`, `move` or `convert` |
| Edit metadata or stop a Session | `PATCH /sessions/{id}`, `DELETE /sessions/{id}` |
| Create, focus or edit a Location | `POST /locations`, `POST /locations/focus`, `POST /locations/action` |
| Control tmux panes | `POST /targets/action` |
| Open a PTY or stream a pane | WebSocket GET on `/sessions/{id}/terminal`, `/locations/terminal` or `/targets/pane-stream` |
| Inspect hosts, adapters and metrics | `GET /hosts`, `GET /adapters`, `GET /metrics` |

Use the Session's `key` as one URL-encoded path segment. A bare ID selects a
local Session. For a direct peer, `/sessions/build%2Fabc/turns` and
`/sessions/abc/turns?host=build` address the same `build/abc` Session. AX queries
peers one hop away. Peer Sessions and Locations are read-only on this node.

A Target requires both the parent and child IDs. Copy `instance`, `session_id`
and `window_id` from the live Location, including any mux prefix on `instance`.
Use them as query parameters for layout and terminal requests, or in the
`location` object for Target actions. The mux `session_id` identifies the
parent. A pane stream also requires a `pane_id` belonging to that Target.

Send `{"restore_target":true}` to resume in the latest remembered Target. AX
focuses an already live Session, reuses a surviving Target, or asks the owning
mux to restore a closed one. Missing or ambiguous history and unsupported
restores return errors. Add `"no_focus":true` to leave focus unchanged.

`--no-terminal` disables interactive streams. Windows servers return HTTP 501
for PTY and pane streaming. Pretty and the HTTP and SSE APIs remain available.

### `ax mcp` (MCP JSON-RPC stdio server)

```sh
ax mcp                # full toolset over stdio
ax mcp --read-only    # read-only inspection tools only
```

`ax mcp` speaks Model Context Protocol (`2024-11-05`) over newline-delimited JSON-RPC 2.0 on stdio. Read tools expose `ax_list_sessions`, `ax_search_transcripts`, `ax_read_turns`, `ax_list_locations`, `ax_list_adapters`, and `ax_metrics`. Without `--read-only`, it also exposes `ax_focus_session`, `ax_send_message`, and `ax_update_metadata`.

## External Adapters & Multi-Mux Aggregation

AX separates coding harnesses (Layer 1) from multiplexers and window managers (Layer 2) via an opt-in JSON-RPC 2.0 stdio adapter protocol. Register external harness or mux plugins explicitly with `[[adapter]]` in `~/.config/ax/config.toml` and verify them with `ax adapter check`, `ax adapter list`, and `ax adapter probe`.

To automatically discover and aggregate live Targets across all running local multiplexers (`tmux`, Herdr TUI, Herdr Desktop, Zellij, and enabled external mux plugins) even when `ax` was launched inside only one of them, set `mux = "all"` (or `muxes = ["auto"]`). Or list explicit backends in `muxes`:

```toml
mux = "all"   # or muxes = ["tmux", "herdr-app", "desktop"]

[[adapter]]
name = "desktop"
kind = "mux"
exec = ["~/.local/bin/ax-mux-desktop", "--backend", "auto"]
```

See [ADAPTERS.md](ADAPTERS.md) for the v1 protocol specification and the reference Go plugins under `examples/` (`ax-adapter-sample`, `ax-mux-wezterm`, and `ax-mux-desktop` for Hyprland, Sway/i3, AeroSpace, and Windows Terminal).

## Upgrading

Coordinators, recipes, supervised workers, automatic retries, and the `process`
backend are retired, along with run/group streaming, fleet profiles and config sync/rollback,
and the network panel. Legacy terminal proxies require the AX version that
started them. New sessions use native handoff; use tmux or your terminal for
persistence. Existing transcripts and metadata remain on disk.

## Data

AX has no telemetry or account. `ax models update` downloads the public catalog
from models.dev. Remote operations use only configured transports. `AX_OFFLINE=1`
also blocks catalog downloads.

State lives in `$XDG_STATE_HOME/ax` (default `~/.local/state/ax`), including
metadata, last-opened timestamps, UI preferences, process identities, and a
plain-text transcript search cache. Directory remaps are saved in AX state. `ax hook install claude` adds
activity hooks to Claude's settings file.

To uninstall, remove the binary, AX config and state directories, and any AX
hooks from Claude's settings. Licensed under [MIT](LICENSE).
