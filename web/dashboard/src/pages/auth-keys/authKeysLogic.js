// Pure logic for the API Keys page.

import * as m from "../../lib/paraglide/messages.js";
import { authKeysNamed } from "../../lib/utils/authKeyLabels.js";
import { modelSelectorOptions, parseModelSelectors } from "../../lib/utils/modelSelectors.js";
import { filterFields } from "../../lib/utils/textMatch.js";

export function defaultAuthKeyForm() {
  return {
    name: "",
    description: "",
    user_path: "",
    labels: "",
    allowed_models: [],
    allowed_mcp: [],
    api_access_groups: ["standard"],
    api_access_patterns: "",
    expires_at: "",
  };
}

// The API access groups a key can hold, in the order the gateway lists them.
// "standard" covers every group but the two privileged ones, passthrough and
// admin, which are granted on their own.
export const API_ACCESS_GROUPS = ["standard", "openai", "anthropic", "gemini", "mcp", "info", "passthrough", "admin"];
const PRIVILEGED_API_ACCESS_GROUPS = ["passthrough", "admin"];
// The model API groups; each also opens the "info" routes.
const INFO_API_ACCESS_GROUPS = ["openai", "anthropic", "gemini", "mcp"];

// apiAccessGroupCovered reports whether the selected groups already include
// `group`: through "standard", or "info" through a model API group.
export function apiAccessGroupCovered(groups, group) {
  const selected = groups || [];
  if (group === "info" && INFO_API_ACCESS_GROUPS.some((one) => selected.includes(one))) {
    return true;
  }
  return group !== "standard" && !PRIVILEGED_API_ACCESS_GROUPS.includes(group) && selected.includes("standard");
}

// apiAccessEntryPrivileged reports whether an `api_access` entry opens the
// admin API or reaches the provider passthrough routes, as a group or as a
// pattern below /p.
export function apiAccessEntryPrivileged(entry) {
  const value = String(entry || "");
  if (PRIVILEGED_API_ACCESS_GROUPS.includes(value)) {
    return true;
  }
  const slash = value.indexOf("/");
  if (slash < 0) {
    return false;
  }
  const path = value.slice(slash);
  return path === "/p" || path.startsWith("/p/");
}

// splitAPIAccess turns a key's `api_access` list into the form's two inputs:
// the ticked groups and the endpoint patterns, one per line.
export function splitAPIAccess(access) {
  const entries = Array.isArray(access) ? access : [];
  return {
    groups: API_ACCESS_GROUPS.filter((group) => entries.includes(group)),
    patterns: entries.filter((entry) => String(entry).includes("/")).join("\n"),
  };
}

// buildAPIAccess builds the `api_access` list from the form's two inputs.
// Returns { error } for a line that is not a pattern, or when nothing is
// selected: the gateway reads a key's empty list as "standard", which is not
// what an emptied form asks for. `optional` is for a user path, whose empty
// list sets no limit.
export function buildAPIAccess(groups, patterns, { optional = false } = {}) {
  const selected = Array.isArray(groups) ? groups : [];
  const access = API_ACCESS_GROUPS.filter(
    (group) => selected.includes(group) && !apiAccessGroupCovered(selected, group),
  );
  for (const line of String(patterns || "").split("\n")) {
    const pattern = line.trim().replace(/\s+/g, " ");
    if (!pattern) {
      continue;
    }
    if (!/^([A-Za-z]+ )?\/\S*$/.test(pattern)) {
      return { error: m.api_keys_api_access_pattern_invalid({ pattern }) };
    }
    if (!access.includes(pattern)) {
      access.push(pattern);
    }
  }
  if (!access.length && !optional) {
    return { error: m.api_keys_api_access_required() };
  }
  return { access };
}

// apiAccessGroupState says how the form offers one group to a credential:
// "covered" (ticked through "standard"), "open" (it may change it), "locked"
// (the key holds it and the credential may not take it away) or "hidden".
// `held` is the list the key has now, empty for a new key. `grants.onPath` is
// keys:grant_access over the key's user path, which adding or removing admin
// and removing passthrough take; `grants.global` is keys:write and
// keys:grant_access over the whole gateway, which adding passthrough takes.
export function apiAccessGroupState(group, groups, held, grants = {}) {
  if (apiAccessGroupCovered(groups, group)) {
    return "covered";
  }
  if (!PRIVILEGED_API_ACCESS_GROUPS.includes(group)) {
    return "open";
  }
  const holds = (held || []).includes(group);
  const allowed = group === "passthrough" && !holds ? grants.global : grants.onPath;
  if (allowed) {
    return "open";
  }
  return holds ? "locked" : "hidden";
}

