// Pure logic for the Users page: the user-path tree (groups and users) and
// its per-node model allowlists, on top of GET/PUT/DELETE /admin/users.

import * as m from "../../lib/paraglide/messages.js";
import { modelSelectorOptions, parseModelSelectors } from "../../lib/utils/modelSelectors.js";
import { buildAPIAccess, splitAPIAccess } from "../auth-keys/authKeysLogic.js";
import { qualifyTarget } from "../models/modelIdentity.js";
import { filterFields, normalizeQuery } from "../../lib/utils/textMatch.js";

export function defaultUserForm() {
  return {
    user_path: "",
    allowed_models: [],
    default_model: "",
    max_reasoning_effort: "",
    max_output_tokens: "",
    api_access_groups: [],
    api_access_patterns: "",
    description: "",
  };
}

// userFormFromNode fills the editor from a tree node. Every field the PUT
// carries is copied: the save sends them all (see buildUpsertUserPayload),
// so a field the form did not hold would be cleared.
export function userFormFromNode(node, displaySelector = (selector) => selector) {
  if (!node) {
    return defaultUserForm();
  }
  const apiAccess = splitAPIAccess(node.api_access);
  return {
    user_path: node.user_path,
    allowed_models: (node.allowed_models || []).map(displaySelector),
    default_model: node.default_model || "",
    max_reasoning_effort: node.max_reasoning_effort || "",
    max_output_tokens: node.max_output_tokens ? String(node.max_output_tokens) : "",
    api_access_groups: apiAccess.groups,
    api_access_patterns: apiAccess.patterns,
    description: node.description || "",
  };
}

// userAPIAccessLimits lists the API access lists in force on a node, root
// first, for the tree's API access column. `from` names the ancestor a list
// is inherited from, and is empty for the node's own.
export function userAPIAccessLimits(node) {
  const limits = (node && node.api_access_limits) || [];
  return limits
    .filter((limit) => (limit.api_access || []).length > 0)
    .map((limit) => ({
      path: limit.user_path,
      entries: limit.api_access,
      from: limit.user_path === node.user_path ? "" : limit.user_path,
    }));
}

// userRequestPolicyItems lists the request policy in force on a node (its
// own combined with its ancestors'), each with the path it comes from, for
// the tree's policy column.
export function userRequestPolicyItems(node) {
  const policy = (node && node.request_policy) || {};
  const items = [];
  if (policy.default_model) {
    items.push({
      key: "default_model",
      label: m.users_policy_default_model({ model: policy.default_model }),
      from: policy.default_model_from || "",
    });
  }
  if (policy.max_reasoning_effort) {
    items.push({
      key: "max_reasoning_effort",
      label: m.users_policy_max_reasoning_effort({ effort: policy.max_reasoning_effort }),
      from: policy.max_reasoning_effort_from || "",
    });
  }
  if (policy.max_output_tokens) {
    items.push({
      key: "max_output_tokens",
      label: m.users_policy_max_output_tokens({ tokens: String(policy.max_output_tokens) }),
      from: policy.max_output_tokens_from || "",
    });
  }
  return items;
}

// userPathDepth counts the segments of a canonical path ("/" is 0).
export function userPathDepth(userPath) {
  const value = String(userPath || "").trim();
  if (!value || value === "/") {
    return 0;
  }
  return value.split("/").filter(Boolean).length;
}

// userPathLeaf returns the last segment of a path ("/" for the root).
export function userPathLeaf(userPath) {
  const value = String(userPath || "").trim();
  if (!value || value === "/") {
    return "/";
  }
  const parts = value.split("/").filter(Boolean);
  return parts[parts.length - 1] || "/";
}

// userNodeRestricted reports whether a node's effective access is narrower
// than "everything": it has its own allowlist or inherits one.
export function userNodeRestricted(node) {
  if (!node) {
    return false;
  }
  return (node.allowed_models || []).length > 0 || (node.inherited_from || []).length > 0;
}

