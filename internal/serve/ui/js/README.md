# @agentswitch/sdk

ES modules for AgentSwitch Session API v1. Requires Node.js 22+ or a modern browser with Fetch, Web Streams, Web Crypto and `AbortSignal`. No build step or runtime dependencies. Only the package root is public.

## Run from source

From the AgentSwitch repository root, pack the shared client and install it in a separate directory. No registry release is required.

```sh
work=$(mktemp -d)
archive=$(npm pack ./internal/serve/ui/js --silent --pack-destination "$work")
cp internal/serve/ui/js/sdk.test.mjs "$work/"
cd "$work"
npm install --offline --ignore-scripts --no-audit --no-fund "./$archive"
node --test sdk.test.mjs
```

Start `ax serve --read-only --no-ui` on the Session host for inspection. Set `AX_URL` to its origin (default `http://127.0.0.1:7742`) and supply its bearer token privately as `AX_TOKEN`. Do not include `/api/v1`, credentials, a query or a fragment in the URL. Use HTTPS or a private tunnel off-host. The SDK sends the token only to that origin, omits cookies and refuses redirects. A custom `fetch` must be trusted to handle the token and honor Fetch options. In a browser, serve the application on the AgentSwitch origin and use a bundler or an import map for the package name. Never embed a secret in a distributed bundle.

Save this as `read.mjs` beside the installed package. Run `node read.mjs` to list identities, then `node read.mjs local FULL_ID` or substitute a configured peer name. Check the harness and directory before selecting a Session. The response key is `ID` locally and `HOST/ID` for peers. Never pass a qualified key as `id`.

```js
import { createSessionClient } from "@agentswitch/sdk";

const ax = createSessionClient({ baseURL: process.env.AX_URL, token: process.env.AX_TOKEN });
await ax.contract(); // requires numeric version 1
const [host, id] = process.argv.slice(2);
if (!host && !id) {
  const { sessions } = await ax.sessions();
  for (const row of sessions ?? []) console.log(row.key, row.harness, row.dir);
} else {
  const s = { host, id };
  const info = await ax.inspect(s);
  if (info.capabilities?.turns !== true) throw new Error("Turns unavailable");
  const tail = await ax.recent(s, { limit: 20 });
  console.log(info.key, info.state, tail.turns?.length ?? 0);
}
```

## Queries and public inventory

Use `ax` from the example above. `(await ax.contract()).query` advertises routes, not permission. Check the authenticated schema for fields, limits and write policy. Older gateways can lack AXQL or `supports_local_only`. If local scope is required, check support and stop if missing. Don't retry a rejected query without the scope.

```js
const signal = AbortSignal.timeout(30000);
const contract = await ax.contract({ signal });
if (contract.query?.language !== "axql" || !contract.query.supports_local_only) {
  throw new Error("Local AXQL unavailable");
}
const schema = await ax.querySchema({ signal });
const page = await ax.query("SELECT * FROM hosts;", { localOnly: true, signal });
const concrete = await ax.query("SELECT id, path FROM locations WHERE live AND kind = 'concrete' LIMIT 20", { localOnly: true, signal });
const occupancy = await ax.query("SELECT id, path, session_count, pane_count FROM location_occupancy WHERE live ORDER BY session_count DESC LIMIT 20", { localOnly: true, signal });
const byHarness = await ax.query(`
  WITH active AS (SELECT harness FROM sessions WHERE live)
  SELECT harness, COUNT(*) AS n FROM active GROUP BY harness ORDER BY n DESC, harness
`, { localOnly: true, signal });
let count = 0;
for await (const p of ax.queryPages("SELECT s.id, s.harness, s.location FROM sessions s LEFT JOIN session_locations sl ON s.id = sl.session_id ORDER BY s.id", { localOnly: true, pageSize: 50, signal })) {
  count += p.rows.length;
}
console.log({ readOnly: schema.read_only, scopes: schema.support.scopes, hosts: page.total, concrete: concrete.total, occupancy: occupancy.total, harnesses: byHarness.total, joinedRows: count });
```

The gateway runs SQLite `SELECT` against the authorized snapshot. Use `WITH`, joins, subqueries, JSON functions, `UNION`, grouping and windows alongside AX functions such as `AGO` and `MAX_BY`. Repeated column labels are valid. Use positional indexes or give columns distinct aliases before mapping them by name.

