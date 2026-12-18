// Targets, strategies and what a virtual model does with requests for its source: view mapping, labels, and the routing kind shown on the models list.
// Pure logic (no Svelte) so the node:test suite can exercise it directly;
// relative imports keep it loadable outside Vite.

import * as m from "../../lib/paraglide/messages.js";
import {
  resolveLabelText,
  resolveStrategyMeta,
} from "../../lib/extensions/merge.js";

import { normalizedAliasName, qualifyTarget } from "./modelIdentity.js";

export { qualifyTarget };

// paramsObject returns a view's `params`/`default_params` map, or an empty
// object when the field is absent or not a JSON object.
export function paramsObject(value) {
  return value && typeof value === "object" && !Array.isArray(value)
    ? value
    : {};
}

function parseWeight(value) {
  if (value === "" || value === null || value === undefined) {
    return null;
  }
  const parsed = Number(value);
  if (!Number.isFinite(parsed) || parsed <= 0) {
    return null;
  }
  return parsed;
}

function cloneMeta(meta) {
  if (!meta || typeof meta !== "object" || Array.isArray(meta)) {
    return null;
  }
  const entries = Object.entries(meta).filter(
    ([, value]) => value !== undefined,
  );
  if (entries.length === 0) {
    return null;
  }
  return Object.fromEntries(entries);
}

// targetEntry builds a {provider?, model, weight?, reasoning_effort?, meta?} API
// target from the qualified name the editor shows, attaching weight only when
// it parses to a positive number and the reasoning effort only when one is
// set. An explicit provider is kept (it pins the target to a concrete model,
// where a bare name may reach a virtual model) and split off the name again,
// since the backend stores the two separately.
export function targetEntry(
  model,
  weightValue,
  provider = "",
  effort = "",
  meta = null,
) {
  const pinned = String(provider || "").trim();
  const name = String(model || "").trim();
  const entry = pinned
    ? { provider: pinned, model: name.startsWith(pinned + "/") ? name.slice(pinned.length + 1) : name }
    : { model: name };
  const weight = parseWeight(weightValue);
  if (weight !== null) {
    entry.weight = weight;
  }
  const reasoningEffort = String(effort || "").trim();
  if (reasoningEffort) {
    entry.reasoning_effort = reasoningEffort;
  }
  const cleanMeta = cloneMeta(meta);
  if (cleanMeta) {
    entry.meta = cleanMeta;
  }
  return entry;
}

// collectExtraTargets normalizes the additional-target rows into API targets,
// dropping blanks and invalid weights.
export function collectExtraTargets(rows) {
  const safeRows = Array.isArray(rows) ? rows : [];
  const targets = [];
  for (const row of safeRows) {
    const model = String((row && row.model) || "").trim();
    if (model) {
      targets.push(
        targetEntry(
          model,
          row.weight,
          row.provider,
          row.reasoning_effort,
          row.meta,
        ),
      );
    }
  }
  return targets;
}

// strategyLabel is the short strategy name used in list cells and summaries
// (the editor dropdown carries the long, explanatory labels). A plugin
// strategy is named after its plugin; extension strategies supply their own
// shortLabel/label through the dashboard extension manifest.
export function strategyLabel(strategy, pluginName = "", extStrategies = null) {
  const normalized = String(strategy || "").toLowerCase();
  switch (normalized) {
    case "cost":
      return m.models_strategy_name_cost();
    case "failover":
      return m.models_strategy_name_failover();
    case "plugin":
      return String(pluginName || "").trim() || m.models_strategy_name_plugin();
    case "round_robin":
    case "":
      return m.models_strategy_name_round_robin();
    default: {
      const ext = resolveStrategyMeta(extStrategies, normalized);
      if (ext) {
        return resolveLabelText(ext.shortLabel || ext.label, strategy);
      }
      return strategy;
    }
  }
}

// Routing-strategy plugins appear in VIRTUAL_MODEL_STRATEGIES as
// "plugin:<name>"; the virtual model stores them as strategy "plugin" plus
// strategy_plugin "<name>". These two map between the dropdown value and the
// stored pair.
export const PLUGIN_STRATEGY_PREFIX = "plugin:";

