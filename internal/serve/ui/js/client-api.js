// AX v1 identities and requests shared by Web and @agentswitch/sdk. The
// transport owns authentication, cancellation and any progress indication.
export class SessionError extends Error {
  constructor(code, message, httpStatus) {
    super(message);
    this.name = "SessionError";
    this.code = code;
    this.httpStatus = httpStatus;
  }
}

export const V1_ENUMS = {
  state: new Set(["", "live", "crash"]),
  activity: new Set(["", "working", "idle"]),
  lifecycle: new Set(["live", "concluded", "crashed", "dormant"]),
  capabilities: new Set(["send", "stage", "interrupt", "respond", "terminal", "turns", "events", "draft", "history_pages", "run_input"]),
  phase: new Set(["working", "tool", "waiting", "error", "idle"]),
  history_role: new Set(["user", "assistant", "error", "trace"]),
  event: new Set(["snapshot", "turns.changed", "status", "live", "reset"]),
  delivery: new Set(["submitted", "staged", "interrupted", "rejected", "unknown"]),
};

export function isValidRequestID(id) {
  return typeof id === "string" &&
    /^(?:[a-f\d]{32}|[a-f\d]{8}-(?:[a-f\d]{4}-){3}[a-f\d]{12})$/i.test(id) &&
    /[1-9a-f]/i.test(id);
}

export function validInspectionEnums(info) {
  return !!info && typeof info === "object" &&
    typeof info.state === "string" && V1_ENUMS.state.has(info.state) &&
    (info.activity == null || (typeof info.activity === "string" && V1_ENUMS.activity.has(info.activity))) &&
    (info.lifecycle == null || (typeof info.lifecycle === "string" && V1_ENUMS.lifecycle.has(info.lifecycle)));
}

export function inspectionAllows(info, capability) {
  return validInspectionEnums(info) && !info.observed_only && !info.non_agent &&
    !!info.capabilities && typeof info.capabilities === "object" && !Array.isArray(info.capabilities) &&
    info.capabilities[capability] === true;
}

export function canPinRunInput(info, op) {
  return (op === "send" || op === "interrupt") &&
    info?.host === "" && info.state === "live" && info.managed === true &&
    typeof info.run_id === "string" && !!info.run_id.trim() &&
    inspectionAllows(info, op) && inspectionAllows(info, "run_input");
}

export function requiresPinnedRunInput(s) {
  return !!s && !s.non_agent && !sessionHost(s) && (s.managed === true || !!s.managed_run_id) &&
    (s.state == null || s.state === "live");
}

export function sendError(status, data, reqID, message = `Session request failed (HTTP ${status})`) {
  const code = typeof data?.code === "string" && data.code ? data.code : "http_error";
  const err = new SessionError(code, message, status);
  if (reqID && (!data?.request_id || data.request_id === reqID) &&
      (data?.delivery === "rejected" || data?.delivery === "unknown" || data?.delivery === "staged")) {
    err.delivery = data.delivery;
  }
  return err;
}

// Every successful v1 /send request carrying a request_id returns
// { ok: true, delivery, request_id }. Missing, empty, mismatched or legacy
// responses are uncertain delivery, never silent success.
export function verifySendReceipt(receipt, reqID, expectedDelivery) {
  if (!receipt || typeof receipt !== "object" || Array.isArray(receipt) ||
      receipt.ok !== true || !V1_ENUMS.delivery.has(receipt.delivery) ||
      receipt.delivery !== expectedDelivery || receipt.request_id !== reqID) {
    throw new SessionError("delivery_unknown", "Unconfirmed Session delivery");
  }
  return receipt;
}

export async function dispatchSend(reqID, expectedDelivery, validate, execute, { signal, onAborted } = {}) {
  let dispatched = false;
  try {
    validate?.();
    if (!isValidRequestID(reqID)) throw new SessionError("invalid_input", "Expected a nonzero request UUID");
    if (signal?.aborted) throw onAborted ? onAborted() : new SessionError("aborted", "Session request cancelled");
    dispatched = true;
    const receipt = await execute();
    return verifySendReceipt(receipt, reqID, expectedDelivery);
  } catch (error) {
    if (error && typeof error === "object") {
      error.requestID = reqID;
      error.delivery ??= dispatched ? "unknown" : "rejected";
    }
    throw error;
  }
}

export function sessionKey(s) {
  return s?.key || (s?.id ? (s.host && !s.id.startsWith(s.host + "/") ? `${s.host}/${s.id}` : s.id) : "");
}

export function sessionHost(s) {
  const key = sessionKey(s);
  return s?.host || (key.includes("/") ? key.slice(0, key.indexOf("/")) : "");
}

export function sessionID(s) {
  const key = sessionKey(s), host = sessionHost(s);
  return host && key.startsWith(host + "/") ? key.slice(host.length + 1) : key;
}

export function sessionProject(s) {
  const label = s?.labels?.find(l => typeof l === "string" && l.startsWith("project="));
  const name = label?.slice(8).trim() || "";
  return /\p{Cc}/u.test(name) ? "" : name;
}

