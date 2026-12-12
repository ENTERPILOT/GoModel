// Pure access-scope helpers shared by the access store, page logic, and the
// node:test suite. Kept free of Svelte/store imports so plain modules can use
// them.
//
// A dashboard credential is either global (master key, or a managed key
// without a bound user path) or scoped to the user-path subtree its key is
// bound to. Scoped admins only see and manage that subtree, and the pages
// that expose gateway-wide configuration are hidden from them.
//
// A credential with a role additionally carries `permissions`: a map from a
// permission ("keys:write") to the user-path subtree it is held over ("/" is
// the whole gateway). When the map is present a missing permission is denied
// and each permission's own subtree replaces the credential scope for what it
// governs. When it is absent (master key, API keys, older backends) the
// credential holds every permission over its scope.
//
// The helpers below take the parsed access state returned by
// parseAccessScope: { scope, userPath, role, permissions }. Passing no
// permission asks about the credential scope itself.

// PENDING_ACCESS is the state while GET /admin/access is in flight: it holds
// no permission, so nothing gated by one is offered on the strength of a
// guess or of the previous credential's answer. Callers that ask about the
// credential scope itself (no permission) see a global scope, as before.
export const PENDING_ACCESS = Object.freeze({
  scope: "global",
  userPath: "",
  role: "",
  permissions: Object.freeze({}),
});

// PAGE_REQUIREMENTS maps a route id to the read permission its page needs;
// `global: true` means the grant must cover the whole gateway, because the
// page's endpoints are gateway-wide configuration. Pages without an entry
// (overview, playground, settings) are always reachable and gate their own
// sections.
export const PAGE_REQUIREMENTS = Object.freeze({
  "providers-config": { permission: "providers:read", global: true },
  models: { permission: "models:read", global: true },
  requests: { permission: "request_logs:read" },
  usage: { permission: "usage:read" },
  budgets: { permission: "budgets:read" },
  "rate-limits": { permission: "rate_limits:read" },
  "auth-keys": { permission: "keys:read" },
  users: { permission: "users:read" },
  workflows: { permission: "workflows:read", global: true },
  guardrails: { permission: "guardrails:read", global: true },
  "mcp-servers": { permission: "mcp:read", global: true },
});

// normalizeScopePath canonicalizes a user path (leading slash, trimmed
// segments, empty segments dropped). Anything unusable normalizes to "".
export function normalizeScopePath(value) {
  const trimmed = String(value || "").trim();
  if (!trimmed) {
    return "";
  }
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  const canonical = [];
  for (const part of raw.split("/")) {
    const segment = part.trim();
    if (!segment) {
      continue;
    }
    if (segment === "." || segment === ".." || segment.includes(":")) {
      return "";
    }
    canonical.push(segment);
  }
  return canonical.length ? "/" + canonical.join("/") : "/";
}

// parseAccessScope reads the GET /admin/access payload. Anything but a
// well-formed scoped payload is treated as global so older backends (no such
// endpoint) keep the dashboard fully usable.
// `role` and `permissions` are optional: `permissions` is null unless the
// payload carries a well-formed map, which keeps today's behaviour.
export function parseAccessScope(data) {
  if (!isPlainObject(data)) {
    return { scope: "global", userPath: "", role: "", permissions: null };
  }
  const extras = {
    role: typeof data.role === "string" ? data.role.trim() : "",
    permissions: parsePermissions(data.permissions),
  };
  if (String(data.scope || "") !== "user_path") {
    return { scope: "global", userPath: "", ...extras };
  }
  const userPath = normalizeScopePath(data.user_path);
  if (!userPath || userPath === "/") {
    return { scope: "global", userPath: "", ...extras };
  }
  return { scope: "user_path", userPath, ...extras };
}

function isPlainObject(value) {
  return Boolean(value) && typeof value === "object" && !Array.isArray(value);
}

// parsePermissions reads the permission -> subtree map. Anything but an
// object means "no permissions field". Inside a map, an entry whose scope is
// not a usable user path is dropped, which denies that permission.
function parsePermissions(raw) {
  if (!isPlainObject(raw)) {
    return null;
  }
  const permissions = {};
  for (const [name, value] of Object.entries(raw)) {
    const permission = name.trim();
    const root = typeof value === "string" ? normalizeScopePath(value) : "";
    if (permission && root) {
      permissions[permission] = root;
    }
  }
  return permissions;
}

