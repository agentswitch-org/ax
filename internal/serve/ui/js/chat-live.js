import { S, ax } from "./state.js";
import { V1_ENUMS, sessionKey } from "./client-api.js";
import { clearPermission } from "./chat-permission.js";

// Snapshots are cumulative, never a sequence of tokens or a terminal capture.
// Keep the transient layer plain text, including unfinished Markdown and errors.
function plain(value) {
  return typeof value === "string" ? value
    .replace(/\x1b\][^\x07\x1b]*(?:\x07|\x1b\\|$)|(?:\x1b\[|\x9b)[0-?]*[ -/]*[@-~]/g, "")
    .replace(/[\x00-\x08\x0b-\x1f\x7f-\x9f]/g, "") : "";
}

// A native journal can persist an intermediate prefix, the whole answer or
// a final error before the corresponding feed update arrives. Never edit the
// saved turn: show only the part not yet covered in this exchange.
export function chatTail(turns, live) {
  let text = live?.text || "", error = live?.error || "";
  if (!text && !error) return { text, error };
  for (let i = turns.length - 1; i >= 0; i--) {
    const turn = turns[i], role = turn.Role || turn.role;
    if (role === "user") {
      if (Date.parse(turn.Time || turn.time) > Date.parse(live.time)) return { text: "", error: "" };
      break;
    }
    if (role === "error" && error) error = "";
    if (!text || (role !== "assistant" && role !== "error")) continue;
    const saved = role === "assistant" && (turn.Text || turn.text || "").trim();
    if (saved && saved.startsWith(text.trim())) text = "";
    else if (saved && text.trimStart().startsWith(saved)) text = text.trimStart().slice(saved.length);
    else if (live.phase === "idle" && Date.parse(turn.Time || turn.time) >= Date.parse(live.time)) text = "";
    if (role === "error") continue;
    break;
  }
  return { text, error };
}

export function renderChatTail(wrap, st) {
  const el = wrap.querySelector(".surf-transient");
  if (!el) return;
  const { text, error } = chatTail(st.turns, st.chat?.live);
  const output = el.querySelector(".surf-output"), failure = el.querySelector(".turn-error");
  if (output.textContent !== text) output.textContent = text;
  output.hidden = !text;
  const detail = failure.querySelector(".pv-turn-body");
  if (detail.textContent !== error) detail.textContent = error;
  failure.hidden = !error;
  el.hidden = !text && !error;
}

function sameTail(a, saved) {
  const b = saved.at(-1);
  if (!a || !b) return !a && !b;
  return (a.Role || a.role) === (b.Role || b.role) && (a.Time || a.time) === (b.Time || b.time) &&
    (a.Text || a.text) === (b.Text || b.text) && !(a.trace || a.Trace);
}

// One EventSource for the focused chat. Native reconnect retains Last-Event-ID;
// a newly focused or resumed chat always starts with a fresh snapshot instead.
export function openChatStream(session, st, { current, refresh, paint }) {
  const key = sessionKey(session), run = session.managed_run_id || "", auth = S.authEpoch;
  const source = ax.sessionEvents(session, receive);
  let cursor, coveredCursor, revision, frame, pendingTail, closed = false, updateStatus = false;
  const chat = {
    key, run, st, current, healthy: false, reconnecting: false, live: null,
    historyLoaded() {
      // The initial /turns read may have raced the first snapshot. Don't
      // request it again if that response already caught up.
      if (pendingTail && !sameTail(pendingTail, st.turns) && active()) refresh();
      pendingTail = null;
    },
    close() {
      closed = true;
      clearPermission(chat);
      source.close();
      if (frame) cancelAnimationFrame(frame);
      chat.live = null;
    },
  };
  const active = () => !closed && S.authEpoch === auth && st.key === key && current();
  const repaint = (status = true) => {
    updateStatus ||= status;
    if (frame) return;
    frame = requestAnimationFrame(() => {
      frame = null;
      if (active()) paint(updateStatus);
      updateStatus = false;
    });
  };
  function clear() {
    clearPermission(chat);
    chat.live = null;
    chat.healthy = false;
    pendingTail = revision = cursor = coveredCursor = undefined;
    repaint();
  }
  source.onerror = reconnecting => {
    if (!active()) return;
    // CLOSED includes unsupported routes on older gateways. Keep normal
    // history polling there, without opening a new stream on each redraw.
    const lost = chat.healthy || chat.reconnecting;
    chat.reconnecting = reconnecting;
    clear();
    // EventSource doesn't expose HTTP status. If reconnect terminated (e.g.
    // expired credentials), the authenticated reader can show the login gate.
    if (lost && !chat.reconnecting) refresh(true);
  };
  source.onopen = () => {
    if (!active()) return;
    if (chat.reconnecting) refresh();
    chat.reconnecting = false;
    repaint();
  };
  function receive(data, type) {
    if (!active() || !V1_ENUMS.event.has(type)) return;
    if (type === "reset") {
      clear();
      refresh(true);
      return;
    }
    if (type === "snapshot" || type === "turns.changed") {
      if (data.cursor && cursor === data.cursor) return;
      cursor = data.cursor;
      chat.healthy = true;
      // A replacement tail may be truncated or lack expanded tool details.
      // Reconcile through the normal history reader, never append this page.
      const tail = Array.isArray(data.turns) && data.turns.at(-1);
      // A faster journal wakeup may already have fetched this exact page.
      // Last-line equality alone cannot distinguish two identical prompts.
      if (type === "turns.changed" && !data.truncated && st.loaded && !st.error &&
          data.turns?.length === st.turns.length && sameTail(tail, st.turns) &&
          JSON.stringify(data.turns) === st.historySignature) {
        coveredCursor = cursor;
        return;
      }
      if (type === "snapshot" && tail && st.inFlight && !st.loaded) pendingTail = tail;
      else if (type === "turns.changed" || !sameTail(tail, st.turns)) refresh();
      return;
    }
    if (!V1_ENUMS.phase.has(data.phase)) return;
    const native = type === "live";
    if (native && (!run || !data.revision || revision === data.revision)) return;
    if (native) revision = data.revision;
    const previous = chat.live;
    const phase = data.phase;
    if (previous?.phase === "waiting" && phase !== "waiting") clearPermission(chat);
    // Idle stops the spinner, not the answer. The journal can still be
    // flushing, and even the first /turns response can predate the final.
    // Keep the partial's original timestamp until saved text takes over.
    const partial = native && phase !== "idle";
    const carry = phase === "idle" ? previous?.phase !== "error" : previous?.phase !== "idle";
    chat.live = {
      phase,
      time: partial ? data.time : previous?.time,
      text: partial ? plain(data.text) : (carry && previous?.text) || "",
      tool: phase === "tool" ? plain(data.tool) || previous?.tool : "",
      error: phase === "error" ? plain(data.error) || previous?.error || "Request failed" : "",
    };
    // The status accompanying a covered history cursor isn't another write.
    const covered = data.cursor && data.cursor === coveredCursor;
    coveredCursor = undefined;
    if (!covered && previous && phase !== previous.phase && ["idle", "error", "waiting"].includes(phase)) refresh();
    repaint(phase !== previous?.phase || chat.live.tool !== previous?.tool);
  }
  return chat;
}
