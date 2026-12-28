// Node 22+, with the packed @agentswitch/sdk installed in the working directory.
// Set AX_URL to the server origin and AX_TOKEN to a read-only bearer token.
// node examples/session-watch.mjs local FULL_SESSION_ID [--once]   (or use a peer name)
// --once reads up to 20 recent turns within 10s. Diagnostics go to stderr.
import { setTimeout as sleep } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { parseArgs, stripVTControlCharacters } from "node:util";
import { createSessionClient } from "@agentswitch/sdk";

const EVENTS = new Set(["reset", "snapshot", "turns.changed", "live", "status"]);
const PHASES = new Set(["working", "tool", "waiting", "error", "idle"]);

// Don't let terminal output or a transcript execute control sequences.
function plain(text) {
  return stripVTControlCharacters(String(text ?? "")).replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, "").replaceAll("\n", "\n  ");
}

function turnEntry(t) {
  const role = t?.Role ?? t?.role ?? "", time = t?.Time ?? t?.time ?? "", text = t?.Text ?? t?.text ?? "";
  const status = t?.Status ?? t?.status ?? "", tool = t?.Tool ?? t?.tool ?? "";
  const trace = Array.isArray(t?.trace) ? t.trace : Array.isArray(t?.Trace) ? t.Trace : [];
  const traceText = trace.map(item => {
    if (!item || typeof item !== "object") return String(item ?? "");
    const name = (item.name || item.tool || item.kind || "trace") + (item.status ? `[${item.status}]` : "");
    return [name, item.summary || item.error].filter(Boolean).join(" ");
  }).join(", ");
  const body = [status && `[${status}]`, tool, text, traceText].filter(Boolean).join(" ");
  return {
    role, time, text,
    line: `${plain(role)}: ${plain(body)}`, // Keep screen labelled as screen.
    sig: JSON.stringify([role, time, text, status, tool, trace]),
  };
}

function sameSlot(a, b) {
  return a.sig === b.sig || (a.role === b.role && a.time === b.time && (a.text === b.text ||
    ((a.role === "assistant" || a.role === "screen") && (!!a.time || (!!a.text && b.text.startsWith(a.text))))));
}

// This is a recent window, not a lossless export. A snapshot replaces it.
// Match the previous suffix against the next prefix so unchanged turns are
// never duplicated while in-place trace/tool/status updates are shown once.
export function createWatcher({ limit = 20, log = line => console.log("%s", line), diag = line => console.error("%s", line) } = {}) {
  let previous = [], lastStatus = "";
  return {
    get count() { return previous.length; },
    resetStatus() { lastStatus = ""; },
    show(turns) {
      if (turns === null) turns = [];
      if (!Array.isArray(turns)) throw new Error("Expected a recent turns array");
      const next = (turns.length > limit ? turns.slice(-limit) : turns).map(turnEntry);
      let overlap = Math.min(previous.length, next.length);
      while (overlap && !next.slice(0, overlap).every((cur, i) => sameSlot(previous[previous.length - overlap + i], cur))) overlap--;
      if (previous.length && !overlap) diag("Recent window replaced");
      let emitted = false;
      for (let i = 0; i < next.length; i++) {
        if (i < overlap && previous[previous.length - overlap + i].sig === next[i].sig) continue;
        log(next[i].line);
        emitted = true;
      }
      if (emitted) lastStatus = "";
      previous = next;
    },
    showStatus(event, data) {
      if (data?.phase != null && !PHASES.has(data.phase)) return false;
      const body = [data?.phase, data?.status, data?.tool, data?.summary, data?.error, data?.text].filter(Boolean).join(" ");
      const line = body ? `${event}: ${plain(body)}` : "";
      if (!line || line === lastStatus) return false;
      lastStatus = line;
      diag(line);
      return true;
    },
  };
}

async function main() {
  const { positionals, values: { once } } = parseArgs({
    allowPositionals: true, options: { once: { type: "boolean" } },
  });
  const [host, id] = positionals;
  if (!host || !id || positionals.length !== 2) throw new Error("Usage: node examples/session-watch.mjs HOST FULL_SESSION_ID [--once]");
  const { AX_URL: baseURL, AX_TOKEN: token } = process.env;
  if (!baseURL || !token) throw new Error("Set AX_URL (server origin) and AX_TOKEN");
  const client = createSessionClient({ baseURL, token });
  const session = { host, id };
  const signal = once ? AbortSignal.timeout(10_000) : undefined;
  const limit = 20, watcher = createWatcher({ limit });
  let cursor, run, mode;
  const refresh = async () => watcher.show((await client.recent(session, { limit, signal })).turns);

  for (;;) {
    try {
      // The SDK verifies the same host and full ID on each read and event.
      const info = await client.inspect(session, { signal });
      if (info.capabilities?.turns !== true) throw new Error("Session turns unavailable");
      const infoRun = info.run_id ?? "";
      if (run !== infoRun) { cursor = undefined; watcher.resetStatus(); }
      run = infoRun;
      const nextMode = once ? "once" : info.capabilities.events === true ? "events" : "polling";
      if (mode !== nextMode) console.error("%s: %s, recent turns only (%s)", plain(info.key), plain(info.harness), nextMode);
      mode = nextMode;
      await refresh();
      if (once) {
        if (!watcher.count) console.error("No recent turns");
        return;
      }
      if (mode === "polling") { await sleep(3000); continue; }
      for await (const { event, id, data } of client.events(session, { cursor })) {
        if (!EVENTS.has(event)) continue;
        if (event === "reset" || (data.run_id ?? "") !== run) { cursor = undefined; watcher.resetStatus(); break; }
        if (event === "snapshot" || event === "turns.changed") {
          if (id && id === cursor) continue;
          if (data.truncated) await refresh();
          else watcher.show(data.turns);
          cursor = id; // SSE IDs aren't forward-history page cursors.
        } else watcher.showStatus(event, data);
      }
    } catch (error) {
      if (signal?.aborted) throw new Error("Session read timed out after 10 seconds");
      if (once || error.httpStatus || error.code !== "network_error") throw error;
      console.error(plain(error.message));
    }
    console.error("Reconnecting and refreshing recent turns");
    await sleep(2000);
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch(error => {
    console.error("session-watch: %s", plain(error.message));
    process.exitCode = 1;
  });
}
