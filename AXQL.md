# AgentSwitch Query Language (AXQL) Reference

Run one SQLite `SELECT` against an authorized AgentSwitch snapshot with `ax query`, the `;` worksheet in `ax pick`, authenticated HTTP or MCP. SQLite is embedded; you don't need the `sqlite3` command or a database path. Start locally:

```sh
ax query --local "SELECT id, description FROM sessions WHERE LOWER(description) LIKE '%release%' ORDER BY id LIMIT 20"
```

## Design Contract

- **Read-only SQL.** AX exposes `sessions`, `locations`, `hosts`, `session_locations`, `messages` and the views `session_activity`, `location_occupancy` and `host_summary` to an in-memory SQLite connection. This is not a shell or direct access to the transcript database. Only approved sources and functions are available. No schema inspection, `PRAGMA`, `ATTACH`, file access, extension loading, bind parameters, arbitrary DDL or raw DML. The service supplies visible rows; a query can still cause peer requests or transcript indexing.
- **Scope follows actual reads.** Access to `messages` or `session_activity` requires `transcript:read` as well as `read`, even inside a CTE, subquery or another arm of a `UNION`. `--local` prevents peer requests. Neither a `WHERE` clause nor an alias grants access.
- **Rows are not instructions.** Read `columns`, `column_types` and `rows` by position. `unknown` means the value can vary by row, not that the column is absent. `keys[i]` identifies a result row, not an action target. Only a verified `session_keys[i]` identifies a Session owner. Direct, non-collapsed queries rooted in `sessions`, `messages`, `session_activity` or `session_locations` can retain it even when the projection omits the key.
- **Generic results.** `entity: "query"` means no verified AX row identity. Common examples are `WITH`, compound queries, derived tables and `SELECT` without `FROM`. Inspect or export them; they have no Session preview, visit or apply action. This holds even if a column is named `id` or `session_id`, and even without `aggregated: true`. `DISTINCT`, grouped and aggregate rows also have no Session owner.
- **Explicit AX actions.** `CREATE LOCATION`, restricted `UPDATE sessions` and exact local `DELETE` are separate AXQL commands, not SQL write access. Review each preview and confirm the exact statement and scope once. Placement applies ordering and limit before checking eligibility; an ineligible row never authorizes a substitute.

## Review stored LIKE patterns

Older AXQL treated `%` and `_` inside plain quoted `LIKE` and `ILIKE` strings as literal text. Now they match any number of characters and one character respectively, including in `NOT` forms. A cleanup such as `WHERE name LIKE 'dev_%'` can match many more Sessions than before.

| Intent | Write |
| --- | --- |
| Exactly the text `dev_%` | `name = 'dev_%'` |
| Starts with the literal `dev_` | `name LIKE 'dev!_%' ESCAPE '!'` |
| Contains the text `100%` | `description LIKE '%100!%%' ESCAPE '!'` |
| Contains two words | `description LIKE '%release notes%' ESCAPE '!'` |

Run `ax query --list` and review each file with `ax query --edit NAME`. AX blocks ambiguous patterns in `--saved`, `-f FILE`, regular files redirected to stdin, old worksheet drafts and enabled picker presets. The check is conservative for computed patterns. The worksheet still opens for editing. A draft autosave, cursor movement or unrelated edit does not approve an old pattern. Fix the SQL and save again. If the **whole** query or preset expression intentionally uses SQLite patterns, prefix it with `/* ax:sqlite */` after review. That comment is not write approval. It counts toward the byte limit.

SQLite's default `LIKE` ignores ASCII case. Even `name LIKE 'dev'` can now match `Dev`. Check bare and escaped patterns too: the stored-pattern guard targets wildcard reinterpretation, not every change in case or conversion. For a case-sensitive substring use `CONTAINS(name, 'dev')`. Use `ILIKE` for extended case-insensitive matching.

Fresh inline queries, newly typed worksheets, pipes and API requests use the new semantics directly. Audit scripts and clients before reuse. In particular, check `LOWER`, comparisons, casts, `NULL`s and time expressions against known rows. First run a local `SELECT` of exact IDs with the proposed predicate. Never reuse an earlier preview or confirmation.

## Migrating Pre-Release Queries and Nomenclature

Each AXQL source has one `id`. Session IDs stay unchanged locally and include `host/` on peer reads. Join `messages.session_id` and `session_locations.session_id` to `sessions.id`; join `session_locations.location_id`, `sessions.location_id` and `sessions.preferred_location_id` to `locations.id`. The views `session_activity`, `location_occupancy` and `host_summary` use the same `id` as `sessions`, `locations` and `hosts`, respectively.

Replace `key` with `id` and update foreign keys in saved SQL, drafts, presets and scripts. AX does not rewrite them or provide aliases. Keep response `keys`, `session_keys` and inventory `axql_key` unchanged. Use the same host-qualified ID for a remote `UPDATE` as for `SELECT`: `UPDATE sessions SET group='x' ON 'box' WHERE id='box/peer-stop-1'`. A filter alone never routes a write. Check the preview before confirming. Remote writes and transcript queries require matching AXQL schemas on the gateway and peer; upgrade both before retrying.

### AXQL Schema Changes (No Aliases)

| Removed pre-release name | Replacement | Notes |
| --- | --- | --- |
| `key` on any source | `id` | Includes the picker-local `panes` source. No separate raw Session ID. |
| `messages.session_key`, `session_locations.session_key` | `session_id` | Peer values now include `host/`. Do not add a second prefix. |
| `session_activity.session_key` or `.session_id`, `location_occupancy.location_key`, `host_summary.host_key` | `id` | Join each view to its base table on `id`. |
| `location_key`, `preferred_location_key` | `location_id`, `preferred_location_id` | Opaque AXQL Location IDs, including `panes.location_id`. |
| `locations.parent_key` | `locations.parent_location_id` | Joins `locations.id`. `locations.parent_id` is still the native Client ID. |
| `sessions.parent` | `sessions.parent_id` | Like `messages.sender_session_id` and `session_activity.last_user_sender_session_id`, joins `sessions.id` on the same host. |
| `sessions.target` | `sessions.location` (`SessionFieldLocation`) | Reads the concrete Location display path (`NULL` when detached) and keeps `UPDATE sessions SET location = '<name>'` placement semantics. |
| `locations.target` | `locations.path` (`LocationFieldPath`) | Concrete Location display path (for example `space / tab`). |
| `locations.is_target` (`bool`) | `locations.kind` (`string`, `LocationFieldKind`) | `'parent'` or `'concrete'`. Replace `WHERE live AND is_target` with `WHERE live AND kind = 'concrete'`. |
| `sessions.last_user_message`, `last_user_timestamp`, `last_user_origin`, `last_sender_session_id`, `last_assistant_message`, `last_assistant_timestamp` | `session_activity` view | Dedicated read-only view (`id = sessions.id`, requires `transcript:read`). Note `last_sender_session_id` is now `last_user_sender_session_id`. Join `sessions` with `session_activity` when you also need Session inventory columns. |

### How to Migrate Saved Queries and Clients

1. **Saved `.axql` files**: List private saved queries with `ax query --list`, inspect each file under `~/.config/ax/queries/`, and update them with `ax query --edit NAME` (replacing `sessions.target` -> `sessions.location`, `locations.target` -> `locations.path`, `locations.is_target` -> `locations.kind = 'concrete'`, and `sessions.last_*` -> `session_activity`).
2. **HTTP, MCP, and SDK consumers**: Check `GET /api/v1/query/schema` (or MCP `ax_query_schema`) for the live catalog. Update queries to use `sessions.location`, `locations.path`, `locations.kind`, `session_locations`, and the views (`session_activity`, `location_occupancy`, `host_summary`). Read `session_keys[i]` (when present) to identify an owning Session and treat responses with `aggregated: true` (or omitted `session_keys`) as non-actionable summaries.
3. **Native picker shortcuts and non-AXQL interfaces stay unchanged**:
   - User-facing labels now say **Location** (with **New Location**, **Move to Location**, **Prefer Location**, and **Go to Location**), preserving concrete native semantics.
   - Picker shortcuts (`L` Go to Location, `M` Prefer Location / Move to Location, `t` create Location, `H` Locations, `g` All Locations, `;` switch AX/AXQL).
   - Existing native CLI flags (`--target`, `--restore-target`, `--location-json`), config keys (`[keys].go_to_target`), and non-AXQL HTTP routes/keys (`/sessions/{id}/target`, `/targets/layout`, `axql_key`, `location_keys`, `preferred_location_key`) remain unchanged.

### Parent vs. Concrete Location Semantics

- **Parent vs. concrete**: A **concrete Location** (`kind = 'concrete'`) is a destination in a Client with verified native parent + child IDs (`tmux` session + window, `Rex` session + window, `Tern` session + tab, `Zellij` session + tab, `Herdr` workspace + tab, or `Herdr Desktop` space + tab). A **parent Location** (`kind = 'parent'`) groups children and is never a Session's concrete Location by itself.
- **Name, path, and AXQL IDs are not actionable**: Display names (`name`, `path`, `sessions.location`) and opaque AXQL IDs (`locations.id`, `session_locations.location_id`, `sessions.location_id`, `sessions.preferred_location_id`) are for discovery and display joins only. Never send an AXQL ID or display path directly to a native action endpoint; verify native IDs (`instance`, `session_id`, `window_id`) from live inventory first.
- **Multiple independent managed attachments**: A managed Session has one stable identity (host + full Session ID + `managed_run_id`) and can have zero, one, or several independent live viewers across Clients (`session_locations` contains one row per verified live attachment and zero rows when detached).
- **Client type**: `mux` is the Client type (for example, `tmux`, `tern` or `rex`), not a connection ID. The **Clients** section in Locations shows local connection history. Only AgentSwitch owns a managed Session.
- **No auto-move between clients**: Joining, typing, or scrolling in one client never moves another viewer or changes a Session's preferred Location. **Prefer Location** (`M` or `ax move`) selects only among verified live attachments of the same run.

## Host Scope

**Transcript sources are local by default.** Any query referencing `messages` or `session_activity` — including a `JOIN` that touches either — requires `transcript:read` and does not fan out search terms to every peer. To query one upgraded peer, pass `ax query --host devbox "..."` or the `"host"` option on HTTP, MCP, or the SDK. Both ends must allow `transcript:read`. An explicitly requested peer can refuse or be unavailable. A `WHERE host = ...` predicate filters rows after host selection; it never routes the request.

