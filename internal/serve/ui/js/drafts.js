import { S, ax, isUncertainSendErr } from "./state.js";

// The preview and chat share a native prompt, even across navigation. Sends
// can queue behind sends, but never queue an Enter behind a Stage (or vice versa).
const inputs = new Set();

function activeInput(key) {
  let sending;
  for (const input of inputs) {
    if (input.epoch !== S.authEpoch || (input.key !== key && input.original !== key)) continue;
    if (input.staging) return input;
    sending = input;
  }
  return sending;
}

function repaint(key) {
  for (const st of Object.values(S.target?.paneTurns || {})) {
    if (st.key === key) st.draftSync?.paint();
  }
}

export function claimPromptInput(key, run, staging = false) {
  const active = activeInput(key);
  if (active && (staging || active.staging)) return null;
  const input = {
    key, original: key, run, staging, epoch: S.authEpoch, scope: S.authIdentity?.draft_scope,
    promoted(st) {
      return this.key !== key && st.key === this.key && st.run === run && this.epoch === S.authEpoch &&
        this.scope === S.authIdentity?.draft_scope && !S.readOnly;
    },
    release() {
      inputs.delete(this);
      repaint(key);
      if (this.key !== key) repaint(this.key);
    },
  };
  inputs.add(input);
  repaint(key);
  return input;
}

// Only a verified launch handoff shares the prompt. Keep both names claimed
// until settlement, but never reuse the launch draft's CAS version on the new key.
export function changeDraftOwner(st, key, confirmedRun) {
  if (confirmedRun && st.run === confirmedRun) {
    for (const input of inputs) {
      if (input.epoch === S.authEpoch && input.key === st.key && input.run === confirmedRun) input.key = key;
    }
  }
  st.draftSync?.dispose();
  st.draftSync = null;
  st.key = key;
}

// One writer per local conversation. The editor stays usable during reads,
// saves and sends. Only a compare-and-set can replace another device's copy.
export class SharedDraft {
  constructor(st, session) {
    this.st = st;
    this.key = st.key;
    this.scope = S.authIdentity.draft_scope;
    this.epoch = S.authEpoch;
    this.session = session;
    this.controller = new AbortController();
    this.dirty = !!st.draft;
    this.revision = 0;
  }

  current() {
    return !this.controller.signal.aborted && this.st.key === this.key && this.epoch === S.authEpoch &&
      this.scope === S.authIdentity?.draft_scope && !S.readOnly;
  }

  dispose() {
    clearTimeout(this.timer);
    this.controller.abort();
    this.view = null;
  }

  get localFiles() {
    return this.st.attachments.length || this.st.uploads.length || this.st.uploadError;
  }

  get staging() {
    return !!activeInput(this.key)?.staging;
  }

  get pending() {
    return this.dirty || this.conflict || this.busy || this.staging;
  }

  paint() {
    if (!this.view) return;
    if (!this.current()) {
      this.st.draft = "";
      this.view.apply();
      this.view.box.hidden = true;
      return;
    }
    const { box, stage, retry, mine, shared, stageProof } = this.view;
    const input = activeInput(this.key);
    this.view.setStaging?.(!!input?.staging);
    if (this.view.canSync?.() === false) {
      box.hidden = true;
      return;
    }
    const text = this.st.draft;
    const canStage = !!text.trim() && !!stageProof() && !this.localFiles && !this.privateInput &&
      !this.conflict && !/[\x00-\x1f\x7f-\x9f]/.test(text);
    stage.hidden = !canStage;
    stage.disabled = !!input || !!this.pending || this.base?.text !== text;
    retry.hidden = !this.error || this.busy || this.privateInput || !!this.localFiles;
    mine.hidden = shared.hidden = !this.conflict || !!this.localFiles || this.privateInput;
    const message = this.staging ? "Staging in PTY…" : this.privateInput ? "Private input · not synced" :
      this.localFiles ? "Attachment draft stays here" : this.conflict ? "Draft changed elsewhere" :
      this.error || this.notice || (text ? this.dirty ? "Saving draft…" : "Draft saved" : "");
    box.querySelector("span").textContent = message;
    box.hidden = !message;
  }

  edit() {
    this.revision++;
    this.dirty = true;
    this.notice = "";
    this.error = "";
    // Never start sharing text entered at an authentication prompt just
    // because the agent later resumes. Discard or submit it explicitly.
    if (!this.st.draft) this.privateInput = false;
    else if (this.view?.sensitive()) this.privateInput = true;
    this.schedule();
  }

  submitted() {
    // The form has already been cleared. Do not wait for storage to send.
    // A late read or an earlier PUT must still observe this newer revision.
    this.edit();
    this.sync();
  }