export function projectPatch(s, value) {
  if (sessionHost(s) || s?.non_agent || s?.live_pane || /^(pane-|proc-)/.test(sessionID(s))) {
    throw new SessionError("invalid_address", "Expected a saved local Session");
  }
  if (typeof value !== "string" || /[\p{Cc}\p{Cs}]/u.test(value)) {
    throw new SessionError("invalid_input", "Expected a single-line project name");
  }
  return { exact_local: true, add_labels: ["project=" + value.trim()] };
}

// Resolve only the advertised live child. A representative, remembered
// Target or a similarly named window is not a replacement for a lost viewer.
export function preferredTarget(s, locations) {
  const key = s?.preferred_location_key;
  if (s?.state !== "live" || !s.managed || s.observed_only || s.non_agent || !key ||
      !Array.isArray(s.location_keys) || !s.location_keys.includes(key)) return null;
  const host = sessionHost(s);
  let match = null;
  for (const l of locations || []) {
    if (l.key !== key) continue;
    if (match || !l.live || !l.session_id || !l.window_id ||
        (l.host || "") !== host || !!l.remote !== !!host) return null;
    match = l;
  }
  return match;
}

export function sessionPath(s, suffix = "") {
  const host = sessionHost(s), id = sessionID(s);
  // The HTTP server reserves ?host=local as an alias for an unqualified
  // local ID. Never send a purported peer address through that alias.
  if (!id || id === "." || id === ".." || host === "local" || /[/\\\x00\r\n]/.test(host + id) || host !== host.trim() ||
      (s.id && s.id !== id && s.id !== sessionKey(s)) || (host && sessionKey(s) !== `${host}/${id}`)) {
    throw new SessionError("invalid_address", "Invalid Session address");
  }
  const route = host || (s.explicitLocal ? "local" : "");
  const query = route ? `${suffix.includes("?") ? "&" : "?"}host=${encodeURIComponent(route)}` : "";
  return `/api/v1/sessions/${encodeURIComponent(id)}${suffix}${query}`;
}

export function matchesInspection(s, info) {
  return !!s && !!info && info.key === sessionKey(s) && info.id === sessionID(s) && (info.host || "") === sessionHost(s) &&
    (!s.state || info.state === s.state) && (!s.managed_run_id || s.managed_run_id === info.run_id);
}

export function changed() {
  return new SessionError("session_changed", "Session changed. Open it again from Sessions.");
}

export function requestID() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
}

export function sessionEventsPath(s, cursor) {
  return sessionPath(s, cursor ? `/events?cursor=${encodeURIComponent(cursor)}` : "/events");
}

export function sessionAPI(get, post) {
  return {
    querySchema: opts => get("/api/v1/query/schema", opts),
    completeQuery: (query, cursor, opts) => post("/api/v1/query/complete", { query, cursor }, opts),
    queryStatements: (query, cursor, opts) => post("/api/v1/query/statements", { query, cursor }, opts),
    query: (body, opts) => post("/api/v1/query", body, opts),
    hosts: opts => get("/api/v1/hosts", { timeoutMs: 8000, ...opts }),
    locations: opts => get("/api/v1/locations", { timeoutMs: 10000, ...opts }),
    sessions: (archived, opts) => get(`/api/v1/sessions?archived=${archived ? 1 : 0}`, { timeoutMs: 10000, ...opts }),
    async inspect(s, opts) {
      const info = await get(sessionPath(s, "/inspect"), { cache: "no-store", ...opts });
      if (!matchesInspection(s, info)) throw changed();
      return info;
    },
    async turns(s, { limit, tools, status, watch, after } = {}, opts) {
      const query = new URLSearchParams();
      if (limit != null) query.set("limit", limit);
      if (after != null) query.set("after", after);
      else {
        if (tools != null) query.set("tools", tools === "summary" ? tools : tools ? 1 : 0);
        if (status === false) query.set("status", "0");
        if (watch) query.set("watch", "1");
      }
      const owner = sessionKey(s);
      const data = await get(sessionPath(s, `/turns?${query}`), opts);
      if ((data?.id && data.id !== owner) || (data?.session_id && data.session_id !== owner) || (data?.resolved_id &&
          (typeof data.resolved_id !== "string" || sessionHost({ key: data.resolved_id }) !== sessionHost(s)))) throw changed();
      // Legacy tail-only servers can ignore `after` and return HTTP 200.
      if (after != null && (data?.session_id !== owner || !data.cursor || !Array.isArray(data.turns))) {
        throw new SessionError("history_unavailable", "Forward history is unavailable on this connection");
      }
      return data;
    },
    submit(s, text, request_id, policy, opts) {
      return post(sessionPath(s, "/send"), { text, enter: true, request_id, ...policy }, opts);
    },
    interrupt(s, request_id, policy, opts) {
      return post(sessionPath(s, "/send"), { interrupt: true, request_id, ...policy }, opts);
    },
    stage(s, text, request_id, run_id, opts) {
      return post(sessionPath(s, "/send"), { text, enter: false, run_id, request_id }, opts);
    },
  };
}
