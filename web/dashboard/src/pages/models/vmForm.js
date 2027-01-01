// The virtual-model editor: form defaults and helpers, and the admin API payloads built from a form.
// Pure logic (no Svelte) so the node:test suite can exercise it directly;
// relative imports keep it loadable outside Vite.

import * as m from "../../lib/paraglide/messages.js";
import { cloneSchemaConfig } from "../../lib/utils/schemaFields.js";
import {
  GLOBAL_OVERRIDE_SELECTOR,
  qualifiedModelName,
} from "./modelIdentity.js";

import {
  collectExtraTargets,
  paramsObject,
  qualifyTarget,
  strategyLabel,
  strategyUsesWeights,
  targetEntry,
} from "./routing.js";

// virtualModelTargetOptions lists what a target row may pick: every catalog
// model (described by its provider) and every other redirect, since a target
// may chain through a virtual model — the one being edited excluded, as a
// redirect cannot target itself alone. When the source is itself a catalog
// model, that model is listed first as "this model": naming it as a target
// keeps serving it and turns the other targets into fallbacks.
export function virtualModelTargetOptions(models, aliases, source) {
  const current = String(source || "").trim();
  const options = [];
  const seen = new Set();
  for (const model of Array.isArray(models) ? models : []) {
    const value = qualifiedModelName(model);
    if (!value || seen.has(value)) continue;
    seen.add(value);
    if (value === current) {
      options.unshift({
        value,
        label: value,
        description: m.models_this_model(),
      });
      continue;
    }
    options.push({
      value,
      label: value,
      description: String(model.provider_name || ""),
    });
  }
  for (const alias of Array.isArray(aliases) ? aliases : []) {
    const value = String((alias && alias.name) || "").trim();
    if (!value || value === current || seen.has(value)) continue;
    seen.add(value);
    options.push({
      value,
      label: value,
      description: m.models_virtual_model(),
    });
  }
  return options;
}

export function defaultVirtualModelForm() {
  return {
    source: "",
    target_provider: "",
    target_model: "",
    target_weight: 1,
    // Reasoning effort forced on the first target; extra rows carry their own.
    target_reasoning_effort: "",
    // Strategy-specific per-target metadata (e.g. tier hints) on the first target.
    target_meta: null,
    targets: [],
    strategy: "round_robin",
    // A "plugin" strategy names its routing plugin and carries that plugin's
    // route-scoped settings (see GET /admin/plugins route_fields).
    strategy_plugin: "",
    strategy_config: {},
    session_affinity: true,
    failover: true,
    user_paths: "",
    description: "",
    slowdown: "",
    // Per-attempt upstream timeouts in whole seconds; empty inherits.
    timeout: "",
    response_header_timeout: "",
    retry_rules: [],
    reasoning_effort: "",
    // JSON-object text; see parseParamsJSON/formatParamsJSON.
    params: "",
    default_params: "",
    enabled: true,
  };
}

// PARAMS_FIELDS are the request-parameter maps a virtual model or model may
// carry: `params` is forced on every request, `default_params` fills in keys
// the client omitted. The editor holds each as JSON text.
export const PARAMS_FIELDS = ["params", "default_params"];

// formatParamsJSON renders a parameter map as the editor's textarea text:
// pretty-printed with a 2-space indent, or empty when there is nothing set.
export function formatParamsJSON(value) {
  const object = paramsObject(value);
  return Object.keys(object).length > 0 ? JSON.stringify(object, null, 2) : "";
}

// parseParamsJSON parses a parameter textarea: blank text is an empty map,
// a JSON object is returned as-is, and anything else (malformed JSON, an
// array, a scalar) yields null so the caller can refuse to save.
export function parseParamsJSON(text) {
  const trimmed = String(text ?? "").trim();
  if (!trimmed) {
    return {};
  }
  let parsed;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    return null;
  }
  return parsed;
}

// vmFormParamsValid reports whether the form's parameter maps are all
// well-formed JSON objects (blank counts as valid).
export function vmFormParamsValid(form) {
  return PARAMS_FIELDS.every(
    (field) => parseParamsJSON(form && form[field]) !== null,
  );
}

// assignParamsFromForm copies each non-empty, well-formed parameter map from
// the form's JSON text onto the payload; blank or malformed text is skipped.
function assignParamsFromForm(payload, form) {
  for (const field of PARAMS_FIELDS) {
    const parsed = parseParamsJSON(form && form[field]);
    if (parsed && Object.keys(parsed).length > 0) {
      payload[field] = parsed;
    }
  }
}

