// Pure helpers for merging a dashboard extension manifest ($ext) into the
// core navigation, router, access-scope, and strategy registries.
// Kept free of Svelte and Vite alias imports so node:test can exercise it.

function asArray(value) {
  return Array.isArray(value) ? value : [];
}

function asObject(value) {
  return value && typeof value === "object" && !Array.isArray(value)
    ? value
    : {};
}

export function normalizeExtensionManifest(raw) {
  const manifest = asObject(raw);
  return {
    pages: asArray(manifest.pages),
    vmStrategies: asObject(manifest.vmStrategies),
    RequestTraceComponent: manifest.RequestTraceComponent || null,
    PlaygroundBadgeComponent: manifest.PlaygroundBadgeComponent || null,
    settingsSections: asArray(manifest.settingsSections),
  };
}

// Canonical core dashboard page IDs; extensions cannot register or attach
// access rules to any core route.
export const CORE_PAGE_IDS = Object.freeze([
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
]);

const CORE_PAGE_ID_SET = new Set(CORE_PAGE_IDS);

// Reserved legacy route aliases in router.svelte.js that redirect on load.
const RESERVED_PAGE_IDS = new Set(["audit", "audit-logs"]);

// Extension page IDs must be single URL-safe lowercase path segments so
// client-side routing, reloads, and browser history round-trip identically
// without colliding with object prototype keys (such as "__proto__").
const VALID_PAGE_ID_PATTERN = /^[a-z0-9][a-z0-9_-]*$/;

function validExtensionPageId(rawId) {
  const id = String(rawId || "").trim();
  return id &&
    VALID_PAGE_ID_PATTERN.test(id) &&
    !CORE_PAGE_ID_SET.has(id) &&
    !RESERVED_PAGE_IDS.has(id)
    ? id
    : "";
}

function setOwnProperty(target, key, value) {
  Object.defineProperty(target, key, {
    value,
    enumerable: true,
    configurable: true,
    writable: true,
  });
}

// mergePages appends extension page ids not already present in basePages.
export function mergePages(basePages, extPages) {
  const result = [...asArray(basePages)];
  const seen = new Set(result);
  for (const page of asArray(extPages)) {
    const id = validExtensionPageId(page && page.id);
    if (id && !seen.has(id)) {
      seen.add(id);
      result.push(id);
    }
  }
  return result;
}

// mergePageRequirements merges optional `{ permission, global }` access rules
// declared on extension pages.
export function mergePageRequirements(baseRequirements, extPages) {
  const merged = { ...asObject(baseRequirements) };
  for (const page of asArray(extPages)) {
    const id = validExtensionPageId(page && page.id);
    const access = page && page.access;
    if (id && !Object.hasOwn(merged, id) && access && typeof access === "object" && access.permission) {
      setOwnProperty(merged, id, {
        permission: String(access.permission),
        ...(access.global ? { global: true } : {}),
      });
    }
  }
  return merged;
}

// mergeNavItems splices extension pages into the sidebar navigation list.
// Each page may declare `after: "<core-page-id>"`; when omitted or missing,
// it is inserted right before `"settings"` (or appended if absent).
export function mergeNavItems(baseItems, extPages) {
  const items = [...asArray(baseItems)];
  const lastInsertedForAnchor = new Map();
  for (const page of asArray(extPages)) {
    const id = validExtensionPageId(page && page.id);
    if (!id || items.some((item) => item && item.page === id)) {
      continue;
    }
    const rawLabel = page.label;
    const label =
      typeof rawLabel === "function"
        ? rawLabel
        : () => String(rawLabel || id);
    const navItem = {
      page: id,
      label,
      icon: page.icon,
      ...(typeof page.visible === "function" ? { visible: page.visible } : {}),
      ...(typeof page.notify === "function" ? { notify: page.notify } : {}),
    };
    const after = String(page.after || "").trim();
    let insertAt = -1;
    if (after) {
      const targetPage = lastInsertedForAnchor.get(after) || after;
      const idx = items.findIndex((item) => item && item.page === targetPage);
      if (idx >= 0) {
        insertAt = idx + 1;
        lastInsertedForAnchor.set(after, id);
      }
    }
    if (insertAt < 0) {
      const settingsIdx = items.findIndex(
        (item) => item && item.page === "settings",
      );
      insertAt = settingsIdx >= 0 ? settingsIdx : items.length;
    }
    items.splice(insertAt, 0, navItem);
  }
  return items;
}

// mergePageComponents maps extension page ids to their Svelte components.
export function mergePageComponents(baseComponents, extPages) {
  const merged = { ...asObject(baseComponents) };
  for (const page of asArray(extPages)) {
    const id = validExtensionPageId(page && page.id);
    if (id && page.Component && !Object.hasOwn(merged, id)) {
      setOwnProperty(merged, id, page.Component);
    }
  }
  return merged;
}

// resolveStrategyMeta looks up an extension strategy definition by name.
export function resolveStrategyMeta(extStrategies, strategy) {
  const strategies = asObject(extStrategies);
  const key = String(strategy || "").trim().toLowerCase();
  if (!key || !Object.hasOwn(strategies, key)) {
    return null;
  }
  const entry = strategies[key];
  return entry && typeof entry === "object" ? entry : null;
}

export function resolveLabelText(labelOrFn, fallback = "") {
  if (typeof labelOrFn === "function") {
    return String(labelOrFn() || fallback);
  }
  if (typeof labelOrFn === "string" && labelOrFn.trim()) {
    return labelOrFn;
  }
  return fallback;
}
