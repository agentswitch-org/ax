import { SessionError, sendError } from "./client-api.js";

/** @typedef {{localOnly?: boolean, host?: string, pageSize?: number, cursor?: string, signal?: AbortSignal}} QueryOptions */
/** @typedef {{name: string, type: string, nullable: boolean, indexed: boolean, updatable?: boolean, allowed_set?: string[]}} QueryField */
/** @typedef {{entities: {name: string, read_only: boolean, primary_key: string[], fields: QueryField[]}[],
 * functions: {name: string, signature: string, return_type: string}[], limits: Record<string, number>,
 * like_syntax?: {standard_wildcards?: boolean, bare_wildcard: string, quoted_wildcard: string, quoted_literal: string, bare_escape: string},
 * support: {enabled: boolean, allow_write: boolean, read_only?: boolean, scopes?: string[], max_page_size: number, max_result_rows: number, max_update_rows: number,
 * max_placement_rows?: number, writable_actions?: string[], allowed_update_fields?: string[], creatable_entities?: string[], deletable_entities?: string[]},
 * read_only: boolean, allow_write: boolean, local_only?: boolean, max_body_bytes?: number}} QuerySchema */
/** @typedef {{kind: 'select'|'update'|'delete'|'create', entity: string, host?: string, columns: string[], column_types: string[],
 * rows: (string|number|boolean|null)[][], keys?: string[], session_keys?: string[], aggregated?: boolean, total: number, snapshot_at: string,
 * page_size?: number, has_more?: boolean, next_cursor?: string, preview?: string, action?: string,
 * requested_status?: string, requires_confirm?: boolean, confirm?: string, expires_at?: string,
 * destination?: string, destination_mux?: string, destination_instance?: string, destination_parent_id?: string,
 * already_placed?: number, will_resume?: number, will_unarchive?: number, will_move?: number, will_prefer?: number,
 * applied: number, unchanged?: number, already_archived?: number, read_only?: boolean}} QueryResult */
/** @typedef {{replace: {start: number, end: number}, context: string,
 * candidates: {label: string, insert_text: string, kind: string, detail?: string, description?: string}[]}} Completion */

const SESSION_ENTITIES = new Set(["sessions", "messages", "session_activity", "session_locations"]);
const DISPLAY_ENTITIES = new Set(["query", "hosts", "locations", "host_summary", "location_occupancy"]);
const TRANSCRIPT_ENTITIES = new Set(["messages", "session_activity"]);

function queryError(status, data) {
  const err = sendError(status, data);
  // Keep server text out of the default Error message and stack. Diagnostics
  // can contain user input; expose the documented fields, never a raw body.
  if (err.code.startsWith("axql_")) {
    if (typeof data.error === "string") err.error = data.error;
    for (const field of ["diagnostics", "rejected", "failed"]) {
      if (Array.isArray(data[field])) err[field] = data[field];
    }
    if (Number.isSafeInteger(data.applied)) err.applied = data.applied;
  }
  return err;
}

function input(ok, message) {
  if (!ok) throw new SessionError("invalid_input", message);
}

function valid(ok) {
  if (!ok) throw new SessionError("invalid_response", "Invalid AXQL response");
}

function checkText(query) {
  input(typeof query === "string" && !/[\0\p{Cs}]/u.test(query), "Expected Unicode AXQL text without NUL");
}

function editorBoundary(query, cursor) {
  checkText(query);
  const bytes = new TextEncoder().encode(query);
  const boundary = n => Number.isInteger(n) && n >= 0 && n <= bytes.length && (n === bytes.length || (bytes[n] & 0xc0) !== 0x80);
  input(cursor === undefined || boundary(cursor), "Expected a UTF-8 byte offset at a character boundary");
  return boundary;
}

function token(value) {
  return typeof value === "string" && !!value && !/[\s\p{Cc}\p{Cs}]/u.test(value);
}

