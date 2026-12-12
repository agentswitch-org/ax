# agentswitch (ax)

AX discovers, searches, previews, and resumes Claude Code, Codex, pi,
OpenCode, and Antigravity CLI sessions. Custom harnesses and remote hosts are configurable.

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
Click a location or press `H` or `f` to focus the sidebar.
Use the arrows to select, `g` for **All Locations**, `G` for the last visible location, and `/`
to filter the sidebar. **Enter** in Locations focuses the Sessions list; it does not switch terminals. On an empty live Target it opens **New session** for that Target instead. **Enter** in Sessions opens the highlighted Session; **Esc** returns to Locations after clearing any active search or selection.
Press `c` (**New session**) in either picker. Use the highlighted Target, or choose **New Target**. In Herdr Desktop the two fields are space and tab. Enter an existing space name to reuse it, or a new name to create it. If a space is already selected, Enter keeps it. Then type the tab name after the fixed space prefix, e.g. `Design / review`. The next menu shows **New session in Design / review**. Nothing is created until you launch. All Locations offers the same **New Target** form. The prompts use the mux’s own terms: space/tab in Herdr Desktop, workspace/tab in Herdr, session/window in tmux, and session/tab in Zellij. In Sessions, `c` reuses an explicitly selected live Target, otherwise the highlighted Session’s live Target. If neither is known, AX asks rather than assuming the origin. Outside a mux there is no Target step. For SSH hosts, choosing the host launches the remote setup in the selected Target; AX asks for the project
directory on the remote machine. If the remote command exits with an error, its terminal keeps the diagnostic on screen until you press Enter. `Ctrl+n` is an alias for `c`. The right arrow also returns to Sessions. `B` shows or hides
the sidebar. Drag its right edge to resize it, or press `[` and `]` while
Locations has focus. AX remembers the width. Press `z` to fit the names
and again to restore the previous width.
**All Locations** is the first row and includes saved sessions. **Live Locations**
comes next and is selected by default; it shows only sessions with a live pane
in this mux. **No Location**, at the bottom, shows sessions with no recorded window.

The circle marks an unread stop, failure, or request for input. Highlighting or
previewing the row doesn't clear it. It clears when you enter that session or
the agent resumes work. Opening the picker highlights the Session in the originating pane when known (`←`); otherwise it restores the last highlighted Session still visible, or the most recently opened visible Session. Highlighting does not acknowledge a stop. Press `R` in Sessions to name that Session, not its Target. For a Pi Session without indexed model metadata, AX checks the model in the live Pi footer; if unavailable it stays unknown.

In tmux, resuming a conversation returns to its recorded window. If the window
or its session closed, AX recreates it with its native name. If the window
survived, AX opens a pane alongside its existing terminals. When only the
working directory matches, choose a destination in **Resume in** or select
**New target** for the configured default.

AX remembers the indexed Sessions it opened or observed in each window. Closed
windows stay searchable. With Locations focused, `o` switches between all and
live locations. Live locations include tabs and windows with no agent. AX remembers this preference. To create a location without starting an agent, press `t`. On **All Locations** or **Live Locations**, the hint names the parent it will create: a tmux or Zellij session, a Herdr workspace, or a Desktop space. On a parent or one of its children, the hint names the destination, e.g. `t new window in dev` or `t new tab in dev`. A child gets a sibling, not a split. Press `g` then `t` to create another parent.
In Locations, `s` reverses name order, `R` renames,
and `x` or `X` closes a live location or forgets a closed one after confirmation.
For a tmux window, `M` moves it to another session and `S` swaps it with
another window. For a Zellij or Herdr tab, `M` moves it left or right.

In tmux or Herdr, highlight a Session in **Sessions** and press `M` (**Move to target**). Type to filter destinations, then press Enter. No marking is needed. To move several Sessions together, select a range with `v` and `j`/`k`, or mark individual rows with `V`, before pressing `M`. Pick an existing Target to place the Sessions together, or choose **Separate target in** a listed location to give each Session its own Target there. You can also choose the row for a completely new path. AX resumes a saved conversation or moves its running terminal. Moving Sessions with `M` is not supported in Zellij.
Press Enter on the conversation to focus it. If its tab closed, AX can restore the
remembered location. Keep the Desktop window open for placement and focus.

Press `?` for the complete key map; `ax help` documents the CLI.