export function strategyDropdownValue(strategy, pluginName) {
  const value = String(strategy || "").trim().toLowerCase();
  if (value === "plugin") {
    return PLUGIN_STRATEGY_PREFIX + String(pluginName || "").trim();
  }
  return value;
}

export function parseStrategyDropdownValue(value) {
  const raw = String(value || "").trim();
  if (raw.toLowerCase().startsWith(PLUGIN_STRATEGY_PREFIX)) {
    return {
      strategy: "plugin",
      strategy_plugin: raw.slice(PLUGIN_STRATEGY_PREFIX.length).trim(),
    };
  }
  return { strategy: raw.toLowerCase(), strategy_plugin: "" };
}

// Strategies where per-target weight has no effect: cost always routes to the
// cheapest target and failover always to the first available one, so the
// editor hides weights and the save path strips them.
const WEIGHTLESS_STRATEGIES = new Set(["cost", "failover"]);

export function strategyUsesWeights(strategy, extStrategies = null) {
  const normalized = String(strategy || "").toLowerCase();
  if (WEIGHTLESS_STRATEGIES.has(normalized)) {
    return false;
  }
  const ext = resolveStrategyMeta(extStrategies, normalized);
  if (ext && ext.usesWeights === false) {
    return false;
  }
  return true;
}

// Editor labels per strategy value. Values come from the backend
// (VIRTUAL_MODEL_STRATEGIES); presentation stays here so copy does not ship
// with the gateway. Unknown values fall back to the extension manifest or the
// raw value.
const STRATEGY_OPTION_LABELS = {
  round_robin: m.models_strategy_round_robin(),
  cost: m.models_strategy_cost(),
  failover: m.models_strategy_failover(),
};

function strategyOptionLabel(value, extStrategies = null) {
  if (STRATEGY_OPTION_LABELS[value]) {
    return STRATEGY_OPTION_LABELS[value];
  }
  const ext = resolveStrategyMeta(extStrategies, value);
  if (ext) {
    return resolveLabelText(ext.label || ext.shortLabel, value);
  }
  const parsed = parseStrategyDropdownValue(value);
  if (parsed.strategy === "plugin" && parsed.strategy_plugin) {
    return m.models_strategy_plugin({ name: parsed.strategy_plugin });
  }
  return value;
}

// strategyOptions builds the editor dropdown from the deployment's supported
// strategies, always including the edited row's current value (a dropdown
// value: "round_robin", "plugin:<name>", ...) so an existing virtual model
// never renders a blank select (and never gets silently rewritten to another
// strategy on save). Plugin names keep their case; built-ins are lowercased.
export function strategyOptions(supported, current, extStrategies = null) {
  const values = (Array.isArray(supported) ? supported : [])
    .map((value) => String(value || "").trim())
    .filter(Boolean);
  const active = String(current || "").trim();
  if (active && !values.includes(active)) {
    values.push(active);
  }
  return values.map((value) => ({
    value,
    label: strategyOptionLabel(value, extStrategies),
  }));
}

// ---- Views mapping ----

// mapRedirectView maps a redirect View into the shape the renderer needs.
export function mapRedirectView(view) {
  const rawTargets = Array.isArray(view.targets) ? view.targets : [];
  const target = rawTargets.length > 0 ? rawTargets[0] : {};
  const targets = rawTargets.map((entry) => {
    const mapped = { provider: entry.provider || "", model: entry.model || "" };
    if (entry.weight) {
      mapped.weight = entry.weight;
    }
    if (entry.reasoning_effort) {
      mapped.reasoning_effort = entry.reasoning_effort;
    }
    const cleanMeta = cloneMeta(entry.meta);
    if (cleanMeta) {
      mapped.meta = cleanMeta;
    }
    return mapped;
  });
  return {
    name: view.source,
    target_provider: target.provider || "",
    target_model: target.model || "",
    targets,
    strategy: view.strategy || "",
    strategy_plugin: String(view.strategy_plugin || "").trim(),
    strategy_config:
      view.strategy_config &&
      typeof view.strategy_config === "object" &&
      !Array.isArray(view.strategy_config)
        ? view.strategy_config
        : {},
    // Tri-state on the wire; only explicit false disables session affinity.
    session_affinity: view.session_affinity !== false,
    failover: view.failover !== false,
    description: view.description || "",
    slowdown: view.slowdown == null ? null : Number(view.slowdown),
    context_window: view.context_window == null ? null : Number(view.context_window),
    max_output_tokens:
      view.max_output_tokens == null ? null : Number(view.max_output_tokens),
    timeout: view.timeout == null ? null : Number(view.timeout),
    response_header_timeout:
      view.response_header_timeout == null
        ? null
        : Number(view.response_header_timeout),
    reasoning_effort: view.reasoning_effort || "",
    params: paramsObject(view.params),
    default_params: paramsObject(view.default_params),
    enabled: view.enabled !== false,
    managed: Boolean(view.managed),
    valid: Boolean(view.valid),
    resolved_model: view.resolved_model || "",
    provider_type: view.provider_type || "",
    user_paths: Array.isArray(view.user_paths) ? view.user_paths : [],
  };
}

