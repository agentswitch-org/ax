import { SessionError, canPinRunInput, dispatchSend, matchesInspection, projectPatch, requestID as newID, sendError, sessionAPI, sessionEventsPath, sessionKey, sessionPath } from "./client-api.js";
import { queryClient } from "./query-client.js";

export { preferredTarget, sessionProject } from "./client-api.js";

export { SessionError };

function address(s) {
  const { host, id } = s ?? {};
  if (typeof host !== "string" || typeof id !== "string" || !host || !id || host.startsWith("-") || id.startsWith("-") ||
      (host.toLowerCase() === "local" && host !== "local") || id === "." || id === ".." || /^(pane-|proc-|%\d+$)/.test(id) ||
      /[\s/\\\p{Cc}\p{Cs}]/u.test(host + id)) {
    throw new SessionError("invalid_address", "Expected an explicit host and unqualified Session ID");
  }
  const target = host === "local" ? { id, host: "", explicitLocal: true } : { id, host };
  if (s.key != null && s.key !== sessionKey(target)) throw new SessionError("invalid_address", "Conflicting Session key");
  return target;
}

function checkLimit(limit) {
  if (!Number.isInteger(limit) || limit < 1 || limit > 500) {
    throw new SessionError("invalid_input", "Expected a turn limit from 1 to 500");
  }
}

function aborted() {
  return new SessionError("aborted", "Session request cancelled");
}

function networkError(signal) {
  return signal?.aborted ? aborted() : new SessionError("network_error", "Session connection failed");
}

