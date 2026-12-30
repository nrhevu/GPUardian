// Runs before first paint, ahead of the app bundle. Plain classic script,
// because the gateway CSP (script-src 'self') blocks inline scripts;
// vite.config.js emits it under a content-hashed name so browsers can cache it.
(() => {
  // Applies the stored (or system) theme.
  try {
    const stored = localStorage.getItem("gpuardian-theme");
    const dark = stored === "dark" || (stored !== "light" && matchMedia("(prefers-color-scheme: dark)").matches);
    document.documentElement.classList.toggle("dark", dark);
  } catch {
    document.documentElement.classList.toggle("dark", matchMedia("(prefers-color-scheme: dark)").matches);
  }
  // Requests the dashboard's startup data now, all at once. Left to the app,
  // it would wait for the bundle, then the session, then the data, one round
  // trip after another. api() in main.jsx consumes each response once.
  try {
    if (localStorage.getItem("gpuardian-signed-in") !== "1") return;
    const responses = new Map();
    for (const path of ["/api/session", "/api/fleet/snapshot?compact=1", "/api/keys", "/api/node-layout"]) {
      const response = fetch(path, { credentials: "same-origin" });
      response.catch(() => {});
      responses.set(path, response);
    }
    window.gpuardianStartup = { at: Date.now(), responses };
  } catch {
    // The app requests everything itself.
  }
})();