function validSegment(value) {
  return typeof value === "string" && !!value && value !== "." && value !== ".." && !value.startsWith("-") &&
    value === value.trim() && !/[/\\\s\p{Cc}\p{Cs}]/u.test(value);
}

function validHost(host) {
  return validSegment(host);
}

function validPeerHost(host) {
  return validSegment(host) && host.toLowerCase() !== "local";
}

function validSessionKey(key, scope) {
  if (typeof key !== "string" || !key) return false;
  if (scope.peer) {
    return key.startsWith(`${scope.peer}/`) && validSegment(key.slice(scope.peer.length + 1));
  }
  if (scope.localOnly) {
    return validSegment(key);
  }
  const slash = key.indexOf("/");
  if (slash < 0) return validSegment(key);
  return validPeerHost(key.slice(0, slash)) && validSegment(key.slice(slash + 1));
}

function queryBody(query, options, paging) {
  checkText(query);
  input(query.trim() && options && typeof options === "object" && !Array.isArray(options), "Expected one AXQL statement and options");
  // Never silently drop a misspelled scope or accept an inline confirmation.
  for (const key of Object.keys(options)) {
    input(key === "signal" || key === "localOnly" || key === "host" || key === "pageSize" || (!paging && key === "cursor"), "Unknown AXQL option");
  }
  const { localOnly, host, pageSize, cursor } = options;
  input(localOnly === undefined || typeof localOnly === "boolean", "Expected a boolean localOnly");
  input(host === undefined || validHost(host), "Expected a valid host alias");
  input(!localOnly || !host || host.toLowerCase() === "local", "A peer host conflicts with localOnly");
  input(pageSize === undefined || (Number.isSafeInteger(pageSize) && pageSize > 0), "Expected a positive pageSize");
  input(cursor === undefined || token(cursor), "Expected an opaque query cursor");
  return { query, host, local_only: localOnly, page_size: pageSize, cursor };
}

function checkHost(result, body) {
  valid(result.host === undefined || validPeerHost(result.host));
  if (body.local_only === true || body.host?.toLowerCase() === "local" ||
      (result.kind === "select" && body.host === undefined)) {
    valid(result.host === undefined);
  } else if (body.host !== undefined) {
    valid(result.host === body.host);
  }
}

const METADATA_COLUMNS = ["id", "status", "action", "name", "group", "labels", "archived"];
const METADATA_ACTION_TRANSITIONS = Object.assign(Object.create(null), {
  update_metadata: "updated_metadata",
  update: "updated",
  unchanged: "unchanged",
});

function checkMetadataReceipt(preview, result) {
  valid(preview.columns.length === METADATA_COLUMNS.length &&
    result.columns.length === METADATA_COLUMNS.length &&
    METADATA_COLUMNS.every((col, i) => preview.columns[i] === col && result.columns[i] === col) &&
    result.column_types.length === preview.column_types.length &&
    result.column_types.every((t, i) => t === preview.column_types[i]) &&
    result.rows.length === preview.rows.length);
  for (let i = 0; i < preview.rows.length; i++) {
    const pRow = preview.rows[i], rRow = result.rows[i];
    const wantAction = METADATA_ACTION_TRANSITIONS[pRow[2]];
    valid(wantAction !== undefined && rRow[2] === wantAction &&
      rRow[0] === pRow[0] &&
      rRow[3] === pRow[3] && rRow[4] === pRow[4] && rRow[5] === pRow[5] && rRow[6] === pRow[6]);
  }
}

function strings(values) {
  return Array.isArray(values) && values.every(v => typeof v === "string" && v.length > 0);
}

