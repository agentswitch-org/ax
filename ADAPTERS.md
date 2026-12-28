# AgentSwitch External Adapter Protocol (v1)

AgentSwitch separates built-in and out-of-tree integrations into two independent layers:

- **Harness adapters** (`kind = "harness"`): discover Sessions, read preview turns, identify live terminal panes, observe turn/permission state, plan launch/resume argv, and optionally apply permission changes natively.
- **Client adapters** (`kind = "mux"`): expose Layer-2 concrete and parent Locations (`inventory`, `focus`, `open`, `place`, `locations`, `readScreen`, `send`, `close`) without knowing anything about individual coding agents.

Built-in harnesses (`claude`, `codex`, `pi`, `omp`, `opencode`, `grok`, `agy`) and Clients (`tmux`, `zellij`, `tern`, `rex`, `herdr`, `herdr-app`, `none`) live inside AgentSwitch as reference implementations. Open-source contributors can build and ship external adapters in any language as standalone executables speaking JSON-RPC 2.0 over stdio.

## Security Model

External adapters are **explicitly opt-in only**. AgentSwitch never auto-discovers or executes adapter binaries from `PATH`, repositories, or transcripts. An executable is only launched when listed in an enabled `[[adapter]]` entry in `~/.config/ax/config.toml` (or explicitly passed to `ax adapter check`).

## Configuration

Add one or more `[[adapter]]` blocks to `~/.config/ax/config.toml`:

```toml
[[adapter]]
name = "aider"
kind = "harness"                 # "harness" or "mux"
exec = ["~/bin/ax-adapter-aider", "--stdio"]
enabled = true                   # optional, defaults to true
timeout_ms = 5000                # optional per-RPC timeout (default 5000ms)
[adapter.env]
AIDER_HOME = "~/.aider"
```

- An enabled `kind = "harness"` adapter automatically registers a harness named `<name>` with `format = "adapter:<name>"`. If a `[[harness]]` entry with the same name already exists, its `format` is switched to `"adapter:<name>"` while retaining any fallback settings.
- An enabled `kind = "mux"` adapter can be selected via `mux = "<name>"` in `config.toml`, or aggregated alongside built-in Clients using `muxes = ["tmux", "wezterm", "desktop"]`.

## Multiple Clients (`muxes`)

Set `muxes = [...]` in `config.toml` to aggregate live Locations across multiple active Clients (for example, `tmux` plus `wezterm` or a desktop window manager):

```toml
muxes = ["tmux", "desktop"]

[[adapter]]
name = "desktop"
kind = "mux"
exec = ["~/.local/bin/ax-mux-desktop", "--backend", "auto"]
```

AgentSwitch queries all active configured backends in parallel, namespaces every Location instance and pane address by its owning backend, and routes `focus`, `send`, `readScreen`, `close`, and location actions back to the owning backend. Inactive backends (for example, a desktop WM when connected over headless SSH) are skipped cleanly. Moving a window between two different Clients is rejected explicitly rather than faked.

## Transport & Lifecycle

- **Framing**: Newline-delimited JSON-RPC 2.0 (NDJSON) over `stdin` / `stdout`. One JSON object per line.
- **Logging**: Write diagnostics only to `stderr` (AgentSwitch forwards adapter stderr to `ax log`). Never print non-JSON bytes to `stdout`.
- **Process reuse**: AgentSwitch keeps a long-lived subprocess per configured adapter and reuses it across RPC calls until `ax` exits. Adapters should loop reading lines from `stdin` until EOF and exit cleanly with status 0.
- **Timeouts**: If a call exceeds `timeout_ms`, AgentSwitch terminates the subprocess and returns an error so the picker never hangs.
- **Unsupported methods**: Return JSON-RPC error code `-32601` (`method not found`).

## Required Handshake Methods

Every adapter must implement:

### `adapter/describe`

Request params: `{}`

Response:

```json
{
  "protocol_version": 1,
  "name": "my-adapter",
  "version": "0.1.0",
  "kinds": ["harness"],
  "capabilities": ["discover", "turns", "launch", "resume"]
}
```

AgentSwitch rejects adapters whose `protocol_version != 1`.

### `adapter/probe`

Request params: `{}`

Response:

```json
{
  "available": true,
  "product": "aider",
  "version": "0.82.0",
  "reason": ""
}
```

## Harness Capabilities & Methods (`kind = "harness"`)

