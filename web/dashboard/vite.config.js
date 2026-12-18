import { defineConfig } from "vite";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import { paraglideVitePlugin } from "@inlang/paraglide-js";
import path from "node:path";
import { paraglideOptions } from "./paraglide.config.js";

// The dashboard is served by the Go binary: `vite build` emits into
// internal/admin/dashboard/static/dist, which is embedded via go:embed and
// served under /admin/static/. The Go handler rewrites the asset prefix when
// the app is mounted under a base path.
//
// The base applies to production builds only: the dev server runs at "/" so
// SPA routes like /admin/dashboard/providers-config resolve via the history
// fallback instead of being nested under /admin/static/.
const rootDir = import.meta.dirname;

// Lets external dashboard extension modules (outside web/dashboard) resolve
// bare runtime imports like "lucide", "svelte", or "chart.js" from Core's
// node_modules under Vite 8 / Rolldown.
function resolveExtensionDeps(extDir) {
  const anchor = path.resolve(rootDir, "src/App.svelte");
  return {
    name: "gomodel-resolve-extension-deps",
    async resolveId(source, importer, options) {
      if (
        !importer ||
        source.startsWith(".") ||
        source.startsWith("/") ||
        source.startsWith("$") ||
        source.startsWith("\0")
      ) {
        return null;
      }
      const rel = path.relative(extDir, path.resolve(importer));
      if (rel.startsWith("..") || path.isAbsolute(rel)) {
        return null;
      }
      return this.resolve(source, anchor, { ...options, skipSelf: true });
    },
  };
}

export default defineConfig(({ command }) => {
  const extEntry = process.env.GOMODEL_DASHBOARD_EXT
    ? path.resolve(process.env.GOMODEL_DASHBOARD_EXT)
    : path.resolve(rootDir, "src/lib/extensions/default.js");
  const extDir = path.dirname(extEntry);
  const outDir = process.env.GOMODEL_DASHBOARD_OUT
    ? path.resolve(process.env.GOMODEL_DASHBOARD_OUT)
    : path.resolve(rootDir, "../../internal/admin/dashboard/static/dist");

  return {
    base: command === "build" ? "/admin/static/" : "/",
    plugins: [
      resolveExtensionDeps(extDir),
      paraglideVitePlugin(paraglideOptions),
      svelte(),
    ],
    resolve: {
      alias: {
        $lib: path.resolve(rootDir, "src/lib"),
        $pages: path.resolve(rootDir, "src/pages"),
        $ext: extEntry,
      },
    },
    build: {
      outDir,
      emptyOutDir: true,
      chunkSizeWarningLimit: 1024,
    },
    server: {
      fs: {
        allow: [rootDir, extDir],
      },
      // Local dev against a running gateway: `npm run dev` proxies API calls
      // to the Go server (default :8080, override with GOMODEL_DEV_PROXY).
      proxy: {
        "/admin": {
          target: process.env.GOMODEL_DEV_PROXY || "http://localhost:8080",
          changeOrigin: true,
          bypass: (req) => {
            // Keep the SPA and its assets served by Vite.
            if (
              req.url.startsWith("/admin/dashboard") ||
              req.url.startsWith("/admin/static/")
            ) {
              return req.url;
            }
            return undefined;
          },
        },
        "/v1": {
          target: process.env.GOMODEL_DEV_PROXY || "http://localhost:8080",
          changeOrigin: true,
        },
        // The update check and its visit cookie are served by the gateway, not
        // by Vite; without this the daily check 404s in frontend dev mode.
        "/version": {
          target: process.env.GOMODEL_DEV_PROXY || "http://localhost:8080",
          changeOrigin: true,
        },
      },
    },
  };
});
