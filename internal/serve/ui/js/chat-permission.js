import { S, ax } from "./state.js";
import { sessionAllows } from "./client-session.js";

// A permission is a native, one-shot challenge, never text for the composer.
// Discard the challenge on disconnect or loss of focus, but a POST already
// sent belongs to the conversation and must not be repeated on reconnect.
export function clearPermission(chat) {
  chat?.inspection?.abort();
  if (chat) chat.inspection = null;
}

export function renderPermission(wrap, session, st, waiting) {
  const panel = wrap.querySelector(".surf-permission");
  if (!panel) return;
  const chat = st.chat;
  if (!waiting || !chat?.run || chat.reconnecting || S.readOnly || session.observed_only) {
    clearPermission(chat);
    if (!panel.hidden) {
      panel.hidden = true;
      panel.replaceChildren();
    }
    return;
  }
  if (chat.inspection) return;
  const controller = new AbortController();
  chat.inspection = controller;
  const current = () => st.chat === chat && chat.current() && !S.readOnly && chat.inspection === controller;
  const button = (label, handler) => {
    const el = document.createElement("button");
    el.type = "button";
    el.className = "term-btn";
    el.textContent = label;
    el.onclick = handler;
    return el;
  };
  function message(text, recheck = false) {
    panel.hidden = false;
    panel.textContent = text;
    if (recheck) panel.append(button("Check again", () => {
      if (!current()) return;
      clearPermission(chat);
      renderPermission(wrap, session, st, true);
    }));
  }
  async function inspect() {
    message("Checking permission…");
    let info;
    try {
      // Share only the in-flight focus read. A later waiting transition or
      // explicit recheck must never resurrect a cached challenge.
      const check = S.target?.inspection;
      if (check?.pending && check.key === chat.key && check.run === chat.run && check.epoch === S.authEpoch && !check.claimed) {
        check.claimed = true;
        info = await check.pending;
      } else {
        info = await ax.inspect(session, { signal: controller.signal });
      }
    } catch {
      if (current()) message("Couldn’t check permission.", true);
      return;
    }
    if (!current()) return;
    const prompt = info?.prompt;
    if (info.key !== chat.key || info.run_id !== chat.run || !sessionAllows(session, "respond", info) || prompt?.kind !== "permission" ||
        !prompt.id || !prompt.challenge || !prompt.action || (prompt.resources && !Array.isArray(prompt.resources)) ||
        !Array.isArray(prompt.choices) ||
        !prompt.choices.includes("once") || !prompt.choices.includes("reject")) {
      panel.hidden = true;
      return;
    }
    const { id: prompt_id, challenge } = prompt;
    const prior = st.response;
    if (prior?.run_id === chat.run && prior.prompt_id === prompt_id && prior.challenge === challenge) {
      if (prior.pending) {
        message("Sending response…");
        await prior.pending;
        if (!current()) return;
        if (!prior.sent) return message("Delivery unconfirmed. Check before retrying.", true);
      }
      if (prior.sent) return message("Response sent.", true);
    }
    const description = document.createElement("div");
    description.textContent = [prompt.action, ...(prompt.resources || [])].join("\n");
    panel.replaceChildren(description, button("Reject", () => respond("reject")), button("Allow once", () => respond("once")));

    async function respond(choice) {
      if (!current() || st.response?.pending || !description.isConnected) return;
      const body = { run_id: chat.run, prompt_id, challenge, choice };
      const attempt = st.response = { ...body };
      message("Sending response…");
      attempt.pending = ax.respond(session, info, choice)
        .then(result => {
          attempt.sent = result?.ok === true && result.run_id === chat.run && result.prompt_id === prompt_id && result.choice === choice;
        }, err => {
          attempt.stale = err.httpStatus === 409 && err.code !== "delivery_unknown";
        });
      await attempt.pending;
      attempt.pending = null;
      if (current()) message(attempt.sent ? "Response sent." : attempt.stale ? "Permission changed or unavailable." : "Delivery unconfirmed. Check before retrying.", true);
    }
  }
  inspect();
}