// userNodeKind labels a node for the tree: a node with keys bound directly to
// it is a user, a node that only contains other nodes is a group.
export function userNodeKind(node, nodes) {
  if (!node) {
    return "group";
  }
  if ((node.key_count || 0) > 0) {
    return "user";
  }
  const prefix = node.user_path === "/" ? "/" : node.user_path + "/";
  const hasChildren = (nodes || []).some(
    (other) => other.user_path !== node.user_path && other.user_path.startsWith(prefix),
  );
  return hasChildren ? "group" : "user";
}

// selectorMatchesModel mirrors the backend matcher for a typed selector
// against a qualified "provider/model" id: "*" matches all, "provider/*" or
// "provider/" the provider, "provider/model" exactly, and a bare name any
// provider's model of that name.
export function selectorMatchesModel(selector, qualifiedID) {
  const entry = String(selector || "").trim();
  const id = String(qualifiedID || "").trim();
  if (!entry || !id) {
    return false;
  }
  if (entry === "*" || entry === "/") {
    return true;
  }
  const slash = id.indexOf("/");
  const provider = slash === -1 ? "" : id.slice(0, slash);
  const model = slash === -1 ? id : id.slice(slash + 1);
  if (entry.endsWith("/*") || entry.endsWith("/")) {
    return provider !== "" && entry.replace(/\/\*?$/, "") === provider;
  }
  if (entry.includes("/")) {
    return entry === id;
  }
  return entry === model;
}

// parentEffectiveModels returns the effective model list of the nearest
// ancestor node present in the tree (the node itself excluded), or null when
// the tree has no ancestor with a computed list.
export function parentEffectiveModels(nodes, userPath) {
  const list = Array.isArray(nodes) ? nodes : [];
  const trimmed = String(userPath || "").trim();
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  const segments = raw.split("/").filter(Boolean);
  for (let depth = segments.length - 1; depth >= 0; depth -= 1) {
    const ancestor = depth === 0 ? "/" : "/" + segments.slice(0, depth).join("/");
    const node = list.find((entry) => entry.user_path === ancestor);
    if (node && Array.isArray(node.effective_models)) {
      return node.effective_models;
    }
  }
  return null;
}

// virtualModelLeaves returns the concrete target selectors behind a virtual
// model, following targets that name another usable virtual model. A disabled
// or invalid virtual model serves nothing.
function virtualModelLeaves(name, byName, seen = new Set()) {
  const entry = byName.get(name);
  if (!entry || seen.has(name)) {
    return [];
  }
  seen.add(name);
  return (Array.isArray(entry.targets) ? entry.targets : []).flatMap((target) => {
    const selector = qualifyTarget(target);
    const chained = !String(target?.provider || "").trim() && selector !== name && byName.has(selector);
    return chained ? virtualModelLeaves(selector, byName, seen) : [selector];
  });
}

// previewEffectiveModels intersects a parent's effective models with the
// selectors being edited. An empty selector list leaves the parent's set.
//
// A virtual model stays when both lists pass a request for it, each by naming
// it or by matching a model it routes to: the edited list names it or matches
// a target, and the parent's effective models hold its name (the parent
// grants it by name) or a target. Its name is returned, not the models behind
// it, which the name alone does not grant.
export function previewEffectiveModels(parentModels, selectors, virtualModels = []) {
  const models = Array.isArray(parentModels) ? parentModels : [];
  const list = Array.isArray(selectors) ? selectors : [];
  if (!list.length) {
    return models;
  }
  const byName = new Map();
  for (const entry of Array.isArray(virtualModels) ? virtualModels : []) {
    const name = String(entry?.name || "").trim();
    if (name && entry.enabled !== false && entry.valid !== false) {
      byName.set(name, entry);
    }
  }
  const named = [...byName.keys()].filter((name) => {
    const leaves = virtualModelLeaves(name, byName);
    const parentPasses =
      models.includes(name) || leaves.some((leaf) => models.some((id) => selectorMatchesModel(leaf, id)));
    const listPasses =
      list.includes(name) || leaves.some((leaf) => list.some((selector) => selectorMatchesModel(selector, leaf)));
    // With both lists passing by target, the targets themselves are in the
    // result and the name adds nothing to it.
    return parentPasses && listPasses && (models.includes(name) || list.includes(name));
  });
  return [
    ...models.filter((id) => !named.includes(id) && list.some((selector) => selectorMatchesModel(selector, id))),
    ...named,
  ];
}

