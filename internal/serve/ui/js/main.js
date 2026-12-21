// AgentSwitch Web Companion entrypoint (strict offline ES modules).
import { S, initThemeAndViewport } from "./state.js";
import { recomputeAndRender } from "./sessions.js";
import { applyTermTheme, renderTargetCanvas } from "./target.js";
import { applyMermaidTheme } from "./diagrams.js";
import { renderSettingsModal } from "./modals.js";
import { initEvents, boot } from "./events.js";

initThemeAndViewport(
  () => {
    if (S.target) renderTargetCanvas();
    recomputeAndRender();
    if (S.modal?.type === "settings") renderSettingsModal();
  },
  () => {
    applyTermTheme();
    applyMermaidTheme();
    if (S.modal?.type === "settings") renderSettingsModal();
  },
);
initEvents();
boot();