// assignParamsFromView copies each non-empty parameter map from an API-shaped
// alias or policy onto the payload, so a toggle round-trips them.
function assignParamsFromView(payload, view) {
  for (const field of PARAMS_FIELDS) {
    const object = paramsObject(view && view[field]);
    if (Object.keys(object).length > 0) {
      payload[field] = object;
    }
  }
}

// REASONING_EFFORT_LEVELS are the reasoning effort values a virtual model or
// model may force upstream; an empty value keeps the client's effort.
export const REASONING_EFFORT_LEVELS = [
  "none",
  "minimal",
  "low",
  "medium",
  "high",
  "xhigh",
  "max",
];

const BUILTIN_STRATEGIES = new Set(["", "round_robin", "cost", "failover"]);

// vmFormPluginStrategy reports whether the form routes through a plugin.
export function vmFormPluginStrategy(form) {
  return String((form && form.strategy) || "").toLowerCase() === "plugin";
}

export function isEngineStrategyName(value) {
  const strategy = String(value || "").toLowerCase();
  return (
    !BUILTIN_STRATEGIES.has(strategy) &&
    strategy !== "plugin" &&
    !strategy.startsWith("plugin:")
  );
}

// vmFormEngineStrategy reports whether the form uses a non-builtin, non-plugin
// route-engine strategy (which may carry its own strategy_config object).
export function vmFormEngineStrategy(form) {
  return isEngineStrategyName(form && form.strategy);
}

// pluginStrategyFields returns the strategy_plugin/strategy_config pair to
// persist for a plugin strategy; an empty config is omitted.
function pluginStrategyFields(source) {
  const fields = {
    strategy_plugin: String((source && source.strategy_plugin) || "").trim(),
  };
  const config = cloneSchemaConfig(source && source.strategy_config);
  if (Object.keys(config).length > 0) {
    fields.strategy_config = config;
  }
  return fields;
}

// engineStrategyFields returns strategy_config for a registered route-engine
// strategy when non-empty.
function engineStrategyFields(source) {
  const config = cloneSchemaConfig(source && source.strategy_config);
  return Object.keys(config).length > 0 ? { strategy_config: config } : {};
}

function cloneTargetMeta(meta) {
  if (!meta || typeof meta !== "object" || Array.isArray(meta)) {
    return null;
  }
  const entries = Object.entries(meta).filter(
    ([, value]) => value !== undefined,
  );
  return entries.length > 0 ? Object.fromEntries(entries) : null;
}

export function vmFormHasPrimaryTarget(form) {
  return String((form && form.target_model) || "").trim() !== "";
}

// vmFormTargetCount is the total number of reorderable rows in the editor.
export function vmFormTargetCount(form) {
  if (!form) return 0;
  const primary = vmFormHasPrimaryTarget(form) ? 1 : 0;
  return primary + (Array.isArray(form.targets) ? form.targets.length : 0);
}

// normalizedTargetWeight mirrors the backend contract: a non-positive or
// unset weight counts as 1.
function normalizedTargetWeight(value) {
  const weight = Number(value);
  return Number.isFinite(weight) && weight > 0 ? weight : 1;
}

// vmFormPopulatedTargetCount counts only targets that hold a model; blank
// placeholder rows do not make reordering meaningful.
export function vmFormPopulatedTargetCount(form) {
  return flattenFormTargets(form).filter((target) => target.model !== "").length;
}

// flattenFormTargets returns the full target list in display order: primary
// first, so position 0 is the failover primary / first round-robin slot.
export function flattenFormTargets(form) {
  if (!form) return [];
  const list = [];
  if (vmFormHasPrimaryTarget(form)) {
    const primary = {
      provider: String(form.target_provider || ""),
      model: String(form.target_model || "").trim(),
      weight: normalizedTargetWeight(form.target_weight),
      reasoning_effort: String(form.target_reasoning_effort || ""),
    };
    const primaryMeta = cloneTargetMeta(form.target_meta);
    if (primaryMeta) primary.meta = primaryMeta;
    list.push(primary);
  }
  if (Array.isArray(form.targets)) {
    for (const target of form.targets) {
      const entry = {
        provider: String((target && target.provider) || ""),
        model: String((target && target.model) || ""),
        weight: normalizedTargetWeight((target && target.weight)),
        reasoning_effort: String((target && target.reasoning_effort) || ""),
      };
      const entryMeta = cloneTargetMeta(target && target.meta);
      if (entryMeta) entry.meta = entryMeta;
      list.push(entry);
    }
  }
  return list;
}

