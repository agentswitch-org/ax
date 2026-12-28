import { V1_ENUMS, inspectionAllows, matchesInspection, sessionHost, sessionID, sessionKey, sessionPath, validInspectionEnums } from "./client-api.js";

const KNOWN_SESSION_STATES = new Set(["", "live", "crash", "stopped"]);

// A tmux sibling may be just an SSH viewer tag, with no embedded Session.
// Only the pane's own fields can qualify its ID, never the opening Session.
export function paneSessionKey(pane) {
  const key = pane?.session_key || pane?.session_id;
  if (!key || (pane.session_id && pane.session_id !== key && pane.session_id !== sessionID({ key }))) return "";
  const row = pane.session;
  if (row && (sessionKey(row) !== key || sessionHost(row) !== sessionHost({ key }) ||
      (row.id && row.id !== key && row.id !== sessionID({ key })))) return "";
  return key;
}

export function isStopped(s) {
  // The inventory uses "" for dormant history, "crash" after a crash and
  // legacy rows may report "stopped". Unknown states fail closed instead.
  return s?.state === "" || s?.state === "crash" || s?.state === "stopped";
}

export function managedSession(s) {
  return !!(s?.managed || s?.managed_run_id);
}

export function canFocusHost(s) {
  return !!s && !sessionHost(s) && !managedSession(s) && (s.state === "live" || !!s.non_agent);
}

export function attachedTarget(s, loc) {
  return s?.managed === true && s.state === "live" && !!s.managed_run_id && !sessionHost(s) &&
    !!loc?.live && !loc.host && !loc.remote && !!loc.session_id && !!loc.window_id &&
    loc.key === `${loc.instance || ""}\0${loc.session_id}\0${loc.window_id}` &&
    Array.isArray(s.location_keys) && s.location_keys.includes(loc.key);
}

// Missing signals on pre-v1 connections are not denials, but once a v1
// inspection is present, absent v1 capabilities and unknown enums fail closed.
// Stage and respond always require affirmative, generation-bound proof.
export function sessionAllows(s, operation, info) {
  if (!s || s.non_agent || s.observed_only) return false;
  if (s.state != null && !KNOWN_SESSION_STATES.has(s.state)) return false;
  if (info && (!matchesInspection(s, info) || !validInspectionEnums(info) || info.observed_only || info.non_agent)) return false;
  if ((operation === "kill" || operation === "permissions") && (managedSession(s) || info?.managed)) {
    if (s.state !== "live" || typeof s.managed_run_id !== "string" || !s.managed_run_id.trim()) return false;
  }
  if (operation === "move") {
    if (sessionHost(s)) return false;
    if (managedSession(s) || info?.managed) {
      if (!s.managed || s.state !== "live" || !s.managed_run_id || !Array.isArray(s.location_keys) || !s.location_keys.length) return false;
    }
  }
  if (operation === "stage" || operation === "respond") {
    return !!info?.run_id && info.state === "live" && inspectionAllows(info, operation) && s.capabilities?.[operation] !== false;
  }
  if (operation === "send" && isStopped(s)) operation = "resume";
  if (s.capabilities?.[operation] === false) return false;
  if (info) {
    if (V1_ENUMS.capabilities.has(operation)) return inspectionAllows(info, operation);
    return info.capabilities?.[operation] !== false;
  }
  return true;
}

export function serializeLocation(loc) {
  const out = {};
  for (const k of ["instance", "session_id", "session", "window_id", "window"]) {
    if (loc?.[k]) out[k] = String(loc[k]);
  }
  return out;
}

export function stripCompositeJS(v) {
  const s = String(v || "");
  const idx = s.indexOf("::");
  return idx >= 0 ? s.slice(idx + 2) : s;
}

// In a real split ownership belongs to the individual Session, not its
// neighboring shells. A managed viewer is never an input transport.
export function managedPane(pane, layout, sess) {
  return !!(managedSession(sess) || managedSession(pane?.session) ||
    (layout?.managed && (layout.panes?.length === 1 || layout.active_pane_id === pane?.pane_id)));
}

export function stoppedAgent(pane, layout, sess) {
  return layout?.live === false && pane?.kind === "agent" && !sess?.non_agent &&
    isStopped(sess) && pane.session_id === sessionKey(sess);
}

export function terminalMode(pane, layout, sess) {
  if (managedPane(pane, layout, sess)) return "managed";
  if (stoppedAgent(pane, layout, sess)) return "stopped";
  if (layout?.mux === "rex" && layout.live) return "screen";
  if (!sessionHost(sess) && layout?.live && layout.controllable &&
      stripCompositeJS(layout.location?.session_id).startsWith("$") && stripCompositeJS(pane?.pane_id).startsWith("%")) return "pane";
  return "session";
}