// SQLite expressions can change storage class between rows. Only the explicit
// "unknown" tag permits mixed scalars; never infer a type from the first page.
const cellTypes = {
  string: v => typeof v === "string",
  timestamp: v => typeof v === "string",
  bool: v => typeof v === "boolean",
  int: Number.isSafeInteger,
  float: Number.isFinite,
  null: v => v === null,
  // JSON decoding may already have rounded a SQLite integer. Without a
  // declared float type we cannot distinguish it from an integral REAL.
  unknown: v => typeof v === "string" || typeof v === "boolean" ||
    (Number.isInteger(v) ? Number.isSafeInteger(v) : Number.isFinite(v)),
};

function checkTable(result) {
  const { columns, column_types, rows, keys = [], total, snapshot_at } = result;
  // SQLite preserves repeated labels. Cells are positional; only row keys
  // must be unique, both here and across the pages of a result.
  valid(strings(columns) && columns.length && strings(column_types) && columns.length === column_types.length &&
    column_types.every(type => Object.hasOwn(cellTypes, type)) &&
    Array.isArray(rows) && rows.every(row => Array.isArray(row) && row.length === columns.length &&
      row.every((cell, i) => cell === null || cellTypes[column_types[i]](cell))) &&
    strings(keys) && keys.length === rows.length && new Set(keys).size === keys.length &&
    Number.isSafeInteger(total) && total >= rows.length &&
    typeof snapshot_at === "string" && Number.isFinite(Date.parse(snapshot_at)));
}

function checkPage(page, body) {
  const { kind, entity, page_size, rows, next_cursor, has_more = false, aggregated = false } = page;
  valid(kind === "select" && (SESSION_ENTITIES.has(entity) || DISPLAY_ENTITIES.has(entity)) &&
    typeof aggregated === "boolean" && typeof has_more === "boolean" &&
    page.applied === 0 && !page.confirm && !page.requires_confirm &&
    page.action === undefined && page.preview === undefined && page.destination === undefined &&
    (page.expires_at === undefined || (typeof page.expires_at === "string" && Number.isFinite(Date.parse(page.expires_at)))) &&
    Number.isSafeInteger(page_size) && page_size > 0 && rows.length <= page_size &&
    (has_more
      ? rows.length > 0 && rows.length < page.total && token(next_cursor) && next_cursor !== body.cursor
      : next_cursor === undefined && (body.cursor !== undefined || rows.length === page.total)));
  if (entity === "query") {
    const opaque = aggregated ? /^grp:[0-9a-f]{32}$/ : /^row:[0-9a-f]{32}$/;
    valid(!rows.length || page.keys.every(key => opaque.test(key)));
  }
  if (!aggregated && SESSION_ENTITIES.has(entity)) {
    const { session_keys = [] } = page;
    const localOnly = body.local_only === true || body.host?.toLowerCase() === "local" ||
      (TRANSCRIPT_ENTITIES.has(entity) && body.host === undefined);
    const scope = { peer: page.host || "", localOnly };
    valid(strings(session_keys) && session_keys.length === rows.length &&
      session_keys.every(key => validSessionKey(key, scope)));
  } else {
    valid(page.session_keys === undefined);
  }
}

