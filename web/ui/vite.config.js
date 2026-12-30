import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";

// Vite only bundles module scripts, so it would leave the classic boot script
// out of the build. Emit it as a hashed asset, which the gateway serves as
// immutable: repeat visits then start without a round trip for it.
function bootScript() {
  const code = readFileSync(new URL("./src/boot.js", import.meta.url), "utf8");
  const fileName = `assets/boot-${createHash("sha256").update(code).digest("hex").slice(0, 8)}.js`;
  return {
    name: "gpuardian-boot-script",
    apply: "build",
    buildStart() {
      this.emitFile({ type: "asset", fileName, source: code });
    },
    transformIndexHtml: (html) => html.replace("/src/boot.js", `/${fileName}`),
  };
}

export default defineConfig({
  plugins: [react(), tailwindcss(), bootScript()],
  server: {
    host: "127.0.0.1",
  },
  preview: {
    host: "127.0.0.1",
  },
  build: {
    outDir: "dist",
    target: "es2022",
  },
});