// apiAccessLimitsTitle lists the API access lists of the user paths a key is
// under, one per line, for a tooltip.
export function apiAccessLimitsTitle(limits) {
  return (limits || []).map((limit) => `${limit.user_path}: ${(limit.api_access || []).join(", ")}`).join("\n");
}

// grantableAPIAccessGroups drops the privileged groups the form would not
// offer: one ticked for a user path the credential may grant on stays ticked
// when the path changes to one it may not.
export function grantableAPIAccessGroups(groups, held, grants) {
  return (groups || []).filter((group) => apiAccessGroupState(group, [], held, grants) !== "hidden");
}

// parseAuthKeyAllowedModels turns the allowed-models field (a list from the
// multi-select, or comma/newline-separated text) into the `allowed_models`
// payload.
export function parseAuthKeyAllowedModels(value) {
  return parseModelSelectors(value);
}

// authKeySelectorOptions builds the allowed-models picker from the inventory
// and the virtual models.
export function authKeySelectorOptions(models, virtualModels = []) {
  return modelSelectorOptions(
    models,
    (name) => m.model_selectors_provider_all({ name }),
    virtualModels,
    m.models_virtual_model(),
  );
}

// parseAuthKeyAllowedMCP turns the MCP access field (a list from the
// multi-select, or comma/newline-separated text) into the `allowed_mcp`
// payload: "server/*" or "server/tool" selectors.
export function parseAuthKeyAllowedMCP(value) {
  return parseModelSelectors(value);
}

// authKeyMCPSelectorOptions builds the MCP access picker: one whole-server
// selector per MCP server slug, sorted. Single tools are typed in as
// "server/tool" through the picker's custom entry.
export function authKeyMCPSelectorOptions(slugs) {
  const list = [...new Set((Array.isArray(slugs) ? slugs : []).filter(Boolean))].sort();
  return list.map((name) => ({
    value: name + "/*",
    label: name + "/*",
    description: m.api_keys_allowed_mcp_server_all({ name }),
  }));
}

// parseAuthKeyLabels splits a comma-separated label string into a trimmed,
// de-duplicated list (order preserved).
export function parseAuthKeyLabels(value) {
  const labels = [];
  for (const piece of String(value || "").split(",")) {
    const label = piece.trim();
    if (label && !labels.includes(label)) {
      labels.push(label);
    }
  }
  return labels;
}

// authKeyUserPathValidationError returns a human-readable validation error
// for a user-path binding, or "" when the value is acceptable.
export function authKeyUserPathValidationError(value) {
  const trimmed = String(value || "").trim();
  if (!trimmed) {
    return "";
  }
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  for (const part of raw.split("/")) {
    const segment = String(part || "").trim();
    if (!segment) {
      continue;
    }
    if (segment === "." || segment === "..") {
      return m.api_keys_user_path_segments();
    }
    if (segment.includes(":")) {
      return m.api_keys_user_path_colon();
    }
  }
  return "";
}

// normalizeAuthKeyUserPath canonicalizes a user path (leading slash, trimmed
// segments, empty segments dropped). Invalid paths normalize to "".
export function normalizeAuthKeyUserPath(value) {
  if (authKeyUserPathValidationError(value)) {
    return "";
  }
  const trimmed = String(value || "").trim();
  if (!trimmed) {
    return "";
  }
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  const canonical = [];
  for (const part of raw.split("/")) {
    const segment = String(part || "").trim();
    if (!segment) {
      continue;
    }
    canonical.push(segment);
  }
  if (!canonical.length) {
    return "/";
  }
  return "/" + canonical.join("/");
}