Check `schema.like_syntax?.standard_wildcards === true` before relying on quoted wildcards. Quoted `LIKE '%term%'` and bare `LIKE %term%` both find substrings. SQLite's default `LIKE` ignores ASCII case. Use `ILIKE` for extended case-insensitive matching. To match an actual `%` or `_`, use `=` or an escape such as `LIKE '%!_%' ESCAPE '!'`.

Find the Session behind a transcript row without relying on the selected columns. Any reference to `messages` or `session_activity`, including inside a CTE, subquery or `UNION`, requires `transcript:read` and runs locally unless `{ host }` selects one peer:

```js
if (schema.support.scopes?.includes("transcript:read")) {
  const matches = await ax.query(
    "SELECT timestamp, content FROM messages WHERE role = 'user' ORDER BY timestamp DESC LIMIT 10",
    { localOnly: true },
  );
  const recent = await ax.query(
    "SELECT id, last_user_message, last_assistant_timestamp FROM session_activity ORDER BY last_user_timestamp DESC LIMIT 10",
    { localOnly: true },
  );
  const sessions = new Set([...(matches.session_keys ?? []), ...(recent.session_keys ?? [])]);
  console.log({ matchingSessions: sessions.size });
}
```

Each AXQL source has one `id`. Session IDs stay unchanged locally and include `host/` on peer reads. Join `messages.session_id` and `session_locations.session_id` to `sessions.id`; join `session_locations.location_id`, `sessions.location_id` and `sessions.preferred_location_id` to `locations.id`. The views `session_activity`, `location_occupancy` and `host_summary` use the same `id` as `sessions`, `locations` and `hosts`, respectively. Replace `key` with `id` and update foreign keys in saved SQL, drafts, presets and scripts. AX does not rewrite them or provide aliases. Keep response `keys`, `session_keys` and inventory `axql_key` unchanged.

Only `session_keys[i]`, when present, identifies an owning Session. Keep its host prefix and reinspect before acting. Generic SQLite results (`entity: "query"`), non-Session sources and `aggregated: true` pages omit `session_keys`. Never derive an owner from opaque row keys or projected values, even a column named `id`. The `user` role includes instructions sent by agents. Historical turns without reliable sender information have `origin = 'unknown'`. Avoid logging transcript content.

