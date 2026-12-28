import { sessionEventsPath, sessionKey } from "./client-api.js";
import { serializeLocation } from "./client-session.js";

function decode(raw) {
  try { return JSON.parse(raw); } catch { return null; }
}

// EventSource owns reconnection and Last-Event-ID. A reset without a run
// can invalidate a conversation but cannot contribute content to it.
function subscribe(Source, path, listeners) {
  const source = new Source(path);
  const stream = { close: () => source.close() };
  source.onopen = () => stream.onopen?.();
  source.onerror = () => stream.onerror?.(source.readyState !== Source.CLOSED);
  for (const [type, receive] of Object.entries(listeners)) {
    source.addEventListener(type, event => {
      const data = decode(event.data);
      if (data) receive(data, type);
    });
  }
  return stream;
}

function controlError(message, transmitted) {
  return Object.assign(new Error(message), { controlChannel: true, transmitted });
}

function controlChannel(ws, { opened, disconnected }, webClientID) {
  const pending = new Map();
  let next = 0;
  function clear(message) {
    for (const p of pending.values()) {
      clearTimeout(p.timer);
      p.reject(controlError(message, true));
    }
    pending.clear();
  }
  ws.onopen = opened;
  ws.onmessage = event => {
    const msg = decode(event.data);
    const p = pending.get(msg?.req_id);
    if (!p) return;
    pending.delete(msg.req_id);
    clearTimeout(p.timer);
    if (msg.ok && msg.layout) p.resolve(msg.layout);
    else p.reject(new Error(msg.error || "target control error"));
  };
  ws.onclose = () => {
    clear("control channel disconnected");
    disconnected?.();
  };
  function request(payload) {
    if (ws.readyState !== 1) return null;
    const req_id = ++next;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        pending.delete(req_id);
        reject(controlError("target control timeout", true));
      }, 10000);
      pending.set(req_id, { resolve, reject, timer });
      try { ws.send(JSON.stringify({ req_id, ...payload })); }
      catch (err) {
        clearTimeout(timer);
        pending.delete(req_id);
        reject(controlError(err.message || "control channel send failed", false));
      }
    });
  }
  return {
    get active() { return ws.readyState < 2; },
    action: action => request({ op: "action", action, client_id: webClientID?.() }),
    layout: loc => request({ op: "layout", location: serializeLocation(loc) }),
    close() {
      ws.onopen = ws.onmessage = ws.onclose = null;
      clear("control channel closed");
      ws.close();
    },
  };
}

export function streams(transport) {
  const source = () => transport.EventSource ?? globalThis.EventSource;
  const socket = () => transport.WebSocket ?? globalThis.WebSocket;
  const origin = () => transport.location ?? globalThis.location;
  function connect(path) {
    const Socket = socket(), { protocol, host } = origin();
    return new Socket(`${protocol === "https:" ? "wss:" : "ws:"}//${host}${path}`);
  }
  return {
    get supportsEvents() { return typeof source() === "function"; },
    inventoryEvents(archived, { snapshot, session, turns, removed }) {
      return subscribe(source(), `/api/v1/events?archived=${archived ? 1 : 0}`, {
        snapshot, "location.updated": snapshot, "session.updated": session, "session.needs_input": session,
        "session.completed": session, "turns.changed": turns, "session.removed": removed,
      });
    },
    sessionEvents(s, receive, cursor) {
      const key = sessionKey(s), run = s.managed_run_id || "";
      function accept(data, type) {
        if (data.session_id !== key || ((type !== "reset" || data.run_id) && (data.run_id || "") !== run)) return;
        receive(data, type);
      }
      return subscribe(source(), sessionEventsPath(s, cursor), {
        snapshot: accept, "turns.changed": accept, live: accept, status: accept, reset: accept,
      });
    },
    targetControl(handlers) {
      if (typeof socket() !== "function" || !origin()?.host) return null;
      return controlChannel(connect("/api/v1/targets/control"), handlers, transport.webClientID);
    },
    openTerminal(route, cols, rows) {
      const { path, params } = route;
      const id = transport.webClientID?.();
      const client = id ? `&ax_client=${encodeURIComponent(id)}` : "";
      const ws = connect(`${path}${path.includes("?") ? "&" : "?"}${params}&cols=${cols}&rows=${rows}${client}`);
      ws.binaryType = "arraybuffer";
      const terminal = {
        get open() { return ws.readyState === 1; },
        get bufferedAmount() { return ws.bufferedAmount; },
        write: bytes => ws.send(bytes),
        resize: (cols, rows, seq) => ws.send(JSON.stringify(seq ? { type: "resize", cols, rows, seq } : { type: "resize", cols, rows })),
        close() { if (ws.readyState < 2) ws.close(1000, "detach"); },
      };
      ws.onopen = () => terminal.onopen?.();
      ws.onclose = () => terminal.onclose?.();
      ws.onerror = () => terminal.onerror?.();
      ws.onmessage = ({ data }) => {
        if (data instanceof ArrayBuffer) terminal.ondata?.(new Uint8Array(data));
        else {
          const msg = decode(data);
          if (msg) terminal.onmessage?.(msg);
        }
      };
      return terminal;
    },
  };
}