// splitVirtualModelViews splits /admin/virtual-models Views into redirect
// aliases (renderer shape) and access-policy overrides.
export function splitVirtualModelViews(views) {
  const safeViews = Array.isArray(views) ? views : [];
  const aliases = [];
  const policies = [];
  for (const view of safeViews) {
    if (!view || typeof view !== "object") {
      continue;
    }
    if (view.kind === "redirect") {
      aliases.push(mapRedirectView(view));
    } else if (view.kind === "policy") {
      policies.push({
        selector: view.source,
        provider_name: view.provider_name || "",
        model: view.model || "",
        user_paths: Array.isArray(view.user_paths) ? view.user_paths : [],
        description: view.description || "",
        slowdown: view.slowdown == null ? null : Number(view.slowdown),
        timeout: view.timeout == null ? null : Number(view.timeout),
        response_header_timeout:
          view.response_header_timeout == null
            ? null
            : Number(view.response_header_timeout),
        reasoning_effort: view.reasoning_effort || "",
        params: paramsObject(view.params),
        default_params: paramsObject(view.default_params),
        enabled: view.enabled !== false,
        managed: Boolean(view.managed),
        scope_kind: view.scope_kind || "",
      });
    }
  }
  return { aliases, policies };
}

// ---- Alias / access presentation ----

// aliasTargets lists a redirect's targets as qualified selectors, falling
// back to the single-target fields of a plain alias.
function aliasTargets(alias) {
  if (!alias) return [];
  const targets = Array.isArray(alias.targets)
    ? alias.targets.map(qualifyTarget).filter(Boolean)
    : [];
  if (targets.length > 0) return targets;
  const single = alias.target_provider
    ? alias.target_provider + "/" + alias.target_model
    : String(alias.target_model || "");
  return single ? [single] : [];
}

// targetListLabel joins targets for a table cell, truncating long lists.
function targetListLabel(targets, separator, limit = 3) {
  const shown = targets.slice(0, limit);
  const more = targets.length - shown.length;
  return shown.join(separator) + (more > 0 ? " +" + more : "");
}

// aliasRouting describes a virtual model for its list row: the strategy that
// picks among its targets (kind "" for a plain alias, which has one target and
// nothing to pick), the targets as the row shows them, and the full list. The
// row names two targets, so name, strategy, and targets stay on one line.
export function aliasRouting(alias, extStrategies = null) {
  const targets = aliasTargets(alias);
  const rawStrategy = String((alias && alias.strategy) || "")
    .trim()
    .toLowerCase();
  const singleTargetEngine =
    targets.length === 1 &&
    Boolean(rawStrategy) &&
    rawStrategy !== "round_robin" &&
    rawStrategy !== "cost" &&
    rawStrategy !== "failover" &&
    rawStrategy !== "plugin" &&
    Boolean(resolveStrategyMeta(extStrategies, rawStrategy));
  if (targets.length > 1 || singleTargetEngine) {
    return {
      kind: rawStrategy || "round_robin",
      label: strategyLabel(alias.strategy, alias.strategy_plugin, extStrategies),
      targets: targetListLabel(targets, ", ", 2),
      all: targets.join(", "),
    };
  }
  const target = (alias && alias.resolved_model) || targets[0] || "—";
  return { kind: "", label: "", targets: target, all: target };
}