| Keys | Action |
| --- | --- |
| `j` / `k`, arrows | Move |
| `i`, `I`, `/` | Filter all columns, filter selected column, search transcript text |
| `Enter` | Keep a typed search; press again to open the session |
| `c` / `ctrl-n`, `C` | New session, or new session with configured arguments |
| `e` / `E` | Resume without / with configured arguments |
| `J` / `K`, `n` / `N` | Scroll preview, next / previous text match |
| `h` / `l`, `s`, `\|` | Select column, sort, configure columns |
| `t`, `m`, `b` | Choose state, machine, grouping |
| `M` | Move selected Sessions to a Target (tmux or Herdr). |
| `v`, `V` | Select a visual range; mark or unmark one row and advance |
| `T`, `D`, `x` | Tag, archive / unarchive, stop |
| `ctrl-r` | Clear filters and selection, include archived rows, expand groups |
| `\`, `ctrl-l` | Toggle stacked / side-by-side layout |
| `q` | Quit |

The picker opens with Main sessions, including manual forks and archived sessions.
Delegated subagents are hidden; press `t` and select All sessions to include them.
`b` selects grouping. Filters apply to the current picker only. The hint
bar uses one row and omits lower-priority shortcuts when space is tight.
Claude subagent transcripts can be inspected here; resume them through their parent in Claude.
Click action hints to run them, or click the title-bar state and grouping to cycle them.

Click a row to preview it, double-click to open it, and drag across rows to
select a range. Ctrl-click toggles selection; Shift-click extends it. Click a
header to sort or a group to fold it. Scroll over either pane; Shift-scroll
moves horizontally. Drag the divider to resize. Click the preview to focus
arrow-key scrolling; `Esc` returns focus to the explorer.

Select a column with `h` / `l`, then use `[` / `]` to narrow or widen it. `z`
toggles auto-fit. Press `|` to edit columns. Type to search, use Up/Down to select, Space to toggle,
and Left/Right (or `[` / `]`) to reorder. `+` / `-` changes width; Ctrl-U clears
search and Ctrl-R resets defaults. The table previews changes immediately.
Enter saves; Esc restores the original layout. Saved changes persist.
You can also drag column-header separators to resize; release saves the width.

The picker honors `NO_COLOR` and uses `COLORFGBG`, when provided, to select its light palette.

Cost is hidden from default columns and summaries; enable it in the column menu.
The default columns are Harness, Session, Directory, and Updated; Target
appears last inside tmux or Zellij. Session uses its name, otherwise its title. Updated
shows conversation activity and sorts newest first. The optional Last opened
column records AX opens and shows `?` when unknown.

## Configuration

Built-in harnesses work without a config file. Copy
[config.example.toml](config.example.toml) to `~/.config/ax/config.toml` to customize.

| Setting | Purpose |
| --- | --- |
| `layout = "side-by-side"` | Explorer left, preview right; default is `"stacked"` |
| `default_location = "live"` | Initial Locations row. Use `"all"` to include saved sessions on startup. |
| `mouse = false` | Disable mouse capture |
| `popup_vim = false` | Turn off Vim modes in filterable popups; type to filter and Esc cancels |
| `columns = ["harness", "name", "dir", "opened"]` | Set initial columns |
| `default_harness = "codex"` | Allow `ax "prompt"`; verbs and harness names take precedence |
| `auto_stores = false` | Use only configured transcript paths |
| `shell = "zsh -lic"` | Explicit shell environment for harness commands |
| `mux = "none"` | Disable multiplexer integration |
| `mux = "zellij"` | Select Zellij explicitly; detected automatically inside Zellij |
| `mux = "herdr-app"` | Select Herdr Desktop. AX auto-detects Desktop terminals and manages local spaces and tabs in the open window. Requires `herdr-app` and `hc` on PATH. Draft-only send (`--no-enter`) is unavailable. |
| `mux = "herdr"` | Select Herdr TUI explicitly; auto-detected inside Herdr TUI on Unix |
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
for each layout; small terminals fall back to stacked. tmux may intercept Ctrl-L;
use `\` or change its binding. `[keys]` overrides picker actions. `[[column]]`
entries accept `key`, `width`, and `visible`; the column dialog saves overrides
and can reset them to config defaults.

Filterable popups start in **INSERT**: type to filter, then press `Esc` once to
keep the filter and navigate with `j`/`k`. Press `i` to edit again, `Enter` to
select, or `Esc` in **NORMAL** to cancel. `Ctrl-C` cancels from either mode.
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
`PI_CODING_AGENT_DIR`, `XDG_DATA_HOME`, and `OPENCODE_DB`. Custom paths replace automatic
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

Custom harnesses specify `name`, `format` (`claude`, `codex`, `pi`, `opencode`, or `antigravity`),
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