// buildCreateAuthKeyPayload validates the create form and builds the POST
// /admin/auth-keys payload. Returns { error } on validation failure, or
// { payload } on success. Date-only expirations are serialized to the end of
// the selected UTC day.
export function buildCreateAuthKeyPayload(form) {
  const source = form || {};
  const name = String(source.name || "").trim();
  if (!name) {
    return { error: m.api_keys_name_required() };
  }
  const userPathError = authKeyUserPathValidationError(source.user_path);
  if (userPathError) {
    return { error: userPathError };
  }
  const userPath = normalizeAuthKeyUserPath(source.user_path);
  const labels = parseAuthKeyLabels(source.labels);
  const allowedModels = parseAuthKeyAllowedModels(source.allowed_models);
  const allowedMCP = parseAuthKeyAllowedMCP(source.allowed_mcp);
  const apiAccess = buildAPIAccess(source.api_access_groups, source.api_access_patterns);
  if (apiAccess.error) {
    return { error: apiAccess.error };
  }
  const payload = {
    name,
    description: String(source.description || "").trim() || undefined,
    user_path: userPath || undefined,
    labels: labels.length ? labels : undefined,
    allowed_models: allowedModels.length ? allowedModels : undefined,
    allowed_mcp: allowedMCP.length ? allowedMCP : undefined,
    api_access: apiAccess.access,
  };
  if (source.expires_at) {
    payload.expires_at = source.expires_at + "T23:59:59Z";
  }
  return { payload };
}


// authKeyExpired reports whether a key's expiration has passed. Keys without
// an expiration never expire; an unparseable timestamp is treated as not
// expired so a bad value never hides a working key.
export function authKeyExpired(key, now = Date.now()) {
  const raw = key && key.expires_at;
  if (!raw) {
    return false;
  }
  const expiresAt = Date.parse(raw);
  return Number.isFinite(expiresAt) && expiresAt <= now;
}

// authKeyDeactivated reports whether a key was permanently deactivated, as
// opposed to merely expired.
export function authKeyDeactivated(key) {
  if (!key) {
    return false;
  }
  return Boolean(key.deactivated_at) || key.enabled === false;
}

// authKeyActive mirrors the backend's `active` flag but re-derives the two
// inputs it can check locally — deactivation and expiration — so visibility
// and sort ranking always agree even if a payload contradicts itself.
export function authKeyActive(key, now = Date.now()) {
  if (!key || key.active === false || authKeyDeactivated(key)) {
    return false;
  }
  return !authKeyExpired(key, now);
}

// listedAuthKeys returns the keys the API Keys page lists under the gateway's
// API_KEY_DELETION_POLICY: "soft-and-hide" drops deactivated keys, which stay
// stored and in the admin API. Expired keys were never deleted, so they stay.
export function listedAuthKeys(keys, deletionPolicy) {
  const list = Array.isArray(keys) ? keys : [];
  return deletionPolicy === "soft-and-hide" ? list.filter((key) => !authKeyDeactivated(key)) : list;
}

// duplicateNameWarning returns a non-blocking warning when `name` (trimmed,
// case kept, as the backend compares it) is already another key's name, or
// "" when it is free. Names need not be unique, so the warning never blocks
// saving; it says whether the existing key is still active. `exceptID` leaves
// out the key being renamed.
export function duplicateNameWarning(keys, name, exceptID = "", now = Date.now()) {
  const matches = authKeysNamed(keys, name, exceptID);
  if (!matches.length) {
    return "";
  }
  const trimmed = String(name).trim();
  return matches.some((key) => authKeyActive(key, now))
    ? m.api_keys_name_in_use_active({ name: trimmed })
    : m.api_keys_name_in_use_inactive({ name: trimmed });
}

// authKeySearchFields lists the text the toolbar query matches against, one
// entry per field so a fuzzy match cannot span two of them.
function authKeySearchFields(key) {
  return [
    key.name,
    key.description,
    key.user_path,
    key.redacted_value,
    ...(key.labels || []),
    ...(key.allowed_models || []),
    ...(key.allowed_mcp || []),
  ].filter(Boolean);
}

// authKeyUnderPath reports whether a key is bound to `userPath` or to a path
// beneath it — a segment-boundary match, so "/acme" never matches "/acme-old".
export function authKeyUnderPath(key, userPath) {
  const base = normalizeAuthKeyUserPath(userPath);
  if (!base) {
    return true;
  }
  const path = normalizeAuthKeyUserPath(key && key.user_path);
  if (!path) {
    return false;
  }
  return path === base || path.startsWith(base === "/" ? "/" : base + "/");
}