function transport(baseURL, token, fetch) {
  // Reject paths (including normalized dot segments), userinfo and ambiguous
  // URL forms before constructing any request with credentials.
  if (typeof baseURL !== "string" || !/^https?:\/\/[^\s\\/?#@]+\/?$/i.test(baseURL) || !URL.canParse(baseURL)) {
    throw new SessionError("invalid_config", "baseURL must be an HTTP(S) origin");
  }
  const { origin } = new URL(baseURL);
  if (typeof fetch !== "function" || typeof token !== "string" || !/^[\x21-\x7e]+$/.test(token)) {
    throw new SessionError("invalid_config", "A bearer token and Fetch implementation are required");
  }
  return async function request(path, { signal, body, stream = false, method = body ? "POST" : "GET", onError = sendError } = {}) {
    const url = new URL(path, origin);
    if (url.origin !== origin) throw new SessionError("invalid_address", "Unexpected request origin");
    if (signal?.aborted) throw aborted();
    const headers = { Authorization: `Bearer ${token}`, Accept: stream ? "text/event-stream" : "application/json" };
    if (body) headers["Content-Type"] = "application/json";
    let response;
    try {
      response = await fetch(url.href, {
        method, body: body && JSON.stringify(body), headers, signal,
        credentials: "omit", redirect: "error", cache: "no-store", referrerPolicy: "no-referrer",
      });
    } catch {
      throw networkError(signal);
    }
    if (signal?.aborted) {
      await response.body?.cancel();
      throw aborted();
    }
    const { status } = response;
    if (stream && response.ok) {
      if (response.body && response.headers.get("content-type")?.split(";", 1)[0].trim().toLowerCase() === "text/event-stream") {
        return response.body;
      }
      await response.body?.cancel();
      throw new SessionError("invalid_response", "Expected a Session event stream", status);
    }
    let data;
    try {
      data = await response.json();
    } catch (err) {
      if (signal?.aborted) throw aborted();
      if (response.ok && !(err instanceof SyntaxError)) throw networkError(signal);
    }
    if (signal?.aborted) throw aborted();
    if (!response.ok) {
      throw onError(status, data, body?.request_id);
    }
    if (!data || typeof data !== "object" || Array.isArray(data)) {
      throw new SessionError("invalid_response", "Expected a JSON object", status);
    }
    return data;
  };
}

// Decode as bytes arrive. A CR dispatches immediately, even when the optional
// LF is delayed until the next chunk. Only the current frame is retained.
async function* readEvents(body, owner, signal) {
  const reader = body.getReader(), decoder = new TextDecoder();
  const cancel = () => reader.cancel().catch(() => {});
  signal?.addEventListener("abort", cancel, { once: true });
  let line = "", cr = false, event = "", id = "", data = [], size = 0;
  try {
    while (true) {
      if (signal?.aborted) throw aborted();
      const { value, done } = await reader.read().catch(() => { throw networkError(signal); });
      if (signal?.aborted) throw aborted();
      if (done) return; // EOF never commits a partial SSE frame.
      const chunk = decoder.decode(value, { stream: true });
      let start = 0;
      for (let i = 0; i < chunk.length; i++) {
        const c = chunk[i];
        const skip = cr && c === "\n";
        cr = c === "\r";
        if (skip) { start = i + 1; continue; }
        if (++size > 8 * 1024 * 1024) throw new SessionError("invalid_response", "Session event too large");
        if (!cr && c !== "\n") continue;
        const field = line + chunk.slice(start, i);
        line = "";
        start = i + 1;
        if (field) {
          const colon = field.indexOf(":");
          const key = colon < 0 ? field : field.slice(0, colon);
          const text = colon < 0 ? "" : field.slice(colon + (field[colon + 1] === " " ? 2 : 1));
          if (key === "event") event = text;
          if (key === "id" && !text.includes("\0")) id = text;
          if (key === "data") data.push(text);
          continue;
        }
        if (data.length) {
          let payload;
          try { payload = JSON.parse(data.join("\n")); }
          catch { throw new SessionError("invalid_response", "Malformed Session event"); }
          if (payload?.session_id !== owner) throw new SessionError("session_changed", "Event belongs to another Session");
          yield { event: event || "message", id, data: payload };
          if (signal?.aborted) throw aborted();
        }
        event = id = "";
        data = [];
        size = 0;
      }
      line += chunk.slice(start);
    }
  } finally {
    signal?.removeEventListener("abort", cancel);
    await cancel();
    reader.releaseLock();
  }
}

export function createSessionClient({ baseURL, token, fetch = globalThis.fetch } = {}) {
  const request = transport(baseURL, token, fetch);
  const api = sessionAPI(request, (path, body, opts) => request(path, { body, ...opts }));
  // Bind eligibility to this client's actual response, not user-supplied flags.
  // The server remains authoritative if ownership changes after inspection.
  const pins = new WeakMap();
  function requirePin(s, op, inspection) {
    const target = address(s);
    const pin = pins.get(inspection);
    if (!pin?.[op] || pin.id !== target.id || pin.run !== inspection.run_id ||
        !matchesInspection(target, inspection) || !canPinRunInput(inspection, op)) {
      throw new SessionError("input_unavailable", `Inspect the same writable local managed run before ${op === "interrupt" ? "interrupting" : "sending"}`);
    }
    return { target, pin };
  }
  return {
    ...queryClient(api),
    async contract({ signal } = {}) {
      const contract = await request("/api/v1/contract", { signal });
      if (contract.version !== 1) throw new SessionError("unsupported_version", "Expected Session API version 1");
      return contract;
    },
    async hosts({ signal } = {}) {
      const inventory = await api.hosts({ signal });
      if (!Array.isArray(inventory.hosts) || !inventory.hosts.every(name => typeof name === "string" && name)) {
        throw new SessionError("invalid_response", "Expected host inventory");
      }
      return inventory;
    },
    async locations({ signal } = {}) {
      const inventory = await api.locations({ signal });
      if (inventory.locations !== null && !Array.isArray(inventory.locations)) {
        throw new SessionError("invalid_response", "Expected Location inventory");
      }
      return inventory;
    },
    async sessions({ signal, archived = false } = {}) {
      const snapshot = await api.sessions(archived, { signal });
      if (snapshot.sessions !== null && !Array.isArray(snapshot.sessions)) throw new SessionError("invalid_response", "Expected Session inventory");
      return snapshot;
    },
    async setProject(s, value, { signal } = {}) {
      const target = address(s);
      const receipt = await request(sessionPath(target), { method: "PATCH", body: projectPatch(target, value), signal });
      if (receipt.ok !== true) throw new SessionError("invalid_response", "Project update not confirmed");
      return receipt;
    },
    async inspect(s, { signal } = {}) {
      const target = address(s);
      const info = await api.inspect(target, { signal });
      const send = canPinRunInput(info, "send"), interrupt = canPinRunInput(info, "interrupt");
      if (send || interrupt) pins.set(info, { id: info.id, run: info.run_id, send, interrupt });
      return info;
    },
    async recent(s, { limit = 30, signal } = {}) {
      const target = address(s), owner = sessionKey(target);
      checkLimit(limit);
      const tail = await api.turns(target, { limit, tools: "summary" }, { signal });
      if (tail.id !== owner || (tail.resolved_id != null && tail.resolved_id !== owner)) {
        throw new SessionError("session_changed", "Recent turns belong to another Session");
      }
      if (tail.turns !== null && !Array.isArray(tail.turns)) throw new SessionError("invalid_response", "Expected recent turns");
      return tail;
    },
    async turns(s, { after = "0", limit = 100, signal } = {}) {
      const target = address(s);
      checkLimit(limit);
      if (typeof after !== "string" || !after || /[\p{Cc}\p{Cs}]/u.test(after)) {
        throw new SessionError("invalid_input", "Expected a page cursor");
      }
      const page = await api.turns(target, { after, limit }, { signal });
      if (typeof page.cursor !== "string" || typeof page.more !== "boolean" || page.turns.length > limit ||
          (page.more && (!page.turns.length || page.cursor === after)) || (page.resolved_id && page.resolved_id !== sessionKey(target))) {
        throw new SessionError("invalid_response", "Invalid Session history page");
      }
      return page;
    },
    async *events(s, { cursor, signal } = {}) {
      const target = address(s);
      if (cursor != null && (typeof cursor !== "string" || /[\p{Cc}\p{Cs}]/u.test(cursor))) {
        throw new SessionError("invalid_input", "Expected an event cursor");
      }
      const body = await request(sessionEventsPath(target, cursor), { stream: true, signal });
      yield* readEvents(body, sessionKey(target), signal);
    },
    async send(s, text, { inspection, requestID = newID(), signal } = {}) {
      let target, pin;
      return dispatchSend(requestID, "submitted", () => {
        ({ target, pin } = requirePin(s, "send", inspection));
        if (typeof text !== "string" || !text.trim()) {
          throw new SessionError("invalid_input", "Expected text and a nonzero request UUID");
        }
      }, () => api.submit(target, text, requestID, { run_id: pin.run }, { signal }), { signal, onAborted: aborted });
    },
    async interrupt(s, { inspection, requestID = newID(), signal } = {}) {
      let target, pin;
      return dispatchSend(requestID, "interrupted", () => {
        ({ target, pin } = requirePin(s, "interrupt", inspection));
      }, () => api.interrupt(target, requestID, { run_id: pin.run }, { signal }), { signal, onAborted: aborted });
    },
  };
}
