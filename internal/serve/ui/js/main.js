// AgentSwitch (AX) Web Companion entrypoint (strict offline ES modules).
import { S, initThemeAndViewport } from "./state.js";
import { render } from "./sessions.js";
import { renderTargetCanvas } from "./target.js";
import { initEvents, boot } from "./events.js";

initThemeAndViewport(() => {
  if (S.target) renderTargetCanvas();
  render();
});
initEvents();
boot();