// previewLeavesNoModels reports whether the selectors being edited would leave
// nothing available under the parent's effective models, for the editor's
// warning. `virtualModels` is null when they cannot be listed (a dashboard key
// bound to a user path): a typed entry that is not a wildcard may then name a
// virtual model, so the preview does not warn about it.
export function previewLeavesNoModels(parentModels, selectors, virtualModels) {
  const list = Array.isArray(selectors) ? selectors : [];
  if (!list.length || !Array.isArray(parentModels)) {
    return false;
  }
  if (previewEffectiveModels(parentModels, list, virtualModels || []).length > 0) {
    return false;
  }
  const wildcard = (selector) => selector === "*" || selector === "/" || /\/\*?$/.test(selector);
  return Array.isArray(virtualModels) || list.every(wildcard);
}

// userSelectorOptions builds the quick-add picker from the shared model
// inventory and the virtual models: one provider-wide wildcard per provider,
// then the virtual models, then every concrete model selector, each sorted.
// Options carry the SearchSelect shape.
export function userSelectorOptions(models, virtualModels = []) {
  return modelSelectorOptions(
    models,
    (name) => m.model_selectors_provider_all({ name }),
    virtualModels,
    m.models_virtual_model(),
  );
}

// userNodeInactive reports whether every key bound to a node is inactive
// (deactivated or expired). Nodes without keys are never inactive: they are
// groups or configured policy rows and must stay visible.
export function userNodeInactive(node) {
  if (!node) {
    return false;
  }
  return (node.key_count || 0) > 0 && (node.active_key_count || 0) === 0;
}

// inactiveAncestors returns the set of ancestor user_paths that are inactive
// (all keys deactivated/expired) for the given path.  The path itself is
// excluded — we only care about what sits above it in the tree.
function inactiveAncestors(nodes, userPath) {
  const trimmed = String(userPath || "").trim();
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  const segments = raw.split("/").filter(Boolean);
  const result = [];
  for (let depth = segments.length - 1; depth >= 0; depth -= 1) {
    const ancestor = depth === 0 ? "/" : "/" + segments.slice(0, depth).join("/");
    const node = nodes.find((entry) => entry.user_path === ancestor);
    if (node && userNodeInactive(node)) {
      result.push(ancestor);
    }
  }
  return result;
}

// userNodeSearchFields lists the text a node query matches against, one entry
// per field so a fuzzy match cannot span two of them.
function userNodeSearchFields(node) {
  return [node.user_path, node.description, node.default_model, ...(node.allowed_models || [])].filter(Boolean);
}

// filterUserNodes applies the toolbar query against the path, description,
// and selectors, and hides nodes whose keys are all inactive unless
// `showInactive` is set.  An inactive node is retained when at least one of
// its descendants remains visible so the tree keeps a valid ancestor chain.
export function filterUserNodes(nodes, query, options = {}) {
  const { showInactive = false } = options;
  const needle = normalizeQuery(query);
  const list = Array.isArray(nodes) ? nodes : [];
  // The matching set is computed once, over the whole list, so the fuzzy
  // fallback stays a list-level decision: it only widens the result when the
  // substring level found nothing at all.
  // Only the rows the view can show take part in the fallback: an inactive
  // node that answers by substring must not suppress the fuzzy matches among
  // the active ones, which are the rows the default view renders.
  const searchable = showInactive ? list : list.filter((node) => !userNodeInactive(node));
  const matching = needle
    ? new Set(filterFields(searchable, needle, userNodeSearchFields).map((node) => node.user_path))
    : null;

  // Which inactive nodes should be retained?  An inactive node is retained
  // only when it is an ancestor of at least one node that is naturally
  // visible (not inactive).  Fully-inactive chains are not retained.
  const inactiveRoots = new Set();
  for (const node of list) {
    if (userNodeInactive(node)) {
      const ancestors = inactiveAncestors(list, node.user_path);
      if (ancestors.length === 0) {
        inactiveRoots.add(node.user_path);
      }
    }
  }
  const retainedInactive = new Set();
  for (const node of list) {
    if (userNodeInactive(node)) continue;
    // Only retain inactive ancestors of nodes that match the query.
    if (matching && !matching.has(node.user_path)) {
      continue;
    }
    for (const anc of inactiveAncestors(list, node.user_path)) {
      retainedInactive.add(anc);
    }
  }

  return list.filter((node) => {
    if (!showInactive && userNodeInactive(node)) {
      return retainedInactive.has(node.user_path);
    }
    if (!matching) {
      return true;
    }
    return matching.has(node.user_path);
  });
}

