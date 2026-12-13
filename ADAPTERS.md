# AX External Adapter Protocol (v1)

AX separates built-in and out-of-tree integrations into two independent layers:

- **Harness adapters** (`kind = "harness"`): discover Sessions, read preview turns, identify live mux panes, observe turn/permission state, plan launch/resume argv, and optionally apply permission changes natively.
- **Mux adapters** (`kind = "mux"`): expose Layer-2 Targets and Locations (`inventory`, `focus`, `open`, `place`, `locations`, `readScreen`, `send`, `close`) without knowing anything about individual coding agents.

Built-in harnesses (`claude`, `codex`, `pi`, `opencode`, `grok`, `agy`) and muxes (`tmux`, `zellij`, `herdr`, `herdr-app`, `none`) live inside AX as reference implementations. Open-source contributors can build and ship external adapters in any language as standalone executables speaking JSON-RPC 2.0 over stdio.

## Security Model

External adapters are **explicitly opt-in only**. AX never auto-discovers or executes adapter binaries from `PATH`, repositories, or transcripts. An executable is only launched when listed in an enabled `[[adapter]]` entry in `~/.config/ax/config.toml` (or explicitly passed to `ax adapter check`).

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
- An enabled `kind = "mux"` adapter can be selected via `mux = "<name>"` in `config.toml`.

## Transport & Lifecycle

- **Framing**: Newline-delimited JSON-RPC 2.0 (NDJSON) over `stdin` / `stdout`. One JSON object per line.
- **Logging**: Write diagnostics only to `stderr` (AX forwards adapter stderr to `ax log`). Never print non-JSON bytes to `stdout`.
- **Process reuse**: AX keeps a long-lived subprocess per configured adapter and reuses it across RPC calls until `ax` exits. Adapters should loop reading lines from `stdin` until EOF and exit cleanly with status 0.
- **Timeouts**: If a call exceeds `timeout_ms`, AX terminates the subprocess and returns an error so the picker never hangs.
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

AX rejects adapters whose `protocol_version != 1`.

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

AX only invokes methods whose capability is declared in `adapter/describe`:

| Capability | Method | Purpose |
| --- | --- | --- |
| `discover` | `harness/list` | Return `{ "conversations": [ ... ] }` for `ax pick` / `ax list`. |
| `turns` | `harness/turns` | Params `{ "id", "file", "limit", "tools" }` -> `{ "turns": [{ "role", "text", "time" }] }`. |
| `identifyPanes` | `harness/identifyPanes` | Params `{ "panes": [{ "id", "pid", "cmd", "agent", "cwd", "start", "tag" }] }` -> `{ "matches": [{ "pane_id", "agent", "session_id" }] }`. |
| `liveState` | `harness/observeState` | Params `{ "id", "file", "pid", "start_at", "database" }` -> `{ "running", "turn_state", "turn_at", "pending_permission", "has_yolo", "yolo" }`. |
| `launch` | `harness/planLaunch` | Params `{ "dir", "model", "yolo", "args" }` -> `{ "argv", "env", "dir" }`. |
| `resume` | `harness/planResume` | Params `{ "id", "file", "dir", "yolo", "args" }` -> `{ "argv", "env", "dir" }`. |
| `permissionMode` | `harness/setPermissionMode` | Params `{ "id", "file", "mode": "on" \| "off" }` -> `{ "applied": true, "message": "" }`. |

Conversation fields supported by `harness/list`:
`id` (required), `store`, `name`, `title`, `dir`, `model`, `effort`, `file`, `database`, `parent`, `subagent`, `created`, `last`, `transcript_at`, `turn_state` (`"working"`, `"blocked"`, `"stop"`), `turn_at`, `in_tok`, `out_tok`, `cache_read_tok`, `cache_write_tok`, `ctx_tok`, `ctx_window`, `cost`, `has_cost`, `bypass`, `bypass_at`.

## Mux Capabilities & Methods (`kind = "mux"`)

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

Set `"complete": true` in `mux/inventory` when returning an authoritative full mux snapshot so AX can auto-prune empty closed Locations cleanly while retaining closed Locations that have Session history.

## CLI & Conformance Validation

Validate any adapter executable before registering it:

```sh
ax adapter check ./path/to/my-adapter
ax adapter list
ax adapter probe
```

See `examples/ax-adapter-sample/main.go` for a complete, zero-dependency reference plugin in Go.