// Validate both the preview and the eventual receipt. A CREATE acquires
// its parent ID on apply; placement must already have pinned that ID.
function checkWrite(result) {
  const { kind, entity, action, total, destination, destination_mux, destination_instance, destination_parent_id } = result;
  valid(!result.read_only && !result.has_more && !result.next_cursor && !result.aggregated &&
    result.session_keys === undefined && result.page_size === undefined &&
    Number.isSafeInteger(result.applied) && result.applied >= 0 && result.rows.length === total);
  if (action === "delete") {
    const localSession = entity === "sessions";
    const columns = ["id", "status", "action", "description"];
    valid(kind === "delete" && (localSession || entity === "locations") && result.host === undefined &&
      (result.applied === 0 || result.applied === total) &&
      result.columns.length === columns.length && columns.every((col, i) =>
        col === result.columns[i] && result.column_types[i] === "string") &&
      result.rows.every(([key, status, verb, description], i) =>
        key === result.keys[i] && typeof description === "string" &&
        verb === (result.applied ? "deleted" : "delete") &&
        (localSession ? validSegment(key) && ["stopped", "archived"].includes(status) :
          /^loc:[a-f0-9]{32}$/.test(key) && status === "closed")));
    return total;
  }
  const sessions = kind === "update" && entity === "sessions";
  if (action === "archive") {
    valid(sessions && ["archived", "closed"].includes(result.requested_status));
  } else if (action === "metadata") {
    valid(sessions);
  } else {
    valid(strings([destination, destination_mux, destination_instance]));
    if (action === "create") {
      valid(kind === "create" && entity === "locations" && total === 1 &&
        (result.applied ? strings([destination_parent_id]) : destination_parent_id === undefined));
      return 1;
    }
    valid(sessions && action === "place" && strings([destination_parent_id]));
  }
  const unchanged = (action === "archive" ? result.already_archived : action === "metadata" ? result.unchanged : result.already_placed) ?? 0;
  valid(Number.isSafeInteger(unchanged) && unchanged >= 0 && unchanged <= total);
  return total - unchanged;
}

