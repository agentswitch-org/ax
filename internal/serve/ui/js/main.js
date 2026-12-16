// AgentSwitch (AX) Web Companion entrypoint (strict offline ES modules).
import { S, initThemeAndViewport } from "./state.js";
import { render } from "./sessions.js";
import { applyTermTheme, renderTargetCanvas } from "./target.js";
import { renderSettingsModal } from "./modals.js";
import { initEvents, boot } from "./events.js";

initThemeAndViewport(
  () => {
    if (S.target) renderTargetCanvas();
    render();
  },
  () => {
    applyTermTheme();
    if (S.modal?.type === "settings") renderSettingsModal();
  },
);
initEvents();
boot();