AgentSwitch only invokes methods whose capability is declared in `adapter/describe`:

| Capability | Method | Purpose |
| --- | --- | --- |
| `discover` | `harness/list` | Return `{ "conversations": [ ... ] }` for `ax pick` / `ax list`. |
| `turns` | `harness/turns` | Params `{ "id", "file", "limit", "tools" }` -> `{ "turns": [{ "role", "text", "time" }] }`. |
| `identifyPanes` | `harness/identifyPanes` | Params `{ "panes": [{ "id", "pid", "cmd", "agent", "cwd", "start", "tag" }] }` -> `{ "matches": [{ "pane_id", "agent", "session_id" }] }`. |
| `liveState` | `harness/observeState` | Params `{ "id", "file", "pid", "start_at", "database" }` -> `{ "running", "turn_state", "turn_at", "pending_permission", "has_yolo", "yolo" }`. |
| `launch` | `harness/planLaunch` | Params `{ "dir", "model", "yolo", "args" }` -> `{ "argv", "env", "dir" }`. |
| `resume` | `harness/planResume` | Params `{ "id", "file", "dir", "yolo", "args" }` -> `{ "argv", "env", "dir" }`. |
| `permissionMode` | `harness/setPermissionMode` | Params `{ "id", "file", "mode": "on" \| "off" }` -> `{ "applied": true, "message": "" }`. |
| `export` | `harness/export` | Params `{ "id", "file", "database", "config_dir", "include_native" }` -> normalized `ax.backup.v1` session (`{ "id", "dir", "title", "model", "created", "last", "messages", "native" }`). |
| `import` | `harness/import` | Params `{ "id", "dir", "title", "model", "created", "last", "messages", "native", "config_dir", "on_conflict" }` -> `{ "id", "path", "database", "messages", "used_native" }`. |


Conversation fields supported by `harness/list`:
`id` (required), `store`, `name`, `title`, `dir`, `model`, `effort`, `file`, `database`, `parent`, `subagent`, `created`, `last`, `transcript_at`, `turn_state` (`"working"`, `"blocked"`, `"stop"`), `turn_at`, `in_tok`, `out_tok`, `cache_read_tok`, `cache_write_tok`, `ctx_tok`, `ctx_window`, `cost`, `has_cost`, `bypass`, `bypass_at`.

For interactive launch and resume, return the native harness command, not a terminal viewer or a background job. On macOS and Linux, AgentSwitch manages the process and PTY. A live Session can have no pane at all. Do not infer a stopped Session from an empty pane list.

## Client Capabilities & Methods (`kind = "mux"`)

| Capability | Method | Purpose |
| --- | --- | --- |
| `inventory` | `mux/inventory` | Return `{ "scope", "complete", "origin", "origin_pane", "locations", "panes", "parent_name", "child_name" }`. |
| `focus` | `mux/focus` | Params `{ "target", "location" }` -> `{ "pane_id" }`. |
| `open` | `mux/open` | Params `{ "dir", "title", "command", "session_id", "target", "focus" }` -> `{}`. |
| `place` | `mux/place` | Params `{ "destination", "agent", "pane", "title", "dir", "command", "exact_title" }` -> `{ "location", "pane_id" }`. |
| `locations` | `mux/createLocation` | Params `{ "parent", "name" }` -> `MuxLocation`. |
| `locations` | `mux/changeLocation` | Params `{ "location", "verb", "value", "destination" }` -> `{}`. (`verb`: `rename`, `close`, `move`, `swap`, `left`, `right`). |
| `readScreen` | `mux/readScreen` | Params `{ "target" }` -> `{ "text" }`. |
| `send` | `mux/send` | Params `{ "target", "text", "enter" }` -> `{}`. |
| `close` | `mux/close` | Params `{ "target" }` -> `{}`. |

Set `"complete": true` in `mux/inventory` when returning an authoritative snapshot of the entire Client inventory so AgentSwitch can auto-prune empty closed Locations cleanly while retaining closed Locations that have Session history.

For an explicit launch, run the supplied command in the requested concrete Location and report the actual pane PID and native address in inventory. A managed Session can have viewers in several Clients. Only AgentSwitch owns the harness and PTY. A client is a separate process; neither its title nor its command string verifies the Session. Closing a client leaves the agent running.

