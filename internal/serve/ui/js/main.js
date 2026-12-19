// AgentSwitch (AX) Web Companion entrypoint (strict offline ES modules).
import { S, initThemeAndViewport } from "./state.js";
import { recomputeAndRender } from "./sessions.js";
import { applyTermTheme, renderTargetCanvas } from "./target.js";
import { renderSettingsModal } from "./modals.js";
import { initEvents, boot } from "./events.js";

initThemeAndViewport(
  () => {
    if (S.target) renderTargetCanvas();
    recomputeAndRender();
  },
  () => {
    applyTermTheme();
    if (S.modal?.type === "settings") renderSettingsModal();
  },
);
initEvents();
boot();