// filterAuthKeys applies the API Keys toolbar: inactive keys (deactivated or
// expired) are hidden unless `showInactive`, `query` matches the name,
// description, user path, labels, or redacted token, and `userPath` keeps
// only keys bound at or beneath that path.
export function filterAuthKeys(keys, options = {}) {
  const { query = "", showInactive = false, userPath = "", now = Date.now() } = options;
  const list = (Array.isArray(keys) ? keys : []).filter((key) => {
    if (!showInactive && !authKeyActive(key, now)) return false;
    return authKeyUnderPath(key, userPath);
  });
  return filterFields(list, query, authKeySearchFields);
}

// authKeyRank groups keys by how usable they are: live keys first, then
// expired ones, then permanently deactivated ones at the bottom.
function authKeyRank(key, now) {
  if (authKeyDeactivated(key)) {
    return 2;
  }
  return authKeyActive(key, now) ? 0 : 1;
}

// expiresAtValue orders expirations by remaining lifetime: a key that never
// expires outlives every dated one, so it sorts above them.
function expiresAtValue(key) {
  const raw = key && key.expires_at;
  if (!raw) {
    return Infinity;
  }
  const parsed = Date.parse(raw);
  return Number.isFinite(parsed) ? parsed : Infinity;
}

// deactivatedAtValue orders deactivations most-recent-first; an unknown
// timestamp sorts last within the group.
function deactivatedAtValue(key) {
  const parsed = Date.parse((key && key.deactivated_at) || "");
  return Number.isFinite(parsed) ? parsed : -Infinity;
}

// sortAuthKeys orders the table: live keys first (longest-lived at the top,
// so keys about to expire surface at the bottom of the group), then expired
// keys most-recently-expired first, then deactivated keys most-recently-
// deactivated first. Names break every tie so the order stays stable.
export function sortAuthKeys(keys, now = Date.now()) {
  const list = Array.isArray(keys) ? keys.slice() : [];
  return list.sort((a, b) => {
    const rankA = authKeyRank(a, now);
    const rankB = authKeyRank(b, now);
    if (rankA !== rankB) {
      return rankA - rankB;
    }
    const [valueA, valueB] =
      rankA === 2
        ? [deactivatedAtValue(a), deactivatedAtValue(b)]
        : [expiresAtValue(a), expiresAtValue(b)];
    if (valueA !== valueB) {
      return valueA > valueB ? -1 : 1;
    }
    return String(a.name || "").localeCompare(String(b.name || ""));
  });
}

// countInactiveAuthKeys counts the keys hidden by the default view.
export function countInactiveAuthKeys(keys, now = Date.now()) {
  const list = Array.isArray(keys) ? keys : [];
  return list.reduce((total, key) => total + (authKeyActive(key, now) ? 0 : 1), 0);
}

// Label chips share the dashboard-wide palette and chip styling.
export { labelChipStyle, labelColor } from "../../lib/utils/chartTheme.js";

// lastUsedCellState picks the Last used column's state for one key. A key
// with a request log entry shows its timestamp; an unavailable lookup yields
// "unavailable"; a successful lookup (even empty) with retention disabled
// (0 days = keep request log data forever) means the key was never used; with a
// retention window the entry may have been purged; with a known lookup but
// unknown window the state is "no_records".
export function lastUsedCellState(lastUsedAt, retentionDays, lastUsedAvailable) {
  if (lastUsedAt) return "used";
  if (!lastUsedAvailable) return "unavailable";
  if (retentionDays === 0) return "never";
  if (retentionDays > 0) return "outside";
  return "no_records";
}

// retentionDaysFromConfig parses the request log retention window from the runtime
// config's LOGGING_RETENTION_DAYS value. Unknown or invalid values yield null;
// 0 is meaningful — retention is disabled and request log data is kept forever.
export function retentionDaysFromConfig(value) {
  const n = Math.trunc(Number(value));
  if (value === undefined || value === null || value === "" || !Number.isFinite(n) || n < 0) {
    return null;
  }
  return n;
}