// countInactiveUserNodes counts the nodes hidden by the default view.
// Inactive ancestors retained to anchor visible descendants are excluded.
// When `needle` is provided, only inactive ancestors of nodes matching the
// query are retained — matching filterUserNodes' query-aware scoping.
export function countInactiveUserNodes(nodes, needle) {
  const list = Array.isArray(nodes) ? nodes : [];
  const search = normalizeQuery(needle);
  const matching = search
    ? new Set(filterFields(list, search, userNodeSearchFields).map((node) => node.user_path))
    : null;

  // Recompute the same retained set used by filterUserNodes.
  const inactiveRoots = new Set();
  for (const node of list) {
    if (userNodeInactive(node)) {
      const ancestors = inactiveAncestors(list, node.user_path);
      if (ancestors.length === 0) {
        inactiveRoots.add(node.user_path);
      }
    }
  }
  const retained = new Set();
  for (const node of list) {
    if (userNodeInactive(node)) continue;
    // Only retain inactive ancestors of query-matching active nodes.
    if (matching && !matching.has(node.user_path)) {
      continue;
    }
    for (const anc of inactiveAncestors(list, node.user_path)) {
      retained.add(anc);
    }
  }
  return list.reduce(
    (total, node) => total + (userNodeInactive(node) && !retained.has(node.user_path) ? 1 : 0),
    0,
  );
}

// sortUserNodes orders the tree depth-first by path so a group is followed
// by its descendants.
export function sortUserNodes(nodes) {
  const list = Array.isArray(nodes) ? nodes.slice() : [];
  return list.sort((a, b) => String(a.user_path).localeCompare(String(b.user_path)));
}

// userPathValidationError mirrors the backend's user path rules.
export function userPathValidationError(value) {
  const trimmed = String(value || "").trim();
  if (!trimmed) {
    return m.users_path_required();
  }
  const raw = trimmed.startsWith("/") ? trimmed : "/" + trimmed;
  for (const part of raw.split("/")) {
    const segment = part.trim();
    if (!segment) {
      continue;
    }
    if (segment === "." || segment === "..") {
      return m.users_path_segments();
    }
    if (segment.includes(":")) {
      return m.users_path_colon();
    }
  }
  return "";
}

// buildUpsertUserPayload validates the editor form and builds the PUT
// /admin/users payload. Returns { error } or { payload }. The request policy
// fields and the API access list are always sent: the endpoint keeps one that
// is left out, so an emptied field has to say so ("", 0 or []) to be cleared.
export function buildUpsertUserPayload(form) {
  const source = form || {};
  const pathError = userPathValidationError(source.user_path);
  if (pathError) {
    return { error: pathError };
  }
  const tokensText = String(source.max_output_tokens ?? "").trim();
  const maxOutputTokens = tokensText ? Number(tokensText) : 0;
  // An empty field clears the ceiling; a typed 0 would clear it silently and
  // an integer past the safe range would not survive the JSON round trip.
  if (tokensText && (!Number.isSafeInteger(maxOutputTokens) || maxOutputTokens < 1)) {
    return { error: m.users_max_output_tokens_invalid() };
  }
  // An empty list is the path setting no limit.
  const apiAccess = buildAPIAccess(source.api_access_groups, source.api_access_patterns, { optional: true });
  if (apiAccess.error) {
    return { error: apiAccess.error };
  }
  const trimmed = String(source.user_path || "").trim();
  return {
    payload: {
      user_path: trimmed.startsWith("/") ? trimmed : "/" + trimmed,
      allowed_models: parseModelSelectors(source.allowed_models),
      default_model: String(source.default_model || "").trim(),
      max_reasoning_effort: String(source.max_reasoning_effort || "").trim(),
      max_output_tokens: maxOutputTokens,
      api_access: apiAccess.access,
      description: String(source.description || "").trim() || undefined,
    },
  };
}