// moveFormTarget splices the flattened target list in place, writing the
// result back into the primary slot plus the extras array. Returns false on
// invalid bounds or no-op moves.
export function moveFormTarget(form, from, to) {
  if (!form) return false;
  const list = flattenFormTargets(form);
  const length = list.length;
  if (length < 2) return false;
  if (from < 0 || to < 0 || from >= length || to >= length) return false;
  if (from === to) return false;
  const [entry] = list.splice(from, 1);
  list.splice(to, 0, entry);
  const first = list[0];
  form.target_provider = String(first.provider || "");
  form.target_model = first.model || "";
  form.target_weight = normalizedTargetWeight(first.weight);
  form.target_reasoning_effort = first.reasoning_effort;
  form.target_meta = cloneTargetMeta(first.meta);
  form.targets = list.slice(1).map((row) => {
    const mapped = {
      provider: row.provider || "",
      model: row.model || "",
      weight: normalizedTargetWeight(row.weight),
      reasoning_effort: row.reasoning_effort,
    };
    const rowMeta = cloneTargetMeta(row.meta);
    if (rowMeta) mapped.meta = rowMeta;
    return mapped;
  });
  return true;
}

// vmFormSelfOnly: the editor opened from a real model pins that model as its
// first target so an added target becomes a fallback rather than a
// replacement. With nothing added, the pinned row is not a redirect — the
// model just serves itself — and the form saves as a plain policy.
export function vmFormSelfOnly(form) {
  const source = String((form && form.source) || "").trim();
  const primary = String((form && form.target_model) || "").trim();
  return (
    Boolean(source) &&
    primary === source &&
    collectExtraTargets(form && form.targets).length === 0
  );
}

export function vmFormIsRedirect(form) {
  if (vmFormSelfOnly(form)) {
    return false;
  }
  if (String((form && form.target_model) || "").trim()) {
    return true;
  }
  return collectExtraTargets(form && form.targets).length > 0;
}

export function vmFormSupportsSlowdown(form) {
  if (vmFormIsRedirect(form)) {
    return true;
  }
  const source = String((form && form.source) || "").trim();
  return (
    Boolean(source) &&
    source !== GLOBAL_OVERRIDE_SELECTOR &&
    !source.endsWith("/")
  );
}

// TIMEOUT_FIELDS are the per-attempt upstream HTTP timeouts, in whole
// seconds, a redirect or model may override (HTTP_TIMEOUT and
// HTTP_RESPONSE_HEADER_TIMEOUT); empty inherits.
export const TIMEOUT_FIELDS = ["timeout", "response_header_timeout"];
export const TIMEOUT_MIN_SECONDS = 1;
export const TIMEOUT_MAX_SECONDS = 86400;

// parseTimeoutSeconds reads a timeout input: blank is null (inherit), a whole
// number of seconds in range is returned, and anything else is NaN so the
// caller can refuse to save.
export function parseTimeoutSeconds(value) {
  if (value == null) return null;
  const text = String(value).trim();
  if (!text) return null;
  const seconds = Number(text);
  if (
    !Number.isInteger(seconds) ||
    seconds < TIMEOUT_MIN_SECONDS ||
    seconds > TIMEOUT_MAX_SECONDS
  ) {
    return NaN;
  }
  return seconds;
}

// vmFormTimeoutsValid reports whether the form's timeouts are blank or whole
// seconds in range. Hidden fields (provider-wide or global sources) are not
// sent, so they never block a save.
export function vmFormTimeoutsValid(form) {
  if (!vmFormSupportsSlowdown(form)) return true;
  return TIMEOUT_FIELDS.every(
    (field) => !Number.isNaN(parseTimeoutSeconds(form && form[field])),
  );
}

// timeoutPayloadFields returns the configured timeouts of a form or an
// API-shaped view as payload fields; unset or invalid values are left out so
// they inherit.
export function timeoutPayloadFields(source) {
  const fields = {};
  for (const field of TIMEOUT_FIELDS) {
    const seconds = parseTimeoutSeconds(source && source[field]);
    if (seconds != null && !Number.isNaN(seconds)) {
      fields[field] = seconds;
    }
  }
  return fields;
}