export function queryClient(api) {
  // Only this client's original, unchanged review can authorize one attempt.
  const previews = new WeakMap();
  return {
    /** @param {{signal?: AbortSignal}} [options] @returns {Promise<QuerySchema>} */
    async querySchema({ signal } = {}) {
      const schema = await api.querySchema({ signal, onError: queryError });
      valid(Array.isArray(schema.entities) && Array.isArray(schema.functions) && schema.limits && schema.support?.enabled === true &&
        typeof schema.allow_write === "boolean" && schema.read_only === !schema.allow_write && schema.support.allow_write === schema.allow_write &&
        (schema.support.read_only === undefined || schema.support.read_only === schema.read_only) &&
        (schema.local_only === undefined || typeof schema.local_only === "boolean") &&
        (schema.like_syntax?.standard_wildcards === undefined || typeof schema.like_syntax.standard_wildcards === "boolean") &&
        (schema.support.scopes === undefined || strings(schema.support.scopes)));
      return schema;
    },

    /** @param {string} query @param {{cursor?: number, signal?: AbortSignal}} [options] UTF-8 byte offset. @returns {Promise<Completion>} */
    async completeQuery(query, { cursor, signal } = {}) {
      const boundary = editorBoundary(query, cursor);
      const result = await api.completeQuery(query, cursor, { signal, onError: queryError });
      const { start, end } = result.replace ?? {};
      valid(boundary(start) && boundary(end) && start <= end && typeof result.context === "string" && Array.isArray(result.candidates) &&
        result.candidates.every(c => typeof c?.label === "string" && typeof c.insert_text === "string" && typeof c.kind === "string"));
      return result;
    },

    async queryStatements(query, options = {}) {
      input(options && typeof options === "object" && !Array.isArray(options) && Object.keys(options).every(k => k === "cursor" || k === "signal"),
        "Expected only an optional byte cursor and signal");
      const { cursor, signal } = options;
      input(cursor !== undefined || !Object.hasOwn(options, "cursor"), "Omit cursor to request all statements");
      const boundary = editorBoundary(query, cursor);
      const result = await api.queryStatements(query, cursor, { signal, onError: queryError });
      valid(Array.isArray(result.statements) && (cursor === undefined || result.statements.length <= 1));
      let previousEnd = 0;
      const statements = result.statements.map(span => {
        const { start, end } = span ?? {};
        valid(boundary(start) && boundary(end) && previousEnd <= start && start < end);
        previousEnd = end;
        return { start, end };
      });
      return { statements };
    },

    /** @param {string} query @param {QueryOptions} [options] @returns {Promise<QueryResult>} */
    async query(query, options = {}) {
      const body = queryBody(query, options, false);
      const result = await api.query(body, { signal: options.signal, onError: queryError });
      checkTable(result);
      checkHost(result, body);
      if (result.kind === "select") {
        checkPage(result, body);
      } else {
        const changes = checkWrite(result);
        valid(result.applied === 0 && !body.cursor && !body.page_size && (changes > 0 ?
          result.requires_confirm === true && token(result.confirm) && Number.isFinite(Date.parse(result.expires_at)) :
          !result.requires_confirm && !result.confirm && result.expires_at === undefined));
        if (changes) {
          for (const row of result.rows) Object.freeze(row);
          for (const field of ["columns", "column_types", "rows", "keys"]) Object.freeze(result[field]);
          previews.set(Object.freeze(result), body);
        }
      }
      return result;
    },

    /** @param {string} query @param {Omit<QueryOptions,'cursor'>} [options] @returns {AsyncGenerator<QueryResult>} */
    async *queryPages(query, options = {}) {
      const body = queryBody(query, options, true);
      // A nonzero page size makes the server reject writes before preview.
      body.page_size ??= 100;
      const { signal } = options;
      const cursors = new Set();
      const seenKeys = new Set();
      let signature, count = 0;
      do {
        const page = await api.query(body, { signal, onError: queryError });
        checkTable(page);
        checkHost(page, body);
        checkPage(page, body);
        for (const key of page.keys ?? []) {
          valid(!seenKeys.has(key));
          seenKeys.add(key);
        }
        const current = JSON.stringify([page.entity, page.host ?? null, !!page.aggregated, page.columns, page.column_types, page.page_size, page.total, page.snapshot_at]);
        signature ??= current;
        count += page.rows.length;
        body.cursor = page.next_cursor;
        valid(current === signature && !cursors.has(body.cursor) && (body.cursor ? count < page.total : count === page.total));
        if (body.cursor) cursors.add(body.cursor);
        yield page;
      } while (body.cursor);
    },

    /** @param {QueryResult} preview @param {{signal?: AbortSignal}} [options] @returns {Promise<QueryResult>} */
    async confirmQuery(preview, options = {}) {
      input(options && typeof options === "object" && !Array.isArray(options) && Object.keys(options).every(k => k === "signal"),
        "Confirmation takes only the original preview and an optional signal");
      const { signal } = options;
      const body = previews.get(preview);
      input(body, "Expected an unused write preview from this client");
      previews.delete(preview); // No replay even after cancellation, connection loss or a bad receipt.
      const result = await api.query({ ...body, confirm: preview.confirm }, { signal, onError: queryError });
      checkTable(result);
      checkHost(result, body);
      const changes = checkWrite(result);
      valid(!result.confirm && !result.requires_confirm && result.expires_at === undefined &&
        result.applied === changes &&
        changes === checkWrite(preview) && result.kind === preview.kind && result.entity === preview.entity &&
        result.host === preview.host &&
        result.total === preview.total && result.action === preview.action &&
        (result.unchanged ?? 0) === (preview.unchanged ?? 0) &&
        (result.already_archived ?? 0) === (preview.already_archived ?? 0) &&
        (result.already_placed ?? 0) === (preview.already_placed ?? 0) &&
        result.requested_status === preview.requested_status && result.destination === preview.destination &&
        result.destination_mux === preview.destination_mux && result.destination_instance === preview.destination_instance &&
        (preview.kind === "create" || result.destination_parent_id === preview.destination_parent_id) &&
        result.columns.length === preview.columns.length &&
        result.columns.every((col, i) => col === preview.columns[i]) &&
        result.column_types.length === preview.column_types.length &&
        result.column_types.every((t, i) => t === preview.column_types[i]) &&
        result.keys.every((key, i) => key === preview.keys[i]));
      if (preview.action === "metadata") checkMetadataReceipt(preview, result);
      if (preview.action === "delete") valid(result.rows.every((row, i) =>
        row[1] === preview.rows[i][1] && row[3] === preview.rows[i][3]));
      return result;
    },
  };
}
