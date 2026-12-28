// Internal same-origin AX v1 client. Transports are late-bound so a caller
// needs only the facilities used by its operations (e.g. fetch alone in Node).
import { SessionError, canPinRunInput, changed, dispatchSend, projectPatch, requestID, requiresPinnedRunInput, sendError, sessionAPI, sessionHost, sessionID, sessionKey, sessionPath } from "./client-api.js";
import { attachedTarget, canFocusHost, isStopped, managedSession, paneSessionKey, serializeLocation, sessionAllows, stripCompositeJS } from "./client-session.js";
import { streams } from "./client-streams.js";

export function isTransientFetchErr(err) {
  const msg = String(err?.message || err || "").toLowerCase();
  return err?.name === "TimeoutError" || err?.httpStatus >= 500 || msg.includes("failed to fetch") || msg.includes("networkerror") || msg.includes("load failed") || msg.includes("network request failed");
}

export function thumbnailURL(url) {
  return url + "&thumbnail=1";
}

function httpError(httpStatus, data, reqID, message = `HTTP ${httpStatus}`) {
  return sendError(httpStatus, data, reqID, data?.error || message);
}

export function createClient(transport = {}) {
  const v1 = "/api/v1";
  async function json(path, method, body, { signal, timeoutMs, revalidate, scope, cache, keepalive, requestID: reqID }) {
    const tag = revalidate?.path === path && revalidate.tag;
    const controller = timeoutMs ? new AbortController() : null;
    const abort = () => controller.abort();
    let timer;
    if (controller) {
      if (signal?.aborted) abort();
      else signal?.addEventListener("abort", abort, { once: true });
      timer = setTimeout(() => controller.abort(new DOMException("Request timed out", "TimeoutError")), timeoutMs);
    }
    const active = controller?.signal || signal;
    try {
      const headers = { "Content-Type": "application/json" };
      if (tag) headers["If-None-Match"] = tag;
      if (scope) headers["X-AX-Draft-Scope"] = scope;
      if (method === "POST" && !path.startsWith(`${v1}/auth`)) {
        const id = transport.webClientID?.();
        if (id) headers["X-AX-Web-Client"] = id;
      }
      const res = await (transport.fetch ?? globalThis.fetch)(path, {
        credentials: "same-origin", method, body, signal: active, headers, cache, keepalive,
      });
      if (active?.aborted) throw active.reason;
      if (res.status === 304 && tag) return revalidate.data;
      if (res.status === 401 && path !== `${v1}/auth` && path !== `${v1}/health`) transport.unauthorized?.();
      if (!res.ok) throw httpError(res.status, await res.json().catch(() => null), reqID);
      let data = null;
      if (res.status !== 204) {
        try {
          data = await res.json();
        } catch (err) {
          if (active?.aborted) throw active.reason;
          if (err instanceof SyntaxError) throw new SessionError("invalid_response", "Expected a JSON response", res.status);
          throw err;
        }
      }
      if (active?.aborted) throw active.reason;
      if (revalidate) {
        revalidate.tag = res.headers?.get("ETag");
        revalidate.path = path;
        revalidate.data = data;
      }
      return data;
    } catch (err) {
      if (active?.aborted && active.reason) throw active.reason;
      throw err;
    } finally {
      clearTimeout(timer);
      if (controller) signal?.removeEventListener("abort", abort);
    }
  }

  // Only discrete, explicitly tracked actions coalesce. No transport retry
  // for sends, launches, repeated resize steps or preference writes.
  function request(path, method, value, opts = {}) {
    const body = JSON.stringify(value);
    const work = () => json(path, method, body, { timeoutMs: opts.progress ? 60000 : 15000, ...opts, requestID: value?.request_id });
    const trackKey = opts.trackKey ?? JSON.stringify([method, path, body]);
    return opts.progress && transport.track ? transport.track(trackKey, opts.progress, work) : work();
  }
  const get = (path, opts) => request(path, "GET", undefined, opts);
  const post = (path, body, opts) => request(path, "POST", body, opts);
  const api = sessionAPI(get, post);
  const { sessions, hosts, locations, inspect, turns } = api;
  const aborted = signal => signal?.reason ?? new SessionError("aborted", "Session request cancelled");
  function input(s, op, path, body, opts) {
    if (!sessionAllows(s, op, opts?.inspection)) return Promise.reject(new Error("Session input unavailable"));
    return post(sessionPath(s, path), body, opts);
  }
  async function controlRun(s, operation, mode, opts) {
    const run_id = s.managed_run_id;
    // A legacy DELETE ignores request bodies. Never retry a run action as
    // a Session-scoped mutation, including after a gateway downgrade.
    const receipt = await input(s, operation, "/run-control", {
      action: operation === "kill" ? "stop" : operation, run_id, mode,
    }, opts);
    if (receipt?.ok !== true || receipt.run_id !== run_id) {
      throw new SessionError("delivery_unknown", "Unconfirmed Session action. Check the Session before retrying.");
    }
    return receipt;
  }
  function targetLayout(loc, opts) {
    return get(`${v1}/targets/layout?${new URLSearchParams(serializeLocation(loc))}`, { timeoutMs: 8000, ...opts });
  }

  function resolveRunInputPolicy(s, op, info, requirePin) {
    if (info) {
      if (canPinRunInput(info, op)) return { run_id: info.run_id };
      if (requiresPinnedRunInput(s) || (info.host === "" && info.managed === true)) {
        throw new SessionError("input_unavailable", `Inspect a writable local managed run before ${op === "interrupt" ? "interrupting" : "sending"}`);
      }
    } else if (requiresPinnedRunInput(s) || requirePin) {
      throw new SessionError("input_unavailable", `Inspect a writable local managed run before ${op === "interrupt" ? "interrupting" : "sending"}`);
    }
    return op === "send" ? { resume_if_stopped: false } : {};
  }
  const client = Object.assign(streams(transport), {
    health: opts => get(`${v1}/health`, { timeoutMs: 8000, ...opts }),
    authenticate: body => post(`${v1}/auth`, body, { timeoutMs: 30000 }),
    logout: opts => post(`${v1}/auth/logout`, undefined, { timeoutMs: 12000, ...opts }),
    updatePreferences: body => request(`${v1}/ui-prefs`, "PATCH", body, { timeoutMs: 10000 }),
    hosts, locations,
    checkHost: (host, opts) => get(`${v1}/hosts/${encodeURIComponent(host)}/check`, { timeoutMs: 6500, ...opts }),
    directories: (host, prefix, opts) => get(`${v1}/hosts/${encodeURIComponent(host)}/dirs?prefix=${encodeURIComponent(prefix || "")}`, { timeoutMs: 6500, ...opts }),
    sessions, inspect, turns,
    search: (query, limit, opts) => get(`${v1}/search?q=${encodeURIComponent(query)}&limit=${encodeURIComponent(limit)}`, opts),
    launch: (body, opts) => post(`${v1}/sessions`, body, { timeoutMs: 30000, ...opts }),
    fork: (s, body, opts) => post(sessionPath(s, "/fork"), body, { timeoutMs: 100000, ...opts }),
    resume: (s, body, opts) => input(s, "resume", "/resume", body, opts),
    visit: (s, opts) => post(sessionPath(s, "/visit"), undefined, opts),
    focus: (s, opts) => canFocusHost(s) ? post(sessionPath(s, "/focus"), undefined, opts) : Promise.reject(changed()),
    updateSession: (s, edits, opts) => request(sessionPath(s), "PATCH", edits, opts),
    setProject: (s, value, opts) => request(sessionPath(s), "PATCH", projectPatch(s, value), opts),
    async move(s, dest, opts) {
      const body = { destination: serializeLocation(dest) };
      if (managedSession(s)) {
        if (!attachedTarget(s, dest) || !sessionAllows(s, "move", opts?.inspection)) throw changed();
        const info = await inspect(s, { signal: opts?.signal });
        if (!info.managed || info.observed_only || info.non_agent || !Array.isArray(info.location_keys) ||
            !info.location_keys.includes(dest.key) || !attachedTarget(s, dest)) throw changed();
        // Strict JSON decoding makes older servers refuse the preference
        // instead of treating a vanished attachment as a placement request.
        body.preference_only = true;
        body.run_id = info.run_id;
      }
      return input(s, "move", "/move", body, opts);
    },
    permissions(s, mode, opts) {
      if (managedSession(s)) return controlRun(s, "permissions", mode, opts);
      const body = { mode };
      if (!sessionHost(s) && (s.format || s.harness) === "omp") {
        if (!isStopped(s)) return Promise.reject(changed());
        body.run_id = "";
      }
      return input(s, "permissions", "/permissions", body, opts);
    },
    kill(s, opts) {
      if (managedSession(s)) return controlRun(s, "kill", undefined, opts);
      if (!sessionAllows(s, "kill", opts?.inspection)) return Promise.reject(new Error("Cannot stop this Session"));
      return request(sessionPath(s), "DELETE", undefined, opts);
    },
    interrupt(s, opts = {}) {
      const reqID = opts.requestID ?? requestID();
      const info = opts.inspection;
      let policy = {};
      return dispatchSend(reqID, "interrupted", () => {
        if (isStopped(s) || !sessionAllows(s, "interrupt", info)) {
          throw new SessionError("input_unavailable", "Session input unavailable");
        }
        policy = resolveRunInputPolicy(s, "interrupt", info, opts.requirePin);
      }, () => {
        const trackKey = opts.progress ? JSON.stringify(["POST", sessionPath(s, "/send"), { interrupt: true, run_id: policy.run_id || "" }]) : undefined;
        return api.interrupt(s, reqID, policy, { ...opts, trackKey });
      }, { signal: opts.signal, onAborted: () => aborted(opts.signal) });
    },
    send(s, text, opts = {}) {
      const reqID = opts.requestID ?? requestID();
      const info = opts.inspection;
      let policy;
      return dispatchSend(reqID, "submitted", () => {
        if (!sessionAllows(s, "send", info)) {
          throw new SessionError("input_unavailable", "Session input unavailable");
        }
        // Explicit stopped resume stays separate from live pinned run input.
        policy = isStopped(s) ? { resume_if_stopped: true } : resolveRunInputPolicy(s, "send", info, opts.requirePin);
      }, () => api.submit(s, text, reqID, policy, { timeoutMs: 90000, ...opts }), {
        signal: opts.signal, onAborted: () => aborted(opts.signal),
      });
    },
    stage(s, text, inspection, opts = {}) {
      const reqID = opts.requestID ?? requestID();
      return dispatchSend(reqID, "staged", () => {
        if (!sessionAllows(s, "stage", inspection)) {
          throw new SessionError("input_unavailable", "Session input unavailable");
        }
      }, () => api.stage(s, text, reqID, inspection.run_id, { timeoutMs: 20000, ...opts, inspection }), {
        signal: opts.signal, onAborted: () => aborted(opts.signal),
      });
    },
    async respond(s, inspection, choice, opts) {
      const prompt = inspection?.prompt;
      if (prompt?.kind !== "permission" || !prompt.id || !prompt.challenge || !["once", "reject"].includes(choice) ||
          !prompt.choices?.includes(choice)) throw changed();
      const receipt = await input(s, "respond", "/respond", {
        run_id: inspection.run_id, prompt_id: prompt.id, challenge: prompt.challenge, choice,
      }, { ...opts, inspection });
      if (!receipt || typeof receipt !== "object" || Array.isArray(receipt) || receipt.ok !== true ||
          receipt.run_id !== inspection.run_id || receipt.prompt_id !== prompt.id || receipt.choice !== choice) {
        const err = new SessionError("delivery_unknown", "Unconfirmed permission response");
        err.delivery = "unknown";
        throw err;
      }
      return receipt;
    },
    draft: (s, opts) => get(sessionPath(s, "/draft"), { timeoutMs: 8000, ...opts }),
    saveDraft: (s, doc, opts) => request(sessionPath(s, "/draft"), "PUT", doc, { timeoutMs: 8000, ...opts }),
    mediaURL: (s, file) => sessionKey(s) && file ? sessionPath(s, `/media?path=${encodeURIComponent(file)}`) : "",
    upload(s, files, onProgress, opts = {}) {
      return new Promise((resolve, reject) => {
        const signal = opts?.signal;
        if (signal?.aborted) return reject(aborted(signal));
        const XHR = transport.XMLHttpRequest ?? globalThis.XMLHttpRequest;
        const xhr = new XHR();
        xhr.open("POST", s ? sessionPath(s, "/attachments") : `${v1}/attachments`, true);
        xhr.withCredentials = true;
        xhr.timeout = 120000;
        let settled = false;
        const onAbort = () => {
          if (settled) return;
          try { xhr.abort?.(); } catch {}
          finish(() => reject(aborted(signal)));
        };
        const finish = fn => {
          if (settled) return;
          settled = true;
          signal?.removeEventListener("abort", onAbort);
          fn();
        };
        signal?.addEventListener("abort", onAbort, { once: true });
        if (onProgress) xhr.upload?.addEventListener("progress", ev => {
          if (!settled && ev.lengthComputable) onProgress(ev.loaded, ev.total);
        });
        xhr.addEventListener("load", () => {
          let data;
          try { data = JSON.parse(xhr.responseText); } catch {}
          if (xhr.status === 401 && !settled) transport.unauthorized?.();
          if (xhr.status < 200 || xhr.status >= 300) return finish(() => reject(httpError(xhr.status, data, undefined, `Upload failed (HTTP ${xhr.status})`)));
          const list = data?.attachments;
          if (!Array.isArray(list) || list.length !== files.length || list.some(a => !a?.path?.trim() || /[\x00-\x1f\x7f]/.test(a.path))) {
            return finish(() => reject(new Error("Incomplete upload. Reattach the file before sending.")));
          }
          finish(() => resolve(list));
        });
        xhr.addEventListener("error", () => finish(() => reject(new Error("Upload failed (network error)"))));
        xhr.addEventListener("timeout", () => finish(() => reject(new Error("Upload timed out"))));
        xhr.addEventListener("abort", () => finish(() => reject(new Error("Upload cancelled"))));
        const form = new FormData();
        for (const f of files) form.append("file", f, f.name || "attachment");
        xhr.send(form);
      });
    },
    createLocation: (body, opts) => post(`${v1}/locations`, body, opts),
    locationAction: (body, opts) => post(`${v1}/locations/action`, body, opts),
    focusLocation: (loc, opts) => post(`${v1}/locations/focus`, { location: serializeLocation(loc) }, opts),
    async sessionTarget(s, opts) {
      const requested = sessionKey(s), host = sessionHost(s);
      const layout = await get(sessionPath(s, "/target"), { timeoutMs: 8000, ...opts });
      const panes = layout.panes || [];
      if (layout.closed || !panes.length) return layout;
      const selected = layout.active_pane_id ? panes.find(p => p.pane_id === layout.active_pane_id)
        : panes.find(p => p.active) || panes.find(p => paneSessionKey(p) === requested) || (panes.length === 1 && panes[0]);
      if (!selected) throw changed();
      const key = paneSessionKey(selected), row = selected.session;
      const provisional = s.managed_launch_id && s.managed_launch_id === sessionID(s);
      if (provisional || (key !== requested && layout.managed)) {
        // Only the initial supervisor can promote its launch handle. A
        // resolved history ID alone is never a terminal or inspection pin.
        if (!layout.live || !layout.managed || layout.controllable || panes.length !== 1 ||
            !key || sessionHost({ key }) !== host || !row?.managed || row.observed_only || row.state !== "live" ||
            !row.managed_run_id || row.managed_launch_id !== sessionID(s) ||
            (s.harness && row.harness !== s.harness) || (s.managed_run_id && row.managed_run_id !== s.managed_run_id) ||
            (managedSession(s) && !provisional)) throw changed();
        return layout;
      }
      if (managedSession(s) && (!layout.managed || layout.controllable || panes.length !== 1 ||
          key !== requested || !s.managed_run_id || row?.managed_run_id !== s.managed_run_id)) {
        throw changed();
      }
      // A local process row can address a shell with no Session tag.
      if (!host && s.non_agent && selected.kind === "shell" && !selected.session_id &&
          s.pane_id && selected.pane_id === stripCompositeJS(s.pane_id)) return layout;
      if (!key || sessionHost({ key }) !== host) throw changed();
      if (key !== requested) {
        // A native pane handle can be promoted by the Target reader without
        // becoming an input alias. Other launch aliases need explicit proof.
        if (panes.some(p => paneSessionKey(p) === requested)) throw changed();
        if (!/^pane-[\da-f]{24}$/i.test(sessionID(s))) {
          const page = await client.turns(s, { limit: 1, tools: false, status: false }, { signal: opts?.signal, timeoutMs: 8000 });
          if (page?.resolved_id !== key) throw changed();
        }
      }
      if (!layout.active_pane_id) layout.active_pane_id = selected.pane_id;
      return layout;
    },
    targetLayout,
    async readLayout(loc, channel, current) {
      try {
        const response = channel?.layout(loc);
        if (response) return await response;
      } catch (err) {
        if (!err.controlChannel || !current()) throw err;
      }
      return targetLayout(loc);
    },
    async targetAction(body, channel, current, uncertain) {
      try {
        const response = channel?.action(body);
        if (response) return await response;
      } catch (err) {
        if (!err.controlChannel || !current()) throw err;
        if (err.transmitted) {
          if (!body.location || !uncertain) throw err;
          uncertain();
          return targetLayout(body.location);
        }
      }
      return post(`${v1}/targets/action`, body, { timeoutMs: 60000 });
    },
    restorePlan: () => get(`${v1}/restore/plan?subagents=1`, { timeoutMs: 30000 }),
    restore: confirmed => post(`${v1}/restore`, { include_subagents: true, confirmed }, { timeoutMs: 90000 }),
    dismissRestore: opts => post(`${v1}/restore/dismiss`, undefined, opts),
    backupLocations: () => get(`${v1}/backups/locations`, { timeoutMs: 8000 }),
    backups: (from, merged) => get(`${v1}/backups?${new URLSearchParams({ from, merged: merged ? 1 : 0 })}`, { timeoutMs: 20000 }),
    inspectBackup: (from, archive, session) => get(`${v1}/backups/inspect?${new URLSearchParams({ from, archive, ...(session && { session }) })}`, { timeoutMs: 20000 }),
    createBackup: body => post(`${v1}/backups/create`, body, { timeoutMs: 60000 }),
    verifyBackup: body => post(`${v1}/backups/verify`, body, { timeoutMs: 30000 }),
    restoreBackup: body => post(`${v1}/backups/restore`, body, { timeoutMs: 60000 }),
  });
  return client;
}