// retryRulesPayloadFields preserves rules the API already stored on toggle
// and strip-redirect payloads, whose input is API-shaped rather than form rows.
export function retryRulesPayloadFields(source) {
  return Array.isArray(source && source.retry_rules) && source.retry_rules.length > 0
    ? { retry_rules: source.retry_rules }
    : {};
}

export const RETRY_RULE_STATUS_MIN = 400;
export const RETRY_RULE_STATUS_MAX = 599;
export const RETRY_RULE_MAX_RETRIES = 10;
export const RETRY_RULE_DELAY_MAX_MS = 3600000;

// defaultRetryRuleFormRow is one blank editor row. Values stay input-shaped
// (strings or numbers) until parseRetryRuleRows validates and converts them.
export function defaultRetryRuleFormRow() {
  return { status: "", max_retries: "", delay_ms: "" };
}

// retryRuleFormRows converts API rules (delay in nanoseconds) into editor
// rows (delay in milliseconds). Up to six decimal places preserves nanosecond
// precision exactly; zero and unset delays stay blank and mean gateway backoff.
export function retryRuleFormRows(source) {
  if (!Array.isArray(source)) {
    return [];
  }
  return source.map((rule) => {
    const delay = Number(rule && rule.delay);
    return {
      status: rule && rule.status != null ? String(rule.status) : "",
      max_retries: rule && rule.max_retries != null ? String(rule.max_retries) : "",
      delay_ms: Number.isFinite(delay) && delay > 0 ? String(Number((delay / 1000000).toFixed(6))) : "",
    };
  });
}

function parseIntegerInput(value, minimum, maximum) {
  if (value == null) return NaN;
  const text = String(value).trim();
  if (!text) return NaN;
  const number = Number(text);
  if (!Number.isInteger(number) || number < minimum || number > maximum) {
    return NaN;
  }
  return number;
}

// parseRetryRuleRows validates editor rows and returns API-shaped rules. Null
// means the form must not save; an empty valid list returns [], which replaces
// the stored rules just like omitting the field does on this full-row upsert.
export function parseRetryRuleRows(rows) {
  if (!Array.isArray(rows)) {
    return [];
  }
  const parsed = [];
  const seen = new Set();
  for (const row of rows) {
    const status = parseIntegerInput(row && row.status, RETRY_RULE_STATUS_MIN, RETRY_RULE_STATUS_MAX);
    const maxRetries = parseIntegerInput(row && row.max_retries, 0, RETRY_RULE_MAX_RETRIES);
    const delayText = row && row.delay_ms != null ? String(row.delay_ms).trim() : "";
    const delayMs = delayText ? Number(delayText) : 0;
    if (
      Number.isNaN(status) ||
      Number.isNaN(maxRetries) ||
      !Number.isFinite(delayMs) ||
      delayMs < 0 ||
      delayMs > RETRY_RULE_DELAY_MAX_MS ||
      seen.has(status)
    ) {
      return null;
    }
    seen.add(status);
    const rule = { status, max_retries: maxRetries };
    const delayNs = Math.round(delayMs * 1000000);
    if (delayNs > 0) {
      rule.delay = delayNs;
    }
    parsed.push(rule);
  }
  return parsed;
}

// retryRulesFormPayloadFields converts the editor's rows for the admin API.
// Empty rows omit the field; on this full-row upsert that still clears any
// stored rules, while creating a rule-free model keeps the payload unchanged.
export function retryRulesFormPayloadFields(form) {
  const parsed = parseRetryRuleRows(form && form.retry_rules);
  return parsed === null || parsed.length === 0 ? {} : { retry_rules: parsed };
}

// vmFormRetryRulesValid reports whether every visible retry-rule row is in
// range and no status repeats. Hidden fields do not block provider-wide or
// global policy saves, matching the timeout fields beside them.
export function vmFormRetryRulesValid(form) {
  if (!vmFormSupportsSlowdown(form)) return true;
  return parseRetryRuleRows(form && form.retry_rules) !== null;
}

// vmFormHasExtraTargetRows: a second target row (filled or not) means the
// editor is configuring a load balancer.
function vmFormHasExtraTargetRows(form) {
  return (
    Boolean(form) && Array.isArray(form.targets) && form.targets.length > 0
  );
}