Joining a live managed Session connects the caller directly to AgentSwitch. Do not focus, place, read from or send input through another client. Changing the preferred Location only selects a verified existing attachment of the same run. Native pane operations are separate; AgentSwitch refuses Location controls that would act on a managed client. Inventory data for verification is not published as a client address in `client_registry`.

## CLI & Conformance Validation

Validate any adapter executable before registering it:

```sh
ax adapter check ./path/to/my-adapter
ax adapter list
ax adapter probe
```

When an external harness adapter advertises both `export` and `import`, `ax adapter check` automatically runs an isolated temporary-directory round-trip (`harness/import` followed by `harness/export`) verifying that canonical messages (including tool calls and outputs) survive intact.

## Built-In Harness Acceptance Gate (CI)

`TestAllBuiltinHarnessesBackupAcceptance` in `internal/backup/harness_acceptance_test.go` covers every built-in harness declared in `internal/config/harnesses.toml`. The existing CI matrix runs it with the backup and adapter regression tests as part of `go test -race ./...` on Linux and macOS and `go test ./...` on Windows. `make release-check` includes the focused `make check-harness-acceptance` gate.

When adding a new built-in harness to AgentSwitch, you must complete all four items or CI will fail:

1. **Capabilities:** advertise `adapter.CapExport` and `adapter.CapImport` on the harness adapter in `internal/harness/`.
2. **Full canonical read & write:** implement canonical load and write support in `internal/convert/` (`Load`, `LoadForBackup`, `WriteWithID`, `SupportsWrite`, `targetRoot`).
3. **Lossless native backup & restore:** preserve native ownership and support ID and directory remapping. Preflight before replacing any files or database rows. A failed overwrite must leave the existing Session usable.
4. **Acceptance fixture:** register a deterministic seed builder in `builtinAcceptanceFixtures` inside `internal/backup/harness_acceptance_test.go`. Include an independent native layout or provider schema, not just output from the AgentSwitch writer. Exercise both a successful restore and a failed overwrite. Run `make check-harness-acceptance` to run the full backup and adapter gates locally.

The CI gate dynamically iterates over `config.Default().Harnesses` and verifies for every built-in harness:
- native `.axbak` export → ZIP checksum verification → manifest inspection → native restore into an isolated store with `--remap-dir` and AgentSwitch `meta` preservation (`Name`, `Group`, `Labels`, `RestoredFrom`),
- conflict policies (`skip`, `fork`, `overwrite`),
- canonical-only (`--no-native`) restore into the same harness,
- cross-harness restore into another built-in harness,
- re-discovery via `session.Index` and readable turns via `session.Turns`.

The Web Explorer uses `[[backup]]` names only. Configure the locations on the host running `ax serve`. The HTTP API accepts relative `.axbak` object names within those locations; it does not accept raw locations, standard input, or working-directory remaps. Use the local CLI for those operations. Stateless gateways (`mux = "none"`) do not provide local backup access.

`ax backup create` reports export omissions in the manifest and exits nonzero on a partial backup. Verify rejects partial archives; an unchanged incremental with zero Sessions and no omissions is valid. Restore requires `--all` or an explicit selector. Restore native children with their parent. Use `--dry-run` before overwriting or converting; only pass `--allow-loss` if the reported losses are acceptable.

## Reference Plugins

Three zero-dependency Go reference plugins live under `adapters/`:

- `adapters/ax-adapter-sample`: minimal dual-kind (`harness` + `mux`) scaffold demonstrating every v1 protocol method.
- `adapters/ax-mux-wezterm`: Client adapter driving WezTerm over `wezterm cli` IPC (`inventory`, `focus`, `open`, `place`, `locations`, `readScreen`, `send`, `close`).
- `adapters/ax-mux-desktop`: Client adapter for desktop window managers and GUI terminals — supports Hyprland (`hyprctl`), Sway/i3 (`swaymsg`/`i3-msg`), macOS AeroSpace (`aerospace`), and Windows Terminal (`wt`). Advertises capabilities honestly (`inventory`, `focus`, `open`, `close` for tiling WMs; `open` only for `wt`) and never fabricates `readScreen` or `send`.

Build and validate any of them directly:

```sh
go build -o ~/.local/bin/ax-mux-wezterm ./adapters/ax-mux-wezterm
ax adapter check ~/.local/bin/ax-mux-wezterm

go build -o ~/.local/bin/ax-mux-desktop ./adapters/ax-mux-desktop
ax adapter check ~/.local/bin/ax-mux-desktop
```
