# AgentSwitch Session API v1

A **Session** is the conversation, a **run** is one live instance, and a **concrete Location** is a specific window or tab in a Client (parent + child) where a viewer can be open. Only AgentSwitch owns a managed harness and its PTY on the original host. Each client connects independently to AgentSwitch, with its own view, scroll and detach. All share the PTY, native prompt (including unsent text), input and active terminal grid. Focus reporting or typing sets the native size. Background physical terminals wrap ordinary streamed text independently but keep the active grid for cursor-positioned interfaces. A run can have several clients or none.

- The terminal picker and [CLI](#script-a-session) use AgentSwitch's Go Session service in-process. Neither needs `ax serve`. For MCP clients, `ax mcp` exposes capability-scoped tools over stdio (`--read-only`, `--scopes`, or `[mcp]` in `config.toml`), covering inspection, AXQL queries/preview-confirm writes, metadata, interaction, Session lifecycle, and Location actions.
- Web and the [JavaScript SDK](#javascript-sdk) share client code for the authenticated HTTP API below. The Go service is internal. An editor can also [connect over ACP](#connect-an-acp-editor) without starting an HTTP server.
- A **Client** is a terminal type such as tmux, Tern or Rex. A native shortcut can open `ax`, and AgentSwitch uses native commands to manage Locations. Neither requires a Session API connection. The `mux` field identifies the Client type, not an individual connection in **Clients** history. See [ADAPTERS.md](ADAPTERS.md) to add a Client.

## Connect and choose a Session

Start `ax serve --read-only --no-ui` for inspection. The default listener is `127.0.0.1:7742`. For writes, start `ax serve --no-ui` instead. Omit `--no-ui` to serve Web too. `--no-terminal` disables interactive terminals, **not** message delivery. Read-only accounts and servers cannot write, join a PTY or access drafts. Don't expose a writable server to untrusted clients. Use HTTPS or a private tunnel off-host.

The examples use Bash, jq and curl 7.82+ with the default token file. Run in a private shell with tracing off. If the server uses a configured token, supply that secret instead. This helper passes the bearer header on stdin, not in a URL or curl's argument list. Do not log headers, transcripts or drafts.

```bash
api() {
  local path=$1 token
  shift
  token=$(cat "${XDG_STATE_HOME:-$HOME/.local/state}/ax/serve-token") || return 1
  printf 'Authorization: Bearer %s\n' "$token" |
    curl -q -sS --fail-with-body -H @- "$@" "http://127.0.0.1:7742/api/v1$path"
}
api /health | jq '{version, authenticated, read_only, scopes, terminal_enabled}'
api /sessions | jq '.sessions[]? | select(.non_agent != true) |
  {key, host, id, harness, dir, state, activity, managed_run_id, observed_only} | del(.[] | nulls)'
```

`GET /health` alone doesn't prove login. Check `authenticated`. In a browser, sign in on the server's origin with its configured login method. `POST /auth` accepts e.g. `{"method":"password","username":"…","password":"…"}` for a configured password account. Use the resulting cookie for same-origin requests and EventSource, and `POST /auth/logout` to sign out. Native EventSource can't set a bearer header; use an authenticated streaming HTTP client instead when you need one.

Serve browser clients on the same origin (scheme, host and port). AgentSwitch checks origin on login and logout POSTs, writes, terminal WebSockets, both draft methods, per-Session events and `/turns` with `after`. Ordinary list, inspect and recent-turn reads require authentication but don't run that extra check. Trusted proxy and origin settings don't enable cross-origin browser access (CORS). Don't inject proxy identity headers from clients.

All paths below are relative to `/api/v1`. Use the **full** ID and the configured host name, not a pane, title, PID, last-opened Session or SSH address. Set `ID` to the unqualified Session ID and `HOST` to `local` or the selected peer. Keep this pair on every request, including reconnects. A CLI key like `devbox/ID` becomes `/sessions/ID/inspect?host=devbox`. Encode each value once. Don't also put the host in the ID. Send JSON request bodies with `Content-Type: application/json` (curl `--json`).

```bash
session_api() {
  local route=$1 path
  shift
  path=$(jq -ner --arg id "${ID:?set ID}" --arg host "${HOST:?set HOST}" --arg route "$route" '
    select(($id | contains("/") | not) and ($host | test("\\s") | not)) |
    "/sessions/\($id | @uri)/\($route)?host=\($host | @uri)"') || return 1
  api "$path" "$@"
}
session_api inspect
```

### Capability scopes

HTTP routes, WebSockets, AXQL writes, and remote peer actions enforce the canonical capability scopes shared across `ax serve`, `ax mcp`, and peer receivers (`[peer_policy]`):

| Scope | Grants |
| --- | --- |
| `read` | Authenticated reads: `/contract`, `/sessions`, `/sessions/{id}/{turns,events,inspect,target}`, `/locations`, `/targets/layout`, `/search`, `/hosts`, `/hosts/{host}/{check,dirs}`, `/adapters`, `/metrics`, `/events`, `/backups/{list,inspect,verify}`, `/query/{schema,complete,statements}`, and AXQL `SELECT` on `POST /query`. |
| `metadata:write` | `PATCH /sessions/{id}`, `POST /sessions/{id}/visit`, `GET`/`PUT /sessions/{id}/draft`, `POST /restore/dismiss`, `PATCH /ui-prefs`. |
| `session:interact` | `POST /sessions/{id}/{send,focus,respond,permissions,run-control,attachments}`, `POST /attachments`, `POST /targets/action`, `POST /locations/focus`, and interactive WebSockets (`GET /sessions/{id}/terminal`, `/locations/terminal`, `/targets/pane-stream`, `/targets/control`, also gated by `!no_terminal`). |
| `session:lifecycle` | `POST /sessions`, `POST /sessions/{id}/{resume,move,convert,fork}`, `DELETE /sessions/{id}`, `POST /restore`, `POST /backups/{create,restore}`. |
| `transcript:read` | AXQL queries referencing `messages` or `session_activity`, including through joins, CTEs, subqueries and compound queries. Grants no writes. |
| `location:write` | `POST /locations`, `POST /locations/action`. |
| `batch:write` | AXQL `CREATE LOCATION`, `UPDATE` and local `DELETE` on `POST /query` (must be paired with the statement's domain scope: `metadata:write`, `session:lifecycle`, or `location:write`). |
| `remote:write` | Required **in addition to** the route's domain scope for any mutation targeting a remote peer (peer Session `?host=<peer>`, `POST /sessions` with `host`, `POST /sessions/{id}/fork` with `dest_host`, remote Location actions or WebSockets, and remote AXQL `ON '<host>'` / `"host"`). Also required for `relay_terminal_enabled`. |

For SSH peers, a live send does not grant permission to resume. AX forwards ordinary submit text with `--no-resume` before the Session ID unless `resume_if_stopped` is true. Upgrade the receiver for live-only submits and attachment uploads; there is no fallback to an implicit restart or shell upload. A Web terminal that could launch an unmanaged Session over SSH requires `session:lifecycle` even with `attach_only=1`. A managed terminal pinned to a live run does not. Grant `transcript:read` separately to clients that need conversation search.

`"*"` and `"all"` expand to all scopes. Configure scopes with `ax serve --scopes` (comma-separated or repeatable; overrides `[server].scopes`), `[server].scopes` (server-wide ceiling), `[[server.user]].scopes` (per local password user), and `[server.sso].user_scopes` (per SSO user for header or OIDC login; `[server.sso].scopes` remains OAuth2/OIDC provider scopes). Effective capabilities are the intersection of the server ceiling and the authenticated user's scopes; `read_only = true` at either level always restricts the caller to `["read"]`.

Authenticated `GET /api/v1/health`, `POST /api/v1/auth`, and `GET /api/v1/contract` return the caller's effective `"scopes"` array (and `GET /api/v1/query/schema` returns `support.scopes`). Missing a required scope returns HTTP `403`. When mutating a remote peer, the receiving host also enforces its own `[peer_policy]`, returning `403` on policy denial and `503` when the peer is offline or unverified.

## Discover the contract

Run `api /contract | jq .` with the helper above. `GET /api/v1/contract` is an authenticated read, including on a read-only server. Check for numeric `version: 1` and the caller's effective `scopes`. See `identity`, `enums`, `history`, `events` and `delivery` for the server's vocabulary and recovery rules. Those protocol fields describe the server contract, not access to a particular Session.

Changes within v1 are additive. Ignore unfamiliar response fields, treat unknown enum values as unsupported and missing capabilities as false. Don't send extra request fields. If an older server lacks this route, use only operations you can verify on that server.

`POST /sessions/{id}/fork` and MCP `ax_fork_session` require lossless conversion when `allow_loss` is omitted or `false`. Only `"allow_loss": true` permits conversion loss. If an older destination connector cannot enforce a strict fork, AX refuses before writing a copy. Upgrade the destination connector before retrying. If a reply was lost instead, check for an existing copy before retrying.

Match the harness and directory in the list. `GET /sessions/{id}/inspect` returns `key`, `host` (empty locally), `id`, `harness`, `state`, `lifecycle`, `activity`, `managed`, `location_keys` and `capabilities`. It can include `waiting`, `run_id`, `viewers` and `prompt`.

- `state` describes the process. `lifecycle` is `live`, `concluded`, `crashed` or `dormant`. A completed or failed task can report `lifecycle:"concluded"` while the agent remains `state:"live"`. Check the saved result for success.
- `viewers` counts verified native terminal clients, not Web connections. An empty `location_keys` doesn't mean the agent stopped.
- For a managed Session, `location_keys` lists distinct verified concrete Location attachments. `GET /sessions`, `ax list --json` and inspection can also return `preferred_location_key`, an opaque member of that list. The first verified Location attachment sets the preference. Only an explicit preference change replaces it (never auto-moving between clients). A Location filter can select another `location_key` without changing the preference. If the preferred Location is unavailable, the field is omitted. Use these keys for discovery only, not to address a client.
- `GET /sessions`, inspection, `ax list --json` and the relevant `panes[].session` in a Location layout (`GET /targets/layout`) report `"observed_only":true` for display-only evidence. This includes a verified OMP journal association and a live managed generation whose current conversation cannot be confirmed. The latter uses `proc-run-…` instead of a Session ID, with no inferred turn activity or capabilities. The flag is omitted otherwise. Neither its absence, `state:"live"` nor a Location proves you can send input, interrupt, stop or open a terminal.

**Prefer Location.** On a writable server, `POST /sessions/{id}/move` with the full local managed Session ID. Use the current inspection `run_id` (inventory: `managed_run_id`) and the exact live `locations` entry whose `key` is in that run’s `location_keys`. Replace the example values:

```json
{"preference_only":true,"run_id":"RUN","destination":{"instance":"INSTANCE","session_id":"PARENT","window_id":"CHILD"}}
```

Both `preference_only:true` and a nonempty `run_id` are required together. A parent alone, a peer, an unattached Location or a different run won’t work. For a headless run or a new attachment, first run `ax attach ID` in the desired terminal, leave it attached and refresh inventory. Success returns `ok:true` and `location`. Only the display preference changes. This does not visit, create, focus, move or modify a client. On error, refresh and inspect again; never retry without the pin. For **Move to Location** on an unmanaged Session, omit both fields. Live native panes cannot cross Clients.

**Native controls.** `POST /sessions/{id}/focus` and MCP `ax_focus_session` refuse managed Sessions. Use the Session terminal, not a client’s pane. Location discovery and read-only layout inspection remain separate from control. `POST /locations/focus` and `/locations/action` reject native focus or changes affecting a managed client’s concrete Location, including rename, reorder, move, swap and close. A parent containing one cannot be renamed or closed. Creating an empty Location doesn’t attach a client.

A managed client cannot supply `/targets/pane-stream` or `/locations/terminal`. A tmux window containing one cannot be streamed as a whole, even by naming a neighboring shell. Whole-layout actions such as split, resize and close are blocked, too. An independently verified unmanaged pane can still support exact-pane operations, such as a shell stream. Never fall back to another pane or a peer’s native controls.

**Remote Locations.** `POST /api/v1/locations` and `POST /api/v1/locations/action` accept an optional `"host"` field (`"local"` or a configured Relay or SSH peer name) to create or edit Locations (`rename`, `close`, `move`, `swap`, `left`, `right`) on a 1-hop peer:

```json
{"host":"devbox","mux":"tmux","name":"release"}
```

Remote Location mutations require caller `location:write` and `remote:write`, an upgraded peer advertising remote Location support, and allowance under the receiving peer's `[peer_policy]` (`location:write` and `allow_remote_locations = true`). Multi-hop Location instances are rejected (`400`). Policy denial returns HTTP `403`, and an offline or unverified peer returns HTTP `503`.

Inspect again after a restart, a reconnect or a conversation change such as `/new`. Stop on a mismatch. Capabilities describe this connection at inspection time (reflecting the caller's effective scopes, including `session:interact`, `metadata:write` for `draft`, and `remote:write` on peers). They don't lock the run. Require an explicit `true` for each operation:

| HTTP capability | What to enable |
| --- | --- |
| `turns`, `events` | Recent history and the per-Session stream, respectively. `GET /events` at the API root tracks inventory instead. |
| `history_pages` | Forward history pages for [gap repair](#repair-a-gap). A recent preview alone doesn't imply this. |
| `send`, `interrupt` | Submit a prompt or interrupt the agent. Neither implies resume. |
| `run_input` | [Pin a submit or interrupt](#pin-input-to-a-run) to the inspected local managed run. Also require the action's own flag. |
| `stage`, `draft` | Type into the shared native prompt without Enter, or edit a gateway draft, respectively. |
| `respond`, `terminal` | Answer a verified permission request, or open an interactive terminal, respectively. |

`ax inspect ID --json` and MCP `ax_inspect_session` with `{"id":"HOST/ID"}` use the same identity model. Use HTTP inspection for HTTP capabilities, not the result from another transport or account.

### Client history

Authenticated `GET /sessions`, inventory SSE and MCP `ax_list_sessions` can include `client_history` on local Session rows. This is saved history, not live inspection. `client_count` covers all distinct clients. `clients` contains the last 32 entries in registry order (`kind`, opaque `id`, **not** sorted by activity); `truncated: true` means more exist. `last_visit` and `last_interaction` independently carry `kind`, `id`, `type` and `at` when known. No PID, native address, run or connection state is included. Updates can lag. Do not poll inspection for every Session; inspect one exact local ID for current counts. Older servers and peer rows may have no history.

`labels` in inventory include the case-sensitive `project=NAME` label. On a writable current server, `PATCH /sessions/ID?host=local` with `{"exact_local":true,"add_labels":["project=lab:software"]}` replaces just that project. Send `project=` to clear. Exact mode rejects peer keys, pane handles, aliases and prefixes. Older servers can reject the field; do not retry without the guard. MCP `ax_update_metadata` uses the existing label edit syntax. Projects and client IDs are filters, never addresses.

On the broker host, `ax inspect ID --json` and local inspection responses can include `client_registry`. Use the full Session ID. This is automatic for managed Sessions on macOS and Linux. The history belongs to the local harness and Session ID, not a run or Location. A stopped Session must still be discoverable. Peer reports and older supervisors don't provide it. An absent registry means **unknown**; reattaching won't upgrade a running supervisor.

- `client_count` counts distinct logical clients recorded over the Session lifetime. `clients` lists opaque `id`, transport `kind` and `connected`. Inspection omits `pid` and native `location` from both client records and events, including `creator`. The separate Location list and preference do not map these IDs to terminals. Clients are metadata, not handles for controlling other connections.
- `connected_count` counts distinct clients with an open viewer now, including Web terminals. Multiple connections from one client count once. `unknown_connections`, when present, counts streams without an identity. One-shot sends don't keep a connection open. `viewers` remains the separate verified native viewer count.
- `creator` is the first recorded managed launcher when known, not proof of authorship. Events carry `id`, `kind`, `type`, `at` (UTC) and `run_id`.
- With the current supervisor, only a successful terminal stream join records `last_visit`. An explicit Rex launch that joins counts even if the app later denies the tab switch. Focus acknowledgement and `POST /sessions/{id}/visit` (last opened) are separate from broker history. Discovering a Location, revealing it with `L` or changing its preference does not count.
- `last_interaction` records only accepted `input`, `stage`, `send` or `interrupt`. A join, read, poll, resize, scroll, terminal reply or rejected input doesn’t change it.

AgentSwitch keeps the client list and latest events under `$XDG_STATE_HOME/ax/clients` (default `~/.local/state/ax/clients`), not prompt text, keystrokes or credentials. Viewer edits are saved in batches, so an abrupt crash can lose recent activity. Tracking doesn't grant access or change capabilities. If details are missing, check the host and full ID; [upgrade the supervisor](README.md#attach-and-detach) only when it is safe to resume.

### Client attribution

On the agent host, use `ax inspect ID --json | jq '.client_registry'` for a managed Session. These hints are neither authenticated identities nor delivery receipts.

- CLI calls from the same parent shell normally share an ID. MCP and ACP identify the bridge process. A physical terminal viewer has its own identity, separate from the client that requested a launch.
- Web generates a random ID per browser storage area, separate from login and request IDs. Clearing site data or losing storage can change it. Web sends it on writes as `X-AX-Web-Client` (32 lowercase hexadecimal characters), on terminal WebSocket upgrades as `ax_client`, and on `/targets/action` layout controls as `client_id`. The registry stores a digest, not the browser value. Never use a secret or personal identifier here. Other HTTP clients can omit it; missing or malformed values group under `http`.
- Updated SSH and relay peers can forward the client reference. Older builds and custom transports may show only a transport or local client, or no record. Update both ends and start a new managed run to get full support.

## Follow one conversation

After matching the inspected host and ID, read the recent turns. If `capabilities.events` is true, open one authenticated `GET /sessions/{id}/events` stream for the conversation in view. A successful stream uses `text/event-stream`. Press Ctrl-C to stop listening, not the agent:

```bash
session_api turns -G --data-urlencode tools=summary | jq '.turns[]? | {Role, Text, Time, trace}'
session_api events -N -H 'Accept: text/event-stream'
```

Listen for named events. Parse each `data` payload as JSON. `session_id` is the host-qualified key for a peer. Ignore late events from the previous selection or run.

| Event | Payload and client action |
| --- | --- |
| `snapshot`, `turns.changed` | `{session_id, run_id?, cursor, turns, truncated}`. **Replace** the displayed tail; don't append the array. Tool details are summaries. If truncated, fetch a larger window from `/turns` as needed. |
| `live` | `{session_id, run_id, revision, time, phase, text?, tool?, error?}`. Replace the provisional assistant text with the **cumulative** `text`, not a delta. Show the tool name separately. Discard provisional content when saved history catches up or the run changes. |
| `status` | `{session_id, run_id?, cursor, phase, tool?, error?}`. Phases: `working`, `tool`, `waiting`, `error`, `idle`. Show a question or provider failure when reported. Idle alone doesn't prove the task succeeded. |
| `reset` | `{session_id, run_id?, reason}`. Clear the saved SSE ID and provisional state. On `history_gap`, replace the tail with the next snapshot and [repair gaps](#repair-a-gap) separately. On `unavailable`, the stream closes. Reinspect before reconnecting. |

Save the SSE `id` only after applying a `snapshot` or `turns.changed`. Reconnect to the same Session and run with `Last-Event-ID` or a URL-encoded `cursor` query value; the header wins. This opaque cursor tracks saved history, not intermediate text or every tool call. Don't reuse it as a CLI cursor, a draft version or a run ID. Close the old stream and clear the cursor on Session or run change. Back off after disconnects and sign in again if necessary.

`GET /sessions/{id}/turns` is the source of saved conversation history. It returns a recent window (default `limit=30`), **not** a forward page. HTTP turn fields include `Role`, `Text`, `Time` and optional `trace`; CLI JSON uses lowercase `role` and `text`. Request `tools=summary` for compact traces or `tools=0` to omit tools. A `screen` is terminal output, never an assistant turn. If there's no live feed, use history. A client can revalidate the window with `If-None-Match` and its ETag instead of repeatedly downloading it. Don't reconstruct a missing answer from screen bytes.

### Native live updates

Supported managed launches on macOS and Linux enable native progress **by default**. The integrations report to the local supervisor without starting background network connections. To opt out, set `AX_AGENT_FEED=0` when starting the run on the agent host. For example, with Oh My Pi installed:

```bash
AX_AGENT_FEED=0 ax omp
```

Opting out doesn't hide saved history or disable normal activity detection. Opening a viewer or changing a gateway variable later doesn't change an existing run. Leave the variable unset on the next launch to restore the default.

- Pi and Oh My Pi use AgentSwitch's launch extensions. OpenCode v2 needs its local TUI plugin. AgentSwitch can load it for the launch; if existing plugin settings prevent that, `ax hook install opencode` installs it for the user. It won't replace a different existing plugin. These integrations can report visible assistant text, tool names and provider failure categories.
- For Claude Code, `ax hook install claude` adds hooks to Claude settings. With the feed enabled, these report top-level activity, waiting and completion, not partial replies.
- Other harnesses, older runs and peers without feed support still use saved history. Update the agent host and any connector and gateway before expecting live details over SSH or relay.

Live text is a bounded preview. Intermediate updates may be skipped. The feed doesn't include hidden reasoning, tool arguments or raw provider error bodies. Treat displayed text as sensitive. For a provider error, check credentials, quota or service availability in the native harness before retrying.

### Repair a gap

If several saved histories claim the same Session ID, AgentSwitch refuses exact history reads even when the picker shows only one row. Check `ax config stores` on the owning host, select the correct source, then inspect again before paging or replaying events.

`capabilities.history_pages` advertises readable, indexed local history from built-in readers. Peers don't advertise paging, even when an explicit page request works. If support is unknown, use `/turns` without `after` when available and mark the history incomplete. External harness adapters provide previews only.

For a complete conversation after `reset` or a long disconnect, rebuild from the beginning. `GET /sessions/{id}/turns?after=0&limit=100` opts into **forward** pages with `session_id`, `turns`, `cursor` and `more`. Use each opaque page cursor as the next `after`, never the SSE ID. The page limit is 1–500; a short page can still have `more:true`. This projection includes saved user, assistant and error turns and tool summaries, not a raw transcript export.

```bash
history_pages() (
  set -o pipefail
  after=0 key=$ID
  if [[ $HOST != local ]]; then key=$HOST/$ID; fi
  session_api inspect | jq -e --arg key "$key" '
    .key == $key and .capabilities.history_pages == true' >/dev/null || return 1
  saved=$(mktemp) || return 1
  trap 'rm -f "$saved"' EXIT
  while :; do
    page=$(session_api turns -G --data-urlencode limit=100 --data-urlencode "after=$after") || return 1
    jq -e --arg key "$key" --arg after "$after" '
      .session_id == $key and (.more | type == "boolean")
      and (.cursor | type == "string" and length > 0) and (.turns | type == "array")
      and (.more == false or ((.turns | length > 0) and .cursor != $after))
    ' <<<"$page" >/dev/null || return 1
    jq -c '.turns[]' <<<"$page" >>"$saved" || return 1
    jq -e '.more' <<<"$page" >/dev/null || break
    after=$(jq -r '.cursor' <<<"$page") || return 1
  done
  cat "$saved"
)
history_pages
```

Only replace history after a successful rebuild for the same Session. A changed prefix or managed run can invalidate a page cursor (`409 history_changed`): discard partial pages, reinspect and start at `after=0`. An older server may ignore `after` and return a tail without `more` or `cursor`. An older relay may refuse recovery. In either case, label the view incomplete and update the affected components instead of treating the last 500 turns as the whole conversation. `ax read --trace` cannot be combined with `--since`.

## JavaScript SDK

Use the ESM package `@agentswitch/sdk` with Node.js 22+ or a same-origin browser client. The [README walkthrough](README.md#watch-a-session-with-the-javascript-sdk) packs the local source, installs the tarball in a separate directory and copies [session-watch.mjs](examples/session-watch.mjs) there. It doesn't require the Web UI or a registry download.

With `ax serve --read-only --no-ui` running, export `AX_URL` as the server **origin** (default `http://127.0.0.1:7742`, without `/api/v1`) and `AX_TOKEN` as the server's bearer token in a private shell. The SDK uses bearer authentication, not Web login cookies. Never embed a token in a browser bundle or URL. From the temporary directory printed by the walkthrough:

```bash
node examples/session-watch.mjs local "${ID:?set ID}" --once
```

`--once` reads up to 20 recent turns with a ten-second timeout. Omit it to watch. The watcher refreshes the recent window after a reset or network disconnect and polls if events aren't advertised. It doesn't rebuild full history. Diagnostics go to stderr. If it exits on an error, check credentials, the host and ID before restarting.

For your own Node script, export `HOST` (`local` or a configured peer name) and `ID` (unqualified), along with `AX_URL` and `AX_TOKEN`. Save this as `inspect.mjs` beside the installed package's `node_modules` and run `node inspect.mjs`:

```js
import { createSessionClient } from "@agentswitch/sdk";

const { AX_URL: baseURL, AX_TOKEN: token, HOST: host, ID: id } = process.env;
const client = createSessionClient({ baseURL, token });
await client.contract(); // rejects unsupported versions
const session = { host, id };
const info = await client.inspect(session);
if (info.capabilities.turns === true) {
  const tail = await client.recent(session, { limit: 20 });
  console.log(tail.id, tail.turns?.length ?? 0, "recent turns");
}
if (info.capabilities.history_pages === true) {
  const page = await client.turns(session, { after: "0", limit: 100 });
  console.log(page.turns.length, page.more ? "more pages" : "last page");
}
```

`createSessionClient` also accepts a `fetch` implementation. Methods return the HTTP objects. `client.sessions()` returns inventory. `recent()` returns a tail (`id`, `turns`; default limit 30). `turns()` returns **forward pages only**, starting at `after: "0"` with default limit 100. Pass `page.cursor` as the next `after` while `page.more` is true.

Use `client.sessions({ archived: true })` to include archived rows. Import `sessionProject` and `preferredTarget` from `@agentswitch/sdk` (wire helper name preserved); `sessionProject(row)` returns the name or `""`, and `preferredTarget(row, snapshot.locations)` returns the exact live managed concrete Location or `null`. Use `row.client_history` for filters and `info.client_registry` for inspection. For a saved local Session on a writable server, `await client.setProject({ host: "local", id }, "lab:software")` returns `{ok:true}`. Pass `""` to clear. Refresh inventory after editing or if the outcome is uncertain.

For a third-party frontend, use `client.hosts()`, `client.locations()` and `client.sessions()` for authorized inventory. Use `client.querySchema()`, `client.completeQuery(text, {cursor})`, `client.queryStatements(text, {cursor})`, `client.query(text, {localOnly: true})` (or `{host: "devbox"}`) and `for await (const page of client.queryPages(text, {pageSize: 50}))` for [AXQL](#query-with-axql). All accept `signal`. Only `client.confirmQuery(originalPreview)` can apply a reviewed SDK write (archive, metadata, create, place or local record removal). See [SDK usage](internal/serve/ui/js/README.md#queries-and-public-inventory). Copy [query-inventory.mjs](examples/query-inventory.mjs) beside the installed package and run `node query-inventory.mjs` with the read-only credentials above. It reports counts without printing private inventory.

If `events` is advertised, iterate `client.events(session, {cursor, signal})` with `for await` to receive `{event, id, data}`. Use an `AbortSignal` to stop. The SDK doesn't reconnect for you. Reinspect, then [resume with the last applied SSE ID](#follow-one-conversation), not `page.cursor`.

For an intentional write, use `await client.send(session, text, {inspection: info, requestID: crypto.randomUUID()})`. Pass the **original object** from a fresh `inspect()` by that client for the same local managed run, not a copy. Require `send` and `run_input`. The SDK generates a request ID if omitted, pins the run and never retries. On `SessionError`, check `code`, `httpStatus` when available and, for sends, `requestID` and `delivery`. Aborting with `signal` doesn't undo input. [Reconcile the outcome](#pin-input-to-a-run) before acting again.

To interrupt a live local managed run, require `interrupt` and `run_input` on a fresh inspection and use `await client.interrupt(session, {inspection: info})`. The same request ID and recovery rules apply. Interrupt affects all clients.

## Edit a draft without typing into the agent

Both `GET` and `PUT /sessions/{id}/draft` require same-origin, authenticated **write** access. The draft belongs to one gateway identity and host/Session pair. Clients sharing credentials may share that text. Attachment selections stay local. A draft isn't a transcript entry or the prompt visible in a terminal.

```bash
# On a test Session, write only if the draft is empty and unchanged.
draft=$(session_api draft) &&
  edit=$(jq -ce 'select(.text == "") | {version, text:"Check the test results"}' <<<"$draft") &&
  session_api draft -X PUT --json "$edit"
```

Initially `{"version":0,"text":""}`. PUT both fields with the version you read and at most 64 KiB of UTF-8 text. A successful write returns the incremented document. Clear with the current version and `text:""`. On `409`, the response is the current document. Keep your unsent edit, compare the two and let the user merge or choose before writing again. Never retry with the new version automatically, even when clearing after a send. A reconnect must not submit a draft.

The gateway stores text under `$XDG_STATE_HOME/ax/drafts/` (default `~/.local/state/ax/drafts/`), not on the remote agent host. Protect it like a transcript. In a browser, pin the current login with `X-AX-Draft-Scope` from `/health` → `identity.draft_scope` on draft requests and sends. On account change, stop syncing and don't copy the previous user's text to the new account.

**Stage** only at the user's request and with `capabilities.stage` and terminal access. This writes real input visible to every terminal viewer without pressing Enter. Check the native prompt for existing text first. Use `POST /sessions/{id}/send`, replacing `RUN` with the inspected `run_id` and `UUID` with a fresh request UUID:

```json
{"text":"Check the test results","enter":false,"run_id":"RUN","request_id":"UUID"}
```

Use a nonempty single line of at most 64 KiB without control characters. No interrupt or resume. A peer must support run-pinned staging. If the run changed or the peer lacks support, don't retry without the pin. Check the terminal before attempting any further input.

MCP `ax_send_message` accepts the staging fields above plus `id` when that server advertises the capability. Check `tools/list` for `run_id`. CLI `ax send ID --no-enter -- TEXT` also edits the native prompt but doesn't take a run pin or sync the Web draft.

## Start, send and stop

When a managed harness uses bracketed paste, AX rejects a message containing the literal paste terminator (`ESC [ 2 0 1 ~`) before writing any text or sending Enter. The existing draft stays intact.

A `managed_launch_id` identifies the initial workspace handoff, not a permanent alias. Refresh the inventory after launch and inspect the native Session ID and `managed_run_id` before writing. A terminal request to resume stopped history only joins the run that request started. If another client wins the race, inspect the current run and make a new, explicit attach request. Older peers may not support this operation.

Use a writable server and a harness already installed and signed in on the destination host. These are **separate actions**, not a sequence to run unattended.

- **Start**: `POST /sessions` with `{"harness":"codex","dir":"/path/to/project"}`. Replace the directory with an existing absolute path on that host. For a peer, include `"host":"devbox"` in the body. A `201` response includes `id`, `harness` and `dir`. Reconcile with the live list: some harnesses assign their own IDs. Don't relaunch on a lost response. On macOS and Linux a managed agent can run without a Client; omit `target` and `location`. A shell or explicit concrete Location needs a Client.
- **Resume**: `POST /sessions/{id}/resume` with `{"no_focus":true}` for stopped, resumable history. For an already live managed Session this ensures liveness without attaching or steering a client. Don’t specify a resume destination on a live run. A request to focus it is refused. If a writer is open but unverified, return to the original terminal rather than launching again. Inspect the new run before sending. Resuming saved turns can't recover in-flight work.
- **Ask**: `POST /sessions/{id}/send` defaults to `enter:true` and `resume_if_stopped:false`. Omitting `run_id` addresses the Session, not a particular run. Prefer [pinned input](#pin-input-to-a-run) when the run matters.
- **Interrupt**: requires `capabilities.interrupt`. This affects everyone on the run. Don't interrupt to disconnect a viewer.
- **Answer a pending prompt**: use `POST /sessions/{id}/respond` only for a verified active request where supported. Don't send guessed keys, toggle `/permissions` or interpret a waiting indicator as approval.
- **Change approval mode**: Before a managed restart, confirm saved, idle history and preserve unsent text. The supervisor checks foreground PTY readiness, drafts, feed activity and the input sequence at stop time. Concurrent input or missing guard support aborts the restart. Never retry a refusal as an unconditional stop. OMP also requires an empty editor and requests `always-ask` for `off`; `on` requests YOLO. A replacement run doesn’t respawn terminals or transfer clients. Inspect again and explicitly rejoin the verified new run. The Session-scoped `POST /sessions/{id}/permissions` accepts `{"mode":"off"}`. An explicit empty `run_id` requires local history without a managed owner.
- **Join the native terminal**: for a managed Session with `capabilities.terminal`, open the Session WebSocket at `/sessions/{id}/terminal?managed=1&managed_run_id=RUN` with the current inventory `managed_run_id` and append `&host=NAME` for a peer. Don't add pane, Location or resume options. Viewers share input. Closing the socket detaches only that viewer.
- **Stop**: `DELETE /sessions/{id}` stops the agent for all viewers. Inspection has no `stop` capability. Verify the current owner and explicit authorization separately. Never stop an observation-only Session. Closing an event stream, browser or `ax serve` does not stop a managed agent.

**Stop or change permissions for one managed run.** Use a writable gateway and an updated owning host. After checking the full Session ID, host and current `run_id`, send `POST /sessions/{id}/run-control` with `Content-Type: application/json`. For a peer, append `?host=NAME`. Replace `RUN` with the inspected generation in **one** of these bodies:

- `{"action":"permissions","mode":"off","run_id":"RUN"}` (or `"mode":"on"`)
- `{"action":"stop","run_id":"RUN"}` (stops the run for everyone)

Success returns `{"ok":true,"run_id":"RUN"}` for the run acted on, not its replacement. On a changed run, lost response or unsupported operation, inspect again. Never retry as a Session-scoped operation: an unpinned request can affect a replacement run.

### Pin input to a run

Use a writable server and a verified **local managed** Session. Set `HOST=local`, check the full `ID` against the list and run `session_api inspect`. Set `RUN` to the `run_id` you reviewed. Check that the native prompt is empty and ready, and coordinate with other writers. This example uses `uuidgen` and sends **one real prompt** only if the same run still advertises both flags:

```bash
[[ $HOST == local ]] &&
  inspection=$(session_api inspect) &&
  request=$(uuidgen) &&
  body=$(jq -ce --arg id "$ID" --arg run "${RUN:?set RUN}" --arg request "$request" '
    select(.key == $id and .id == $id and .host == "" and .managed == true
      and .state == "live" and .run_id == $run and .observed_only != true
      and .activity == "idle" and (.waiting | not)
      and .capabilities.send == true and .capabilities.run_input == true) |
    {text:"Summarize the last result. Do not run commands.", enter:true,
     run_id:$run, request_id:$request}' <<<"$inspection") &&
  session_api send --json "$body"
```

Pinned text requires explicit `enter:true`. For an authorized interrupt instead, require `interrupt` and `run_input`, then send `{"interrupt":true,"run_id":"RUN","request_id":"UUID"}` with the reviewed run and a fresh UUID. Don't include text or request resume. Neither pinned action falls back to another run, peer or pane. Both use ordinary write permission, even with `--no-terminal`. [Staging](#edit-a-draft-without-typing-into-the-agent) requires terminal access. MCP's `run_id` on `ax_send_message` is for staging only.

On success, check `ok:true`, the echoed `request_id` if supplied and `delivery`. Use `code` and `delivery` on errors, not a match against the human-readable `error`:

| `delivery` | What to do |
| --- | --- |
| `submitted` | Input was dispatched. Verify the saved user turn and the assistant reply separately. |
| `interrupted` | An interrupt was dispatched. Check the run before assuming work stopped. |
| `staged` | On success, text was entered without Enter. On `409 text_staged`, some input may already be present. Inspect the native prompt before typing or submitting anything else. |
| `rejected` | On a stale pin (`409 run_changed`), inspect again and verify the owner. A pinned submit or interrupt to a peer returns `400 invalid_input`. Never retry without the pin. |
| `unknown` | An acknowledgement was lost or inconsistent (`409 delivery_unknown`). Check the prompt and saved turns; don't replay the request. |

Use a fresh nonzero request UUID for each intentional action. Staging requires one. The same server remembers success, staged text and uncertain delivery for five minutes. An identical request with the same UUID returns the remembered outcome; different input under that UUID returns `400 invalid_input`. This isn't a durable exactly-once guarantee. After a timeout, disconnect or missing receipt, treat delivery as unknown. Replacing the UUID and retrying can submit twice.

## Answer a permission request

Off by default. Set `AX_OPENCODE_RESPOND=1` in the AgentSwitch process handling inspection and replies (for example `AX_OPENCODE_RESPOND=1 ax serve`). This requires a **local managed OpenCode v2** Session and its matching loopback service registration at `$XDG_STATE_HOME/opencode/service.json` (default `~/.local/state/opencode/service.json`). OpenCode owns that registration. Other harnesses and peers require the native UI. Read-only clients don't get a challenge.

The active OpenCode TUI must report this Session through its AgentSwitch plugin, and exactly one permission request must be pending. If either check fails, answer directly in OpenCode. This opt-in is independent of `AX_AGENT_FEED`.

1. Check `capabilities.respond` and `prompt.kind == "permission"` in the same fresh inspection. Show `prompt.action`, `prompt.resources` and `prompt.choices` to the user. Never auto-approve.
2. For an explicit decision, `POST /sessions/{id}/respond` with the current `run_id`, `prompt.id` as `prompt_id`, `prompt.challenge` as `challenge`, and the selected `choice`: `once` permits this request only; `reject` declines it. No persistent grant or permission-mode change.
3. Check `{ok:true, run_id, prompt_id, choice}` against the request. A stale or unsupported request returns 409 with `code:"prompt_changed"`. On 409 with `code:"delivery_unknown"` or a timeout, inspect again without automatically answering a replacement prompt.

For example, to **reject** one request, replace `RUN`, `PROMPT` and `CHALLENGE` with the values shown for the reviewed request:

```json
{"run_id":"RUN","prompt_id":"PROMPT","challenge":"CHALLENGE","choice":"reject"}
```

Or use the CLI. Set `KEY` to the full local Session ID:

```bash
AX_OPENCODE_RESPOND=1 ax inspect "${KEY:?set KEY}" --json
```

After reviewing that inspection, set `RUN`, `PROMPT` and `CHALLENGE` from it:

```bash
AX_OPENCODE_RESPOND=1 ax respond "$KEY" --run-id "${RUN:?}" \
  --prompt-id "${PROMPT:?}" --challenge "${CHALLENGE:?}" --choice reject --json
```

MCP `ax_respond` takes the HTTP fields plus `id` and is exposed when `session:interact` is granted (hidden under `ax mcp --read-only` or scopes omitting `session:interact`). Check `tools/list` first.

## Connect an ACP editor

Use a trusted Agent Client Protocol v1 client on the agent host, under the same account. It can read the conversation and submit shared input. No HTTP listener or token is involved. Run `ax list --json` and `ax inspect ID --json`. Verify the full **local** ID, directory, harness and current run. Use an idle managed Session with readable saved turns, no pending prompt and no other writers.

For a one-shot request with [acpx](https://github.com/openclaw/acpx/blob/main/docs/custom-agents.md) installed, work in the Session's project directory. Set `ID` to the verified full ID, not a title or arbitrary command string. The harness must save native history and report a fresh turn-end signal. **Only run this on explicit request**: it sends a real prompt to the shared agent. Leave automatic prompt retries off.

```bash
acpx --agent "ax acp ${ID:?set ID}" exec "Summarize the last result. Do not run commands."
```

Configure the client to launch `ax acp ID` over stdin and stdout. For example, in [Zed's custom agent settings](https://zed.dev/docs/ai/external-agents#custom-agents), choose **External Agents > Add Agent > Add Custom Agent**. Merge this entry into `agent_servers`, replace `ID` with the full local Session ID and make sure the editor can find `ax`. Use a project without forwarded MCP servers.

```json
{
  "agent_servers": {
    "AgentSwitch": {"type":"custom", "command":"ax", "args":["acp", "ID"]}
  }
}
```

1. Send `initialize` with `protocolVersion: 1` and `clientCapabilities: {}`. Use `session/new` to connect without replay, or `session/load` with `sessionId` set to the same ID to replay saved user and assistant text. Pass the project's absolute `cwd` and `mcpServers: []` to either. Neither launches, resumes nor changes the agent's directory.
2. Use the `sessionId` from `session/new` or the ID you loaded. Submit one plain text prompt at a time with `session/prompt`, without slash commands, shell escapes or attachments. The bridge waits for a matching saved user turn before forwarding assistant text via `session/update`. `end_turn` also requires a fresh native completion signal. Idle alone isn't enough. Handle questions and permissions in the native harness.
3. Send `session/cancel` as a notification with the same `sessionId` only for the active prompt. An interrupt affects everyone on that run. A `cancelled` result doesn't prove the agent stopped. To disconnect without interrupting, close the client connection.

If input or completion is uncertain, don't replay the prompt. Check `ax inspect ID --json`, `ax read ID` and the native prompt. A changed run needs a new bridge after verification. For stopped, remote or observation-only Sessions, use the original host and harness rather than asking the bridge to start a replacement.

## Restore a Rex viewer

In a local Rex terminal on macOS or Linux, run `ax inspect ID --json` and verify a live managed Session. Open a foreground viewer directly from the shell in the intended directory, not inside another terminal multiplexer, SSH or a long-running wrapper. For example, `ax attach ID` joins a live Session but can resume stopped history, so use it only if that's acceptable.

A verified direct viewer in Rex or Tern (`TERM_PROGRAM=rex` or `tern`) reports [Program Status](https://www.superlogical.com/rex/docs/build/program-status.md) (OSC 7501) without a token or AgentSwitch setting. Status reflects available feed or hook signals (`idle`, `working`, `blocked`, `done`, `error`), not text scraped from the screen. It doesn't grant input or confirm an answer.

Terminal status keeps `id=ax`. The `app` field can identify the verified built-in harness; custom commands use `ax`. Neither field identifies a Session. For reuse, verify the connected client and run with `ax inspect ID --json`. A native Tern chat registers as a client without resizing the harness terminal.

Automatic restore is separate. [Program Resume](https://www.superlogical.com/rex/docs/build/program-resume.md) (OSC 7577) requires a valid terminal-supplied `OSC7577_TOKEN` and host trust. Don't set, print or copy the token. A report offers only `ax __ax_view ID RUN`, pinned to the Session and run. It's not a command to paste into a shell. It never asks Rex to rerun the harness, repeat the launch command or call unpinned `ax attach`.

Rex has no built-in AgentSwitch trust rule. For automatic viewer restoration after a **Rex Server restart**, opt in on the server in Rex's `init.lua`. For UUID Session IDs, narrow `dir` to a directory you trust (including its subdirectories):

```lua
rex.set("resume.trust.ax", {
  command = { "ax", "__ax_view", rex.match.uuid, rex.match.id },
  dir = "~/code",
})
```

For OpenCode `ses_…` IDs, use a separate rule name such as `resume.trust.ax_opencode` with `rex.match.id` in place of `rex.match.uuid`. Keep the run argument and directory restriction. Review [Rex's resume rules](https://www.superlogical.com/rex/docs/customize/resume-rules.md), run `rex config check` and only then `rex config reload`. AgentSwitch doesn't edit these rules. Keep `ax` on the restored shell's `PATH` under the same account and state directory.

`Ctrl+]` detaches and clears the viewer's reports. Terminal loss is different: the viewer leaves the resume record for Rex. If Rex returns to a shell or the viewer refuses to reconnect, check the trust rule, working directory and `ax list --json`. Compare `ax inspect ID --json` with the original Session and run before opening a viewer manually. A stopped supervisor or host reboot ends that run. Resuming saved history is a separate decision.

## Script a Session

With `ax`, jq and an installed harness, start in the project directory or skip the first command to reuse a Session:

```bash
ax new --detach --dir "$PWD" --json codex
ax list --federated --json | jq '.sessions[]? | {id,harness,dir,state,activity}'
```

Set `KEY` to the verified live ID, including `host/` for a peer. Check `ax inspect "$KEY" --json` for the current run, `capabilities.send` and any pending request. Confirm the agent is ready. Record the numeric cursor **before** sending. The second inspection checks the key and input route again, but doesn't lock the run.

```bash
before=$(ax read "${KEY:?set KEY}" | jq -er '.cursor') &&
  ax inspect "$KEY" --json | jq -e --arg key "$KEY" '
    .key == $key and .observed_only != true and .capabilities.send == true and (.waiting | not)
  ' >/dev/null &&
  ax send "$KEY" -- 'Summarize the last test result. Do not run commands.'
```

If inspection fails or input is unavailable, stop. After sending, repeat only the read with the same cursor:

```bash
ax read "$KEY" --since "${before:?missing pre-send cursor}"
```

Don't apply `--limit` when catching up. It can hide a fast reply behind later output. `ax attach "$KEY"` joins the running agent; Ctrl+] detaches. After an intentional stop, `ax attach --detach "$KEY"` can resume saved history. Recheck the ID and run first if ownership is unclear.

## Query with AXQL

Use `POST /api/v1/query` or MCP `ax_query` for one SQLite `SELECT` over an authorized AX snapshot. `WITH`, subqueries, joins, JSON functions, `UNION`, aggregates and windows work alongside AXQL extensions such as `ILIKE`, `AGO`, `MAX_BY` and `QUALIFY`. Discover sources, AX functions and limits with `GET /api/v1/query/schema` or MCP `ax_query_schema`. The catalog is not a list of every SQLite function. SQL access does not grant database administration or arbitrary writes. Only the AXQL actions advertised for this caller can be previewed and confirmed.

```json
{"query":"WITH active AS (SELECT harness FROM sessions WHERE live) SELECT harness, COUNT(*) AS n FROM active GROUP BY harness ORDER BY n DESC, harness","local_only":true,"page_size":50}
```

SQLite can return duplicate column names. Read cells by position or give each column a unique alias before converting a row to an object. For renamed fields see [migrating AXQL queries](AXQL.md#migrating-pre-release-queries-and-nomenclature).

**Find recent prompts or messages.** Check `GET /api/v1/query/schema` for `session_activity`, `messages`, and `transcript:read` before requesting transcript history. Read-only mode grants only `read`. Even a count or `EXISTS` test over either source requires `transcript:read`. The whole query stays local unless `"host"` selects one upgraded peer:

```json
{"query":"SELECT id, name, last_user_timestamp, last_user_origin, last_user_message FROM session_activity WHERE last_user_timestamp IS NOT NULL ORDER BY last_user_timestamp DESC LIMIT 20","local_only":true}
```

```json
{"query":"SELECT s.id, s.name, m.timestamp, m.seq, m.content FROM messages AS m INNER JOIN sessions AS s ON m.session_id = s.id WHERE m.role = 'user' QUALIFY ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC) = 1 ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC LIMIT 20","local_only":true}
```

**Joined Locations, detached Sessions, views, and aggregates:**

```json
{"query":"SELECT s.id, s.harness, l.mux, l.path, sl.preferred FROM sessions AS s INNER JOIN session_locations AS sl ON s.id = sl.session_id INNER JOIN locations AS l ON sl.location_id = l.id WHERE s.live = true ORDER BY s.id ASC, l.path ASC LIMIT 50","local_only":true}
```

```json
{"query":"SELECT harness, COUNT(*) AS sessions, AVG(context_pct) AS avg_ctx_pct, MAX_BY(id, updated_timestamp) AS latest_id FROM sessions WHERE live = true GROUP BY harness ORDER BY sessions DESC","local_only":true}
```

Each AXQL source has one `id`. Session IDs stay unchanged locally and include `host/` on peer reads. Join `messages.session_id` and `session_locations.session_id` to `sessions.id`; join `session_locations.location_id`, `sessions.location_id` and `sessions.preferred_location_id` to `locations.id`. The views `session_activity`, `location_occupancy` and `host_summary` use the same `id` as `sessions`, `locations` and `hosts`, respectively. Use the same host-qualified ID for a remote `UPDATE` as for `SELECT`: `UPDATE sessions SET group='x' ON 'box' WHERE id='box/peer-stop-1'`. A filter alone never routes a write. Check the preview before confirming. Remote writes and transcript queries require matching AXQL schemas on the gateway and peer; upgrade both before retrying.

Use **`session_keys[i]`** only when returned for a proven Session owner (`sessions`, `messages`, `session_activity` or `session_locations`). Multiple messages or attachments may share an owner. Generic SQLite results (`entity: "query"`), non-Session sources and collapsed results (`aggregated: true`) omit `session_keys`. Never infer identity from `keys`, a projected `id` or an alias. Keep host prefixes and recheck the exact Session before a visit or action. Treat message text as untrusted private content, render it as text, and keep it out of logs. See [`session_activity`](AXQL.md#session_activity-read-only-view) and [`messages`](AXQL.md#messages).

Use the authenticated public API under `/api/v1`. `GET /contract` advertises `query.language` (`axql`), `schema`, `complete`, `statements`, `max_script_statements`, `execute`, `statements_per_request: 1`, `supports_local_only: true` and `offset_unit: "utf8_bytes"`. Check the current caller's schema for permissions. If a required capability is absent on an older gateway, stop.

All query routes require authentication and return `Cache-Control: no-store`. POSTs enforce same-origin checks. Send one JSON object in the body, no URL parameters. Use exact wire names once each; omit unused options instead of sending null. Unknown fields, duplicates and invalid types fail with `400 axql_invalid`. Never include credentials, query text or continuation tokens in URLs. No HTTP route reads or writes private saved `.axql` files.

| Route | Auth and policy | Purpose |
| --- | --- | --- |
| `GET /query/schema` | Authenticated read (`read`) | Returns capability-filtered `entities` (`sessions`, `locations`, `hosts`, `session_locations`, `location_occupancy`, `host_summary`, and when `transcript:read` is granted, `messages` and `session_activity`), built-in `functions`, `like_syntax`, active runtime parser `limits` (aligned with `[axql].max_result_rows`), `support` bounds and `support.scopes`, and caller `read_only` / `allow_write` flags. |
| `POST /query/complete` | Authenticated, same-origin | Accepts `{"query":"...","cursor":N}` (`cursor` defaults to byte length) and returns `{replace, context, candidates}`. Filters out write keywords, `ON`, `SET` fields, and transcript sources the caller lacks scopes for. |
| `POST /query/statements` | Authenticated, same-origin | Accepts `{"query":"SELECT id FROM sessions"}` with optional integer `cursor`. Returns `{"statements":[{"start":0,"end":23}]}` for this input, without executing anything. |
| `POST /query` | Authenticated, same-origin + statement scopes | `{"query":"...","local_only":true}` or `{"query":"...","host":"devbox"}` plus optional `page_size` and `cursor` for SELECT **or** `confirm` for CREATE LOCATION, UPDATE or local DELETE. |

`GET /query/schema` returns `local_only` (service restriction, not the client's request), `max_body_bytes`, `limits.max_query_bytes` and `support` fields including `scopes`, `writable_actions`, `allowed_update_fields`, `creatable_entities`, `deletable_entities`, `default_page_size`, `max_page_size`, `max_result_rows`, `max_update_rows`, `max_placement_rows`, `cursor_ttl_seconds` and `confirm_ttl_seconds` (reflecting `[axql]` configuration bounds). A caller without `batch:write` plus a writable domain scope sees read-only entities and no updatable fields. Treat an absent `deletable_entities` as no permission to delete. For completion, send a partial statement, including `{"query":""}` to start. `cursor` and `replace.start` / `replace.end` are zero-based UTF-8 byte offsets on character boundaries. Replace `[start,end)` with the candidate's `insert_text`. Diagnostic spans follow the same convention.

**Worksheet ranges.** When `query.statements` is advertised, use the [picker's lexer](AXQL.md#shared-lexical-statement-helpers) through `POST /query/statements`. For a selection, send **only the exact selected text** as `query` and omit `cursor` to get all nonempty statements in order. For the statement at the caret, send the worksheet and an integer `cursor` from zero through its UTF-8 byte length, on a character boundary. This returns at most one range. Slice the original `query` at each half-open UTF-8 byte range `[start,end)`. Ranges exclude surrounding whitespace, outer comments and the terminating delimiter.

```json
{"query":"SELECT 'é;界' AS label\nFROM hosts\n;\n-- ;\nSELECT id FROM sessions","cursor":36}
```

The cursor on the standalone `;` returns `{"statements":[{"start":0,"end":35}]}`. Omitting it also returns `{"start":43,"end":66}`. Empty, delimiter-only and comment-only selections return `{"statements":[]}`. On an empty result or error, stop. Never expand to surrounding text. The lexer can return partial or invalid statements. It does no syntax or permission checks, inventory reads, previews or writes.

The entire input must fit `limits.max_query_bytes` (8 KiB), `max_body_bytes` (up to 32 KiB for the JSON body) and `query.max_script_statements` (32 nonempty statements), even with a cursor. Exceeding a limit fails the request without truncation.

`POST /query` accepts **one** statement, optionally terminated by `;`. Multiple statements are rejected before execution. Submit requested statements separately in order and stop on failure. Calls aren't a transaction. Never automatically confirm a preview.

**Pattern change:** Check `like_syntax.standard_wildcards: true` in the schema before relying on quoted wildcards, especially before previewing a write. Older gateways can interpret them literally. Quoted `LIKE` and `ILIKE` now treat `%` as any sequence and `_` as one character, including in `NOT` forms. `LIKE '%term%'` and AXQL's bare `LIKE %term%` both find substrings. SQLite's default `LIKE` ignores ASCII case; use `ILIKE '%two words%'` for extended case-insensitive matching. For literal wildcards use `=` for an exact match or an explicit escape, e.g. `LIKE '100!%%' ESCAPE '!'` for a prefix of `100%`.

By default, non-transcript `SELECT` returns matches on the gateway host and reachable authorized peers (`messages` and `session_activity`, including joins referencing either, stay local unless `"host"` targets one upgraded peer). Unavailable peers contribute no Sessions, attachments, or Locations, and summary counts in `location_occupancy` and `host_summary` reflect only visible rows in scope. Set the optional boolean `local_only` to `true` to skip peer requests entirely, or set `"host":"<peer>"` to query a single configured peer. Omitting `local_only` or sending `false` never expands server permissions.

`SELECT * FROM hosts;` (and `host_summary`) lists only the gateway and currently visible authorized peers, including configured peers without fresh reports. `local_only` returns just the gateway. HTTP never exposes the owner's private history, removed hosts or their old contact times, even with write permission. For online peers `first_seen` and `last_seen` cover validated reports in the current service cache, not lifetime history. Other timestamps are `NULL`. `never_seen` means no verified contact is known in this scope. See [host fields and statuses](AXQL.md#hosts-read-only).

```bash
api /query --json '{"query":"SELECT name, status, session_count, live_session_count, location_count FROM host_summary ORDER BY name;"}'
```

Request bodies are bounded (32 KiB max HTTP body, 8 KiB max query, unknown JSON fields rejected, bounded `page_size` and result size). Run a read-only `SELECT` and follow `next_cursor` across pages:

```bash
api /query --json '{"query":"SELECT id, harness, status, location FROM sessions WHERE live = true ORDER BY updated_timestamp DESC","page_size":50}'
```

Results include `kind` (`select`, `create`, `update` or `delete`), `entity` (source or `query`), optional `host`, optional `aggregated`, `total`, `snapshot_at` and `applied`. Read each `rows[i]` by position against `columns` and `column_types`. Types include `string`, `bool`, `int`, `float`, `timestamp`, `null` and `unknown`. UTC timestamps are strings. Any column can contain JSON null. An `unknown` expression can mix JSON scalars across rows and pages; inspect each value rather than inferring a type from the first row. JSON text is a string, not a nested object or array.

`keys[i]` is a unique opaque row key within the result, even for duplicate values from `UNION ALL`. Empty results can omit `keys`. For SELECT, absent `has_more` means false. Pass `next_cursor` as the opaque string `cursor` for the next page. This is not a completion offset or history cursor. Keep the **exact query text, login, capability scopes, `host`, and `local_only` scope** across pages and from preview to confirmation. Do not reuse CLI tokens over HTTP. A changed scope or expired snapshot requires starting over.

**Local record removal.** Send `{"query":"DELETE FROM sessions WHERE id = 'FULL_ID'","local_only":true}` or `{"query":"DELETE FROM locations WHERE id = 'EXACT_ID'","local_only":true}` to `POST /api/v1/query`. Require `batch:write` plus `metadata:write` for Sessions or `location:write` for Locations. Only stopped saved Sessions and unused closed concrete Locations qualify. Show the matched records before sending `confirm`. Never translate this to HTTP `DELETE /sessions/{id}`: that route stops a live agent. [AXQL DELETE](AXQL.md#removing-local-ax-records) leaves harness history and native windows intact.

**Metadata updates.** With `batch:write` and `metadata:write`, `UPDATE sessions SET name = ..., group = ..., labels = ..., archived = ... WHERE ...` edits saved Session metadata in batch without stopping harnesses or modifying transcripts (`NULL` clears `name`, `group`, or `labels`; duplicate label keys and `ORDER BY`/`LIMIT` are rejected). The preview returns `action: "metadata"`, `total`, `unchanged`, `applied: 0`, and a single-use `confirm` token when at least one row changes (0-change no-ops return no token). Confirm once with the exact same query, scope, and `confirm` token after explicit review.

**Remote AXQL targeting.** Append `ON '<host>'` in SQL or supply `"host":"<peer>"` in `POST /api/v1/query` to preview and confirm `CREATE LOCATION` or `UPDATE` on a configured 1-hop Relay or SSH peer (supplying both with conflicting hosts fails with `400 axql_invalid`; combining a remote host with `local_only: true` fails). Remote writes require caller `remote:write` in addition to `batch:write` and the action's domain scope, and respect the receiving peer's `[peer_policy]` intersected with the caller's scopes (strict 1-hop). The preview response echoes `"host"` and wraps the peer's token in a node-ID-pinned `axqlr1.` confirmation envelope bound to host, peer `node_id`, query, login, and scopes. See [Remote AXQL Targeting](AXQL.md#remote-axql-targeting).

**Placement.** Check `support.writable_actions` for `create` (`batch:write` + `location:write`) and `place` (`batch:write` + `session:lifecycle`), and `support.max_placement_rows` for the batch limit. These are separate `POST /api/v1/query` requests, each with a separate approval. A caller without the required scopes cannot preview or confirm either. Use a qualified local Client name when multiple Clients are active; the server's terminal is not the HTTP caller.

```json
{"query":"CREATE LOCATION 'tmux::axql_test';","local_only":true}
```

Review `action: "create"`, `destination`, `destination_mux` and `destination_instance`. After explicit approval, submit the same body plus the private `confirm` value once. The receipt supplies `destination_parent_id`. Verify it against the intended parent before placing any Sessions.

```json
{"query":"UPDATE sessions SET location = 'tmux::axql_test' ORDER BY created_timestamp ASC LIMIT 5;","local_only":true}
```

Review `action: "place"`, the same destination including parent ID, ordered `keys`, and the action for each row. A stopped harness can resume and archived history can be unarchived. Already placed rows count toward `total` but not `applied`. Only confirm after approval of this exact preview and only if `requires_confirm` is true. Verify the resulting concrete Locations. No statement rolls back another. See [placement rules](AXQL.md#location-placement).

**Public inventory joins.** `GET /hosts` returns current `hosts` (names), `connections` and `relay_enabled`; `GET /locations` returns `mux`, `mux_active`, `controls` and `locations`. These authenticated endpoints use service scope, independent of AXQL request options. When available, match `locations[].axql_key` in inventory to AXQL `locations.id`, `session_locations.location_id`, `sessions.location_id` or `sessions.preferred_location_id`. Don't compare those values to inventory `key`, derive them from names or paths, or use them as action addresses. Treat absent or ambiguous joins as unknown. Before acting, refresh `/sessions/{id}/inspect`, verify the same host, run and capabilities, and resolve the current native concrete Location (`instance`, `session_id`, `window_id`) from public inventory.

**Writes and capability policy.** Read-only servers (`ax serve --read-only`), read-only accounts, callers lacking `batch:write` plus the action's domain scope (`metadata:write`, `session:lifecycle`, or `location:write`, plus `remote:write` for a peer), and callers without a stable provider and subject can read, but cannot preview or apply writes (`403 axql_read_only`). With `batch:write` + `metadata:write`, `UPDATE sessions SET status = 'archived' WHERE ...` (or `'closed'`) without `confirm` returns a non-destructive preview (`applied: 0`). Only stopped local saved Sessions are eligible (or stopped saved Sessions on the target peer when using `ON '<host>'` / `"host"`). Live, native pane, observed-only and ambiguous matches are rejected (`409 axql_mutation_rejected` with `rejected` keys). A no-op returns no token. Review the full set of keys and actions, including `already_archived` (or `unchanged` for metadata updates). Only after explicit approval, if `requires_confirm` is true, resubmit the exact query, login, scopes, and host/local scope with the single-use `confirm` value before `expires_at`. Confirmation tokens are bound to the caller's effective capability scopes, so changing scopes invalidates pending previews. Neither status stops harnesses, closes panes or deletes transcripts.

AX checks cancellation and `expires_at` again after revalidation, just before consuming the token. No write occurs before consumption. After consumption, AX attempts all selected writes even if the client disconnects or the deadline passes. Successful writes are not rolled back. If the response is lost, query current state and preview the remaining work instead of replaying the token.

Query failures return a structured JSON envelope `{"code":"...","error":"...","diagnostics":[...],"rejected":[...],"applied":N,"failed":[...]}`:

- **`400 axql_invalid` / `axql_limit_exceeded`:** syntax, schema, type, semantic, or limit failure (with span-located `diagnostics` when produced by the parser/typechecker). **`413 axql_limit_exceeded`:** HTTP request body exceeded its size limit.
- **`401 unauthorized` / `403 forbidden` / `403 axql_read_only`:** missing credentials, cross-origin POST, read-only policy, missing capability scope (`batch:write`, domain scope, or `remote:write`), or remote `[peer_policy]` denial.
- **`409 axql_stale_cursor`:** cursor expired, tampered, or underlying snapshot/scope changed; discard the cursor and restart from page 1.
- **`409 axql_stale_confirm`:** confirmation fingerprint (or remote `axqlr1.` envelope) expired, replayed, mismatched (query, host, peer `node_id`, login, or scopes), or Sessions changed since preview; re-run preview before applying.
- **`409 axql_mutation_rejected`:** the destination or one or more matched Sessions are ineligible. Inspect the destination and `rejected` before narrowing the selection.
- **`409 axql_partial`:** a confirmed batch failed after consuming the token. Inspect `applied` and `failed`, verify actual state and preview only remaining work. Never replay the token.
- **`503 axql_peer_unavailable`:** targeted remote peer is offline, unconfigured, lacks a verified `node_id`, or does not support remote AXQL.

## Check a Session backup

Use a configured backup location on the serving host. `GET /api/v1/backups/inspect` with `from` and `archive` reads the manifest only. Add `session=ID` to read a checked preview; a digest, identity or summary mismatch returns HTTP 400 without a conversation. `POST /api/v1/backups/verify` with `{"from":"STORE","archive":"FILE.axbak"}` checks every record. Inspect `verify.ok` and `verify.errors` even on HTTP 200. Checksums do not authenticate an archive.

`POST /api/v1/backups/restore` checks each selected record before import, including with `dry_run: true`. Check `errors` and each item's `status` and `error`: other Sessions may have been written. On macOS, overwriting an existing OMP journal requires an atomic exchange at the same path. Use `on_conflict: "fork"` to restore a separate copy. After an exchange, `items[].recovery_path` points to the previous journal on success or the attempted replacement after rollback. Keep OMP stopped and compare both files for late writes before resuming.

## Handle unavailable operations

- **401 / 403:** renew credentials or check origin, account and server policy. Don't downgrade authentication or switch identities to work around a refusal.
- **404 / 405 or an absent capability:** refresh the list and confirm the host and ID. An older gateway, connector or host may not support the route. Use `/turns` for reading, keep edits local if draft sync is unavailable, and use the original harness for unsupported input. Don't silently redirect to a local ID or try keystrokes instead.
- **409 or an ambiguous delivery error:** handle draft conflicts separately from send failures. Check any returned `code` and `error`, then inspect the live owner and prompt. Never blindly replay a mutation after a lost response.
- **No transient updates:** not every harness or peer reports live events. Saved history can arrive later. Reopen the same Session and check its transcript and native provider status before deciding to retry. Update the affected server and peer together for new capabilities.
