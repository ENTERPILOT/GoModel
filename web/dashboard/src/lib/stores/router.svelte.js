// Path-based client-side router for /admin/dashboard/{page}. Route aliases:
// /admin/dashboard/audit-logs and /admin/dashboard/audit -> requests (the
// page's former slugs; old links and bookmarks keep working),
// /admin/dashboard/settings/guardrails -> guardrails.

import { gomodelPath, unprefixedPath } from "$lib/api/paths.js";
import { extensionManifest } from "$ext";
import { mergePages } from "$lib/extensions/merge.js";

const CORE_PAGES = [
  "overview",
  "usage",
  "budgets",
  "rate-limits",
  "models",
  "playground",
  "workflows",
  "requests",
  "guardrails",
  "mcp-servers",
  "providers-config",
  "auth-keys",
  "users",
  "settings",
];

export const PAGES = mergePages(CORE_PAGES, extensionManifest.pages);

// stripViteBase removes the Vite base prefix when the app is served under
// one (defensive: shouldn't occur since dev runs at "/", but keeps routes
// working if the page is ever opened via the asset base path).
function stripViteBase(path) {
  const base = import.meta.env.BASE_URL || "/";
  if (base !== "/" && path.startsWith(base)) {
    return "/" + path.slice(base.length).replace(/^\/+/, "");
  }
  return path;
}

export function parseRoute(pathname) {
  const path = stripViteBase(unprefixedPath(pathname)).replace(/\/$/, "");
  const rest = path.replace("/admin/dashboard", "").replace(/^\//, "");
  const parts = rest.split("/");
  let page = parts[0];
  if (page === "audit-logs" || page === "audit") {
    page = "requests";
  }
  const sub = parts[1] || null;
  if (page === "settings" && sub === "guardrails") {
    return { page: "guardrails", sub: null };
  }
  page = PAGES.includes(page) ? page : "overview";
  return { page, sub };
}

class Router {
  page = $state("overview");
  sub = $state(null);
  // Bumped on every back/forward, so pages that keep state in the query
  // string can restore it even when page and sub stay the same.
  historyTick = $state(0);

  init() {
    const { page, sub } = parseRoute(window.location.pathname);
    this.page = page;
    this.sub = sub;
    window.addEventListener("popstate", () => {
      const { page: p, sub: s } = parseRoute(window.location.pathname);
      this.page = p;
      this.sub = s;
      this.historyTick++;
    });
  }

  navigate(page, sub = null) {
    const suffix = sub ? "/" + sub : "";
    history.pushState(
      null,
      "",
      gomodelPath("/admin/dashboard/" + page + suffix),
    );
    this.page = page;
    this.sub = sub;
  }
}

export const router = new Router();