// grantRoot returns the subtree a permission is held over ("/" is the whole
// gateway), or "" when it is not held.
function grantRoot(state, permission) {
  if (!permission || !state.permissions) {
    return state.scope === "user_path" ? state.userPath : "/";
  }
  return Object.hasOwn(state.permissions, permission) ? state.permissions[permission] : "";
}

// accessCan reports whether the permission is held over any subtree.
export function accessCan(state, permission) {
  return grantRoot(state, permission) !== "";
}

// accessCanGlobally reports whether the permission covers the whole gateway.
export function accessCanGlobally(state, permission) {
  return grantRoot(state, permission) === "/";
}

// accessCanAttemptGlobally gates a gateway-wide action that the dashboard has
// always offered to every credential, leaving a scoped key to the server's
// refusal. Without a permission map that stays so; with one the permission
// must cover the whole gateway.
export function accessCanAttemptGlobally(state, permission) {
  return !state.permissions || accessCanGlobally(state, permission);
}

// accessScopeFor returns the subtree root a permission is limited to, or ""
// when it is gateway-wide. A denied permission also answers "", so ask
// accessCan first (accessAllows does).
export function accessScopeFor(state, permission) {
  const root = grantRoot(state, permission);
  return root === "/" ? "" : root;
}

// accessAllows reports whether a user path lies inside the subtree the
// permission is held over.
export function accessAllows(state, path, permission) {
  const root = grantRoot(state, permission);
  return root !== "" && scopeAllows(root, path);
}

// accessIsGrantRoot reports whether a user path is the root of the subtree a
// permission is limited to. Users, budgets, and rate limits on that root are
// what the credential itself was granted, so the server keeps them with
// whoever holds the permission over a wider subtree: writes reach only the
// descendants. A gateway-wide grant has no such root.
export function accessIsGrantRoot(state, path, permission) {
  const root = grantRoot(state, permission);
  return root !== "" && root !== "/" && normalizeScopePath(path) === root;
}

// accessAllowsListed reports whether a row the server listed (a key, a user,
// a request) is within the permission's reach. Without a permission map the
// list is already filtered to the credential scope, so every row qualifies;
// with one the permission can be narrower than the read permission that
// listed the row. A row without a user path belongs to the gateway.
export function accessAllowsListed(state, path, permission) {
  return !state.permissions || accessAllows(state, path || "/", permission);
}

// accessAllowsListedSubject is accessAllowsListed for a budget or rate-limit
// rule: a user-path rule follows its subject, every other rule (label,
// provider, model) is gateway-wide.
export function accessAllowsListedSubject(state, isUserPath, subject, permission) {
  if (!state.permissions) {
    return true;
  }
  return isUserPath
    ? accessAllows(state, subject, permission)
    : accessCanGlobally(state, permission);
}

// scopeAllows mirrors the backend rule: a global root ("" or "/") admits
// every path; otherwise the path must be the root itself or a descendant
// on a segment boundary ("/acme" never admits "/acme-old").
export function scopeAllows(root, path) {
  const base = normalizeScopePath(root);
  if (!base || base === "/") {
    return true;
  }
  const candidate = normalizeScopePath(path);
  if (!candidate) {
    return false;
  }
  return candidate === base || candidate.startsWith(base + "/");
}

// pageVisible reports whether a route id is usable: the credential must hold
// the page's read permission with the reach the page needs.
export function pageVisible(page, state, extraRequirements = null) {
  const requirement = Object.hasOwn(PAGE_REQUIREMENTS, page)
    ? PAGE_REQUIREMENTS[page]
    : extraRequirements && Object.hasOwn(extraRequirements, page)
      ? extraRequirements[page]
      : null;
  if (!requirement) {
    return true;
  }
  return requirement.global
    ? accessCanGlobally(state, requirement.permission)
    : accessCan(state, requirement.permission);
}

// scopedSubjectAllowed reports whether a budget or rate-limit form may be
// submitted under the credential's scope: global credentials may send any
// rule, scoped ones only user-path rules whose subject lies strictly inside
// the scope: the rule on the scope root itself is the limit placed on the
// credential, which the server does not let it change.
export function scopedSubjectAllowed(scoped, root, scope, subject) {
  if (!scoped) {
    return true;
  }
  return (
    scope === "user_path" &&
    scopeAllows(root, subject) &&
    normalizeScopePath(subject) !== normalizeScopePath(root)
  );
}