// vmFormStrategyPending: the strategy is always shown, so the editor does not
// change shape as targets come and go; until a second target row exists the
// dropdown is disabled and its help explains that the choice applies from
// the second target on.
export function vmFormStrategyPending(form) {
  return !vmFormHasExtraTargetRows(form);
}

// vmFormEngineStrategyPending reports whether an extension route-engine
// strategy editor is still waiting for at least one redirect target (engine
// strategies can execute with a single target, unlike built-in balancers).
export function vmFormEngineStrategyPending(form) {
  return !vmFormIsRedirect(form);
}

// vmFormStrategySelectPending reports whether the strategy dropdown itself
// should be disabled. When any route-engine strategy is available in options
// (or already selected on the form), a single redirect target is enough to
// choose it without adding a dummy second target row first; plugin-selected
// forms stay on the two-target gate so saving never silently discards a plugin.
export function vmFormStrategySelectPending(form, options = null) {
  const hasEngineOption =
    vmFormEngineStrategy(form) ||
    (Array.isArray(options) &&
      options.some((opt) =>
        isEngineStrategyName(opt && typeof opt === "object" ? opt.value : opt),
      ));
  return hasEngineOption && !vmFormPluginStrategy(form)
    ? vmFormEngineStrategyPending(form)
    : vmFormStrategyPending(form);
}

// vmFormStrategyOptionPending reports whether an individual strategy option in
// the dropdown requires a second target row before it can be chosen. Built-in
// cost/failover and plugin strategies only apply across 2+ targets, whereas
// round_robin (the default plain-alias placeholder) and extension route engines
// can be selected on a single-target redirect.
export function vmFormStrategyOptionPending(form, optionValue) {
  if (vmFormHasExtraTargetRows(form)) {
    return false;
  }
  const raw = String(optionValue || "").trim().toLowerCase();
  if (!raw || raw === "round_robin") {
    return false;
  }
  if (raw.startsWith("plugin:")) {
    return true;
  }
  return !isEngineStrategyName(raw);
}

// vmFormShowWeights: weights are hidden for strategies that ignore them, to
// avoid implying they have an effect, and until there is something to
// balance against.
export function vmFormShowWeights(form, extStrategies = null) {
  return (
    vmFormHasExtraTargetRows(form) &&
    strategyUsesWeights(form && form.strategy, extStrategies)
  );
}

// vmFormShowTargetEffort: a per-target reasoning effort only differs from the
// virtual model's own once there are several targets, so a plain alias keeps
// the one field under advanced settings. A row that already carries an effort
// (set through the API or config, or left after removing the other targets)
// always shows it, so a stored value is never hidden.
export function vmFormShowTargetEffort(form, effort) {
  return vmFormHasExtraTargetRows(form) || Boolean(effort);
}

// vmFormTargetColumns: which column labels sit above the target rows. They
// follow the rows: with one row only its own effort can show the dropdown,
// with more every row has it.
export function vmFormTargetColumns(form, extStrategies = null) {
  return {
    effort: vmFormShowTargetEffort(form, form && form.target_reasoning_effort),
    weight: vmFormShowWeights(form, extStrategies),
  };
}

// vmFormShowFailoverOption: the failover opt-out only means something for
// strategies that spread requests. The failover strategy always fails over
// (nothing to opt out of), so the checkbox is hidden for it. Session keeping
// applies to every strategy: under failover it keeps a session on the
// fallback that served it.
export function vmFormShowFailoverOption(form) {
  return !isFailoverStrategy(form && form.strategy);
}