export function aliasTargetLabel(alias, extStrategies = null) {
  if (!alias) return "—";
  const routing = aliasRouting(alias, extStrategies);
  return routing.kind ? routing.targets + " · " + routing.label : routing.targets;
}

// aliasSearchText is what the list filter matches for a virtual model: every
// target, including the ones the row has no room to show, and the strategy.
export function aliasSearchText(alias, extStrategies = null) {
  if (!alias) return "";
  const routing = aliasRouting(alias, extStrategies);
  return routing.kind ? routing.all + " · " + routing.label : routing.all;
}

// ---- Routing kind of a virtual model over a real model ----

// maskingRoutingKind says what a redirect whose source is a real model does
// to requests for that model, so the list can show the right icon and words:
//   "failover" — the model serves first; the other targets are its safety net
//                (failover strategy with the model as the first target).
//   "balanced" — the model is one of several targets a strategy spreads
//                requests across (it may or may not fail over).
//   "redirect" — the model is not a target at all: requests go elsewhere.
// With failover switched off globally, a failover-strategy redirect always
// serves its first target, which for these rows is the model itself, so it
// reads as balanced-without-failover rather than promising a fallback.
export function maskingRoutingKind(alias, globalFailover = true) {
  const targets = aliasTargets(alias);
  const source = normalizedAliasName(alias && alias.name);
  const selfIndex = targets.findIndex(
    (target) => normalizedAliasName(target) === source,
  );
  if (selfIndex < 0) return "redirect";
  const strategy = String((alias && alias.strategy) || "").toLowerCase();
  if (strategy === "failover") {
    if (selfIndex !== 0) return "redirect";
    return globalFailover && targets.length > 1 ? "failover" : "balanced";
  }
  return "balanced";
}

// maskingFailsOver reports whether a balanced/failover row actually retries
// on the remaining targets, for the tooltip.
export function maskingFailsOver(alias, globalFailover = true) {
  if (!globalFailover) return false;
  if (aliasTargets(alias).length < 2) return false;
  if (String((alias && alias.strategy) || "").toLowerCase() === "failover")
    return true;
  return !(alias && alias.failover === false);
}

// maskingRoutingLabel is the secondary line next to the kind's prefix: the
// fallbacks in order, the balancing peers with the strategy, or the redirect
// destination.
export function maskingRoutingLabel(alias, kind, extStrategies = null) {
  const source = normalizedAliasName(alias && alias.name);
  const others = aliasTargets(alias).filter(
    (target) => normalizedAliasName(target) !== source,
  );
  switch (kind) {
    case "failover":
      return targetListLabel(others, " → ");
    case "balanced":
      return (
        targetListLabel(others, ", ") +
        " · " +
        strategyLabel(
          alias && alias.strategy,
          alias && alias.strategy_plugin,
          extStrategies,
        )
      );
    default:
      return aliasTargetLabel(alias, extStrategies);
  }
}

export function aliasStateClass(alias) {
  if (!alias) return "is-invalid";
  if (alias.enabled === false) return "is-disabled";
  if (!alias.valid) return "is-invalid";
  return "is-valid";
}

export function aliasStateText(alias) {
  if (!alias) return m.models_invalid();
  if (alias.enabled === false) return m.models_disabled();
  if (!alias.valid) return m.models_invalid();
  return m.models_active();
}

export function modelAccessUserPathsRestrict(paths) {
  return Array.isArray(paths) && paths.length > 0 && paths.indexOf("/") === -1;
}

export function modelAccessStateClass(access, virtualModelsAvailable) {
  if (!virtualModelsAvailable) return "";
  if (!access) return "";
  if (access.effective_enabled === false) return "is-disabled";
  if (modelAccessUserPathsRestrict(access.user_paths)) {
    return "is-restricted";
  }
  return "is-enabled";
}

export function modelAccessSummary(access) {
  if (!access) {
    return "";
  }

  const parts = [];
  if (access.effective_enabled === false) {
    parts.push(
      access.default_enabled === false
        ? m.models_disabled_default()
        : m.models_disabled(),
    );
  }

  const userPaths = Array.isArray(access.user_paths) ? access.user_paths : [];
  if (userPaths.length > 0) {
    parts.push(m.models_allowed_for({ paths: userPaths.join(", ") }));
  }

  return parts.join(" · ");
}
