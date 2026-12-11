# agentswitch (ax)

AX discovers, searches, previews, and resumes Claude Code, Codex, pi,
OpenCode, and Antigravity CLI sessions. Custom harnesses and remote hosts are configurable.

AX hands the terminal to the selected harness. tmux owns windows and
persistence; SSH owns remote connections. Local use requires neither.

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

Enter focuses a known tmux pane or resumes the selected session. Inside tmux,
cold sessions open in native windows. Outside a multiplexer, the harness takes
over the current terminal. Install each harness on the machine owning its sessions.
AX preserves the harness's approval, sandbox, model, and project-trust defaults.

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
| `Tab`, `v`, `T`, `D`, `x` | Select, select range, tag, archive / unarchive, stop |
| `ctrl-r` | Clear filters and selection, include archived rows, expand groups |
| `\`, `ctrl-l` | Toggle stacked / side-by-side layout |
| `q` | Quit |

The picker opens with All sessions, including archived sessions. `t` selects a
state; `b` selects grouping. Filters apply to the current picker only. The hint
bar uses one row and omits lower-priority shortcuts when space is tight.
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
The default columns are Harness, Session, Directory, and Last opened; Window
appears last inside tmux. Session uses its name, otherwise its title. Last opened
records AX opens, including on configured remote hosts, displays elapsed time, and shows `?` when
unknown. The preview includes the exact timestamp; Age measures transcript activity.

## Configuration

Built-in harnesses work without a config file. Copy
[config.example.toml](config.example.toml) to `~/.config/ax/config.toml` to customize.

| Setting | Purpose |
| --- | --- |
| `layout = "side-by-side"` | Explorer left, preview right; default is `"stacked"` |
| `mouse = false` | Disable mouse capture |
| `popup_vim = false` | Turn off Vim modes in filterable popups; type to filter and Esc cancels |
| `columns = ["harness", "name", "dir", "opened"]` | Set initial columns |
| `default_harness = "codex"` | Allow `ax "prompt"`; verbs and harness names take precedence |
| `auto_stores = false` | Use only configured transcript paths |
| `shell = "zsh -lic"` | Explicit shell environment for harness commands |
| `mux = "none"` | Disable multiplexer integration |
| `mux_prefix = "off"` | Disable AX window prefixes |
| `mux_group = "project"` | Group native tmux windows by project label |
| `offline = true` | Block model catalog downloads; configured transports still work |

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

Antigravity CLI reads `~/.gemini/antigravity-cli/conversation_summaries.db` and
its `brain/*/.system_generated/logs/transcript_full.jsonl` files. `ax antigravity`
starts `agy`; resume uses [`agy --conversation <id>`](https://antigravity.google/docs/cli/conversations/).

Custom harnesses specify `name`, `format` (`claude`, `codex`, `pi`, `opencode`, or `antigravity`),
`glob` or `db`, and native `resume_argv` / `launch_argv` arrays. `id_regex` can
extract an ID from filenames. Literal placeholders are `{id}`, `{transcript}`,
`{session}`, `{dir}`, `{model}`, and `{newid}`; `{session}` is the transcript path
for pi and the ID otherwise. `args` supplies flags for the picker's `C` / `E`
actions. Explicit `resume` / `launch` shell templates override the native arrays. The optional `{isolation}` placeholder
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
(or Enter in the picker) to open it. On a Unix SSH host using the tmux backend,
AX attaches the SSH terminal to the matching pane. If the conversation is stopped,
AX resumes it inside tmux so it survives a dropped connection. Run the same attach
again to reconnect. Set `mux = "none"` on the remote for direct terminal handoff
without persistence. This applies to ordinary attach, not `--yolo` relaunches.

## Terminal shortcuts

Add native bindings to your tmux config:

```tmux
bind-key a display-popup -E -w 90% -h 85% -d "#{pane_current_path}" "exec ax pick"
bind-key A display-popup -E -w 90% -h 85% -d "#{pane_current_path}" "exec ax new"
```

`prefix a` opens the picker; `prefix A` opens the new-session chooser. Popups
require tmux 3.2+. For a normal window, use
`bind-key a new-window -n ax -c "#{pane_current_path}" "exec ax pick"`.
The same popup bindings are in [tmux/ax.tmux](tmux/ax.tmux), also installed at
`/usr/share/doc/ax/ax.tmux` by Debian/RPM packages. AX installs no bindings itself.

Without tmux, configure your terminal's native new-tab or new-window shortcut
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