- `query(text, {localOnly, host, pageSize, cursor, signal})` sends one statement. Never pass `confirm` here. `localOnly` is a boolean; omitted or false means the authorized gateway scope, including reachable peers. `true` skips peers. `host` is an optional trimmed host alias (`"local"` or a configured peer name; no `/`, `\`, whitespace, or control characters) that targets one host for `SELECT`, `CREATE LOCATION`, or `UPDATE` (equivalent to SQL `ON '<host>'` for writes). Core tables are `hosts`, `locations`, `sessions`, `messages`, and `session_locations`; built-in read-only views are `session_activity`, `location_occupancy`, and `host_summary`. Transcript reads (`messages`, `session_activity`, or joins touching either) run strictly locally when `host` is omitted. Offline peers contribute no Sessions or Locations. HTTP `hosts` lists current visible inventory, not the local owner's historical ledger.
- `querySchema({signal})` validates and returns the caller's authorized catalog (core tables and built-in read-only views), runtime limits, and `support`, including optional `schema.support.scopes` (the caller's effective canonical scope list, when reported by the server) and `schema.support.writable_actions` (`archive`, `metadata`, `create`, `place`).
- Results use wire names: `kind` (`select`, `create`, `update` or `delete`), `entity`, optional `host`, `columns`, `column_types`, `rows`, `total`, `snapshot_at`, `applied`, optional `unchanged`, `keys`, `session_keys` and `aggregated`. Read `rows[i][j]` using `columns[j]` and `column_types[j]`. Timestamps are UTC strings. `unknown` allows mixed JSON scalars (string, number, boolean or null) across pages, never nested objects or arrays. Don't use results as HTML or commands.
- The SDK rejects a page with `invalid_response` if an `int` or dynamic (`unknown`) column contains an integer outside JavaScript's safe range. To preserve exact digits, cast to text in the query, for example `SELECT CAST(9007199254740993 AS TEXT) AS n`.
- For one more SELECT page pass `cursor: page.next_cursor` with the same query, scope and login. `queryPages(text, {localOnly, host, pageSize, signal})` starts at page one, defaults to 100 rows and yields whole SELECT pages on demand. Break to stop. On `axql_stale_cursor` or inconsistent pages, discard the incomplete result. A SQL `LIMIT` still bounds the result.
- `hosts({signal})` returns `{hosts, connections, relay_enabled}`. `locations({signal})` returns `{mux, mux_active, controls, locations}`; use `locations ?? []`. These public inventory reads use the service scope, **not** a previous query's `localOnly`. Use scoped SELECTs instead when peer contact is inappropriate. Don't log connection metadata, native identifiers or paths.
- For a frontend, index `locations ?? []` by **`axql_key`**, where available. Match that value to AXQL `locations.id`, `sessions.location_id`, `sessions.preferred_location_id`, `session_locations.location_id`, or `location_occupancy.id`. Missing or ambiguous matches are unknown. Inventory `key` is a separate namespace. Neither a join nor a query key authorizes an action. Reinspect the Session and its capabilities and use only the current verified concrete Location for supported operations.

### Worksheet statements

Check `contract.query?.statements` before using `queryStatements(text, {cursor, signal})`. Pass only the exact selection and omit `cursor` to get every nonempty statement in order. To locate one statement, pass the worksheet and a zero-based UTF-8 byte cursor on a character boundary. Zero is valid. An explicit `undefined` or `null` cursor is rejected. Use the returned half-open byte ranges to slice the same, unchanged input.

```js
if (!contract.query?.statements) throw new Error("Worksheet ranges unavailable");
const first = "SELECT 'é;界' AS label\nFROM hosts";
const worksheet = first + "\n;\n-- ;\nSELECT id FROM sessions";
const encoder = new TextEncoder();
const bytes = encoder.encode(worksheet);
const cursor = encoder.encode(first + "\n").length;
const { statements } = await ax.queryStatements(worksheet, { cursor, signal });
const atCaret = statements.map(({ start, end }) => new TextDecoder().decode(bytes.subarray(start, end)));
```

Here `atCaret` contains just `first`. For a selection use `await ax.queryStatements(selectedText, { signal })` and slice the bytes of `selectedText`. Empty or comment-only input gives `{ statements: [] }`. Stop on an empty result, error or changed text. Never fall back to the full worksheet or split on `;` yourself.

The whole input is subject to `contract.query.max_script_statements` (32), `schema.limits.max_query_bytes` (8192) and `schema.max_body_bytes` for the JSON body. Discovery only locates text, even for incomplete statements and UPDATEs. For an explicit run, submit one statement at a time in order, stop on failure and require separate approval for each write. Use `queryPages` for SELECT-only workflows.

### Completion

`completeQuery(text, {cursor, signal})` accepts an incomplete statement. `cursor` defaults to the end. Both the cursor and half-open `replace` range are UTF-8 **byte offsets**, not JavaScript string indexes. Convert from an editor position at a character boundary. Use `insert_text`, not the display label.

```js
const text = "SELECT 'é' AS label FROM ho";
const utf8 = new TextEncoder().encode(text);
const { replace, candidates } = await ax.completeQuery(text, { cursor: utf8.length });
const pick = candidates.find(c => c.label === "hosts");
if (pick) {
  const decode = bytes => new TextDecoder().decode(bytes);
  const completed = decode(utf8.subarray(0, replace.start)) + pick.insert_text + decode(utf8.subarray(replace.end));
  console.log(completed);
}
```

### Location creation and placement

Check `schema.support.writable_actions` for `create` and `place`. On a gateway with several Clients, qualify the local Client name. Use one preview at a time:

```js
const create = await ax.query("CREATE LOCATION 'tmux::axql_test';", { localOnly: true });
```

Display the name, Client type (`mux`) and instance. Only after explicit approval call `await ax.confirmQuery(create)` once. Verify the new parent ID, then request a separate preview:

```js
const place = await ax.query(
  "UPDATE sessions SET location = 'tmux::axql_test' ORDER BY created_timestamp ASC LIMIT 5;",
  { localOnly: true }
);
```

Verify `place.destination_parent_id` against the intended parent. Review the ordered `keys`, `rows`, and actions, including any resume or unarchive. Already placed rows count toward `LIMIT` but not `applied`. Only after separate approval of this preview, if `requires_confirm` is true, call `await ax.confirmQuery(place)` once. On error inspect the actual inventory; never replay either request automatically.

### Metadata updates and remote host pinning

Check `schema.support.writable_actions` for `"metadata"` (requires `batch:write` + `metadata:write`, plus `remote:write` when targeting a peer via `{ host }` or `ON '<host>'`). Metadata `UPDATE` edits `name`, `group`, `labels`, or `archived` on saved Sessions without stopping harnesses or touching transcripts:

```js
const preview = await ax.query(
  "UPDATE sessions SET group = 'backend', labels = 'env=prod' WHERE harness = 'codex'",
  { host: "devbox", signal } // omit host (or use localOnly: true) for local Sessions
);
// Inspect preview.action ("metadata"), preview.host, preview.total, preview.unchanged,
// preview.keys, preview.rows, and preview.expires_at before explicit user approval.
if (preview.requires_confirm === true) {
  const receipt = await ax.confirmQuery(preview, { signal });
  console.log({ host: receipt.host, applied: receipt.applied, unchanged: receipt.unchanged });
}
```

- A 0-change no-op preview (zero matched rows or `unchanged === total`) returns `applied: 0` with no `requires_confirm` or `confirm` token; passing it to `confirmQuery()` throws `SessionError("invalid_input")`.
- For non-empty previews, `query()` freezes the preview and binds it to this client. `confirmQuery(preview, { signal })` submits the exact original query, `localOnly`, and `host` with the single-use `confirm` token, and verifies the receipt's `kind`, `entity`, `action`, `host`, `total`, `unchanged`, `applied === total - unchanged`, ordered `keys`, and absence of `confirm`/`requires_confirm`. A swapped or missing `host` (or any tampered receipt field) throws `SessionError("invalid_response")` and still consumes the preview so it cannot be replayed.

### Archive approval

Only a caller with `batch:write` + `metadata:write` (plus `remote:write` for a peer) can preview an archive UPDATE. This example previews one verified, stopped local Session after replacing the example ID. `archived` and `closed` both archive history only. No Session is stopped or deleted.

```js
const statement = "UPDATE sessions SET status = 'archived' WHERE id = 'FULL_ID' AND live = false AND archived = false";
const review = await ax.query(statement, { localOnly: true });
// Display review.columns, review.rows, review.keys and review.expires_at privately.
// A separate, explicit user approval of these exact changes is required.
```

If `review.requires_confirm === true` and the user explicitly approved that set, call `await ax.confirmQuery(review, {signal})` once with the **original** preview from this client. It pins the query, `localOnly`, and `host` scope. Don't serialize the preview, pass a token directly or bind confirmation to a retry handler. A no-op has no token.

On `SessionError`, inspect `code` and `httpStatus`. AXQL errors can include `error`, `diagnostics` (byte `start` and `end`, message, hint), `rejected`, `applied` and `failed`. Treat them as private. On a lost response, cancellation, `axql_partial` or a malformed receipt, verify each key's current state. Do not replay. A fresh preview and approval are required for remaining changes.

## Projects, clients and preferred Locations

```js
import { sessionProject, preferredTarget } from "@agentswitch/sdk";

const snapshot = await ax.sessions({ archived: true }); // default: exclude archived
for (const row of snapshot.sessions ?? []) {
  if (row.non_agent) continue;
  const location = preferredTarget(row, snapshot.locations);
  console.log(row.key, sessionProject(row), location?.display_path, row.client_history?.client_count);
}
```

`sessionProject` reads the case-sensitive `project=` label or returns `""`. `preferredTarget` returns `null` without a unique, live, same-host child matching the managed Session's verified preference. It never focuses a Client or chooses another viewer.

`client_history` is optional local history, not ownership. Use `clients` (kind and ID, last 32 in registry order; `truncated` if incomplete) for filters. With a current supervisor, `last_visit` records a successful terminal stream join, not focus or a preference change. `last_interaction` records accepted input only.

Inspect one local Session for `client_registry` and the separate native `viewers` count. The registry reports distinct and connected counts, opaque IDs, transport kinds and connection states. Its events include times and `run_id`. Neither records nor events expose `pid` or native `location`. Missing fields mean unknown. Don't inspect every list item.

Location discovery does not grant control of another client. To add an attachment, run `ax attach ID` in the intended terminal. To change the display preference, use **Prefer Location** in Web on a live local managed Session with an existing attachment. The public SDK does not move clients or open terminals.

On a writable current server, `await ax.setProject({ host: "local", id }, "Mobile Lab", { signal })` replaces the project on one exact saved Session. Pass `""` to clear. Uses `PATCH` with `exact_local: true`, returns `{ ok: true }`. No peer, prefix, pane or legacy fallback. Refresh inventory after success or uncertainty. Older servers may reject the request.

## Read and reconcile

Methods return v1 wire objects, not UI state. All accept `signal` in their options, including `contract({ signal })`, `sessions({ signal })` and `inspect(s, { signal })`. Set your own deadline, e.g. `AbortSignal.timeout(10000)`. No retries or automatic reconnects.

- `recent(s, { limit })` reads the newest window (`id`, `turns`, optional `live_status`), with tool summaries. Default 30; limits 1–500. A `screen` row is terminal output, never an assistant turn.
- `turns(s, { after, limit })` reads **forward** from `after: "0"` by default, 100 turns per page (1–500). Use `page.cursor` as the next `after` while `page.more` is true. Replace complete history only after all pages for the same `session_id` succeed. On HTTP 409 discard the partial rebuild and restart at `"0"`. `capabilities.history_pages` advertises known support; peers can support explicit paging without advertising it. Never treat an unsupported or tail-only response as complete history.
- `events(s, { cursor, signal })` is an async iterable of `{ event, id, data }`. `data` is parsed JSON. Only frames with an explicit SSE ID have a nonempty `id`. Break the loop or abort to close the stream. Neither stops the agent. Use a separate event cursor per Session and run, never a page cursor.

```js
// With ax, s and a fresh info from above:
if (info.capabilities?.events === true) {
  let cursor;
  for await (const { event, id, data } of ax.events(s, { cursor })) {
    if (event === "reset" || data.run_id !== info.run_id) {
      cursor = undefined;
      break; // reinspect and rebuild before reconnecting
    }
    if (event === "snapshot" || event === "turns.changed") {
      console.log("Replacement tail:", data.turns.length, "turns");
      cursor = id; // save only after applying the update
    }
  }
}
```

Snapshots replace the previous tail. `live` text is cumulative and provisional. Discard it when saved turns catch up, after `reset`, or on a run change. After disconnect, back off, inspect again and reconnect using the last applied SSE ID only for the same owner and run. Refresh saved turns even if the stream ended normally.

## Submit once

On a writable server, verify the live local managed run, that it is ready for input, and the user's intent. Record the pre-send history cursor first. Pass the original `inspection` object returned by this client, not a copy. `send` requires affirmative `send` and `run_input` capabilities, pins `run_id` and never resumes or falls back to another route. Inspection isn't a lock. There is no peer send or staging in this SDK.

To interrupt **everyone** on that run, verify `interrupt` and `run_input` on a fresh inspection, then use `await client.interrupt(session, {inspection})`. Don't interrupt to detach. If delivery is uncertain, inspect again rather than retrying.

```js
import { SessionError } from "@agentswitch/sdk";

async function submit(ax, s, reviewedText) {
  const inspection = await ax.inspect(s);
  const requestID = crypto.randomUUID(); // optional; otherwise generated by the SDK
  try {
    return await ax.send(s, reviewedText, { inspection, requestID, signal: AbortSignal.timeout(30000) });
  } catch (err) {
    if (err instanceof SessionError) console.error(err.code, err.httpStatus, err.delivery, err.requestID);
    throw err;
  }
}
```

Success is `{ ok: true, request_id, delivery: "submitted" }`: dispatch, not an agent acknowledgement or completed answer. Check for a new saved user echo and then a reply. A request ID must be a fresh nonzero UUID for each distinct action. Server deduplication is temporary, not an exactly-once guarantee.

`SessionError.code` reports the server code when available, otherwise a client code such as `network_error`, `aborted`, `invalid_response`, `session_changed` or `input_unavailable`. Check `httpStatus` for HTTP failures, including 401/403 (check credentials and policy). Send errors also carry `requestID` and `delivery`: `rejected` means no dispatch, `staged` means text may remain in the shared prompt, and `unknown` includes connection loss, cancellation after dispatch or an inconsistent receipt. Reinspect on a stale run. For uncertain delivery, inspect the native prompt and reconcile saved turns from the pre-send cursor before deciding what to do. Never blindly replay a send.