// vmRoutingSummary spells out, in one sentence, what saving the form does to
// requests for its source, so the effect is visible before it is saved —
// above all that a real model listed without itself as a target is replaced,
// not backed up. It returns "" for a form with no target (an access policy)
// and flags the replacement case so the editor can make it stand out.
export function vmRoutingSummary(form, sourceIsModel, extStrategies = null) {
  const source = String((form && form.source) || "").trim();
  const targets = [];
  const primary = String((form && form.target_model) || "").trim();
  if (primary) targets.push(primary);
  targets.push(
    ...collectExtraTargets(form && form.targets).map(qualifyTarget),
  );
  if (!source || targets.length === 0) return { text: "", replaces: false };

  const strategy = strategyLabel(
    form.strategy,
    form.strategy_plugin,
    extStrategies,
  );
  const failover = isFailoverStrategy(form && form.strategy);
  const others = targets.filter((target) => target !== source);
  const selfFirst = targets[0] === source;

  if (sourceIsModel && others.length < targets.length) {
    if (others.length === 0) return { text: "", replaces: false };
    if (failover && selfFirst) {
      return {
        text: m.models_summary_failover({
          source,
          fallbacks: others.join(" → "),
        }),
        replaces: false,
      };
    }
    return {
      text: m.models_summary_balanced({
        source,
        peers: others.join(", "),
        strategy,
      }),
      replaces: false,
    };
  }
  if (targets.length === 1) {
    return {
      text: sourceIsModel
        ? m.models_summary_replaced({ source, target: targets[0] })
        : m.models_summary_alias({ source, target: targets[0] }),
      replaces: sourceIsModel,
    };
  }
  if (failover) {
    return {
      text: sourceIsModel
        ? m.models_summary_replaced_failover({
            source,
            first: targets[0],
            rest: targets.slice(1).join(" → "),
          })
        : m.models_summary_alias_failover({
            source,
            first: targets[0],
            rest: targets.slice(1).join(" → "),
          }),
      replaces: sourceIsModel,
    };
  }
  return {
    text: sourceIsModel
      ? m.models_summary_replaced_balanced({
          source,
          targets: targets.join(", "),
          strategy,
        })
      : m.models_summary_alias_balanced({
          source,
          targets: targets.join(", "),
          strategy,
        }),
    replaces: sourceIsModel,
  };
}

function isFailoverStrategy(strategy) {
  return String(strategy || "").toLowerCase() === "failover";
}

// removePrimaryTarget clears the first target row, promoting the next
// additional target (if any) into that slot to keep the list contiguous.
export function removePrimaryTarget(form) {
  const rows = Array.isArray(form.targets) ? form.targets : [];
  if (rows.length > 0) {
    const next = rows.shift();
    form.target_provider = next.provider || "";
    form.target_model = next.model || "";
    form.target_weight = next.weight || 1;
    form.target_reasoning_effort = next.reasoning_effort || "";
    form.target_meta = cloneTargetMeta(next.meta);
    return;
  }
  form.target_provider = "";
  form.target_model = "";
  form.target_weight = 1;
  form.target_reasoning_effort = "";
  form.target_meta = null;
}

// aliasFormTargets maps a stored alias onto the editor's primary/extra target
// fields (a stored target with no explicit weight is the neutral default 1).
// An explicit provider rides along so an edit does not turn a pinned target
// into a by-name one.
export function aliasFormTargets(alias) {
  const lbTargets = Array.isArray(alias && alias.targets) ? alias.targets : [];
  if (lbTargets.length > 0) {
    return {
      primaryProvider: lbTargets[0].provider || "",
      primaryModel: qualifyTarget(lbTargets[0]),
      primaryWeight: lbTargets[0].weight || 1,
      primaryReasoningEffort: lbTargets[0].reasoning_effort || "",
      primaryMeta: cloneTargetMeta(lbTargets[0].meta),
      extraTargets: lbTargets.slice(1).map((target) => {
        const mapped = {
          provider: target.provider || "",
          model: qualifyTarget(target),
          weight: target.weight || 1,
          reasoning_effort: target.reasoning_effort || "",
        };
        const targetMeta = cloneTargetMeta(target.meta);
        if (targetMeta) mapped.meta = targetMeta;
        return mapped;
      }),
    };
  }
  return {
    primaryProvider: (alias && alias.target_provider) || "",
    primaryModel:
      alias && alias.target_provider
        ? alias.target_provider + "/" + alias.target_model
        : (alias && alias.target_model) || "",
    primaryWeight: 1,
    primaryReasoningEffort: "",
    primaryMeta: null,
    extraTargets: [],
  };
}

// weightless strips the weight from an API target for strategies that ignore
// it, so a value with no effect is not persisted.
function weightless({ weight: _ignored, ...target }) {
  return target;
}

// needsTargetsList: a single target that pins a provider, forces a reasoning
// effort, or carries strategy metadata cannot ride the back-compat target_model field.
function needsTargetsList(target) {
  return Boolean(
    target.provider || target.reasoning_effort || cloneTargetMeta(target.meta),
  );
}

export function normalizeUserPaths(raw) {
  return String(raw || "")
    .split(/\r?\n|,/)
    .map((value) => String(value || "").trim())
    .filter(Boolean);
}