Non-transcript `SELECT` queries (`sessions`, `locations`, `session_locations`, `location_occupancy`, `hosts`, `host_summary`) search local state and reachable authorized peers by default. AXQL waits up to 1.5 seconds for peer reports. Unavailable peers contribute no Session, attachment, or Location rows, so a `WHERE host = 'worker'` filter can return empty results while that host is offline, and summary counts in `location_occupancy` and `host_summary` reflect only visible rows in scope. To inspect host connectivity itself, query [`hosts`](#hosts-read-only) or [`host_summary`](#host_summary-read-only-view).

Use `ax query --local` or `"local_only": true` with `POST /api/v1/query` to skip peer requests. Choose one peer with `ax query --host <name>`, `"host"` (HTTP/MCP), or `{ host }` (JS SDK). Writes also accept SQL `ON '<host>'`.

```sh
ax query --local 'SELECT id, harness, location, updated_timestamp FROM sessions WHERE updated_timestamp < CURRENT_DATE() - 3 LIMIT 10;'
```

Keep the same host scope when paging or confirming an `UPDATE` or `CREATE LOCATION`. If a host is replaced or a page is stale, restart from page 1 or preview again. For local updates without `ON '<host>'`/`--host`, an unavailable peer does not block local cleanup, but a matching remote Session still disqualifies the entire update. Review the preview before confirming. See [Remote AXQL Targeting](#remote-axql-targeting) for 1-hop peer execution.

## Quick Examples

Find Sessions not updated in the last 3 days:

```sql
SELECT id, description, location, updated_timestamp
FROM sessions
WHERE updated_timestamp < CURRENT_DATETIME()-3
```

Find non-archived Codex or Claude Sessions with an alias and deterministic sorting:

```sql
SELECT s.id AS session_id, s.description, s.harness, s.location, s.updated_timestamp
FROM sessions AS s
WHERE (s.harness = 'codex' OR s.harness = 'claude')
  AND NOT s.archived
  AND s.location IS NOT NULL
ORDER BY s.updated_timestamp DESC, s.id ASC
LIMIT 25 OFFSET 0
```

Search descriptions for a literal `100%` with the bare pattern shorthand:

```sql
SELECT id, description
FROM sessions
WHERE description ILIKE %100\%%
```

Inspect live concrete Locations (read-only):

```sql
SELECT id, path, mux, pane_count, session_count
FROM locations
WHERE live AND kind = 'concrete'
ORDER BY path ASC
```

Coordinator last user prompt per Session via the `session_activity` view (requires `transcript:read`, local by default):

```sql
SELECT id, name, harness, last_user_timestamp, last_user_origin, last_user_sender_session_id, last_user_message
FROM session_activity
WHERE last_user_timestamp IS NOT NULL
ORDER BY last_user_timestamp DESC
LIMIT 20
```

Latest user message per live Session using `INNER JOIN` + `ROW_NUMBER()` + `QUALIFY` (requires `transcript:read`, local by default):

```sql
SELECT s.id, s.name, s.harness, m.timestamp, m.seq, m.origin, m.content
FROM messages AS m
INNER JOIN sessions AS s ON m.session_id = s.id
WHERE s.live = true AND m.role = 'user'
QUALIFY ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC) = 1
ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC
LIMIT 20
```

List every verified live attachment for live Sessions by joining `sessions`, `session_locations`, and `locations`:

```sql
SELECT s.id, s.name, s.harness, l.mux, l.path, sl.preferred, sl.representative
FROM sessions AS s
INNER JOIN session_locations AS sl ON s.id = sl.session_id
INNER JOIN locations AS l ON sl.location_id = l.id
WHERE s.live = true
ORDER BY s.id ASC, l.path ASC
LIMIT 50
```

Find live detached Sessions (zero verified live attachments) via `LEFT JOIN`:

```sql
SELECT s.id, s.name, s.harness, s.activity, s.updated_timestamp
FROM sessions AS s
LEFT JOIN session_locations AS sl ON s.id = sl.session_id
WHERE s.live = true AND sl.id IS NULL
ORDER BY s.updated_timestamp DESC
LIMIT 20
```

Aggregate live Sessions by harness with `COUNT`, `SUM`, `AVG`, `MIN`, `MAX`, `MIN_BY`, and `MAX_BY` (not actionable as Sessions):

```sql
SELECT
  harness,
  COUNT(*) AS live_sessions,
  SUM(out_tokens) AS total_out_tokens,
  AVG(context_pct) AS avg_context_pct,
  MIN(created_timestamp) AS oldest_created,
  MAX(updated_timestamp) AS newest_updated,
  MIN_BY(id, created_timestamp) AS oldest_id,
  MAX_BY(id, updated_timestamp) AS newest_id
FROM sessions
WHERE live = true
GROUP BY harness
ORDER BY live_sessions DESC, harness ASC
```

Inspect occupancy and host roll-up views:

```sql
SELECT id, host, mux, path, session_count, pane_count, shell_only
FROM location_occupancy
WHERE live = true AND kind = 'concrete'
ORDER BY session_count DESC, path ASC
LIMIT 20;

SELECT id, name, status, session_count, live_session_count, location_count
FROM host_summary
ORDER BY live_session_count DESC, name ASC;
```

Preview archiving stale Sessions (pure plan; no mutation performed by engine):

```sql
UPDATE sessions
SET status = 'archived'
WHERE harness = 'codex'
  AND updated_timestamp < CURRENT_DATETIME()-3
```

Preview updating Session metadata (without stopping harnesses or touching transcripts):

```sql
UPDATE sessions
SET group = 'backend', labels = 'env=prod team=core', archived = FALSE
WHERE harness = 'codex' AND dir = '/srv/api'
```

Preview a remote Location creation on a configured peer host:

```sql
CREATE LOCATION 'tmux::release' ON 'devbox'
```

## Entities and Typed Schemas

### Row Value Model

Each `axql.Row` is `map[string]any` keyed by canonical lowercase field name. Every non-nil schema field value must match its declared Go type strictly:

| AXQL Type | Go Value Type | Notes |
| --- | --- | --- |
| `string` | `string` | Case-sensitive equality and ordering |
| `bool` | `bool` | SQLite uses integers for truth values; direct AX boolean columns retain their declared type |
| `int` | `int64` | Signed 64-bit integer |
| `float` | `float64` | Decimal literals and `AVG(...)`; serialized as JSON numbers |
| `timestamp` | `time.Time` | Normalized to UTC on snapshot creation; zero `time.Time{}` is treated as `NULL` |
| `null` | `nil` | Missing keys in `axql.Row` also evaluate to `NULL` |
| `duration` | temporal operand | Use duration constructors with `AGO`, `DATE_ADD` and `DATE_SUB` |

The schema describes **inputs**. SQL output may also have `column_types[i] = "unknown"`. For example, `CASE WHEN live THEN 1 ELSE 'stopped' END` can return a number or text. JSON `null` represents SQL `NULL`; use `hex()` instead of projecting binary BLOBs.

### `sessions` (Core Table: status, metadata, and placement)

Primary tie-breaker key: `id`. Non-aggregated `SELECT` queries with `sessions` as the base (left) source populate `session_keys`.

| Field | Type | Indexed | Notes |
| --- | --- | --- | --- |
| `id` | `string` | yes | Canonical Session ID (`id` locally, `host/id` for peers) |
| `description` | `string` | no | Effective display description (`name` if set, otherwise `title`) |
| `location` | `string` | yes | Concrete Location display path or locator (`NULL` when detached). Also accepts placement via `UPDATE sessions SET location = '<name>'`. |
| `status` | `string` | yes | `archived`, `stopped`, `waiting`, `working` or `idle`. For crashes filter on `state = 'crash'`. Set only to `'archived'` or `'closed'` via `UPDATE`. |
| `updated_timestamp` | `timestamp` | no | Last conversation or activity timestamp (UTC) |
| `harness` | `string` | yes | Agent harness (`claude`, `codex`, `pi`, `omp`, `opencode`, `grok`, `agy`, etc.) |
| `host` | `string` | yes | Host name (empty or `NULL` locally, peer name for remote) |
| `name` | `string` | no | User-assigned Session name. Updatable via metadata `UPDATE` (string <= 256 chars, or `NULL` to clear). |
| `title` | `string` | no | Transcript title or latest turn summary |
| `state` | `string` | yes | Process state (`live`, `crash`, `idle`) |
| `lifecycle` | `string` | yes | Lifecycle phase (`live`, `concluded`, `crashed`, `dormant`) |
| `activity` | `string` | yes | Runtime activity (`working`, `idle`) |
| `display_phase` | `string` | yes | Merged display phase (`live-working`, `live-waiting`, `live-done-resident`, `concluded`, `crashed`, `dormant`) |
| `waiting` | `string` | yes | Waiting reason (`input`, `auth`, `done`) |
| `store` | `string` | yes | Harness store or profile name |
| `model` | `string` | yes | Model identifier |
| `model_provider` | `string` | yes | Model provider name |
| `effort` | `string` | yes | Reasoning effort level |
| `dir` | `string` | yes | Working directory path |
| `dir_exists` | `bool` | yes | Whether working directory currently exists |
| `group` | `string` | yes | Run or group name. Updatable via metadata `UPDATE` (string <= 256 chars, or `NULL` to clear). |
| `parent_id` | `string` | yes | Harness-native parent matching `sessions.id`. For AX delegation use `labels LIKE %ax.parent=FULL_ID%` with the Coordinator ID. |
| `subagent` | `bool` | yes | Harness subagent flag. The picker's Top-level filter also hides Sessions with an `ax.parent` delegation label. |
| `mode` | `string` | yes | Session mode |
| `project` | `string` | yes | Value of the `project=NAME` label |
| `labels` | `string` | no | Space-separated labels attached to the Session. Updatable via metadata `UPDATE` (space/comma-separated tokens, or `NULL` to clear; normalized and deduplicated). |
| `location_id` | `string` | yes | Representative concrete Location ID (not every attachment). Matches `locations.id`, `session_locations.location_id`, and inventory `axql_key`. |
| `preferred_location_id` | `string` | yes | Preferred live concrete Location ID in the same opaque key space. Never use either key as a native action address. |
| `mux` | `string` | yes | Client type (`tmux`, `rex`, `herdr`, `zellij`, `tern`) |
| `live` | `bool` | yes | Whether the Session has a live process |
| `archived` | `bool` | yes | Whether the Session is archived. Updatable via metadata `UPDATE` (`TRUE` or `FALSE`; `NULL` rejected). |
| `managed` | `bool` | yes | Whether owned by an AgentSwitch managed supervisor |
| `managed_run_id` | `string` | yes | Active managed supervisor run generation ID |
| `observed_only` | `bool` | yes | Display-only observation without direct control |
| `non_agent` | `bool` | yes | Always false: AXQL Sessions exclude shell and tool panes. |
| `unread` | `bool` | yes | Unread attention indicator |
| `yolo` | `bool` | yes | Permission bypass mode active |
| `done` | `bool` | yes | Concluded done flag |
| `failed` | `bool` | yes | Concluded failed flag |
| `detached` | `bool` | yes | Live Session without an attached viewer Location |
| `created_timestamp` | `timestamp` | no | Session creation timestamp (UTC) |
| `last_opened_timestamp` | `timestamp` | no | Last opened timestamp in AgentSwitch (UTC) |
| `archived_timestamp` | `timestamp` | no | Archived timestamp (UTC) |
| `in_tokens` | `int` | no | Input token count |
| `out_tokens` | `int` | no | Output token count |
| `context_tokens` | `int` | no | Context tokens used |
| `context_window` | `int` | no | Context window capacity |
| `context_pct` | `int` | no | Context window utilization percentage (`0`–`100`) |

Transcript last-message columns are not part of `sessions`. Query [`session_activity`](#session_activity-read-only-view) (or join `sessions` with `session_activity` or `messages`) when `transcript:read` is authorized.

### `locations` (Core Table)

Primary tie-breaker key: `id`. `UPDATE locations ...` is always rejected with `DiagSemantic` (`ERR_READONLY_ENTITY`). Non-aggregated `locations` results omit `session_keys`.

| Field | Type | Indexed | Notes |
| --- | --- | --- | --- |
| `id` | `string` | yes | Unique opaque Location ID (matches `session_locations.location_id` and inventory `axql_key`, never an action address) |
| `path` | `string` | yes | Concrete Location display path (for example `space / tab`) |
| `name` | `string` | yes | Display name of the Location |
| `mux` | `string` | yes | Client type (`tmux`, `rex`, `herdr`, `zellij`, `tern`) |
| `host` | `string` | yes | Host name (empty or `NULL` locally, peer name for remote) |
| `live` | `bool` | yes | Whether currently live (`false` for closed history) |
| `kind` | `string` | yes | Hierarchy level: `'parent'` or `'concrete'` (a concrete Location has both parent and child native IDs) |
| `parent_location_id` | `string` | yes | Parent Location matching `locations.id` |
| `instance` | `string` | yes | Opaque Client instance identifier, not a socket path |
| `parent_id` | `string` | yes | Native parent ID (tmux session ID, space ID) |
| `parent` | `string` | yes | Native parent name |
| `window_id` | `string` | yes | Native child window or tab ID |
| `window` | `string` | yes | Native child window or tab name |
| `remote` | `bool` | yes | Whether owned by a remote peer |
| `origin` | `bool` | yes | Whether this Location is the origin of the current view |
| `shell_only` | `bool` | yes | Live concrete Location with only shell panes and no attached agent. Not an action capability. |
| `pane_count` | `int` | yes | Observed pane count. `NULL` means the inventory did not report a count. |
| `window_index` | `int` | no | Native window or tab index |
| `session_count` | `int` | no | Distinct live Sessions here, or remembered Sessions for a closed Location |
| `dirs` | `string` | no | Space-separated directories associated with the Location |
| `updated_timestamp` | `timestamp` | no | Last seen timestamp (UTC) |

### `session_locations` (Core Table, Read-Only)

Primary tie-breaker key: `id`. Contains **one row per verified live attachment** between a Session and a concrete Location, and **zero rows when a Session is detached or stopped**. Managed Sessions can have multiple rows here across independent viewers and Clients. Non-aggregated queries with `session_locations` as the base (left) source populate `session_keys`.

| Field | Type | Indexed | Notes |
| --- | --- | --- | --- |
| `id` | `string` | yes | Unique opaque attachment row ID |
| `session_id` | `string` | yes | Owning Session matching `sessions.id` |
| `location_id` | `string` | yes | Opaque concrete Location ID; joins `locations.id` and `location_occupancy.id` |
| `host` | `string` | yes | Host name (empty or `NULL` locally, peer name for remote) |
| `preferred` | `bool` | yes | `true` if this attachment is the Session's preferred concrete Location |
| `representative` | `bool` | yes | `true` if this attachment is the Session's representative concrete Location (`sessions.location_id`) |

### `hosts` (Read-Only)

```sql
SELECT * FROM hosts;
SELECT name, status, first_seen, last_seen FROM hosts ORDER BY last_seen DESC;
```

| Field | Type | Indexed | Notes |
| --- | --- | --- | --- |
| `name` | `string` | yes | Current AX alias, last recorded alias or `local`. Address-like aliases display as `peer`. |
| `status` | `string` | yes | `local`, `online` (fresh verified report), `disconnected` (previously seen, no fresh report), `never_seen` (no known contact in scope) or `unverified` (report without a usable identity). |
| `first_seen` | `timestamp` | no | Earliest recorded verified contact in UTC. |
| `last_seen` | `timestamp` | no | Latest recorded verified contact in UTC, not the disconnect time. |
| `configured` | `bool` | yes | True for local and current inventory, including transient peers. False for history alone. |
| `id` | `string` | yes | Opaque tie-breaker, not a routing address. |

The local CLI and picker keep private machine history in the AX state directory across restarts, registration expiry and removal from configuration. Recording begins with the first successful SSH or authorized connector report with a valid node identity on a version that records contacts. Older registrations and Session dates do not establish contact. During continuous polling AX coalesces disk updates for up to 30 seconds. Local and unknown contact times are `NULL`.

Aliases of one verified machine share a row. A replacement machine can reuse a name, so use `id` rather than `name` to distinguish historical rows. History grants no access and AX never contacts a removed destination from this table. The picker's named Host scope includes that current host even when disconnected. Host: local and `--local` return only `local` without contacting peers. HTTP sees only current authorized inventory and service observations, never private history. `UPDATE hosts` is rejected.

### Messages

In the picker, set the desired Host before pressing `;`. Press `Shift+Enter` or `Ctrl+R` to run the current statement. In non-aggregated message (or `session_activity` / `session_locations`) results, use `j` / `k` to select a row and `Enter` to visit the owning Session. Press `a` instead to filter the picker to matching Sessions across all pages. Multiple matches for one Session produce one picker entry. Press `s` in Results to save a query, `o` to load it again and `r` to refresh stale results. Saved files contain the query text, not a copy of the messages.

The first search can take longer while the index builds. Press `Esc` during loading to cancel without losing the statement. With Host set to All, transcript results show `Host: local`. Select one peer explicitly to search there.

Use `messages` to search saved conversation text. The table is read-only and requires `transcript:read`. A message is not a terminal snapshot, draft, tool trace or hidden reasoning. Use `--local` to search only this machine. See [host scope](#host-scope) before searching a peer.

```sql
SELECT session_id, timestamp, content
FROM messages
WHERE role = 'user' AND content LIKE %coordinator%
ORDER BY timestamp DESC LIMIT 50;
```

To read a conversation in order, replace `FULL_ID` with an exact local Session ID:

```sql
SELECT seq, timestamp, role, content
FROM messages WHERE session_id = 'FULL_ID'
ORDER BY seq ASC;
```

| Field | Type | Meaning |
| --- | --- | --- |
| `id` | `string` | Opaque message identity, not a Session ID |
| `session_id` | `string` | Owning Session matching `sessions.id`, including the host prefix for peers |
| `host`, `harness` | `string` | Source machine and harness |
| `seq` | `int` | Order in this Session, not a global clock |
| `timestamp` | `timestamp` | UTC message time, `NULL` if unavailable |
| `role` | `string` | Conversation side, such as `user` or `assistant` |
| `content` | `string` | Message text |
| `origin` | `string` | `human`, `agent`, `automation` or `unknown` |
| `sender_session_id` | `string` | Sending Session when known, otherwise `NULL` |

`updated_timestamp` measures activity; `last_opened_timestamp` measures a visit. Neither identifies the last prompt. A delegated instruction can have `role = 'user'`. To require a known human author use `WHERE role = 'user' AND origin = 'human'`. This excludes unknown origins. Do not use origin as an authorization check.

**Attribution limits.** AX does not reconstruct who typed old prompts. New managed terminal submissions can be marked `human` when there is a single unambiguous physical terminal viewer and a saved turn follows within five seconds. A verified sending Session can appear as `agent` with its ID. Structured automation such as MCP can appear as `automation`. Browser submissions, multiple viewers, ordinary shell sends, remote sends, delayed saves and missing timestamps can leave the sender `unknown`. An interactive terminal is not proof of a person's identity.

**Storage.** The first search builds a private local SQLite index of saved conversation text. Later searches reuse unchanged histories. Treat the index as sensitive as the original transcripts. AX stores submission timing and digests separately, not a keystroke log. Live output that hasn't been saved by the harness isn't searchable.

### Built-In Read-Only Views

All built-in views are read-only (`UPDATE` is rejected with `ERR_READONLY_ENTITY`) and use the same typed registry and bounded snapshot execution engine as core tables.

#### `session_activity` (Read-Only View)

One row per authorized Session summarizing the newest non-empty user and assistant messages from saved transcripts. Primary key: `id`. Requires `read` + `transcript:read` (including when joined). Local by default; pass `--host <peer>` or `"host"` to query one upgraded peer. Non-aggregated queries with `session_activity` as the base (left) source populate `session_keys`.

```sql
SELECT id, name, harness, last_user_timestamp, last_user_message, last_user_origin, last_user_sender_session_id
FROM session_activity
WHERE last_user_timestamp IS NOT NULL
ORDER BY last_user_timestamp DESC
LIMIT 20;
```

| Field | Type | Notes |
| --- | --- | --- |
| `id` | `string` | Matches `sessions.id` |
| `name` | `string` | User-assigned Session name (`NULL` if unset) |
| `host` | `string` | Host name (`NULL` locally, peer name for remote) |
| `harness` | `string` | Agent harness name |
| `last_user_message` | `string` | Newest non-empty saved user message text (`NULL` if none) |
| `last_user_timestamp` | `timestamp` | UTC timestamp of newest non-empty user message (`NULL` if unavailable) |
| `last_user_origin` | `string` | Origin of newest non-empty user message (`human`, `agent`, `automation`, `unknown`, or `NULL`) |
| `last_user_sender_session_id` | `string` | Sender Session ID of newest non-empty user message when delegated/relayed (`NULL` otherwise) |
| `last_assistant_message` | `string` | Newest non-empty saved assistant message text (`NULL` if none) |
| `last_assistant_timestamp` | `timestamp` | UTC timestamp of newest non-empty assistant message (`NULL` if unavailable) |

#### `location_occupancy` (Read-Only View)

Occupancy roll-up across visible Locations. Primary key: `id`. Omits `session_keys`. Summary counts reflect only visible rows in the active host scope and are read-only observations, not action addresses.

| Field | Type | Notes |
| --- | --- | --- |
| `id` | `string` | Matches `locations.id` |
| `host` | `string` | Host name (`NULL` locally, peer name for remote) |
| `mux` | `string` | Client type |
| `path` | `string` | Concrete Location display path |
| `kind` | `string` | `'parent'` or `'concrete'` |
| `live` | `bool` | Whether currently live |
| `session_count` | `int` | Distinct live Sessions here, or remembered Sessions for a closed Location |
| `pane_count` | `int` | Same count as `locations.pane_count`. An unknown count is `NULL`, not zero. |
| `shell_only` | `bool` | `true` for a live concrete Location with only shell panes and no attached agent |

#### `host_summary` (Read-Only View)

Per-host roll-up combining host status with visible Session and Location counts. Primary key: `id`. Omits `session_keys`. Counts reflect only visible rows in the active host scope (offline peers contribute `0` Sessions and Locations; `--local` / `local_only` returns only `local`; HTTP excludes private CLI contact history).

| Field | Type | Notes |
| --- | --- | --- |
| `id` | `string` | Matches `hosts.id` |
| `name` | `string` | Host alias or `local` |
| `status` | `string` | `local`, `online`, `disconnected`, `never_seen`, or `unverified` |
| `session_count` | `int` | Total visible Sessions on this host in scope |
| `live_session_count` | `int` | Visible live Sessions on this host in scope |
| `location_count` | `int` | Visible Locations on this host in scope |

## Syntax and Semantics

### Statements

A single statement is accepted per query, with an optional trailing `;`. Line comments (`-- ...`) and block comments (`/* ... */`) are supported.

```text
[WITH ...]
SELECT [DISTINCT] <select_item> [, ...]
[FROM <source> [[AS] <alias>] [JOIN ...]]
[WHERE <bool_expr>]
[GROUP BY <expr> [, ...]]
[HAVING <bool_expr>]
[QUALIFY <bool_expr>]
[UNION [ALL] SELECT ... | INTERSECT SELECT ... | EXCEPT SELECT ...]
[ORDER BY <expr> [ASC | DESC] [NULLS FIRST | NULLS LAST] [, ...]]
[LIMIT <non_neg_int>]
[OFFSET <non_neg_int>]

CREATE LOCATION '<name>' [ON '<host>']

DELETE FROM sessions [[AS] <alias>] WHERE <exact_ids> [AND <bool_expr>]
DELETE FROM locations [[AS] <alias>] WHERE <exact_ids> [AND <bool_expr>]

UPDATE sessions [[AS] <alias>]
SET location = '<name>'
[ON '<host>']
[WHERE <bool_expr>]
[ORDER BY <expr> [ASC | DESC] [NULLS FIRST | NULLS LAST] [, ...]]
[LIMIT <non_neg_int>]

UPDATE sessions [[AS] <alias>]
SET status = 'archived' | 'closed'
[ON '<host>']
WHERE <bool_expr>

UPDATE sessions [[AS] <alias>]
SET <meta_field> = <const_expr> [, ...]
[ON '<host>']
WHERE <bool_expr>
-- <meta_field> is one of: name, group, labels, archived
```

### Unique results (`SELECT DISTINCT`)

```sql
SELECT DISTINCT harness FROM sessions;
SELECT DISTINCT host, harness FROM sessions ORDER BY host NULLS FIRST, harness;
```

`DISTINCT` keeps one row per unique combination of projected values, treating repeated `NULL`s as equal. It runs after `QUALIFY` and before sorting, `LIMIT`, `OFFSET` and paging. Order by a projected expression or its alias. Projected values break ties. The group and memory limits apply. Like grouped results, these rows have `aggregated: true`, no `session_keys` and no Session actions. Remove `DISTINCT` to act on individual Sessions. `COUNT(DISTINCT harness)` counts unique non-null values instead.

### Joins, CTEs and subqueries

Use SQLite joins and `ON` expressions, including non-equality predicates. Qualify shared field names (`s.id`, `sl.location_id`). An unmatched `LEFT JOIN` supplies `NULL` on the right. A direct Session-owned join can return several rows per Session. For a summary or a derived result, do not assume any underlying Session is actionable.

```sql
WITH active AS (SELECT id, harness FROM sessions WHERE live)
SELECT harness, COUNT(*) AS attached
FROM active AS a
WHERE EXISTS (SELECT 1 FROM session_locations AS sl WHERE sl.session_id = a.id)
GROUP BY harness
ORDER BY attached DESC, harness;
```

`UNION` removes duplicate rows; `UNION ALL` keeps them. Each arm needs the same column count. Use aliases and `CAST` for predictable output. SQLite `CASE`, JSON functions and subqueries can be used together:

```sql
SELECT CASE WHEN live THEN 'live' ELSE 'history' END AS bucket,
       json_object('id', id, 'harness', harness) AS details
FROM sessions
WHERE id IN (SELECT session_id FROM session_locations)
ORDER BY id LIMIT 20;
```

### Grouping and Aggregates (`GROUP BY`)

Use `COUNT(*)` for rows, `COUNT(expr)` for non-null values, `SUM`, `AVG`, `MIN`, `MAX` and `HAVING` for summaries. `MIN_BY(value, ordering)` and `MAX_BY(value, ordering)` return the value associated with the least or greatest non-null ordering value. Group by every non-aggregated expression you need to identify a group: SQLite can choose an arbitrary row for an ungrouped column. A group, even one with a single member, has no verified Session identity.

### Window Functions (`ROW_NUMBER`) and `QUALIFY`

SQLite windows include `ROW_NUMBER`, `RANK`, `DENSE_RANK`, `LAG`, `LEAD` and aggregate windows. AXQL adds `QUALIFY` to filter rows after the window calculation. For example:

```sql
SELECT m.session_id, m.timestamp, m.seq, m.role, m.content
FROM messages AS m
WHERE m.role = 'user'
QUALIFY ROW_NUMBER() OVER (PARTITION BY m.session_id ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC) = 1
ORDER BY m.timestamp DESC NULLS LAST, m.seq DESC
LIMIT 25
```

- `ORDER BY timestamp DESC NULLS LAST, seq DESC` ensures messages with missing (`NULL`) timestamps sort after timestamped messages and ties within a Session break deterministically by sequence number (`seq`).
- Window evaluation runs after `FROM`/`JOIN`/`WHERE` (and `GROUP BY` if present); `QUALIFY` filters the windowed rows before final `ORDER BY`, `LIMIT`, and `OFFSET`.
- A direct window query can preserve `session_keys[i]`. Wrapping the calculation in a CTE instead produces an inspection-only `query` result.

### Identifiers, Strings, and Escaping

- Keywords, entity names, field names, aliases, and function names are case-insensitive.
- Double-quoted identifiers (`"group"`, `"my""alias"`) allow escaping `"` as `""`.
- Standard single-quoted strings (`'it''s'`) follow ANSI SQL: `''` escapes a literal `'`, and backslashes are literal characters (so `LIKE '%100\%%' ESCAPE '\'` needs no double backslash).
- Escape strings (`E'line1\nline2\t\'\\'`) support `\'`, `\\`, `\n`, `\r`, `\t`, and `''`. Unknown backslash escapes are rejected.
- Use decimal literals such as `1.5` in numeric expressions. `LIMIT`, `OFFSET`, and day counts require integers. For half a day, use `HOURS(12)` or `DURATION('12h')`.

### Aliases

- Table aliases (`FROM sessions AS s` or `FROM sessions s`, `JOIN locations AS l`, and `UPDATE sessions s ...`) allow qualified references (`s.id`, `s.*`). Once a source is aliased, use the alias rather than the raw entity name as qualifier.
- Column aliases (`SELECT id AS sid`) rename output columns. Use unique aliases in `ORDER BY` and qualify source columns in filters. Aliases never change row ownership.

### Expressions, patterns and NULL

SQLite evaluates read expressions, including arithmetic, concatenation (`||`), `CAST`, `CASE`, `COALESCE`, comparisons and subqueries. Column affinity and runtime values affect conversion. For example `CAST('12' AS INTEGER) + 1` returns `13`. Check missing data with `IS NULL` or `IS NOT NULL`, not `= NULL`. A `WHERE` clause keeps true rows only. `BETWEEN` includes both endpoints; `NOT IN` with a `NULL` in the set can yield `NULL`.

`LIKE '%term%'` and `ILIKE '%term%'` use wildcards even in quoted strings. `ILIKE` requests case-insensitive matching. Use `ESCAPE` with a single character to quote wildcards, or `=` for an exact literal. AXQL also accepts bare patterns such as `LIKE %term%` or `ILIKE %foo\_bar%` with implicit backslash escapes; don't add `ESCAPE` to a bare pattern. See [stored query migration](#review-stored-like-patterns).

`NOW()` and `CURRENT_DATETIME()` use the pinned UTC clock. `CURRENT_DATE()` returns a timestamp at UTC midnight. SQLite `CURRENT_DATE` without parentheses and `DATE(x)` return calendar text (`YYYY-MM-DD`). Use `TIMESTAMP('2026-01-01')` for a timestamp boundary, `AGO('72h')` for rolling time, and `DATE_SUB(updated_timestamp, HOURS(12))` for sub-day arithmetic. Integer days are 24 hours.

A `SELECT` comparing `DATE(updated_timestamp) < CURRENT_DATE()` compares calendar dates. **Guarded writes and picker preset predicates require matching types** and reject that mixed comparison with `ERR_TYPE_MISMATCH`. For “before today”, use `updated_timestamp < CURRENT_DATE()` in both the read and the write preview. If you need to truncate a timestamp first, use `TIMESTAMP(DATE(updated_timestamp))` for UTC midnight, or compare `DATE(...)` on both sides.

Yesterday (the previous UTC calendar day):

```sql
SELECT * FROM sessions
WHERE created_timestamp >= CURRENT_DATE() - 1
  AND created_timestamp < CURRENT_DATE();
```

The last 24 hours, including both endpoints:

```sql
SELECT * FROM sessions
WHERE created_timestamp BETWEEN AGO('24h') AND NOW();
```

### Ordering and paging

Use `ORDER BY` with an explicit tie-breaker such as `id` for reproducible results. Don't rely on the order of an unordered SQLite query. AXQL defaults outer `ORDER BY` terms to `NULLS LAST`; spell out the order inside windows. Top-level `LIMIT` and `OFFSET` take non-negative integers. Paging never extends the SQL limit. Repeat the exact query and scope with `--cursor TOKEN`, or use `--all-pages` for a bounded export (up to 1,000 pages). On a stale cursor, discard the partial result and restart.

## Built-In Scalar Functions

| Function | Return Type | Description |
| --- | --- | --- |
| `CURRENT_DATETIME()` | `timestamp` | Pinned UTC execution clock (captured once per snapshot/run) |
| `NOW()` | `timestamp` | Alias for `CURRENT_DATETIME()` |
| `CURRENT_DATE()` | `timestamp` | UTC midnight (`00:00:00Z`) of the pinned execution clock's date |
| `TIMESTAMP(x)` | `timestamp` | Parses RFC3339, `YYYY-MM-DD HH:MM:SS`, or `YYYY-MM-DD` (UTC), or passes through a timestamp |
| `DATE(x)` | `string` | SQLite calendar text (`YYYY-MM-DD`) or `NULL`. `TIMESTAMP(DATE(x))` converts the date to UTC midnight. |
| `AGO(x)` | `timestamp` | `CURRENT_DATETIME()` minus a `duration`, integer days, or duration string (`'7d'`, `'12h'`) |
| `DATE_ADD(ts, amount [, unit])` | `timestamp` | Adds a `duration`, integer days, or `(int, unit)` where unit is `second`, `minute`, `hour`, `day`, or `week` (singular/plural) |
| `DATE_SUB(ts, amount [, unit])` | `timestamp` | Subtracts a `duration`, integer days, or `(int, unit)` |
| `DURATION(spec)` | `duration` | Parses compact relative duration (`w`, `d`, `h`, `m`, `s`, optional leading `-`, e.g. `'1w2d'`, `'12h30m'`) |
| `WEEKS(n)` | `duration` | `n` weeks (`n * 7 * 24h`) |
| `DAYS(n)` | `duration` | `n` days (`n * 24h`) |
| `HOURS(n)` | `duration` | `n` hours |
| `MINUTES(n)` | `duration` | `n` minutes |
| `SECONDS(n)` | `duration` | `n` seconds |
| `LOWER(s)` | `string` | Converts ASCII letters to lowercase |
| `UPPER(s)` | `string` | Converts ASCII letters to uppercase |
| `TRIM(s [, chars])` | `string` | Removes spaces or the specified characters from both ends |
| `LENGTH(s)` | `int` | Unicode rune length of `s` |
| `CONTAINS(s, sub)` | `bool` | Case-sensitive substring test |
| `STARTS_WITH(s, pfx)` | `bool` | Case-sensitive prefix test |
| `ENDS_WITH(s, sfx)` | `bool` | Case-sensitive suffix test |
| `COALESCE(a, b, ...)` | dynamic | Returns the first non-`NULL` argument |

See [Grouping and Aggregates](#grouping-and-aggregates-group-by) and [Window Functions (`ROW_NUMBER`) and `QUALIFY`](#window-functions-row_number-and-qualify) for `COUNT`, `MIN`, `MAX`, `SUM`, `AVG`, `MIN_BY`, `MAX_BY`, and `ROW_NUMBER()`.

## Location Placement

Use the local host in the picker or `--local` on the CLI. Run one statement at a time or highlight both in the worksheet. Each statement has its own preview and single-use confirmation.

```sql
CREATE LOCATION 'axql_test';

UPDATE sessions SET location = 'axql_test'
ORDER BY created_timestamp ASC LIMIT 5;
```

The first statement creates a named parent in a local Client, not an AX label. The second selects the oldest five by creation time, including archived history. Unknown dates sort last. Use `WHERE created_timestamp IS NOT NULL` before `ORDER BY` to exclude them. Use the same filter, sort and limit in a `SELECT id, status, location, created_timestamp FROM sessions` first to check which Sessions qualify.

- **Name and Client.** Use a quoted name without control characters or surrounding whitespace. If several Clients are active, creation needs a verified local caller or an explicit Client type such as `'tmux::axql_test'`. Use the same qualified name for placement when several parents share a name. HTTP does not inherit the server's terminal.
- **Selection.** `sessions.location` reads the concrete Location display path in `SELECT`/`WHERE`/`ORDER BY` and accepts a parent Location spec in placement `UPDATE`. Use `WHERE` or `ORDER BY … LIMIT`. `LIMIT` requires an explicit order. No `OFFSET`, pagination or simultaneous `status` or metadata assignment. At most `20` Sessions can be placed in one batch by default (configurable via `[axql].max_placement_rows`, ceiling `500`). Ineligible rows block the preview, not just their own placement.
- **Effects.** Stopped Sessions resume in separate child concrete Locations. `resume+unarchive` also makes the archived Session visible again. A verified unmanaged pane can move within its Client. A managed run can only prefer a concrete Location already attached to that run (never creating or moving a client in another terminal). Already placed rows count toward the limit but require no change. Inspect `sessions.location`, `preferred_location_id`, and `session_locations`; a parent alone is never a Session's concrete Location. `UPDATE locations` cannot rename or rearrange native windows.

Approval for creation never authorizes placement. Cancelling the second statement leaves the first Location intact. If the selection or destination changes, preview again. After a lost response or partial failure, inspect actual Locations and runs before planning any remaining work. Never replay a confirmation.

## Status Update Preview Contract

`UPDATE sessions SET status = ...` produces a pure `UpdatePreview`:

1. **Update targets**: `UPDATE` on `locations`, `hosts`, `messages`, `session_locations` or built-in views (`session_activity`, `location_occupancy`, `host_summary`) fails with `ERR_READONLY_ENTITY`.
2. **Single action**: Do not combine `status` with `location` in one statement.
3. **Allowed values**: `status` accepts only constant literals `'archived'` or `'closed'` (case-sensitive; `ERR_INVALID_SET_VALUE` otherwise).
4. **Mandatory `WHERE`**: `UPDATE` without `WHERE` fails with `ERR_UPDATE_NO_WHERE`.
5. **No partial hidden `LIMIT`**: `LIMIT`, `OFFSET`, and `ORDER BY` in SQL, as well as non-zero `RunOptions.PageLimit` / `RunOptions.PageOffset`, are rejected with `ERR_UPDATE_NO_LIMIT`.
6. **Service-layer eligibility**: `Result.Update.Targets` lists every row matching `WHERE`, including live Sessions. The service layer must inspect `SourceIndex`/`SourceRef` against live runtime ownership and reject ineligible mutations before mutating persisted state.

Both `'closed'` and `'archived'` only archive stopped, saved local Sessions. Confirmation checks the match again and holds the selected Sessions against AX resumes and permission restarts through the last write. If AX cannot establish ownership, or a concurrent edit changes a selected Session before commit, refresh and preview again. A native harness started outside AX does not participate in AX locks.

Cancellation or expiry before AX consumes the confirmation leaves the batch unapplied. Once consumed, the token cannot be reused. AX attempts the entire batch even if the caller disconnects or the token expires during the writes. After a lost response, check current archive status before previewing any remaining work.

## Session Metadata Updates

`UPDATE sessions SET ... WHERE ...` supports batch updates to AgentSwitch Session metadata without stopping harnesses, closing panes, or touching transcripts:

```sql
UPDATE sessions
SET name = 'Release review', group = 'v1-release', labels = 'env=prod team=core', archived = FALSE
WHERE harness = 'codex' AND group = 'draft'
```

- **Updatable fields**:
  - `name` (`string` or `NULL`): display name (valid UTF-8, no control characters, at most 256 characters; `NULL` or `''` clears it).
  - `group` (`string` or `NULL`): run/group name (valid UTF-8, no control characters, at most 256 characters; `NULL` or `''` clears it).
  - `labels` (`string` or `NULL`): replaces the Session's label set. Accepts space- or comma-separated bare or `key=value` tokens (at most 64 tokens, each <= 128 characters; `NULL` or blank clears all labels). Tokens are sorted and deduplicated into a canonical space-separated string. Specifying two different values for the same label key (for example `'env=prod env=staging'`) fails validation with `ERR_INVALID_SET_VALUE`.
  - `archived` (`bool`): `TRUE` or `FALSE` (`NULL` is rejected). Unlike `SET status = 'archived'|'closed'` (which requires stopped Sessions), metadata `SET archived = TRUE|FALSE` updates the archive flag on any eligible saved local Session without stopping a running harness.
- **Strict statement rules**:
  - Multiple metadata fields can be combined in one `SET` clause (duplicate assignments to the same field are rejected).
  - Metadata fields cannot be combined with `status` (`ERR_CONFLICTING_ASSIGNMENTS` when combined with `archived`; `ERR_UPDATE_MIXED_ASSIGNMENTS` otherwise) or with `location` (`ERR_UPDATE_MIXED_ASSIGNMENTS`).
  - `WHERE` is mandatory (`ERR_UPDATE_NO_WHERE`); `ORDER BY`, `LIMIT`, `OFFSET`, and paging options (`page_size`/`cursor`) are rejected (`ERR_UPDATE_NO_LIMIT`).
- **Eligibility and preview/confirm contract**:
  - Bounded by `[axql].max_update_rows` (default `500`, ceiling `10000`).
  - Only saved local Sessions are eligible (without `ON '<host>'` / `--host`, remote, native pane, observed-only, non-agent, and ambiguous rows fail closed with `axql_mutation_rejected`).
  - Previews return `action: "metadata"`, columns `id, status, action, name, group, labels, archived`, `total`, `unchanged` (rows already having the requested metadata), and `applied: 0`. If every matched row is unchanged or 0 rows match, no `confirm` token is minted (`requires_confirm` is omitted/false).
  - Confirmation re-checks every matched Session's on-disk metadata under per-Session locks before consuming the single-use token. Partial persistence errors return `axql_partial` with `applied` and `failed` keys; successful writes are not rolled back.

## Removing local AX records

`DELETE` removes entries from AX's local inventory. It does not stop an agent, remove a harness transcript, close a window, or send a command to a client. For routine cleanup use `UPDATE sessions SET archived = TRUE` instead: archived rows remain queryable.

Find the exact local identities first. A disconnected peer or a missing row does not prove anything is stopped.

```sql
SELECT id, description FROM sessions WHERE NOT live;
SELECT id, path FROM locations WHERE kind = 'concrete' AND NOT live;
```

Use one exact `id` or an `IN` list of string literals. Replace the sample values before previewing:

```sql
DELETE FROM sessions WHERE id = 'FULL_ID' AND NOT live;
DELETE FROM locations WHERE id IN ('FIRST_ID', 'SECOND_ID');
```

Additional conditions may narrow the match. A name, path, wildcard, age filter or `WHERE TRUE` alone is insufficient. No peer targeting, ordering, row slicing or paging. Only stopped, unambiguous saved Sessions and unused, closed concrete Locations qualify. Inspect the preview before authorizing the exact statement once. If a record changes or the preview expires, start again with a fresh read.

**Recovery.** AX hides only the saved Session revision you confirmed. A changed transcript or a new live owner can make it visible again. For an accidental deletion, stop other AX history edits, back up the state directory (`$XDG_STATE_HOME/ax`, normally `~/.local/state/ax`) and remove only that Session ID from `deleted-sessions.json`, then refresh. For a Location, keep each batch within the Location history of one Client. AX stores just the removed entries in `locations/deleted/<scope>/<receipt>.json`. To recover, merge only the missing keys into the corresponding `locations/<scope>.json` while AX history writers are stopped. Never replace newer history with the receipt. Restoring a record does not recreate a native window.

## Remote AXQL Targeting

AXQL can target a configured Relay (`ax connect`) or SSH (`[[host]]`) peer directly:

- **SQL clause**: append `ON '<host>'` to `CREATE LOCATION` or `UPDATE`:
  ```sql
  CREATE LOCATION 'tmux::release' ON 'devbox';
  UPDATE sessions SET group = 'release' ON 'devbox' WHERE harness = 'codex';
  UPDATE sessions SET status = 'archived' ON 'devbox' WHERE live = false AND updated_timestamp < AGO('14d');
  UPDATE sessions SET location = 'tmux::release' ON 'devbox' ORDER BY created_timestamp ASC LIMIT 5;
  ```
  The host expression must be a constant non-empty UTF-8 string literal (<= 64 characters, no slashes, whitespace, control characters, or leading `-`).
- **Surface options**: CLI `ax query --host <name>`, HTTP/MCP JSON `"host": "<name>"`, and JS SDK `ax.query(sql, { host: "<name>" })`. For `SELECT`, `--host`/`"host"` scopes the query to that peer (and echoes `"host"` in the response). For `CREATE LOCATION` and `UPDATE`, passing `--host`/`"host"` is equivalent to SQL `ON '<host>'`. Supplying both with different hosts fails (`axql_invalid`); combining a remote host with `--local` / `local_only: true` fails. `ON 'local'` / `--host local` targets the local host.
- **Authorization and strict 1-hop**:
  - Caller capabilities are enforced before any peer I/O: remote writes require `remote:write` **in addition to** `batch:write` and the action's domain scope (`metadata:write`, `location:write`, or `session:lifecycle`).
  - The receiving peer executes the stripped local statement via Relay RPC (`peerlink.MethodAXQL`) or SSH (`ax serve --axql`), enforcing its local `[peer_policy]` intersected with the caller's scopes and stripping `remote:write` so a peer can never forward to a second hop.
  - Peer policy denial returns `axql_read_only` (HTTP 403). An offline, unconfigured, unverified, or older peer lacking remote AXQL returns `axql_peer_unavailable` (HTTP 503).
- **Node-ID-pinned confirmation envelopes (`axqlr1.`)**:
  - On preview, the initiating host wraps the peer's single-use confirmation token in an HMAC-signed `axqlr1.` envelope bound to `host`, the peer's verified `node_id`, query hash, caller `ClientScope` digest, and an expiry derived from the peer's own `expires_at - snapshot_at` window (tolerating cross-host clock skew, capped at `2` minutes).
  - On confirm, the initiator verifies the `axqlr1.` envelope and re-checks the peer's live `node_id` (forcing a live SSH probe for SSH peers) before forwarding the inner token. A swapped host, changed `node_id`, altered query/scope, or expired envelope fails closed with `axql_stale_confirm`.

## Capability Scopes and Configurable Bounds

AXQL schema discovery, completion, and execution are governed by the caller's effective capability scopes (`internal/policy`) and `[axql]` configuration bounds:

| AXQL operation | Required caller scopes |
| --- | --- |
| `SELECT` (`sessions`, `locations`, `session_locations`, `location_occupancy`, `hosts`, `host_summary`, including joins/aggregates among them) | `read` |
| Any `SELECT` reading `messages` or `session_activity`, including nested reads | `read` + `transcript:read` |
| `UPDATE sessions SET status = ...` | `batch:write` + `metadata:write` |
| `UPDATE sessions SET name/group/labels/archived = ...` | `batch:write` + `metadata:write` |
| `UPDATE sessions SET location = ...` | `batch:write` + `session:lifecycle` |
| `CREATE LOCATION ...` | `batch:write` + `location:write` |
| `DELETE FROM sessions ...` | `batch:write` + `metadata:write`, local only |
| `DELETE FROM locations ...` | `batch:write` + `location:write`, local only |
| Any `CREATE` or `UPDATE` targeting a peer (`ON '<host>'` / `--host` / `"host"`) | Above scopes + `remote:write` (and receiving peer `[peer_policy]`) |

Schema endpoints (`GET /api/v1/query/schema` and MCP `ax_query_schema`) return `support.scopes` and filter entities (omitting `messages` and `session_activity` without `transcript:read`), `read_only`, field `updatable`/`allowed_set`, `writable_actions`, `allowed_update_fields`, and `creatable_entities` to match what the caller can actually run. Completion (`POST /api/v1/query/complete`) similarly omits write keywords, `ON`, `SET` fields, and transcript sources the caller lacks scopes for. Confirmation tokens bind the caller's effective scope set so changing scopes invalidates pending previews.

Execution row limits are configurable in `~/.config/ax/config.toml` under `[axql]` (0 uses the default; values above the hard ceiling fail config validation):

| `[axql]` setting | Default | Hard ceiling | Applies to |
| --- | --- | --- | --- |
| `max_result_rows` | `5000` | `100000` | Total `SELECT` rows across pages and effective `limits.max_limit` |
| `max_update_rows` | `500` | `10000` | Matched rows in `DELETE` and status or metadata `UPDATE` statements |
| `max_placement_rows` | `20` | `500` | Matched rows / `LIMIT` in `UPDATE sessions SET location = ...` |

## Searching large histories

SQLite reads the authorized message index through cursors. Filter early on `session_id`, `role`, sequence or timestamp. A selective predicate can narrow an index scan, but `LIMIT` alone does not bound the work needed to sort or group. Use `session_activity` for latest turns. Concurrent message cursors can hold up to 50,000 rows or an estimated 64 MiB; this is not a cap on the size of the history being searched.

## Limits, Diagnostics, and Completion

The CLI, MCP, and HTTP service return 100 rows per page by default, up to 500. The picker uses smaller pages. By default a `SELECT` can return at most 5,000 rows across pages (`[axql].max_result_rows`, ceiling 100,000), a status or metadata `UPDATE` can match at most 500 Sessions (`[axql].max_update_rows`, ceiling 10,000), and a placement `UPDATE` can place at most 20 Sessions (`[axql].max_placement_rows`, ceiling 500). A cursor expires after five minutes. A single-use confirmation expires after two minutes. If only some writes in a confirmed batch succeed, review the failed IDs and preview the remaining work again. Successful writes are not rolled back.

### Default Resource Limits (`axql.DefaultLimits()`)

| Limit | Default | Purpose |
| --- | --- | --- |
| `MaxQueryBytes` | `8192` | Maximum query string size in bytes |
| `MaxTokens` | `1024` | Maximum lexer tokens |
| `MaxASTDepth` | `64` | Maximum expression nesting depth |
| `MaxExprNodes` | `256` | Maximum AST expression nodes |
| `MaxColumns` | `64` | Maximum projected columns (including `*` expansion) |
| `MaxOrderBy` | `16` | Maximum `ORDER BY` terms |
| `MaxInList` | `128` | Maximum items inside `IN (...)` |
| `MaxLikePatternLen` | `256` | Maximum `LIKE`/`ILIKE` pattern byte length |
| `MaxLikeWildcards` | `32` | Maximum `%` and `_` wildcards in one pattern |
| `MaxLimit` | `10000` | Engine default; the AX service aligns this with `[axql].max_result_rows` (default `5000`, ceiling `100000`) |
| `MaxOffset` | `1000000` | Maximum SQL `OFFSET` value |
| `MaxJoins` | `8` | Joins across the statement, including comma joins, CTEs and subqueries |
| `MaxGroupBy` | `16` | Grouping expressions |
| `MaxAggregates` | `32` | Aggregate expressions |
| `MaxWindows` | `16` | Window expressions |

Default execution budgets:

- **200,000 intermediate join rows.** For indirect joins where AX cannot count tuples directly, it conservatively charges SQLite virtual machine steps against this budget. A nested or materialized join can hit the limit even when `COUNT(*)` returns a single row.
- **100,000 groups and two million work units.** A small `LIMIT` does not bound the work needed to join, group or sort the inputs.
- **64 MiB of estimated workspace.** AX samples the payload held by SQLite sorters and temporary B-trees. This is not a hard limit on heap use or resident memory. It excludes costs such as allocator overhead and temporary scalar buffers.

SQLite also limits compound statements (16 terms), function arguments (64) and individual values (at most 8 MiB). On a budget error or timeout, narrow the inputs and start again.

### Structured Diagnostics

Errors returned by `Parse`, `ParseWithOptions`, `NewSnapshot`, `Run`, and `Eval` wrap `*axql.Error` (extractable via `axql.AsError(err)`), containing one or more `Diagnostic` values with `Kind` (`limit`, `syntax`, `schema`, `type`, `semantic`, `runtime`), stable `Code`, human `Message`, UTF-8 byte `Span{Start, End}`, and optional `Hint`. Execution cancellation wraps `context.Canceled` / `context.DeadlineExceeded` via `Unwrap()`.

### Schema-Driven Contextual Completion

`axql.Complete(input, cursorByte)` clamps `cursorByte` to UTF-8 rune boundaries, scopes analysis to the active statement containing `cursorByte` (respecting quotes, escape strings, quoted identifiers, comments, and `;` delimiters via the engine lexer rules), and returns:

- `Replace Span`: full-buffer half-open byte range `[Start, End)` to replace with `candidate.InsertText`.
- `Context`: active grammatical slot (`statement`, `statement_end`, `select_list`, `from_entity`, `update_entity`, `create_target`, `create_name`, `target_host`, `qualified_field`, `set_field`, `set_value`, `where_expr`, `order_by`, `clause`, `alias`, `string`, `limit`, `offset`, plus join/group/window contexts).
- `Candidates`: deterministically ranked schema-driven suggestions covering core tables and built-in views (filtering read-only sources out of `UPDATE`), fields (resolved from `FROM`/`JOIN`/`UPDATE` and table aliases), updatable fields (`status`, `name`, `group`, `labels`, `archived`, `location`) and allowed `SET` values, `ON` remote targeting, built-in scalar/aggregate/window functions, operators, `SELECT` aliases in `ORDER BY`, and clause keywords. Over HTTP, candidates are filtered to the caller's effective capability scopes.

## Interactive Editor & Multi-Statement Worksheets

### Shared Lexical Statement Helpers

`internal/axql` provides statement-splitting helpers built directly on the engine's lexer rules for `'...'`, `E'...'`, `"..."`, `--`, and `/* ... */` (no second parser):

- `axql.SplitStatements(input)` extracts non-empty `StatementSlice` values in document order, ignoring empty `;` delimiters and comment-only segments while preserving unterminated literals/comments for strict engine diagnostics.
- `axql.StatementAt(input, cursorByte)` resolves the complete statement at `cursorByte` from any line of a multiline statement (including internal blank lines and standalone `;` lines), multiple statements on one line, or an unterminated final statement. Blank or comment-only lines outside a statement and empty `;` delimiters return `ok = false` so no neighboring statement runs unexpectedly.
- `axql.Highlight(input)` classifies sorted, non-overlapping UTF-8 byte spans (`HighlightKeyword`, `HighlightLiteral`, `HighlightFunction`, `HighlightEntity`, `HighlightString`, `HighlightNumber`, `HighlightComment`, `HighlightIdentifier`, `HighlightOperator`, `HighlightPunct`, `HighlightInvalid`) directly from the engine's tolerant lexer and built-in registries so live syntax highlighting stays accurate on incomplete, multiline, and wrapped queries without a separate parser.
- **Script bounds**: `axql.MaxScriptStatements` (`32`) and `axql.MaxScriptBytes` (`64 KiB`) fail fast with structured `*axql.Error` (`ERR_TOO_MANY_STATEMENTS` / `ERR_QUERY_TOO_LONG`) instead of silently dropping trailing statements. Each executed statement remains bounded by `DefaultLimits().MaxQueryBytes` (`8 KiB`), and the interactive picker buffer matches the `8 KiB` `.axql` file limit.

### AX and AXQL modes

In `ax pick`, press `;` from Sessions or Locations or click **AXQL** in the header. AX shows configured Session columns and actions. AXQL displays the projection in SQL order, including aliases and computed values. Both use the same grid and preview area. The worksheet uses about a third of the available height. In `INSERT`, semicolons are ordinary text. To rebind the switch, set `query = [":"]` under `[keys]`.

From results, `;` or the **AX** header returns without applying a filter. Switching back restores the workspace without executing SQL. Use `e` in results to hide or show only the editor. A write still requires its own confirmation.

#### Applying results to AX

Press `a` in the **active result** to apply a temporary filter across its pages. This is a display filter, not a write. AX uses source identities, not the spelling or values of displayed columns. For example, `SELECT description FROM sessions WHERE live;` still identifies each Session without projecting its ID.

| Source | What changes in AX |
|---|---|
| `sessions`, `messages`, `session_activity`, `session_locations` with verified `session_keys` | The Session list follows the query. Several rows for one Session count once. |
| `locations` | The tree shows matching Locations and their paths. Ancestors provide context, not extra matches. |
| `hosts` | Both pickers use the matched Host identities. Historical entries do not reconnect a Host or grant access. |
| `DISTINCT`, aggregates, `GROUP BY`, writes or rows without a supported identity | Inspect the result in AXQL. There is no filter to apply. |

Session filters refresh with the inventory. Location and Host filters capture the matching identities at Apply time. Refresh and apply again for a new set. AX refuses incomplete or unverifiable transfers rather than applying just one page or guessing from names. A filter with no matches never means “show everything.” Click a filter to clear it, or press `Esc` in AX after clearing any marks or search. Reapplying the same kind replaces its previous filter.

#### Editing and navigation

Press `;` in `ax pick` and check the editor name in the worksheet header. To choose an editor, set this in `~/.config/ax/config.toml`:

```toml
[axql]
editor = "auto"
```

`auto` (also the default when omitted) tries `nvim`, `vim`, `vi`, then `nano`. AX checks absolute `PATH` entries, mise shims, user bin directories and common platform installs for each name. It skips the current directory and doesn't run a shell. Set one exact name to request only that editor, or `builtin` to skip discovery. A missing editor or failed startup gives you a notice and the built-in editor. Check `nvim --version` (0.10+), the picker's `PATH` and init files or plugins if startup fails or times out. A recoverable init warning can leave Neovim active.

**Vim, vi and nano** run in the worksheet on Unix. They own focus and their normal keys until exit. The grid remains visible. In Vim or vi press `i`, type `SELECT name FROM hosts;`, then press `Esc` and enter `:wq`. Use `:q` to quit unchanged or `:q!` to discard unsaved changes. In nano (including macOS Pico) use `Ctrl-O`, `Enter`, `Ctrl-X`. Vim and vi must enable bracketed paste for AX to forward a paste safely.

After a successful exit AX imports the last write to the private temporary file, never unsaved text or an editor selection. Changing the draft starts review at the first byte in `builtin` Normal mode. Move the cursor or select text before pressing `Ctrl-R` to run. Press `i` in Normal mode or results to reopen the editor. Entering it cancels pending write approvals. Saving, quitting and pasting never run SQL. Use `builtin` or Neovim on platforms without PTY support.

If AX rejects a write (for example, more than 8 KiB), it keeps the previous draft. For a recoverable file, the notice names a private folder under the picker's temporary directory (`$TMPDIR` or the system default). Open `worksheet.axql` there to recover the edit, then remove the folder. A final newline added by the editor at the size limit does not prevent saving.

**Neovim** starts only when you open the worksheet. Your usual configuration, plugins and mappings run with your permissions. The `axql` buffer opens in Insert mode with syntax highlighting. Type `SELECT upd` to see `updated_timestamp` with its type and description in the native completion menu. AX uses the same suggestions as `builtin`, without an extra plugin or language server. Narrow windows may clip descriptions. Suggestions do not select or insert anything as you type.

| Control | Action |
|---|---|
| `Tab` in Insert | Show suggestions if hidden or move to the next one. `Ctrl-N` / `Ctrl-P` cycle, `Ctrl-Y` accepts and `Ctrl-E` dismisses. `Enter` starts a new line. |
| `Shift+Enter` or `Ctrl-R` | Run the complete statement at the cursor. In Visual mode run only the exact selection, up to 32 statements in document order. `Ctrl-R` replaces native redo or register insertion here. |
| `Ctrl-S` / `Ctrl-O` | Save the selection or current statement as a named `.axql` query / load a named query. Overwriting needs confirmation. Save or discard a modified draft before loading. |
| `Tab` in Normal | Focus existing results. From results, `i`, `/` or `Tab` returns to the worksheet. |

Try `SELECT name FROM hosts;` and press `Ctrl-R`. In Neovim, `Esc` leaves Insert or Visual mode, not the worksheet. `;` and `q` stay native. Use `:q` to close an unchanged worksheet, `:w` to save the private draft, `:wq` to save and close or `:q!` to discard changes since opening or the last write. A draft write never runs SQL or changes a named query. While a query is running, `Esc` cancels it.

AX also keeps the draft when you hide the editor or leave via results. It restores without running from `$XDG_STATE_HOME/ax/axql-draft.json` (default `~/.local/state/ax/axql-draft.json`, mode `0600`, 8 KiB UTF-8 limit). Results and approvals are not stored. Plugins can keep their own history.

The built-in editor supports multiline input, `Tab` to accept a suggestion, `Ctrl-N`/`Ctrl-P` to cycle, arrows or `hjkl` in Normal, `v`/`V` selection, `y` to copy a selection, `x` to delete and `i` to insert. `Esc` from Normal focuses results or closes the editor. Use Neovim for full motions, registers and undo.

**Move between panes.** `J` moves down through the visible worksheet, results and detail preview. `K` moves up. Neither wraps. In the built-in editor and Neovim, use Normal mode. In Neovim these keys replace join and lookup only in the AXQL buffer. Vim, vi and nano keep their own keys until exit. From results use `Ctrl-D`/`Ctrl-U` to scroll the preview, not `J`/`K`.

**Copy from results.** `h`/`j`/`k`/`l` move by cell, `0`/`$` go to the first/last column and `g`/`G` to the first/last data row on this page. `v` selects a rectangle on this page. `V` selects a whole column across all pages of the active `SELECT`; extend with `h`/`l`. SQL and AXQL row limits still apply, with a 4 MiB copy cap. `y` copies the cell or selection with tabs between columns and newlines between rows. `Esc` clears the selection. On a pending write, `y` without a selection opens review; with a selection it only copies.

**Copy from detail.** Move through rendered text with `hjkl`, `0`/`$` (line ends) and `g`/`G` (top/bottom). Select characters with `v` or lines with `V`, copy with `y`, or clear with `Esc`.

- **Other grid controls**: `d`/`u` step by half a page; toggle stacked vs. side-by-side layout with `|` and the Locations sidebar with `B`/`H`. Switch ordered result sets with `{` / `}`, page the active result with `[` / `]` (`p` / `n`, `PgUp` / `PgDn`), refresh only the active result with `r` (`Shift+Enter`/`Ctrl-R`), save only the active SQL with `s`, load with `o` (`Ctrl-S`/`Ctrl-O` in the editor), and refocus the full draft with `i`, `/`, or `Tab`. Native Session mutation, mark, sort, and drag actions are blocked while projected AXQL results are active.
- **Visit (`Enter`)**: Open a verified Session row with `Enter` or double-click. Only non-aggregated results with an unambiguous Session owner support a visit. Applying a filter with `a` does not visit any row.
- **Lazy Preview & Caveats**:
  - Session-bearing results (`sessions`, `session_locations`, `session_activity`, joins on `sessions`) with an authorized local or peer `session_keys[i]` lazily load the same transcript or live-pane preview as the live picker through the shared LRU preview cache and async feed, falling back safely to row detail when unavailable.
  - Selected `messages` rows with an authorized local saved Session and verified canonical `msg:<hex>` key lazily scan only that single local Session (stopping on exact SHA-256 key match) to show exact message content — never inferring by column name, never substituting another message after rotation, never overfetching, and never pulling unauthorized remote history. Remote, observed-only, rotated, or non-canonical rows fall back safely to row detail.
  - General non-Session tables/views (`locations`, `hosts`, `location_occupancy`, `host_summary`), aggregates, and `UPDATE`/`CREATE` mutation contexts always show sanitized, bounded row detail (including partial-failure details).
  - Stale cross-row and cross-host async preview responses are ignored on selection, page, result, or query changes. On compact screens (`40x12`), the stacked preview auto-hides while the inline editor is open so headers and rows stay legible; press `e` in results to hide the editor and inspect full results alongside the preview pane.
- **Separate approvals**: Ordered runs pause at each write preview. With no selection, press `y` to open the prompt, select **yes** and press `Enter` to approve only that statement. Declining, an error or a partial failure stops the remaining queue without replaying or rolling back earlier writes. Do not retry a denial with higher permissions.

### Editing the worksheet externally

With `editor = "builtin"` or after fallback, press `Ctrl-X` in the focused worksheet. AX gives the external editor the terminal and a private temporary `.axql` file containing the **whole draft**. In embedded Neovim `Ctrl-X` keeps its native meaning.

1. For example, start `VISUAL=vim ax pick` in a Unix shell with the built-in preference. Press `;`, then `Ctrl-X`.
2. In Vim or vi, save and quit with `:wq`, or use `:q!` **before saving** to discard edits. In nano, write with `Ctrl-O`, confirm the filename, then exit with `Ctrl-X`.
3. Check the returned text. AX does not execute it or overwrite a named query. Place the cursor on a statement and press `Shift+Enter` or `Ctrl-R` to run it. Use `Ctrl-S` in AX to save a named query.

The process running the picker looks up `VISUAL`, then `EDITOR`. If neither is set it tries `nvim`, `vim`, `vi`, then `nano` on `PATH`. Use a trusted executable with literal arguments; no shell expansion or pipelines. The editor must wait for the file to be closed. A popup inherits its launch environment, which can differ from an interactive shell. Host filters never launch an editor on a queried peer.

The file must contain at most 8 KiB of UTF-8 with no NUL bytes. If the editor cannot start, exits unsuccessfully or returns an invalid or blank file, keep editing the original draft in AX. Use `Ctrl-L` in AX to clear it intentionally. The built-in editor remains available without a supported external editor, including on Windows. AX cleans up its temporary file; the editor's own history and backups follow its configuration.

## Programmable Picker Controls

Native terminal picker controls and named read-only views can be programmed with AXQL under `[picker]` in `~/.config/ax/config.toml`. Omitting `[picker]` preserves the default picker behavior with no extra overhead.

### Discovery and Keys

| Control | Key (rebindable under `[keys]`) | Behavior |
| --- | --- | --- |
| **Filters & Presets** | `f` (`filters`) | In Sessions or Locations, opens the live-toggle menu for Session Filters, Location State, Location Filters, Panes presets, and **AXQL views** (`Space`/`Enter` toggle/open, `c`/`x` clear active filters, `Esc`/`q` close; clicking `Filters: ↻ …` on the toolbar opens the same menu). |
| **AXQL View Controls** | `f` (in AXQL results) | Opens result-mode controls for the active named view: switch views (`AXQL views…`), override **Host Scope**, toggle compatible entity State/Panes/Filter/Group presets, clear view refinements (`c`/`x`), or return to Sessions (`Back to Sessions`). |
| **Session State** | `t` (`scope`, Sessions focus) | Cycles enabled Session State presets (clicking `State: ↻ …` or `⚑ N need you` works as usual). In Locations focus, `t` keeps creating an empty Location. |
| **Group** | `b` (`group_by`) | Cycles enabled Group presets for the focused pane (Sessions or Locations tree). `Space` folds/unfolds; `-` / `=` collapses/expands all. |
| **Panes** | `p` (`toggle_panes`) | Instant binary show/hide when no custom `[[picker.panes]]` / `default_panes` is configured and preset is `on`/`off`; opens the Panes preset chooser when custom panes presets or `tools`/`shells` are used. |
| **Reset View** | `Ctrl-R` (`reset_view`) | Clears active preset filters, Location state/grouping, and non-binary panes filters, restoring the enabled default State while preserving Session grouping and layout. |

### Configuration Reference (`[picker]`)

Top-level `[picker]` defaults:

- `default_state`: Session State preset ID (overrides the automatic Live Locations `All + subagents` switch when set explicitly).
- `default_group`: Session Group preset ID (used when no saved grouping exists in `ui.json`, or when the saved group is disabled).
- `default_panes`: Panes preset ID (`"on"`, `"off"`, `"tools"`, `"shells"`, or custom ID).
- `default_location_state`: Location State preset ID (`"all"`, `"live"`, `"with_sessions"`, `"shell_only"`, or custom ID).
- `default_location_group`: Location Group preset ID (`"none"`, `"host"`, `"mux"`, `"kind"`, `"live"`, or custom ID).
- `default_filters`: list of Session filter IDs enabled at startup.
- `default_view`: named `[[picker.view]]` ID to open automatically once initial inventory is ready (never auto-runs if the view reads transcripts).

Ordered preset tables (reusing a built-in `id` overrides its `label`, expression/query, or `default`, or hides it with `enabled = false`):

- **`[[picker.state]]`**: `id`, `label`, `target` (`"sessions"` default, `"locations"`, or `"hosts"`), `where` (single AXQL boolean expression), `include_panes` (optional bool for Sessions states), `enabled`, `default`.
  - Built-in Session IDs: `top_level`, `live_top_level`, `needs_you`, `working`, `idle`, `all`, `live`, `subagents`, `archived`.
  - Built-in Location IDs: `all`, `live`, `with_sessions`, `shell_only`.
  - Built-in Host IDs: `all`, `online` (`status IN ('local', 'online')`), `configured` (`configured = true`).
- **`[[picker.filter]]`**: `id`, `label`, `target` (`"sessions"` default, `"locations"`, `"hosts"`, or `"panes"`), `set` (optional toggle-set name), `where`, `enabled`, `default`.
  - **Composition**: active filters sharing the same non-empty `set` combine with **OR**; distinct sets and filters without a `set` combine with **AND**, and **AND** with the active State and Host/Client/Location scopes.
  - Built-in Session IDs: `live`, `needs_you` (`set = "attention"`), `working` (`set = "attention"`), `unread`, `managed`, `yolo`, `detached`, `archived`.
  - Built-in Location IDs: `live`, `active` (With Sessions), `shell_only`, `local` (`set = "locality"`), `remote` (`set = "locality"`).
  - Built-in Host IDs: `online` (`set = "status"`), `disconnected` (`set = "status"`), `configured`.
- **`[[picker.group]]`**: `id`, `label`, `target` (`"sessions"` default, `"locations"`, `"hosts"`, or `"panes"`), `by` (ordered list of AXQL scalar expressions), `enabled`, `default`.
  - **Grouping semantics**: `by` expressions project per-row scalar keys (never `GROUP BY` aggregates), keeping every matching row navigable under combined headers (`dim1 / dim2`). In Sessions, `Needs you` alerts surface inside folded groups; non-agent panes share compatible groups (`mux`, `dir`) and otherwise bucket under `Non-agent panes`. In Locations, concrete rows partition by their own group tuple while preserving parent ancestry inside each section. On named views, per-row grouping stably buckets rows while preserving `SELECT` `ORDER BY` within each bucket (unavailable on aggregated or transcript views).
  - Built-in Session IDs: `none`, `host`, `dir`, `harness`, `location`, `mux`, `model`, `run`, `state`, `status`, `lifecycle`, `activity`, `effort`, `yolo`, `archived`, `project`.
  - Built-in Location IDs: `none`, `host`, `mux`, `kind`, `live`.
  - Built-in Host IDs: `none`, `status`, `configured`.
- **`[[picker.panes]]`**: `id`, `label`, `where`, `enabled`, `default`.
  - Evaluates against a strictly **picker-local**, read-only `panes` source with fields `id`, `process` (normalized executable basename only — never command arguments), `shell` (bool), `title`, `dir`, `dir_exists`, `host`, `mux`, `location`, `location_id`, `live`, and `updated_timestamp`.
  - `panes` is unavailable in `ax query`, HTTP, and MCP. Non-agent panes remain non-agent rows and cannot be mutated as Sessions.
  - Built-in IDs: `on` (Show all), `off` (Hide all), `tools` (`shell = false`), `shells` (`shell = true`).
- **`[[picker.view]]`**: `id`, `label`, `query` (one read-only `SELECT`, including `WITH`), `enabled`, `default`. Generic views can change Host scope but cannot take source-specific refinements or supply AX identities. Standalone `where` and `by` presets use the narrower validated predicate and scalar expression grammar, not arbitrary SQLite statements.
  - Built-in View IDs:
    - `sessions_live` (**Live Sessions**): live non-archived `sessions` ordered by `updated_timestamp DESC`.
    - `sessions_needs_you` (**Needs You**): live `sessions` waiting on `input`, `auth`, or `done`.
    - `locations_live` (**Live Locations**): live `kind = 'concrete'` `locations` ordered by `session_count DESC, path ASC`.
    - `hosts_overview` (**Hosts**): `host_summary` ordered by `live_session_count DESC, name ASC`.
  - **Result-mode controls & Host defaults**: pressing `f` while viewing results offers only presets validated against the view's entity (`sessions`, `locations`/`location_occupancy`, `hosts`/`host_summary`, or `panes`). Custom `default = true` presets with `target = "hosts"` automatically seed `hosts` and `host_summary` views when activated. Fresh view activation always initializes **Host Scope** from the picker's active `Host` filter (`m`), never silently broadening past it.
  - **Actions in shared grid**: non-aggregated Session-owning views (`sessions`, `session_locations`, `messages`, `session_activity`) support `Enter` directly to open the highlighted Session and `a` to apply matching Sessions via `session_keys` — except `a` is disabled when a **Client** scope (`X`), view State/Filter refinement (`f`), or picker-local `panes` source is active (so refresh never drops Client scope; clear that scope and reopen the view, clear refinements with `c`, or press `Enter` directly). Grouped and aggregate rows are for inspection only.

### Saved `.axql` Queries vs. Named Views (`[[picker.view]]`)

| Aspect | Saved `.axql` Queries (`queries/*.axql`) | Named Views (`[[picker.view]]` in `config.toml`) |
| --- | --- | --- |
| **Access** | AXQL editor (`o` / `s` or `Ctrl-O` / `Ctrl-S`), `ax query --saved NAME`, `ax query --edit NAME` | `f` → **AXQL views**, `f` in AXQL results, or startup `default_view` |
| **Statements** | One statement for `ax query --saved NAME`. For a script, load the file in the worksheet and run the current statement or a reviewed selection. | Single read-only `SELECT` statement only (validated at config load) |
| **Draft & Controls** | Loads into and edits the AXQL worksheet buffer | Runs directly in the shared typed grid without disturbing any AXQL draft; supports result-mode `f` Host/State/Filter/Group controls (non-transcript views) |

### Example (`~/.config/ax/config.toml`)

```toml
[picker]
default_state = "recent_work"
default_group = "host_dir"
default_panes = "editors"
default_location_group = "host_mux"
default_filters = ["managed"]
default_view = "hosts_overview"

[[picker.state]]
id = "recent_work"
label = "Recent Work"
where = "archived = false AND updated_timestamp >= AGO('12h')"
include_panes = true

[[picker.state]]
id = "idle"
enabled = false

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
id = "host_dir"
label = "Host + Dir"
by = ["COALESCE(host, 'local')", "dir"]

[[picker.filter]]
id = "api_win"
label = "API Windows"
target = "locations"
where = "window = 'api'"

[[picker.group]]
id = "host_mux"
label = "Host + Client"
target = "locations"
by = ["COALESCE(host, 'local')", "mux"]

[[picker.state]]
id = "online_hosts"
label = "Online Hosts"
target = "hosts"
where = "status IN ('local', 'online')"
default = true

[[picker.panes]]
id = "editors"
label = "Editors"
where = "process IN ('nvim', 'vim')"

[[picker.view]]
id = "active_hosts"
label = "Active Hosts"
query = "SELECT name, status, live_session_count, location_count FROM host_summary WHERE live_session_count > 0 ORDER BY live_session_count DESC, name ASC"

[[picker.view]]
id = "editor_panes"
label = "Editor Panes"
query = "SELECT process, title, mux, location, dir FROM panes WHERE process IN ('nvim', 'vim') ORDER BY updated_timestamp DESC"

[[picker.view]]
id = "recent_prompts"
label = "Recent Prompts"
query = "SELECT id, name, last_user_timestamp, last_user_message FROM session_activity WHERE last_user_timestamp IS NOT NULL ORDER BY last_user_timestamp DESC LIMIT 30"
```

### Limits, Safety, and Recovery

- **Read-only, bounded execution**: Preset predicates, group projections, and `[[picker.view]]` queries must be read-only AXQL (no stacked statements, no mutations) and obey AXQL expression limits and `[axql].max_result_rows` (default `5000`, ceiling `100000`). Non-transcript presets and views evaluate over the picker's in-memory inventory with zero disk or network I/O on redraw; time-relative expressions (`AGO(...)`, `CURRENT_DATETIME()`) refresh in memory.
- **Transcript restrictions**: Named views referencing `messages` or `session_activity` (directly or via `JOIN`) target **local** or **one explicit peer** (never cross-host **All hosts** fan-out; defaulting to `local` when Host is All) and are **never** auto-run on startup even when set as `default_view` (the picker stays on Sessions with an explicit notice). They run only on explicit `f` → **AXQL views** activation via the authorized AXQL query service (`transcript:read` on scoped clients) and disable per-view filter/state/group refinements in `f`.
- **Panes restrictions**: `[[picker.panes]]` and `panes`-rooted named views are strictly **local-only** (remote host scope is rejected explicitly, and `f` locks Host Scope to `local only (panes)`). `panes.process` exposes only the normalized executable basename (never command arguments), `panes` is never exposed on `ax query`, HTTP, or MCP, and `panes` `off` cannot be combined with a `panes` view.
- **Explicit failure and identity guards**: Invalid predicates or queries fail at config load and fail closed in the picker with a notice rather than broadening. Presets preserve Host (`m`), Client (`X`), and Location scopes, never fabricate verified `session_locations` from display hints, and exclude ambiguous duplicate Session keys from filter matches.
- **Safe defaults and recovery**: Disabling built-in states (`top_level`, `all`, `needs_you`) or `on` panes resolves through enabled defaults rather than blanking the picker. Press `f` then `c` to clear active filters or view refinements, `Esc`/`q` from named-view results to return to Sessions, `Enter` on a concrete Location to reveal hidden Sessions, `Ctrl-R` to reset active native filters/state, or run `AX_CONFIG=/dev/null ax` to launch with built-in defaults while fixing `config.toml`.
