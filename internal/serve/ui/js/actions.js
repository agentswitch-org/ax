// A request outlives the button or sheet that started it. Share work by
// operation and owner, not by DOM node or a global tap debounce.
const pending = new Map();

function renderProgress() {
  const status = document.getElementById("action-status");
  if (!status) return;
  const first = pending.values().next().value;
  const text = pending.size > 1 ? `${pending.size} actions in progress…` : first?.label || "";
  if (status.textContent !== text) status.textContent = text;
}

export function clearActions() {
  pending.clear();
  renderProgress();
}

export function runAction(key, label, work) {
  const prior = pending.get(key);
  if (prior) return prior.promise;
  const entry = { label };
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