// ---- API payload builders ----

// buildVirtualModelSavePayload assembles the unified editor's PUT body: a
// filled target makes a redirect/alias (several targets load balance by
// strategy), an empty one makes an access policy.
export function buildVirtualModelSavePayload(
  form,
  originalSource,
  mode,
  extStrategies = null,
) {
  const source = String((form && form.source) || "").trim();
  const primaryTarget = String((form && form.target_model) || "").trim();
  const extraTargets = collectExtraTargets(form && form.targets);
  const isRedirect = vmFormIsRedirect(form);
  const original = String(originalSource || "").trim();
  const isRename = mode === "edit" && Boolean(original) && source !== original;

  const payload = {
    source,
    user_paths: normalizeUserPaths(form && form.user_paths),
    description: String((form && form.description) || "").trim(),
    enabled: Boolean(form && form.enabled),
  };
  const slowdownInput = form && form.slowdown;
  if (slowdownInput !== "" && slowdownInput != null) {
    const slowdown = Number(slowdownInput);
    if (Number.isFinite(slowdown)) {
      payload.slowdown = slowdown;
    }
  }
  // Timeouts are only valid on a model or redirect; the backend rejects them
  // on provider-wide and global policies, where the fields are hidden.
  if (vmFormSupportsSlowdown(form)) {
    Object.assign(payload, timeoutPayloadFields(form), retryRulesFormPayloadFields(form));
  }
  // A model left as its own only target saves as a policy, which has no
  // targets: the effort still shown on that row becomes the policy's, as it
  // beat the virtual model's own while the redirect existed.
  const reasoningEffort = String(
    (vmFormSelfOnly(form) && form.target_reasoning_effort) ||
      (form && form.reasoning_effort) ||
      "",
  ).trim();
  if (reasoningEffort) {
    payload.reasoning_effort = reasoningEffort;
  }
  assignParamsFromForm(payload, form);
  if (isRename) {
    // Carry the prior key so the backend moves the row instead of leaving an
    // orphan behind under the old source.
    payload.old_source = original;
  }
  if (isRedirect) {
    const targets = [];
    if (primaryTarget) {
      targets.push(
        targetEntry(
          primaryTarget,
          form.target_weight,
          form.target_provider,
          form.target_reasoning_effort,
          form.target_meta,
        ),
      );
    }
    targets.push(...extraTargets);
    if (targets.length > 1 || (targets.length === 1 && vmFormEngineStrategy(form))) {
      // Multiple targets load balance; single-target route-engine redirects
      // also carry their chosen strategy and strategy_config. Strategies that
      // ignore weight drop it rather than persist a value with no effect.
      const strategy = form.strategy || "round_robin";
      payload.targets = strategyUsesWeights(strategy, extStrategies)
        ? targets
        : targets.map(weightless);
      payload.strategy = strategy;
      if (vmFormPluginStrategy(form)) {
        Object.assign(payload, pluginStrategyFields(form));
      } else if (vmFormEngineStrategy(form)) {
        Object.assign(payload, engineStrategyFields(form));
      }
      // Affinity defaults to on server-side; only an explicit opt-out is sent.
      if (form && form.session_affinity === false) {
        payload.session_affinity = false;
      }
      // Same for failover: on by default, only the opt-out travels.
      if (form && form.failover === false) {
        payload.failover = false;
      }
    } else if (needsTargetsList(targets[0])) {
      // Only the targets list can carry an explicit provider or an effort.
      payload.targets = [weightless(targets[0])];
    } else {
      // A single target stays a plain alias on the back-compat field.
      payload.target_model = targets[0].model;
    }
  }
  return { payload, source, isRedirect, isRename };
}

