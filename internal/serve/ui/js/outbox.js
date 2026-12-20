import { esc, reconcileSendReceipts } from "./state.js";

function normalized(text) {
  return String(text || "").replace(/\s+/g, " ").trim();
}

function turnTime(t) {
  return Math.max(0, Date.parse(t.Time || t.time || t.ts) || 0);
}

// Transcripts don't carry HTTP request IDs. The history window can grow from
// 24 to 80 turns or slide forward, so only count matches at or past its tail.
function matches(text, turns, liveStatus, through) {
  let newer = 0, same = 0, queued = 0;
  for (const t of turns) {
    if ((t.Role || t.role) !== "user" || normalized(t.Text || t.text) !== text) continue;
    const time = turnTime(t);
    if (time > through) newer++;
    else if (!time || time === through) same++;
  }
  for (const q of liveStatus?.queued || []) {
    if (normalized(q) === text) queued++;
  }
  return { newer, same, queued };
}

export function beginOutgoing(outbox, text, turns, liveStatus, queued = false) {
  const key = normalized(text);
  // Until the full read arrives, neither historical counts nor the existing
  // queue are known. Only a dated turn after submission proves delivery.
  const through = turns ? turns.reduce((last, t) => Math.max(last, turnTime(t)), 0) : Date.now();
  const prior = matches(key, turns || [], liveStatus, through);
  const repeats = outbox.filter(m => m.key === key).length;
  const item = { text, key, queued, through, prior, repeats, sending: true, loading: !turns };
  outbox.push(item);
  return item;
}

export function finishOutgoing(outbox, item, failed = false) {
  const index = outbox.indexOf(item);
  if (index < 0) return; // A live update already confirmed it.
  if (failed) {
    outbox.splice(index, 1);
    for (const later of outbox.slice(index)) {
      if (later.key === item.key) later.repeats--;
    }
  } else {
    item.sending = false;
    item.sentAt = Date.now();
  }
}

export function reconcileOutgoing(outbox, turns, liveStatus, session, now = Date.now()) {
  const echoed = m => {
    const current = matches(m.key, turns, liveStatus, m.through);
    if (m.loading && m.sending) return current.newer > m.repeats;
    // Only use ambiguous (undated or same-timestamp) matches to tidy up a
    // successful POST. They must never suppress recovery of a failed send.
    const same = m.sending ? 0 : Math.max(0, current.same - m.prior.same);
    // A queued copy moving into history is not a second copy.
    return current.newer + same + current.queued - m.prior.queued > m.repeats;
  };
  reconcileSendReceipts(session, echoed);
  let changed = false;
  for (let i = outbox.length - 1; i >= 0; i--) {
    const m = outbox[i];
    // A stale read must never erase an in-flight send. Bound the lifetime of
    // acknowledged text that a harness transforms or doesn't record at all.
    const expired = !m.sending && now - m.sentAt > (m.queued ? 300000 : 30000);
    if (echoed(m)) {
      m.confirmed = true;
      m.onEcho?.();
      outbox.splice(i, 1);
    } else if (expired) {
      finishOutgoing(outbox, m, true);
    } else continue;
    changed = true;
  }
  return changed;
}

// Patch only the local tail; a keystroke or POST completion must not rebuild
// the Markdown and expanded traces of the confirmed conversation.
export function renderOutgoing(el, outbox, preview = false) {
  if (!el || (!outbox.length && el.hidden)) return false;
  const html = outbox.map(m => {
    const label = m.queued ? (m.sending ? "Queuing…" : "Queued") : (m.sending ? "Sending…" : "Sent");
    if (preview) return `<div class="pv-turn user"><div class="pv-turn-head"><span class="pv-role c-bold">You</span><span class="pv-stamp${m.sending ? " ax-busy" : ""}">${label}</span></div><div class="pv-turn-body outgoing-text">${esc(m.text)}</div></div>`;
    return `<div class="surf-prompt"><span class="surf-prompt-glyph">›</span><div class="surf-prompt-body outgoing-text">${esc(m.text)}</div><span class="surf-stamp${m.sending ? " ax-busy" : ""}">${label}</span></div>`;
  }).join("");
  if (el._lastHTML === html) return false;
  el._lastHTML = html;
  el.innerHTML = html;
  el.hidden = !html;
  return true;
}
