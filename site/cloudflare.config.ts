import { defineConfig } from "cf/config";

// Assets-only Worker: `bun run deploy` builds ./dist and publishes it.
export default defineConfig({
  worker: {
    name: "runq-site",
    compatibilityDate: "2026-11-25",
    workersDev: false,
    previewUrls: false,
    domains: ["runq.hamardikan.com"],
    assets: { htmlHandling: "auto-trailing-slash", notFoundHandling: "404-page" },
  },
});