  schedule() {
    clearTimeout(this.timer);
    this.paint();
    if (this.current() && this.dirty && !this.privateInput && !this.conflict && !this.localFiles) {
      this.timer = setTimeout(() => this.sync(), 600);
    }
  }

  request(doc, keepalive = false) {
    const opts = { scope: this.scope, signal: this.controller.signal, keepalive };
    return doc ? ax.saveDraft(this.session, doc, opts) : ax.draft(this.session, opts);
  }

  async sync(refresh = false, keepalive = false) {
    if (!this.current() || this.view?.canSync?.() === false || this.busy || this.staging || this.conflict || this.privateInput || this.localFiles) return;
    if (!this.dirty && !refresh) return;
    clearTimeout(this.timer);
    this.busy = true;
    this.error = "";
    try {
      if (!this.base || (refresh && !this.dirty)) {
        const remote = await this.request();
        if (!remote || typeof remote.text !== "string" || !Number.isSafeInteger(remote.version)) throw new Error("Invalid draft");
        if (!this.current() || this.privateInput || this.localFiles) return;
        if (!this.dirty) {
          this.st.draft = remote.text;
          this.view?.apply();
        } else if (remote.text !== this.st.draft && remote.text !== (this.base?.text || "")) {
          this.conflict = remote;
          return;
        }
        this.base = remote;
      }
      if (!this.dirty) return;
      const text = this.st.draft;
      if (text !== this.base.text) {
        try {
          this.base = await this.request({ version: this.base.version, text }, keepalive);
          if (!this.current()) return;
        } catch (err) {
          if (err.httpStatus !== 409 || !this.current()) throw err;
          // A lost acknowledgement may be our own successful write. Read
          // the authoritative copy, never retry on top of a different one.
          const other = await this.request();
          if (!this.current()) return;
          if (other.text !== text && other.text !== this.st.draft) {
            this.conflict = other;
            return;
          }
          this.base = other;
        }
      }
      this.dirty = this.st.draft !== this.base.text;
    } catch (err) {
      if (!this.current()) return;
      this.error = err.httpStatus === 413 ? "Draft too large · kept here" : "Draft not synced";
    } finally {
      this.busy = false;
      if (this.current() && !this.error && this.dirty) this.schedule();
      else this.paint();
    }
  }

  resolve(useShared) {
    if (!this.current() || !this.conflict || this.localFiles || this.privateInput) return;
    this.base = this.conflict;
    this.conflict = null;
    if (useShared) {
      this.st.draft = this.base.text;
      this.dirty = false;
      this.view?.apply();
      this.paint();
    } else {
      this.dirty = true;
      this.sync();
    }
  }

  async stage() {
    const proof = this.view?.stageProof();
    const text = this.st.draft;
    if (!this.current() || !proof || this.pending || this.localFiles || this.privateInput ||
        !text.trim() || text !== this.base?.text || /[\x00-\x1f\x7f-\x9f]/.test(text)) return;
    const run = proof.info.run_id;
    const input = claimPromptInput(this.key, run, true);
    if (!input) return;
    // Claim this exact version before appending it. Two devices staging the
    // same draft cannot both win, and a lost POST reply cannot resurrect it.
    this.st.draft = "";
    this.view.apply();
    this.paint();
    const revision = this.revision;
    let dispatched = false;
    try {
      this.base = await this.request({ version: this.base.version, text: "" });
      if (!this.current()) throw new Error("Session changed");
      const current = this.view?.stageProof();
      if (current?.info !== proof.info || current.session.managed_run_id !== run) throw new Error("Session changed");
      dispatched = true;
      await ax.stage(proof.session, text, proof.info, { scope: this.scope });
      this.notice = "Staged without Enter · check PTY";
    } catch (err) {
      const promoted = input.promoted(this.st);
      if (!this.current() && !promoted) return;
      const uncertain = dispatched && isUncertainSendErr(err);
      this.notice = uncertain ? "May already be staged · check PTY before retrying" : "Not staged · check Session";
      if (promoted || uncertain || this.revision !== revision || this.localFiles) {
        // Keep a local, manual recovery copy. Never sync or replay ambiguous input.
        this.st.failedDrafts ??= [];
        this.st.failedDrafts.push({ text, attachments: [], uncertain });
        const view = promoted ? this.st.draftSync?.view : this.view;
        view?.recover();
      } else {
        this.st.draft = text;
        this.view?.apply();
        this.dirty = true;
      }
      if (!promoted && !dispatched && err.httpStatus === 409) {
        try {
          const remote = await this.request();
          if (!this.current()) return;
          this.conflict = remote;
        } catch {
          if (!this.current()) return;
          this.error = "Draft not synced";
        }
      }
    } finally {
      input.release();
      if (this.current()) this.schedule();
      else if (input.promoted(this.st)) this.st.draftSync?.sync(true);
    }
  }
}