// Health constrains the connection; inspection can narrow it further.
// Mux details select a protocol, never override either denial.
export function terminalUnavailable(pane, layout, sess, access, info) {
  const mode = terminalMode(pane, layout, sess);
  const remote = sessionHost(sess);
  if (access.readOnly) return mode === "screen" ? "Live screen requires write access." : "PTY requires write access.";
  if (sess?.observed_only || pane?.session?.observed_only || (layout?.live && sess && !sess.non_agent && !sessionAllows(sess, "terminal", info))) {
    return "This Session does not offer a writable terminal.";
  }
  if (info?.managed && mode !== "managed") return "Session changed. Open it again from Sessions.";
  if (mode === "managed") {
    if (!layout.live || sess?.state !== "live") return "The managed Session is no longer live.";
    if (pane?.kind !== "agent" || !pane.session_id || sess?.non_agent || sessionKey(sess) !== pane.session_id ||
        !sess.managed_run_id || (pane.session?.managed_run_id && pane.session.managed_run_id !== sess.managed_run_id) ||
        (layout.relay && !remote)) return "Session changed. Open it again from Sessions.";
  }
  if (mode === "stopped" && !remote && access.stateless) return "This gateway cannot resume local Sessions.";
  if (mode === "managed" || mode === "stopped") {
    if (layout.relay ? !remote || !access.relayTerminalEnabled : !access.terminalEnabled) return "This gateway doesn’t offer PTY for this Session.";
    return "";
  }
  if (layout?.mux === "rex") {
    if (!layout.live) return "Open a live Rex Session to use its screen.";
    if (layout.relay || remote) {
      if (!layout.relay || !remote || !access.relayTerminalEnabled || pane.kind !== "agent" || sess.non_agent) {
        return "This gateway doesn’t offer a live Rex screen for this Session.";
      }
    } else if (!access.terminalEnabled) return "Live screen is disabled on this server. Open the Location in Rex.";
    else if (!layout.controllable) return "Live screen requires a verified Rex block.";
    return "";
  }
  if (layout?.live && layout.mux === "tern") return "Tern doesn’t expose a live browser PTY. Open this Location in Tern, or start a Session in tmux for Web PTY.";
  if (layout?.live && layout.mux === "zellij") return "Web PTY can’t attach to Zellij. Open this Location in Zellij, or start a Session in tmux.";
  if (layout?.relay ? !remote || !access.relayTerminalEnabled : !access.terminalEnabled) {
    return "This gateway doesn’t offer PTY for this Session. Open the Location on its host or ask the administrator to enable Web terminals.";
  }
  return "";
}

export function terminalRoute(pane, layout, sess, access, info, resume) {
  if (terminalUnavailable(pane, layout, sess, access, info)) return null;
  const mode = terminalMode(pane, layout, sess), key = sessionKey(sess);
  const pid = pane.pane_id, loc = layout.location || {};
  const params = new URLSearchParams();
  let path;
  if (mode === "managed") {
    params.set("managed", "1");
    params.set("managed_run_id", sess.managed_run_id);
  }
  if (mode === "pane" || (mode === "screen" && !sessionHost(sess))) {
    if (mode === "pane" && pane.session_id && (!sess || key !== paneSessionKey(pane))) return null;
    if (mode === "screen" && (!loc.instance?.startsWith("rex:") || !loc.session_id?.startsWith("session:") ||
        !loc.window_id?.startsWith("window:") || !pid?.startsWith("block:") || !key || key !== pane.session_id ||
        (sess?.pane_id && stripCompositeJS(sess.pane_id) !== pid) ||
        (sess?.location_key && sess.location_key !== `${loc.instance}\0${loc.session_id}\0${loc.window_id}`))) return null;
    if (loc.instance) params.set("instance", loc.instance);
    params.set("session_id", loc.session_id);
    if (loc.window_id) params.set("window_id", loc.window_id);
    params.set("pane_id", pid);
    if (mode === "pane") path = "/api/v1/targets/pane-stream";
    else if (pane.kind === "shell" || sess?.non_agent) path = "/api/v1/locations/terminal";
  }
  if (!path) {
    if (!pane.session_id || !key || key !== pane.session_id || (mode === "screen" && sess?.non_agent)) return null;
    path = sessionPath(sess, "/terminal");
  }
  const resuming = mode === "stopped" && !!resume;
  if (resuming) {
    params.set("resume", "1");
    if (resume.yolo) params.set("yolo", "1");
    if (resume.args) params.set("args", resume.args);
  } else if (mode !== "pane") params.set("attach_only", "1");
  if (mode !== "pane") params.set("status", "off");
  // Resume is consumed by the first socket. A reconnect uses attach-only.
  return { path, params, mode, resuming, managed: mode === "managed", nativeSize: mode === "pane" || mode === "screen",
    key: `${path}|${mode === "stopped" ? mode : params}|${key}` };
}