// buildAliasTogglePayload flips an alias's enabled flag, round-tripping every
// target and the strategy so toggling a load-balanced redirect never
// collapses it to its first target.
export function buildAliasTogglePayload(alias, extStrategies = null) {
  const payload = {
    source: alias.name,
    description: String(alias.description || "").trim(),
    user_paths: Array.isArray(alias.user_paths) ? alias.user_paths : [],
    enabled: alias.enabled === false,
  };
  if (alias.slowdown != null) {
    const slowdown = Number(alias.slowdown);
    if (Number.isFinite(slowdown)) {
      payload.slowdown = slowdown;
    }
  }
  Object.assign(payload, timeoutPayloadFields(alias), retryRulesPayloadFields(alias));
  if (alias.reasoning_effort) {
    payload.reasoning_effort = alias.reasoning_effort;
  }
  assignParamsFromView(payload, alias);
  const lbTargets = Array.isArray(alias.targets) ? alias.targets : [];
  if (lbTargets.length > 1 || (lbTargets.length === 1 && vmFormEngineStrategy(alias))) {
    payload.strategy = alias.strategy || "round_robin";
    if (vmFormPluginStrategy(alias)) {
      Object.assign(payload, pluginStrategyFields(alias));
    } else if (vmFormEngineStrategy(alias)) {
      Object.assign(payload, engineStrategyFields(alias));
    }
    if (alias.session_affinity === false) {
      payload.session_affinity = false;
    }
    if (alias.failover === false) {
      payload.failover = false;
    }
    // Strategies that ignore weight persist weight-less targets — same
    // contract as the editor save path.
    const targets = lbTargets.map((target) =>
      targetEntry(
        qualifyTarget(target),
        target.weight,
        target.provider,
        target.reasoning_effort,
        target.meta,
      ),
    );
    payload.targets = strategyUsesWeights(payload.strategy, extStrategies)
      ? targets
      : targets.map(weightless);
  } else if (lbTargets.length === 1 && needsTargetsList(lbTargets[0])) {
    payload.targets = [
      targetEntry(
        qualifyTarget(lbTargets[0]),
        null,
        lbTargets[0].provider,
        lbTargets[0].reasoning_effort,
        lbTargets[0].meta,
      ),
    ];
  } else if (lbTargets.length === 1) {
    payload.target_model = qualifyTarget(lbTargets[0]);
  } else {
    payload.target_model = alias.target_provider
      ? alias.target_provider + "/" + alias.target_model
      : alias.target_model;
  }
  return payload;
}

// buildModelTogglePayload flips a real-model/provider/global policy row.
export function buildModelTogglePayload(selector, existingPolicy, access) {
  const safeAccess = access || {};
  const desired = !(safeAccess.effective_enabled !== false);
  const existingPaths =
    existingPolicy && Array.isArray(existingPolicy.user_paths)
      ? existingPolicy.user_paths
      : [];
  const existingDescription = String(
    (existingPolicy && existingPolicy.description) || "",
  ).trim();
  const hasExistingSlowdown = Boolean(
    existingPolicy && existingPolicy.slowdown != null,
  );
  const existingSlowdown = Number(
    hasExistingSlowdown ? existingPolicy.slowdown : 0,
  );

  const existingReasoningEffort = String(
    (existingPolicy && existingPolicy.reasoning_effort) || "",
  ).trim();

  const preserved = {};
  if (existingDescription) preserved.description = existingDescription;
  if (hasExistingSlowdown && Number.isFinite(existingSlowdown)) {
    preserved.slowdown = existingSlowdown;
  }
  const existingTimeouts = timeoutPayloadFields(existingPolicy);
  const hasExistingTimeouts = Object.keys(existingTimeouts).length > 0;
  Object.assign(preserved, existingTimeouts, retryRulesPayloadFields(existingPolicy));
  if (existingReasoningEffort) {
    preserved.reasoning_effort = existingReasoningEffort;
  }
  assignParamsFromView(preserved, existingPolicy);
  const hasExistingParams = PARAMS_FIELDS.some((field) => field in preserved);
  const hasExistingRetryRules = Object.keys(retryRulesPayloadFields(existingPolicy)).length > 0;

  let method = "PUT";
  let payload;
  if (desired === false) {
    payload = {
      source: selector,
      enabled: false,
      user_paths: existingPaths,
      ...preserved,
    };
  } else if (
    existingPolicy &&
    existingPaths.length === 0 &&
    !existingDescription &&
    !hasExistingSlowdown &&
    !hasExistingTimeouts &&
    !existingReasoningEffort &&
    !hasExistingParams &&
    !hasExistingRetryRules &&
    safeAccess.default_enabled !== false
  ) {
    // Removing a path-less policy only enables the model when the default is
    // on; in a default-disabled deployment we must keep an explicit enabled
    // policy instead of falling back to the default.
    method = "DELETE";
    payload = { source: selector };
  } else {
    payload = {
      source: selector,
      enabled: true,
      user_paths: existingPaths,
      ...preserved,
    };
  }
  return { method, payload, desired };
}
