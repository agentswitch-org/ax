// Track operations, not buttons. A sheet can be dismissed or redrawn while
// a write is pending. Its progress then belongs to the page, not the old DOM.
const pending = new Map();
let clock;

function elapsed(node, start) {
  if (!node?.dataset) return;
  const seconds = Math.floor((Date.now() - start) / 1000);
  if (seconds > 0) node.dataset.elapsed = `${seconds}s`;
  else delete node.dataset.elapsed;
}

export function renderProgress() {
  const status = document.getElementById("action-status");
  const visible = [];
  for (const entry of pending.values()) {
    const inline = entry.inline?.();
    if (inline?.isConnected) elapsed(inline, entry.start);
    else visible.push(entry);
  }
  if (status) {
    const text = visible.length > 1 ? `${visible.length} actions in progress…` : visible[0]?.label || "";
    if (status.textContent !== text) status.textContent = text;
    elapsed(status, visible[0]?.start || Date.now());
  }
  if (pending.size && !clock) clock = setInterval(renderProgress, 1000);
  if (!pending.size && clock) { clearInterval(clock); clock = null; }
}

export function clearActions() {
  pending.clear();
  renderProgress();
}

export function actionPending(key) { return pending.has(key); }

export function runAction(key, label, work, inline) {
  const prior = pending.get(key);
  if (prior) return prior.promise;
  const entry = { label, start: Date.now(), inline };
  pending.set(key, entry);
  renderProgress();
  entry.promise = (async () => {
    try {
      return await work();
    } finally {
      if (pending.get(key) === entry) {
        pending.delete(key);
        renderProgress();
      }
    }
  })();
  return entry.promise;
}
