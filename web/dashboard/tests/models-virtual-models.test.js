// Ported pure-logic cases from the legacy
// internal/admin/dashboard/static/js/modules/virtual-models.test.cjs,
// exercising the pure modules under web/dashboard/src/pages/models/.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import {
  aliasRowCanRemove,
  buildDisplayModels,
  displayRowClass,
  displayRowEnabled,
  filterDisplayModels,
  filterDisplayModelsByStatus,
  groupDisplayModels,
  rowIsManaged,
  rowRedirectCanRemove,
  rowAnchorID,
  rowSlowdown,
  rowUpstreamTimeouts,
  slowdownLabel,
  upstreamTimeoutsLabel,
} from "../src/pages/models/displayRows.js";
import {
  qualifiedModelName,
} from "../src/pages/models/modelIdentity.js";
import {
  computeRenderStep,
  initialRenderStep,
} from "../src/pages/models/renderBatching.js";
import {
  aliasRouting,
  aliasTargetLabel,
  mapRedirectView,
  maskingFailsOver,
  maskingRoutingKind,
  maskingRoutingLabel,
  splitVirtualModelViews,
  strategyOptions,
} from "../src/pages/models/routing.js";
import {
  aliasFormTargets,
  buildAliasTogglePayload,
  buildModelTogglePayload,
  buildVirtualModelSavePayload,
  defaultVirtualModelForm,
  formatParamsJSON,
  parseParamsJSON,
  parseRetryRuleRows,
  parseTimeoutSeconds,
  removePrimaryTarget,
  retryRuleFormRows,
  virtualModelTargetOptions,
  vmFormHasPrimaryTarget,
  vmFormIsRedirect,
  vmFormParamsValid,
  vmFormSelfOnly,
  vmFormShowFailoverOption,
  vmFormShowTargetEffort,
  vmFormShowWeights,
  vmFormTargetColumns,
  vmFormStrategyPending,
  vmFormSupportsSlowdown,
  vmFormRetryRulesValid,
  vmFormTimeoutsValid,
  vmRoutingSummary,
} from "../src/pages/models/vmForm.js";

function display(models, aliases, { available = true, activeCategory = "" } = {}) {
  return buildDisplayModels({
    models,
    aliases,
    virtualModelsAvailable: available,
    activeCategory,
  });
}

test("filterDisplayModels returns stable rows when the filter is empty", () => {
  const rows = display(
    [
      {
        provider_type: "openai",
        model: {
          id: "davinci-002",
          object: "model",
          owned_by: "openai",
          metadata: { modes: ["chat"], categories: ["text_generation"] },
        },
      },
    ],
    [],
  );

  const first = filterDisplayModels(rows, "");
  const second = filterDisplayModels(rows, "");

  assert.equal(first.length, 1);
  assert.strictEqual(second, first);
  assert.strictEqual(second[0], first[0]);
  assert.equal(first[0].key, "model:openai/davinci-002");
});

function statusFilterRows() {
  const model = (id, access) => ({
    provider_name: "openai",
    provider_type: "openai",
    model: { id, object: "model", owned_by: "openai" },
    access,
  });
  return display(
    [
      model("gpt-on", { effective_enabled: true, user_paths: [] }),
      model("gpt-off", { effective_enabled: false, user_paths: [] }),
      model("gpt-team", { effective_enabled: true, user_paths: ["/team"] }),
    ],
    [
      { name: "smart", target_model: "gpt-on", enabled: true, valid: true },
      { name: "retired", target_model: "gpt-on", enabled: false, valid: true },
      { name: "broken", target_model: "missing", enabled: true, valid: false },
    ],
  );
}

test("displayRowEnabled follows the access toggle state", () => {
  const cases = [
    { name: "missing row", row: null, want: false },
    { name: "enabled model", row: { access: { effective_enabled: true } }, want: true },
    { name: "disabled model", row: { access: { effective_enabled: false } }, want: false },
    { name: "model without access", row: { access: null }, want: false },
    { name: "enabled alias", row: { is_alias: true, alias: { enabled: true } }, want: true },
    { name: "alias without flag", row: { is_alias: true, alias: {} }, want: true },
    { name: "disabled alias", row: { is_alias: true, alias: { enabled: false } }, want: false },
  ];
  for (const tc of cases) {
    assert.equal(displayRowEnabled(tc.row), tc.want, tc.name);
  }
});

test("filterDisplayModelsByStatus keeps rows matching the status", () => {
  const rows = statusFilterRows();
  const cases = [
    { status: "enabled", want: ["broken", "openai/gpt-on", "openai/gpt-team", "smart"] },
    { status: "disabled", want: ["openai/gpt-off", "retired"] },
  ];
  for (const tc of cases) {
    const got = filterDisplayModelsByStatus(rows, tc.status)
      .map((row) => row.display_name)
      .sort();
    assert.deepEqual(got, tc.want, tc.status);
  }
});

test("filterDisplayModelsByStatus returns the input for all or unknown statuses", () => {
  const rows = statusFilterRows();
  for (const status of ["all", "", undefined, "bogus"]) {
    assert.strictEqual(filterDisplayModelsByStatus(rows, status), rows, String(status));
  }
});

test("status filter composes with the text filter", () => {
  const rows = filterDisplayModels(statusFilterRows(), "openai/gpt");
  const names = (status) =>
    filterDisplayModelsByStatus(rows, status).map((row) => row.display_name);
  assert.deepEqual(names("enabled"), ["openai/gpt-on", "openai/gpt-team"]);
  assert.deepEqual(names("disabled"), ["openai/gpt-off"]);
});

test("qualifiedModelName prefers selector when available", () => {
  assert.equal(
    qualifiedModelName({
      selector: "openrouter/openai/gpt-3.5-turbo",
      provider_name: "openrouter",
      provider_type: "openrouter",
      model: { id: "openai/gpt-3.5-turbo", object: "model", owned_by: "openai" },
    }),
    "openrouter/openai/gpt-3.5-turbo",
  );
});

test("splitVirtualModelViews parses redirect and policy Views", () => {
  const { aliases, policies } = splitVirtualModelViews([
    {
      source: "smart",
      kind: "redirect",
      targets: [{ provider: "openai", model: "gpt-4o" }],
      enabled: true,
      valid: true,
      user_paths: ["/team/alpha"],
      slowdown: 0.4,
    },
    {
      source: "openai/gpt-4o",
      kind: "policy",
      enabled: false,
      user_paths: ["/team/alpha"],
      managed: true,
      slowdown: 0.2,
    },
    null,
  ]);

  assert.equal(aliases.length, 1);
  assert.equal(aliases[0].name, "smart");
  assert.equal(aliases[0].target_provider, "openai");
  assert.equal(aliases[0].target_model, "gpt-4o");
  assert.deepEqual(aliases[0].user_paths, ["/team/alpha"]);
  assert.equal(aliases[0].slowdown, 0.4);
  assert.equal(policies.length, 1);
  assert.equal(policies[0].selector, "openai/gpt-4o");
  assert.equal(policies[0].enabled, false);
  assert.equal(policies[0].managed, true);
  assert.equal(policies[0].slowdown, 0.2);
});

test("mapRedirectView keeps load-balanced targets, strategy, and labels them", () => {
  const alias = mapRedirectView({
    source: "smart",
    kind: "redirect",
    targets: [
      { provider: "openai", model: "gpt-4o" },
      { provider: "groq", model: "llama", weight: 2 },
    ],
    strategy: "round_robin",
    enabled: true,
    valid: true,
  });

  assert.equal(alias.targets.length, 2);
  assert.equal(alias.targets[1].weight, 2);
  assert.equal(alias.strategy, "round_robin");
  assert.equal(aliasTargetLabel(alias), "openai/gpt-4o, groq/llama · Round-robin");
});

test("aliasRouting names two targets in the row and keeps the full list", () => {
  const pool = mapRedirectView({
    source: "cheap",
    kind: "redirect",
    targets: [
      { provider: "groq", model: "llama" },
      { provider: "gemini", model: "flash-lite" },
      { provider: "bailian", model: "qwen-flash" },
      { provider: "openai", model: "gpt-luna" },
    ],
    strategy: "cost",
    enabled: true,
    valid: true,
  });
  assert.deepEqual(aliasRouting(pool), {
    kind: "cost",
    label: "Lowest cost",
    targets: "groq/llama, gemini/flash-lite +2",
    all: "groq/llama, gemini/flash-lite, bailian/qwen-flash, openai/gpt-luna",
  });

  // The filter still finds the row by a target the row has no room to show.
  const rows = buildDisplayModels({ models: [], aliases: [pool], virtualModelsAvailable: true });
  assert.equal(filterDisplayModels(rows, "gpt-luna").length, 1);

  // A plain alias has one target and no strategy to show.
  const plain = mapRedirectView({
    source: "default",
    kind: "redirect",
    targets: [{ provider: "openai", model: "gpt-luna" }],
    strategy: "round_robin",
    enabled: true,
    valid: true,
  });
  assert.deepEqual(aliasRouting(plain), {
    kind: "",
    label: "",
    targets: "openai/gpt-luna",
    all: "openai/gpt-luna",
  });
});

test("buildDisplayModels combines source-backed redirects with the concrete model row", () => {
  const models = [
    {
      provider_name: "openai",
      provider_type: "openai",
      selector: "openai/gpt-4o",
      model: { id: "gpt-4o", object: "model" },
    },
    {
      provider_name: "openrouter",
      provider_type: "openrouter",
      selector: "openrouter/anthropic/claude-fable-5",
      model: { id: "anthropic/claude-fable-5", object: "model" },
    },
  ];
  const aliases = [
    { name: "smart", target_provider: "openai", target_model: "gpt-4o", enabled: true, valid: true },
    { name: "gpt-4o", target_provider: "openai", target_model: "gpt-4o", enabled: true, valid: true },
    {
      name: "anthropic/claude-fable-5",
      target_provider: "openrouter",
      target_model: "anthropic/claude-fable-5",
      resolved_model: "openrouter/anthropic/claude-fable-5",
      enabled: true,
      valid: true,
    },
  ];
  const rows = display(models, aliases);

  const aliasOnly = rows.find((row) => row.key === "alias:smart");
  const modelBackedAliasRow = rows.find((row) => row.key === "alias:gpt-4o");
  const modelBacked = rows.find((row) => row.key === "model:openai/gpt-4o");
  const nestedTargetAlias = rows.find((row) => row.key === "alias:anthropic/claude-fable-5");
  const nestedTargetModel = rows.find(
    (row) => row.key === "model:openrouter/anthropic/claude-fable-5",
  );

  assert.equal(aliasOnly.source_model_exists, false);
  assert.equal(aliasRowCanRemove(aliasOnly), true);
  // Redirects named like a model's bare upstream ID are separate models: the
  // gateway matches the requested name exactly, so requests for the model's
  // qualified name never reach them.
  assert.equal(modelBackedAliasRow.source_model_exists, true);
  assert.equal(aliasRowCanRemove(modelBackedAliasRow), true);
  assert.equal(modelBacked.masking_alias, null);
  assert.equal(modelBacked.has_virtual_model, false);
  assert.ok(nestedTargetAlias);
  assert.equal(nestedTargetModel.masking_alias, null);
});

test("buildDisplayModels keeps a virtual model named like an upstream model ID visible (#1379)", () => {
  const models = [
    {
      provider_name: "local",
      provider_type: "openai",
      selector: "local/qwen3-vl-8b",
      model: { id: "qwen3-vl-8b", object: "model" },
    },
    {
      provider_name: "openrouter",
      provider_type: "openrouter",
      selector: "openrouter/qwen/qwen3-vl-8b-instruct",
      model: { id: "qwen/qwen3-vl-8b-instruct", object: "model" },
    },
  ];
  const aliases = [
    {
      name: "qwen/qwen3-vl-8b-instruct",
      strategy: "failover",
      targets: [
        { provider: "local", model: "qwen3-vl-8b" },
        { provider: "openrouter", model: "qwen/qwen3-vl-8b-instruct" },
      ],
      enabled: true,
      valid: true,
    },
  ];
  const rows = display(models, aliases);

  const virtualRow = rows.find((row) => row.key === "alias:qwen/qwen3-vl-8b-instruct");
  const upstreamRow = rows.find((row) => row.key === "model:openrouter/qwen/qwen3-vl-8b-instruct");
  assert.ok(virtualRow, "the virtual model keeps its own row");
  assert.equal(virtualRow.is_alias, true);
  assert.equal(upstreamRow.masking_alias, null, "the upstream row stays a plain model row");
  assert.equal(upstreamRow.has_virtual_model, false);

  const groups = groupDisplayModels(rows, models, []);
  assert.equal(groups[0].key, "virtual-model-group");
  assert.deepEqual(Array.from(groups[0].rows, (row) => row.display_name), ["qwen/qwen3-vl-8b-instruct"]);
});

test("buildDisplayModels folds a virtual model into the row that owns its name, whatever the model order", () => {
  // The openrouter model also answers to "anthropic/claude-fable-5" and is
  // listed first; the anthropic model owns that qualified name.
  const models = [
    {
      provider_name: "openrouter",
      provider_type: "openrouter",
      selector: "openrouter/anthropic/claude-fable-5",
      model: { id: "anthropic/claude-fable-5", object: "model" },
    },
    {
      provider_name: "anthropic",
      provider_type: "anthropic",
      selector: "anthropic/claude-fable-5",
      model: { id: "claude-fable-5", object: "model" },
    },
  ];
  const aliases = [
    {
      name: "anthropic/claude-fable-5",
      target_provider: "anthropic",
      target_model: "claude-opus-5",
      enabled: true,
      valid: true,
    },
  ];
  const rows = display(models, aliases);

  assert.equal(rows.length, 2, "the virtual model is not rendered twice");
  assert.equal(rows.some((row) => row.is_alias), false);
  const owner = rows.find((row) => row.key === "model:anthropic/claude-fable-5");
  const other = rows.find((row) => row.key === "model:openrouter/anthropic/claude-fable-5");
  assert.equal(owner.masking_alias.name, "anthropic/claude-fable-5");
  assert.equal(rowRedirectCanRemove(owner), true);
  assert.equal(other.masking_alias, null);
});

test("buildDisplayModels gives a bare-name redirect served by several providers its own row", () => {
  const models = [
    { provider_name: "openai", provider_type: "openai", selector: "openai/gpt-5", model: { id: "gpt-5", object: "model" } },
    { provider_name: "azure", provider_type: "azure", selector: "azure/gpt-5", model: { id: "gpt-5", object: "model" } },
  ];
  const aliases = [
    { name: "gpt-5", target_provider: "azure", target_model: "gpt-5", enabled: true, valid: true },
  ];
  const rows = display(models, aliases);

  const virtualRow = rows.find((row) => row.key === "alias:gpt-5");
  assert.ok(virtualRow);
  for (const key of ["model:openai/gpt-5", "model:azure/gpt-5"]) {
    assert.equal(rows.find((row) => row.key === key).masking_alias, null, key);
  }
});

test("buildDisplayModels flags model rows with a policy override as carrying a virtual model", () => {
  const rows = display(
    [
      {
        provider_name: "openai",
        provider_type: "openai",
        access: {
          selector: "openai/gpt-4o",
          default_enabled: true,
          effective_enabled: true,
          override: { selector: "openai/gpt-4o" },
        },
        model: { id: "gpt-4o", object: "model" },
      },
      {
        provider_name: "openai",
        provider_type: "openai",
        access: { selector: "openai/gpt-4o-mini", default_enabled: true, effective_enabled: true },
        model: { id: "gpt-4o-mini", object: "model" },
      },
    ],
    [],
  );

  const withOverride = rows.find((row) => row.display_name === "openai/gpt-4o");
  const without = rows.find((row) => row.display_name === "openai/gpt-4o-mini");

  assert.equal(withOverride.has_virtual_model, true);
  assert.equal(without.has_virtual_model, false);
});

test("displayRowClass renders real models carrying a virtual model as alias-like", () => {
  const overrideRow = { is_alias: false, has_virtual_model: true, access: { effective_enabled: true } };
  assert.deepEqual(displayRowClass(overrideRow), ["alias-row", "is-valid"]);

  const redirectRow = {
    is_alias: false,
    has_virtual_model: true,
    masking_alias: { name: "openai/gpt-4o" },
    access: { effective_enabled: true },
  };
  assert.deepEqual(displayRowClass(redirectRow), ["alias-row", "is-valid", "masked-model-row"]);
  assert.equal(rowRedirectCanRemove(redirectRow), true);

  const plainRow = { is_alias: false, has_virtual_model: false, access: { effective_enabled: true } };
  assert.deepEqual(displayRowClass(plainRow), []);

  const aliasRow = { is_alias: true, alias: { enabled: true, valid: true } };
  assert.deepEqual(displayRowClass(aliasRow), ["alias-row", "is-valid"]);
  assert.equal(
    aliasRowCanRemove({ is_alias: true, source_model_exists: true, alias: { name: "openai/gpt-4o" } }),
    true,
  );
});

test("groupDisplayModels groups rows by provider_name and applies provider-wide overrides", () => {
  const models = [
    {
      provider_name: "openai-backup",
      provider_type: "openai",
      access: { selector: "openai-backup/gpt-4.1-mini", default_enabled: true, effective_enabled: true },
      model: { id: "gpt-4.1-mini", object: "model", owned_by: "openai" },
    },
    {
      provider_name: "openai-primary",
      provider_type: "openai",
      access: { selector: "openai-primary/gpt-4.1", default_enabled: false, effective_enabled: true },
      model: { id: "gpt-4.1", object: "model", owned_by: "openai" },
    },
  ];
  const overrides = [
    { selector: "openai-backup/", provider_name: "openai-backup", user_paths: ["/non-existing"] },
    { selector: "openai-primary/", provider_name: "openai-primary", user_paths: ["/team/alpha"] },
  ];
  const groups = groupDisplayModels(display(models, []), models, overrides);
  const primary = groups.find((group) => group.provider_name === "openai-primary");
  const backup = groups.find((group) => group.provider_name === "openai-backup");

  assert.equal(groups.length, 2);
  assert.equal(primary.type_label, "openai");
  assert.equal(primary.access.selector, "openai-primary/");
  assert.equal(primary.access.default_enabled, false);
  assert.equal(primary.access.effective_enabled, true);
  assert.deepEqual(Array.from(primary.access.user_paths), ["/team/alpha"]);
  assert.equal(primary.item_count_label, "1 model");
  assert.equal(backup.access.selector, "openai-backup/");
  assert.equal(backup.access.effective_enabled, true);
  assert.deepEqual(Array.from(backup.access.user_paths), ["/non-existing"]);
});

test("groupDisplayModels keeps alias-only virtual models in a first group", () => {
  const models = [
    { provider_name: "alpha", provider_type: "test", selector: "alpha/model-a", model: { id: "model-a", object: "model" } },
    { provider_name: "zulu", provider_type: "test", selector: "zulu/model-z", model: { id: "model-z", object: "model" } },
  ];
  const aliases = [
    { name: "smart", target_provider: "zulu", target_model: "model-z", enabled: true, valid: true },
    { name: "alpha/model-a", target_provider: "zulu", target_model: "model-z", enabled: true, valid: true },
  ];
  const rows = display(models, aliases, { activeCategory: "all" });
  const groups = groupDisplayModels(rows, models, []);

  assert.equal(groups[0].key, "virtual-model-group");
  assert.equal(groups[0].display_name, "Virtual models");
  assert.deepEqual(Array.from(groups[0].rows, (row) => row.display_name), ["smart"]);
  assert.equal(groups[0].provider_name, "");
  assert.equal(groups[0].access.selector, "");
  assert.deepEqual(Array.from(groups, (group) => group.display_name), ["Virtual models", "alpha", "zulu"]);

  const overriddenModel = groups[1].rows.find((row) => row.display_name === "alpha/model-a");
  assert.equal(overriddenModel.masking_alias.name, "alpha/model-a");
});

test("groupDisplayModels lets provider-wide overrides replace global paths", () => {
  const models = [
    {
      provider_name: "anthropic-primary",
      provider_type: "anthropic",
      access: {
        selector: "anthropic-primary/claude-3-7-sonnet",
        default_enabled: false,
        effective_enabled: false,
      },
      model: { id: "claude-3-7-sonnet", object: "model", owned_by: "anthropic" },
    },
    {
      provider_name: "openai-primary",
      provider_type: "openai",
      access: { selector: "openai-primary/gpt-4.1", default_enabled: false, effective_enabled: false },
      model: { id: "gpt-4.1", object: "model", owned_by: "openai" },
    },
  ];
  const overrides = [
    { selector: "/", user_paths: ["/team/alpha"] },
    { selector: "openai-primary/", provider_name: "openai-primary", user_paths: ["/team/openai"] },
  ];
  const groups = groupDisplayModels(display(models, []), models, overrides);
  const anthropic = groups.find((group) => group.provider_name === "anthropic-primary");
  const openai = groups.find((group) => group.provider_name === "openai-primary");

  assert.equal(anthropic.access.effective_enabled, true);
  assert.deepEqual(Array.from(anthropic.access.user_paths), ["/team/alpha"]);
  assert.equal(openai.access.effective_enabled, true);
  assert.deepEqual(Array.from(openai.access.user_paths), ["/team/openai"]);
});

test("buildModelTogglePayload disabling a real model sends a policy PUT with enabled false", () => {
  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    null,
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: true },
  );
  assert.equal(method, "PUT");
  assert.deepEqual(payload, { source: "openai/gpt-4o", enabled: false, user_paths: [] });
});

test("buildModelTogglePayload enabling a model with an existing path-less policy sends DELETE", () => {
  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "DELETE");
  assert.deepEqual(payload, { source: "openai/gpt-4o" });
});

test("buildModelTogglePayload enabling a model with restricted paths sends PUT enabled true", () => {
  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: ["/team/alpha"], enabled: false },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.deepEqual(payload, { source: "openai/gpt-4o", enabled: true, user_paths: ["/team/alpha"] });
});

test("buildModelTogglePayload preserves a configured slowdown instead of deleting the policy", () => {
  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false, slowdown: 0.5 },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.equal(payload.enabled, true);
  assert.equal(payload.slowdown, 0.5);
});

test("buildModelTogglePayload preserves an explicit zero slowdown override", () => {
  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false, slowdown: 0 },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.equal(payload.slowdown, 0);
});

test("buildAliasTogglePayload flips an alias enabled flag preserving the target", () => {
  const payload = buildAliasTogglePayload({
    name: "smart",
    target_provider: "openai",
    target_model: "gpt-4o",
    description: "chat",
    enabled: true,
    user_paths: ["/team/alpha"],
  });
  assert.deepEqual(payload, {
    source: "smart",
    target_model: "openai/gpt-4o",
    description: "chat",
    user_paths: ["/team/alpha"],
    enabled: false,
  });
});

test("buildAliasTogglePayload preserves an alias slowdown", () => {
  const payload = buildAliasTogglePayload({
    name: "slow",
    target_model: "openai/gpt-4o",
    slowdown: 1.5,
    enabled: true,
  });
  assert.equal(payload.slowdown, 1.5);
});

test("buildAliasTogglePayload preserves an explicit zero slowdown", () => {
  const payload = buildAliasTogglePayload({
    name: "fast",
    target_model: "openai/gpt-4o",
    slowdown: 0,
    enabled: true,
  });
  assert.equal(payload.slowdown, 0);
});

test("buildAliasTogglePayload round-trips every target and strategy for a cost alias", () => {
  const payload = buildAliasTogglePayload({
    name: "smart",
    targets: [
      { provider: "openai", model: "gpt-4o" },
      { provider: "groq", model: "llama", weight: 2 },
    ],
    strategy: "cost",
    enabled: true,
    user_paths: [],
  });
  // Cost balancers persist weight-less targets, matching the save path, even
  // though a stored target happened to carry a weight. An explicit provider
  // stays explicit, so the toggle never turns a pinned target into a name.
  assert.deepEqual(payload.targets, [
    { provider: "openai", model: "gpt-4o" },
    { provider: "groq", model: "llama" },
  ]);
  assert.equal(payload.strategy, "cost");
  assert.equal(payload.enabled, false);
});

test("buildAliasTogglePayload keeps per-target weights for a round-robin alias", () => {
  const payload = buildAliasTogglePayload({
    name: "smart",
    targets: [
      { provider: "openai", model: "gpt-4o" },
      { provider: "groq", model: "llama", weight: 2 },
    ],
    strategy: "round_robin",
    enabled: true,
    user_paths: [],
  });
  assert.deepEqual(payload.targets, [
    { provider: "openai", model: "gpt-4o" },
    { provider: "groq", model: "llama", weight: 2 },
  ]);
  assert.equal(payload.strategy, "round_robin");
});

test("buildAliasTogglePayload keeps a by-name target by name", () => {
  const payload = buildAliasTogglePayload({
    name: "outer",
    targets: [{ model: "team/cheap" }, { model: "openai/gpt-4o", weight: 2 }],
    strategy: "round_robin",
    enabled: true,
    user_paths: [],
  });
  assert.deepEqual(payload.targets, [
    { model: "team/cheap" },
    { model: "openai/gpt-4o", weight: 2 },
  ]);
});

test("buildAliasTogglePayload sends a single pinned target through the targets list", () => {
  const payload = buildAliasTogglePayload({
    name: "pinned",
    targets: [{ provider: "openai", model: "gpt-4o" }],
    enabled: true,
    user_paths: [],
  });
  assert.equal(payload.target_model, undefined);
  assert.deepEqual(payload.targets, [{ provider: "openai", model: "gpt-4o" }]);
});

test("save payload sends a redirect body when target_model is filled", () => {
  const { payload, isRedirect } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_model: "openai/gpt-4o",
      target_weight: 1,
      targets: [],
      strategy: "round_robin",
      user_paths: "/\n/team/alpha",
      description: " chat ",
      enabled: true,
    },
    "",
    "create",
  );
  assert.equal(isRedirect, true);
  assert.deepEqual(payload, {
    source: "smart",
    user_paths: ["/", "/team/alpha"],
    description: "chat",
    enabled: true,
    target_model: "openai/gpt-4o",
  });
});

test("save payload sends a policy body when target_model is empty", () => {
  const { payload, isRedirect } = buildVirtualModelSavePayload(
    {
      source: "openai/gpt-4o",
      target_model: "",
      target_weight: "",
      targets: [],
      strategy: "round_robin",
      user_paths: "/team/alpha",
      description: "",
      enabled: false,
    },
    "openai/gpt-4o",
    "edit",
  );
  assert.equal(isRedirect, false);
  assert.deepEqual(payload, {
    source: "openai/gpt-4o",
    user_paths: ["/team/alpha"],
    description: "",
    enabled: false,
  });
});

test("save payload distinguishes configured slowdown, explicit zero, and inherited slowdown", () => {
  const configured = buildVirtualModelSavePayload(
    { source: "slow", target_model: "openai/gpt-4o", targets: [], slowdown: 2.5, enabled: true },
    "",
    "create",
  );
  assert.equal(configured.payload.slowdown, 2.5);

  const disabled = buildVirtualModelSavePayload(
    { source: "fast", target_model: "openai/gpt-4o", targets: [], slowdown: "", enabled: true },
    "",
    "create",
  );
  assert.equal(Object.prototype.hasOwnProperty.call(disabled.payload, "slowdown"), false);

  const explicitlyDisabled = buildVirtualModelSavePayload(
    { source: "fast", target_model: "openai/gpt-4o", targets: [], slowdown: 0, enabled: true },
    "",
    "create",
  );
  assert.equal(explicitlyDisabled.payload.slowdown, 0);

  const invalid = buildVirtualModelSavePayload(
    { source: "invalid", target_model: "openai/gpt-4o", targets: [], slowdown: 10.1, enabled: true },
    "",
    "create",
  );
  assert.equal(invalid.payload.slowdown, 10.1);
});

test("slowdown is available for redirects and model policies only", () => {
  assert.equal(vmFormSupportsSlowdown({ source: "slow", target_model: "openai/gpt-4o" }), true);
  assert.equal(vmFormSupportsSlowdown({ source: "openai/gpt-4o", target_model: "" }), true);
  assert.equal(vmFormSupportsSlowdown({ source: "openai/", target_model: "" }), false);
  assert.equal(vmFormSupportsSlowdown({ source: "/", target_model: "" }), false);
});

test("save payload carries old_source only when an edit renames the Source", () => {
  const renamed = buildVirtualModelSavePayload(
    { source: "smarter", target_model: "openai/gpt-4o", targets: [], enabled: true },
    "smart",
    "edit",
  );
  assert.equal(renamed.isRename, true);
  assert.equal(renamed.payload.old_source, "smart");

  const kept = buildVirtualModelSavePayload(
    { source: "smart", target_model: "openai/gpt-4o", targets: [], enabled: true },
    "smart",
    "edit",
  );
  assert.equal(kept.isRename, false);
  assert.equal(Object.prototype.hasOwnProperty.call(kept.payload, "old_source"), false);

  // Case-only renames are renames too: sources are case-sensitive backend keys.
  const caseOnly = buildVirtualModelSavePayload(
    { source: "smart", target_model: "openai/gpt-4o", targets: [], enabled: true },
    "Smart",
    "edit",
  );
  assert.equal(caseOnly.isRename, true);
  assert.equal(caseOnly.payload.old_source, "Smart");
});

test("save payload sends targets and strategy for load balancing", () => {
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_model: "openai/gpt-4o",
      targets: [{ model: "groq/llama", weight: 2 }],
      strategy: "round_robin",
      user_paths: "",
      description: "",
      enabled: true,
    },
    "",
    "create",
  );
  assert.equal(Object.prototype.hasOwnProperty.call(payload, "target_model"), false);
  assert.deepEqual(payload.targets, [{ model: "openai/gpt-4o" }, { model: "groq/llama", weight: 2 }]);
  assert.equal(payload.strategy, "round_robin");
});

test("save payload drops per-target weights for the cost strategy", () => {
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_model: "openai/gpt-4o",
      target_weight: 1,
      targets: [{ model: "groq/llama", weight: 2 }],
      strategy: "cost",
      user_paths: "",
      description: "",
      enabled: true,
    },
    "",
    "create",
  );
  // Cost routes to the cheapest target, so weights carry no meaning and are
  // stripped rather than persisted as dead data.
  assert.deepEqual(payload.targets, [{ model: "openai/gpt-4o" }, { model: "groq/llama" }]);
  assert.equal(payload.strategy, "cost");
});

test("save payload keeps declared order and drops weights for the failover strategy", () => {
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "resilient",
      target_model: "openai/gpt-4o",
      target_weight: 3,
      targets: [{ model: "groq/llama", weight: 1 }],
      strategy: "failover",
      user_paths: "",
      description: "",
      enabled: true,
    },
    "",
    "create",
  );
  assert.deepEqual(payload.targets, [{ model: "openai/gpt-4o" }, { model: "groq/llama" }]);
  assert.equal(payload.strategy, "failover");
});

test("editing a weighted redirect preserves the primary target weight", () => {
  const { primaryProvider, primaryModel, primaryWeight, extraTargets } =
    aliasFormTargets({
      name: "smart",
      strategy: "round_robin",
      enabled: true,
      targets: [
        { provider: "openai", model: "gpt-4o", weight: 3 },
        { provider: "groq", model: "llama", weight: 1 },
      ],
    });
  assert.equal(primaryProvider, "openai");
  assert.equal(primaryModel, "openai/gpt-4o");
  assert.equal(primaryWeight, 3);

  const { payload } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_provider: primaryProvider,
      target_model: primaryModel,
      target_weight: primaryWeight,
      targets: extraTargets,
      strategy: "round_robin",
      enabled: true,
    },
    "smart",
    "edit",
  );
  // The explicit providers the row was stored with survive the round trip.
  assert.deepEqual(payload.targets, [
    { provider: "openai", model: "gpt-4o", weight: 3 },
    { provider: "groq", model: "llama", weight: 1 },
  ]);
  assert.equal(payload.strategy, "round_robin");
});

test("picking another target in the editor drops the stored provider pin", () => {
  // VmTargetRow clears `provider` on selection; the payload then sends the
  // chosen name as written, so it may reach a virtual model of that name.
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_provider: "",
      target_model: "team/cheap",
      target_weight: 1,
      targets: [{ provider: "groq", model: "groq/llama", weight: 1 }],
      strategy: "round_robin",
      enabled: true,
    },
    "smart",
    "edit",
  );
  assert.deepEqual(payload.targets, [
    { model: "team/cheap", weight: 1 },
    { provider: "groq", model: "llama", weight: 1 },
  ]);
});

test("a single pinned target is saved through the targets list", () => {
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "pinned",
      target_provider: "openai",
      target_model: "openai/gpt-4o",
      target_weight: 1,
      targets: [],
      enabled: true,
    },
    "pinned",
    "edit",
  );
  assert.equal(payload.target_model, undefined);
  assert.deepEqual(payload.targets, [{ provider: "openai", model: "gpt-4o" }]);
});

test("editing a redirect preserves a provider prefix on a multi-slash model name", () => {
  // The provider is "groq" and the model name itself contains slashes. The
  // editor must rejoin them, not drop the provider because the model has a "/".
  const { primaryModel, extraTargets } = aliasFormTargets({
    name: "oss",
    strategy: "round_robin",
    enabled: true,
    targets: [
      { provider: "groq", model: "openai/gpt-oss-120b" },
      { provider: "openrouter", model: "openai/gpt-4o" },
    ],
  });
  assert.equal(primaryModel, "groq/openai/gpt-oss-120b");
  // Stored targets without an explicit weight surface the neutral default of 1,
  // and without a reasoning effort an empty one.
  assert.deepEqual(extraTargets, [
    { provider: "openrouter", model: "openrouter/openai/gpt-4o", weight: 1, reasoning_effort: "" },
  ]);

  const { payload } = buildVirtualModelSavePayload(
    {
      source: "oss",
      target_provider: "groq",
      target_model: primaryModel,
      target_weight: 1,
      targets: extraTargets,
      strategy: "round_robin",
      enabled: true,
    },
    "oss",
    "edit",
  );
  // Only the provider's own prefix is split back off; the model's slashes stay.
  assert.deepEqual(payload.targets, [
    { provider: "groq", model: "openai/gpt-oss-120b", weight: 1 },
    { provider: "openrouter", model: "openai/gpt-4o", weight: 1 },
  ]);
});

test("vmFormHasPrimaryTarget hides the primary remove button until a model is set", () => {
  const form = defaultVirtualModelForm();
  form.target_model = "";
  assert.equal(vmFormHasPrimaryTarget(form), false);
  form.target_model = "   ";
  assert.equal(vmFormHasPrimaryTarget(form), false);
  form.target_model = "openai/gpt-4o";
  assert.equal(vmFormHasPrimaryTarget(form), true);
});

test("removePrimaryTarget promotes the next target into the primary slot", () => {
  const form = defaultVirtualModelForm();
  form.target_model = "openai/gpt-4o";
  form.target_weight = 3;
  form.targets = [
    { model: "groq/llama", weight: 2 },
    { model: "anthropic/claude-fable-5", weight: 1 },
  ];

  removePrimaryTarget(form);

  // The first additional target moves up; the rest shift down by one.
  assert.equal(form.target_model, "groq/llama");
  assert.equal(form.target_weight, 2);
  assert.deepEqual(form.targets, [{ model: "anthropic/claude-fable-5", weight: 1 }]);
});

test("removePrimaryTarget clears the primary when it is the only target", () => {
  const form = defaultVirtualModelForm();
  form.target_model = "openai/gpt-4o";
  form.target_weight = 5;
  form.targets = [];

  removePrimaryTarget(form);

  // No targets left: the redirect collapses toward an access policy.
  assert.equal(form.target_model, "");
  assert.equal(form.target_weight, 1);
  assert.equal(vmFormIsRedirect(form), false);
});

test("strategy is always shown; weights and the failover option follow targets and strategy", () => {
  // Single target: nothing balances yet, so the strategy carries a hint.
  let form = { target_model: "openai/gpt-4o", targets: [], strategy: "round_robin" };
  assert.equal(vmFormStrategyPending(form), true);
  assert.equal(vmFormShowWeights(form), false);

  // Two targets under round-robin: weights are meaningful.
  form = {
    target_model: "openai/gpt-4o",
    targets: [{ model: "groq/llama", weight: "" }],
    strategy: "round_robin",
  };
  assert.equal(vmFormStrategyPending(form), false);
  assert.equal(vmFormShowWeights(form), true);
  assert.equal(vmFormShowFailoverOption(form), true);

  // Cost: weights disappear, the failover option stays.
  form.strategy = "cost";
  assert.equal(vmFormShowWeights(form), false);
  assert.equal(vmFormShowFailoverOption(form), true);

  // Failover is a priority list: no weights and no failover opt-out (it
  // always fails over). Session keeping stays: it holds a session on the
  // fallback that served it.
  form.strategy = "failover";
  assert.equal(vmFormShowWeights(form), false);
  assert.equal(vmFormShowFailoverOption(form), false);

  // A blank second row already counts as a second target for the hint.
  const blank = defaultVirtualModelForm();
  blank.targets = [{ model: "", weight: 1 }];
  assert.equal(vmFormStrategyPending(blank), false);
});

test("session keeping is offered for every strategy, failover included", () => {
  // Under failover it keeps a session on the fallback that served it, so the
  // checkbox must not sit inside any conditional block of the editor.
  const source = readFileSync(
    fileURLToPath(new URL("../src/pages/models/VirtualModelEditor.svelte", import.meta.url)),
    "utf8",
  );
  const at = source.indexOf("bind:checked={vm.vmForm.session_affinity}");
  assert.ok(at > 0, "editor renders the session keeping checkbox");
  const before = source.slice(0, at);
  const opened = (before.match(/\{#if /g) || []).length;
  const closed = (before.match(/\{\/if\}/g) || []).length;
  assert.equal(opened, closed, "session keeping checkbox is not conditional");
});

test("vmRoutingSummary spells out the effect on the source, warning when a real model is replaced", () => {
  const form = (source, target_model, targets, strategy) => ({
    ...defaultVirtualModelForm(),
    source,
    target_model,
    targets: targets.map((model) => ({ model, weight: 1 })),
    strategy,
  });
  const me = "openai/gpt-4o";

  // Real model kept as its own first target: a safety net, never a warning.
  let s = vmRoutingSummary(form(me, me, ["azure/gpt-4o", "gemini/g"], "failover"), true);
  assert.equal(s.text, "Requests for openai/gpt-4o are served by openai/gpt-4o; if it fails, by azure/gpt-4o → gemini/g.");
  assert.equal(s.replaces, false);
  s = vmRoutingSummary(form(me, me, ["azure/gpt-4o"], "round_robin"), true);
  assert.equal(s.text, "Requests for openai/gpt-4o are balanced across openai/gpt-4o and azure/gpt-4o (Round-robin).");
  assert.equal(s.replaces, false);
  // Only itself: a plain policy, nothing to say.
  assert.equal(vmRoutingSummary(form(me, me, [], "failover"), true).text, "");

  // Real model missing from its own targets: replaced, and flagged.
  s = vmRoutingSummary(form(me, "azure/gpt-4o", [], "failover"), true);
  assert.equal(s.text, "Requests are routed to azure/gpt-4o. Add openai/gpt-4o as a target if you don't want to shadow the source model.");
  assert.equal(s.replaces, true);
  s = vmRoutingSummary(form(me, "azure/gpt-4o", ["gemini/g"], "failover"), true);
  assert.equal(s.text, "Requests are routed to azure/gpt-4o; if it fails, to gemini/g. Add openai/gpt-4o as a target if you don't want to shadow the source model.");
  assert.equal(s.replaces, true);
  s = vmRoutingSummary(form(me, "azure/gpt-4o", ["gemini/g"], "cost"), true);
  assert.equal(s.replaces, true);

  // Named virtual models: plain wording, never a warning.
  s = vmRoutingSummary(form("smart", "openai/gpt-4o", ["groq/llama"], "failover"), false);
  assert.equal(s.text, "Requests for smart go to openai/gpt-4o; if it fails, to groq/llama.");
  assert.equal(s.replaces, false);
  assert.equal(vmRoutingSummary(form("smart", "openai/gpt-4o", [], "round_robin"), false).text, "Requests for smart go to openai/gpt-4o.");
  assert.equal(vmRoutingSummary(form("smart", "", [], "round_robin"), false).text, "");
});

test("managed rows are read-only: rowIsManaged and can-remove predicates", () => {
  assert.equal(rowIsManaged({ is_alias: true, alias: { name: "smart", managed: true } }), true);
  assert.equal(aliasRowCanRemove({ is_alias: true, alias: { name: "smart", managed: true } }), false);
  assert.equal(
    rowIsManaged({ is_alias: false, masking_alias: { name: "gpt-4o", managed: true } }),
    true,
  );
  assert.equal(
    rowRedirectCanRemove({ is_alias: false, masking_alias: { name: "gpt-4o", managed: true } }),
    false,
  );
  assert.equal(
    rowIsManaged({
      is_alias: false,
      access: { override: { selector: "openai/gpt-4o", managed: true } },
    }),
    true,
  );
  assert.equal(rowIsManaged({ is_alias: false, access: { override: { managed: false } } }), false);
});

test("render batching advances in paint-separated steps (50 / 100 / 130)", () => {
  const total = 130;
  let step = initialRenderStep(50, total);
  assert.deepEqual(step, { limit: 50, rendering: true });

  step = computeRenderStep(step.limit, 50, total);
  assert.deepEqual(step, { limit: 100, rendering: true });

  step = computeRenderStep(step.limit, 50, total);
  assert.deepEqual(step, { limit: 130, rendering: false });

  // A catalog smaller than one batch renders fully with no follow-up batch.
  assert.deepEqual(initialRenderStep(75, 10), { limit: 10, rendering: false });
});

test("strategyOptions serves the deployment's strategies with labels", () => {
  const extStrategies = {
    custom_engine: { label: "Custom Engine (extension-provided)" },
  };
  const options = strategyOptions(
    ["round_robin", "cost", "custom_engine"],
    "round_robin",
    extStrategies,
  );
  assert.deepEqual(
    options.map((option) => option.value),
    ["round_robin", "cost", "custom_engine"],
  );
  for (const option of options) {
    assert.notEqual(option.label, option.value, `expected a human label for ${option.value}`);
  }
});

test("strategyOptions keeps the edited value selectable when unsupported", () => {
  const options = strategyOptions(["round_robin", "cost"], "custom_engine");
  assert.deepEqual(
    options.map((option) => option.value),
    ["round_robin", "cost", "custom_engine"],
  );
});

test("strategyOptions labels unknown strategies with their raw value", () => {
  const options = strategyOptions(["round_robin"], "experimental");
  assert.deepEqual(options[1], { value: "experimental", label: "experimental" });
});

test("failover is on by default and only the opt-out reaches the server", () => {
  const form = defaultVirtualModelForm();
  form.source = "smart";
  form.target_model = "openai/gpt-4o";
  form.targets = [{ model: "groq/llama", weight: 1 }];
  assert.equal(form.failover, true);

  let { payload } = buildVirtualModelSavePayload(form, "", "create");
  assert.equal("failover" in payload, false);

  form.failover = false;
  ({ payload } = buildVirtualModelSavePayload(form, "", "create"));
  assert.equal(payload.failover, false);

  // Toggling an alias keeps the opt-out so it never silently re-enables.
  const toggle = buildAliasTogglePayload({
    name: "smart",
    targets: [
      { provider: "openai", model: "gpt-4o" },
      { provider: "groq", model: "llama" },
    ],
    strategy: "round_robin",
    failover: false,
    enabled: true,
    user_paths: [],
  });
  assert.equal(toggle.failover, false);
});

test("virtualModelTargetOptions lists catalog models and other virtual models", () => {
  const models = [
    { selector: "openai/gpt-4o", provider_name: "openai", model: { id: "gpt-4o" } },
    { selector: "groq/llama", provider_name: "groq", model: { id: "llama" } },
    { selector: "openai/gpt-4o", provider_name: "openai", model: { id: "gpt-4o" } },
  ];
  const aliases = [{ name: "cheap" }, { name: "smart" }, { name: "" }];
  // Editing a real model lists it first as "this model".
  assert.deepEqual(
    virtualModelTargetOptions(models, aliases, "groq/llama").slice(0, 2).map((o) => [o.value, o.description]),
    [
      ["groq/llama", "This model"],
      ["openai/gpt-4o", "openai"],
    ],
  );
  const options = virtualModelTargetOptions(models, aliases, "smart");
  assert.deepEqual(
    options.map((option) => [option.value, option.description]),
    [
      ["openai/gpt-4o", "openai"],
      ["groq/llama", "groq"],
      ["cheap", "Virtual model"],
    ],
    "duplicates collapse, the edited redirect is excluded, blanks are dropped",
  );
  assert.deepEqual(virtualModelTargetOptions(null, null, ""), []);
});

test("a real model pinned as its own only target saves as a policy, with a fallback as a failover redirect", () => {
  const form = defaultVirtualModelForm();
  form.source = "openai/gpt-4o";
  form.target_model = "openai/gpt-4o";
  form.strategy = "failover";
  assert.equal(vmFormSelfOnly(form), true);
  assert.equal(vmFormIsRedirect(form), false);
  let { payload } = buildVirtualModelSavePayload(form, "openai/gpt-4o", "edit");
  assert.equal("targets" in payload, false);
  assert.equal("target_model" in payload, false);

  form.targets = [{ model: "azure/gpt-4o", weight: 1 }];
  assert.equal(vmFormSelfOnly(form), false);
  assert.equal(vmFormIsRedirect(form), true);
  ({ payload } = buildVirtualModelSavePayload(form, "openai/gpt-4o", "edit"));
  assert.deepEqual(payload.targets, [{ model: "openai/gpt-4o" }, { model: "azure/gpt-4o" }]);
  assert.equal(payload.strategy, "failover");
});

test("maskingRoutingKind tells failover, balancing, and true redirects apart", () => {
  const self = { provider: "openai", model: "gpt-4o" };
  const azure = { provider: "azure", model: "gpt-4o" };
  const gemini = { provider: "gemini", model: "gemini-2.5-pro" };
  const over = (targets, extra = {}) => ({ name: "openai/gpt-4o", targets, ...extra });

  // Failover strategy with the model first: a safety net, listed in order.
  const failover = over([self, azure, gemini], { strategy: "failover" });
  assert.equal(maskingRoutingKind(failover), "failover");
  assert.equal(maskingRoutingLabel(failover, "failover"), "azure/gpt-4o → gemini/gemini-2.5-pro");
  assert.equal(maskingFailsOver(failover), true);
  // Failover switched off globally: it only ever serves itself.
  assert.equal(maskingRoutingKind(failover, false), "balanced");
  assert.equal(maskingFailsOver(failover, false), false);
  // The model listed after another one is replaced as the primary.
  assert.equal(maskingRoutingKind(over([azure, self], { strategy: "failover" })), "redirect");

  // Round-robin including the model: balanced; the flag decides retries.
  const balanced = over([self, azure], { strategy: "round_robin" });
  assert.equal(maskingRoutingKind(balanced), "balanced");
  assert.equal(maskingRoutingLabel(balanced, "balanced"), "azure/gpt-4o · Round-robin");
  assert.equal(maskingFailsOver(balanced), true);
  assert.equal(maskingFailsOver(over([self, azure], { strategy: "round_robin", failover: false })), false);

  // Not a target at all: a real redirect, single or balanced.
  assert.equal(maskingRoutingKind(over([azure])), "redirect");
  assert.equal(maskingRoutingLabel(over([azure]), "redirect"), "azure/gpt-4o");
  assert.equal(maskingRoutingKind(over([azure, gemini], { strategy: "cost" })), "redirect");
  // Plain single-target alias fields are honoured too.
  assert.equal(maskingRoutingKind({ name: "openai/gpt-4o", target_provider: "azure", target_model: "gpt-4o" }), "redirect");
});

test("rowAnchorID keeps distinct alias names on distinct DOM ids", () => {
  const id = (name) => rowAnchorID({ is_alias: true, alias: { name } });
  assert.notEqual(id("foo/bar"), id("foo-bar"));
  assert.match(id("team/cheap"), /^alias-row-[A-Za-z0-9%._~-]+$/);
  assert.equal(rowAnchorID({ is_alias: false, alias: { name: "x" } }), "");
});

// ─── Plugin routing strategies ───

import {
  parseStrategyDropdownValue,
  strategyDropdownValue,
  strategyLabel,
} from "../src/pages/models/routing.js";

test("strategyOptions lists plugin:<name> entries labelled by plugin name, keeping case", () => {
  const options = strategyOptions(["round_robin", "plugin:latency-Aware"], "plugin:latency-Aware");
  assert.deepEqual(
    options.map((option) => option.value),
    ["round_robin", "plugin:latency-Aware"],
  );
  assert.equal(options[1].label, "latency-Aware (routing plugin)");

  // An existing plugin VM whose plugin is no longer loaded stays selectable.
  const stale = strategyOptions(["round_robin"], "plugin:gone");
  assert.deepEqual(stale[1], { value: "plugin:gone", label: "gone (routing plugin)" });
});

test("strategy dropdown values map to and from strategy/strategy_plugin", () => {
  assert.equal(strategyDropdownValue("plugin", "latency-aware"), "plugin:latency-aware");
  assert.equal(strategyDropdownValue("cost", ""), "cost");
  assert.deepEqual(parseStrategyDropdownValue("plugin:latency-aware"), {
    strategy: "plugin",
    strategy_plugin: "latency-aware",
  });
  assert.deepEqual(parseStrategyDropdownValue("round_robin"), {
    strategy: "round_robin",
    strategy_plugin: "",
  });
  assert.equal(strategyLabel("plugin", "latency-aware"), "latency-aware");
  assert.equal(strategyLabel("plugin"), "Plugin");
});

test("save payload carries strategy_plugin and strategy_config for a plugin strategy", () => {
  const form = {
    ...defaultVirtualModelForm(),
    source: "smart",
    target_model: "openai/gpt-4o",
    targets: [{ model: "groq/llama", weight: 2 }],
    strategy: "plugin",
    strategy_plugin: "latency-aware",
    strategy_config: { p95_window: "5m" },
  };
  const { payload } = buildVirtualModelSavePayload(form, "", "create");
  assert.equal(payload.strategy, "plugin");
  assert.equal(payload.strategy_plugin, "latency-aware");
  assert.deepEqual(payload.strategy_config, { p95_window: "5m" });
  // Plugins decide what weights mean, so they are kept.
  assert.deepEqual(payload.targets, [
    { model: "openai/gpt-4o", weight: 1 },
    { model: "groq/llama", weight: 2 },
  ]);

  // An empty config is omitted; a non-plugin strategy sends no plugin fields.
  const bare = buildVirtualModelSavePayload(
    { ...form, strategy_config: {} },
    "",
    "create",
  ).payload;
  assert.equal("strategy_config" in bare, false);
  const cost = buildVirtualModelSavePayload({ ...form, strategy: "cost" }, "", "create").payload;
  assert.equal("strategy_plugin" in cost, false);
});

test("redirect views and toggle payloads round-trip plugin strategy fields", () => {
  const alias = mapRedirectView({
    source: "smart",
    kind: "redirect",
    targets: [
      { provider: "openai", model: "gpt-4o" },
      { provider: "groq", model: "llama" },
    ],
    strategy: "plugin",
    strategy_plugin: "latency-aware",
    strategy_config: { p95_window: "5m" },
    enabled: true,
    valid: true,
  });
  assert.equal(alias.strategy_plugin, "latency-aware");
  assert.deepEqual(alias.strategy_config, { p95_window: "5m" });
  assert.equal(aliasTargetLabel(alias), "openai/gpt-4o, groq/llama · latency-aware");

  const payload = buildAliasTogglePayload(alias);
  assert.equal(payload.strategy, "plugin");
  assert.equal(payload.strategy_plugin, "latency-aware");
  assert.deepEqual(payload.strategy_config, { p95_window: "5m" });

  const plain = mapRedirectView({ source: "x", kind: "redirect", targets: [], strategy: "cost" });
  assert.equal(plain.strategy_plugin, "");
  assert.deepEqual(plain.strategy_config, {});
});

test("reasoning effort override round-trips through views and payloads", () => {
  const { aliases, policies } = splitVirtualModelViews([
    { source: "smart", kind: "redirect", targets: [{ model: "openai/gpt-4o" }], enabled: true, reasoning_effort: "medium" },
    { source: "openai/gpt-4o", kind: "policy", enabled: true, reasoning_effort: "low" },
  ]);
  assert.equal(aliases[0].reasoning_effort, "medium");
  assert.equal(policies[0].reasoning_effort, "low");

  assert.equal(buildAliasTogglePayload(aliases[0]).reasoning_effort, "medium");

  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: true, reasoning_effort: "low" },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.equal(payload.reasoning_effort, "low");

  const forced = buildVirtualModelSavePayload(
    { source: "smart", target_model: "openai/gpt-4o", targets: [], reasoning_effort: "high", enabled: true },
    "",
    "create",
  );
  assert.equal(forced.payload.reasoning_effort, "high");

  const inherited = buildVirtualModelSavePayload(
    { source: "smart", target_model: "openai/gpt-4o", targets: [], reasoning_effort: "", enabled: true },
    "",
    "create",
  );
  assert.equal(Object.prototype.hasOwnProperty.call(inherited.payload, "reasoning_effort"), false);
});

test("per-target reasoning effort round-trips through views, the form, and payloads", () => {
  const alias = mapRedirectView({
    source: "faq-reply-bot",
    kind: "redirect",
    strategy: "failover",
    enabled: true,
    targets: [
      { model: "deepseek/deepseek-chat", reasoning_effort: "high" },
      { provider: "openai", model: "gpt-4o", reasoning_effort: "low" },
      { model: "groq/llama" },
    ],
  });
  assert.deepEqual(alias.targets, [
    { provider: "", model: "deepseek/deepseek-chat", reasoning_effort: "high" },
    { provider: "openai", model: "gpt-4o", reasoning_effort: "low" },
    { provider: "", model: "groq/llama" },
  ]);

  // Toggling the alias keeps every target's effort; failover drops weights only.
  const stored = [
    { model: "deepseek/deepseek-chat", reasoning_effort: "high" },
    { provider: "openai", model: "gpt-4o", reasoning_effort: "low" },
    { model: "groq/llama" },
  ];
  assert.deepEqual(buildAliasTogglePayload(alias).targets, stored);

  const { primaryModel, primaryReasoningEffort, extraTargets } = aliasFormTargets(alias);
  assert.equal(primaryReasoningEffort, "high");
  assert.deepEqual(
    extraTargets.map((target) => target.reasoning_effort),
    ["low", ""],
  );

  const form = {
    ...defaultVirtualModelForm(),
    source: "faq-reply-bot",
    target_model: primaryModel,
    target_reasoning_effort: primaryReasoningEffort,
    targets: extraTargets,
    strategy: "failover",
  };
  assert.deepEqual(buildVirtualModelSavePayload(form, "faq-reply-bot", "edit").payload.targets, stored);

  // Removing the first target promotes the next one together with its effort.
  removePrimaryTarget(form);
  assert.equal(form.target_model, "openai/gpt-4o");
  assert.equal(form.target_reasoning_effort, "low");
});

test("a single target with a reasoning effort is saved through the targets list", () => {
  const { payload } = buildVirtualModelSavePayload(
    { ...defaultVirtualModelForm(), source: "smart", target_model: "openai/gpt-4o", target_reasoning_effort: "high" },
    "",
    "create",
  );
  assert.deepEqual(payload.targets, [{ model: "openai/gpt-4o", reasoning_effort: "high" }]);
  assert.equal(Object.prototype.hasOwnProperty.call(payload, "target_model"), false);

  const toggled = buildAliasTogglePayload({
    name: "smart",
    enabled: true,
    targets: [{ provider: "", model: "openai/gpt-4o", reasoning_effort: "high" }],
  });
  assert.deepEqual(toggled.targets, [{ model: "openai/gpt-4o", reasoning_effort: "high" }]);
});

test("removing the last fallback of a real model keeps its target effort as the policy's", () => {
  const form = {
    ...defaultVirtualModelForm(),
    source: "openai/gpt-4o",
    target_model: "openai/gpt-4o",
    target_reasoning_effort: "high",
    reasoning_effort: "low",
    targets: [{ model: "groq/llama", weight: 1, reasoning_effort: "medium" }],
    strategy: "failover",
  };
  form.targets = [];

  const { payload, isRedirect } = buildVirtualModelSavePayload(form, "openai/gpt-4o", "edit");
  assert.equal(isRedirect, false);
  assert.equal(Object.prototype.hasOwnProperty.call(payload, "targets"), false);
  // The effort still shown on the remaining row wins, as it did in the redirect.
  assert.equal(payload.reasoning_effort, "high");

  form.target_reasoning_effort = "";
  assert.equal(buildVirtualModelSavePayload(form, "openai/gpt-4o", "edit").payload.reasoning_effort, "low");
});

test("the per-target effort shows with several targets or when a row already sets one", () => {
  const form = defaultVirtualModelForm();
  form.target_model = "openai/gpt-4o";
  assert.equal(vmFormShowTargetEffort(form, ""), false);
  assert.equal(vmFormShowTargetEffort(form, "high"), true);

  form.targets = [{ model: "", weight: 1 }];
  assert.equal(vmFormShowTargetEffort(form, ""), true);
});

test("the target column labels show exactly when the rows show their controls", () => {
  const cases = [
    {
      name: "plain alias",
      form: { target_model: "openai/gpt-4o", targets: [], strategy: "round_robin" },
      want: { effort: false, weight: false },
    },
    {
      name: "single target that already sets an effort",
      form: { target_model: "openai/gpt-4o", target_reasoning_effort: "high", targets: [], strategy: "round_robin" },
      want: { effort: true, weight: false },
    },
    {
      name: "several targets under round-robin",
      form: { target_model: "openai/gpt-4o", targets: [{ model: "groq/llama", weight: 1 }], strategy: "round_robin" },
      want: { effort: true, weight: true },
    },
    {
      name: "several targets under failover",
      form: { target_model: "openai/gpt-4o", targets: [{ model: "groq/llama" }], strategy: "failover" },
      want: { effort: true, weight: false },
    },
    {
      name: "empty first row with a second row",
      form: { target_model: "", targets: [{ model: "", weight: 1 }], strategy: "round_robin" },
      want: { effort: true, weight: true },
    },
  ];
  for (const { name, form, want } of cases) {
    const columns = vmFormTargetColumns(form);
    assert.deepEqual(columns, want, name);
    // The effort label shows when at least one row shows its dropdown.
    const efforts = [form.target_reasoning_effort, ...form.targets.map((target) => target.reasoning_effort)];
    assert.equal(efforts.some((effort) => vmFormShowTargetEffort(form, effort || "")), columns.effort, name);
  }
});

test("a hidden model's substring hit does not hide a shown model's fuzzy match", () => {
  const rows = [
    { display_name: "zz-provider-hit", access: { effective_enabled: false } },
    { display_name: "p-r-o-vi-d-e-r", access: { effective_enabled: true } },
  ];
  const shown = filterDisplayModels(
    filterDisplayModelsByStatus(rows, "enabled"),
    "provider",
  );
  assert.deepEqual(shown.map((row) => row.display_name), ["p-r-o-vi-d-e-r"]);
});

test("buildVirtualModelSavePayload sends non-empty params and default_params as parsed objects", () => {
  const { payload } = buildVirtualModelSavePayload(
    {
      source: "smart",
      target_model: "openai/gpt-4o",
      targets: [],
      params: '{\n  "temperature": 0.2,\n  "top_k": null\n}',
      default_params: '{"top_p": 0.9, "chat_template_kwargs": {"thinking": true}}',
      enabled: true,
    },
    "",
    "create",
  );
  assert.deepEqual(payload.params, { temperature: 0.2, top_k: null });
  assert.deepEqual(payload.default_params, {
    top_p: 0.9,
    chat_template_kwargs: { thinking: true },
  });
});

test("buildVirtualModelSavePayload omits empty, whitespace, empty-object and malformed params", () => {
  for (const text of ["", "   \n\t", "{}", "{ }", "not json", "[1]", '"s"']) {
    const { payload } = buildVirtualModelSavePayload(
      {
        source: "smart",
        target_model: "openai/gpt-4o",
        targets: [],
        params: text,
        default_params: text,
        enabled: true,
      },
      "",
      "create",
    );
    assert.equal(Object.prototype.hasOwnProperty.call(payload, "params"), false, JSON.stringify(text));
    assert.equal(Object.prototype.hasOwnProperty.call(payload, "default_params"), false, JSON.stringify(text));
  }
});

test("parseParamsJSON and vmFormParamsValid accept blank or object text and reject the rest", () => {
  assert.deepEqual(parseParamsJSON(""), {});
  assert.deepEqual(parseParamsJSON("  "), {});
  assert.deepEqual(parseParamsJSON(undefined), {});
  assert.deepEqual(parseParamsJSON('{"temperature": 1}'), { temperature: 1 });
  assert.equal(parseParamsJSON("{"), null);
  assert.equal(parseParamsJSON("[]"), null);
  assert.equal(parseParamsJSON("null"), null);
  assert.equal(parseParamsJSON("42"), null);
  assert.equal(vmFormParamsValid({ params: "", default_params: "{}" }), true);
  assert.equal(vmFormParamsValid({ params: "{", default_params: "" }), false);
  assert.equal(vmFormParamsValid({ params: "", default_params: "oops" }), false);
});

test("formatParamsJSON pretty-prints a map with a 2-space indent and is empty when absent", () => {
  assert.equal(formatParamsJSON({ temperature: 0.2, nested: { a: 1 } }), '{\n  "temperature": 0.2,\n  "nested": {\n    "a": 1\n  }\n}');
  assert.equal(formatParamsJSON({}), "");
  assert.equal(formatParamsJSON(undefined), "");
  assert.equal(formatParamsJSON(null), "");
  assert.equal(formatParamsJSON([1]), "");
  assert.equal(defaultVirtualModelForm().params, "");
  assert.equal(defaultVirtualModelForm().default_params, "");
});

test("params and default_params round-trip through views and toggle payloads", () => {
  const { aliases, policies } = splitVirtualModelViews([
    {
      source: "smart",
      kind: "redirect",
      targets: [{ model: "openai/gpt-4o" }],
      enabled: true,
      params: { temperature: 0.2 },
      default_params: { top_p: 0.9 },
    },
    { source: "openai/gpt-4o", kind: "policy", enabled: true, params: { min_p: 0.1 } },
    { source: "plain", kind: "redirect", targets: [{ model: "openai/gpt-4o" }], enabled: true },
  ]);
  assert.deepEqual(aliases[0].params, { temperature: 0.2 });
  assert.deepEqual(aliases[0].default_params, { top_p: 0.9 });
  assert.deepEqual(policies[0].params, { min_p: 0.1 });
  assert.deepEqual(policies[0].default_params, {});
  assert.deepEqual(aliases[1].params, {});

  const aliasToggle = buildAliasTogglePayload(aliases[0]);
  assert.deepEqual(aliasToggle.params, { temperature: 0.2 });
  assert.deepEqual(aliasToggle.default_params, { top_p: 0.9 });
  const plainToggle = buildAliasTogglePayload(aliases[1]);
  assert.equal(Object.prototype.hasOwnProperty.call(plainToggle, "params"), false);
  assert.equal(Object.prototype.hasOwnProperty.call(plainToggle, "default_params"), false);

  // A policy whose only content is a parameter map must be kept on
  // re-enable, not deleted as if it were path-less and empty.
  const enable = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false, default_params: { top_p: 0.9 } },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(enable.method, "PUT");
  assert.equal(enable.payload.enabled, true);
  assert.deepEqual(enable.payload.default_params, { top_p: 0.9 });
  assert.equal(Object.prototype.hasOwnProperty.call(enable.payload, "params"), false);

  const disable = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: true, params: { min_p: 0.1 } },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: true },
  );
  assert.equal(disable.method, "PUT");
  assert.equal(disable.payload.enabled, false);
  assert.deepEqual(disable.payload.params, { min_p: 0.1 });
});

test("buildDisplayModels matches a virtual model to a row by its exact, case-sensitive name", () => {
  // The gateway resolves redirect sources by exact trimmed name, so
  // "OPENAI/gpt-5" never answers requests for "openai/gpt-5".
  const models = [
    {
      provider_name: "openai",
      provider_type: "openai",
      selector: "openai/gpt-5",
      model: { id: "gpt-5", object: "model" },
    },
  ];
  const aliases = [
    {
      name: "OPENAI/gpt-5",
      target_provider: "openai",
      target_model: "gpt-5",
      enabled: true,
      valid: true,
    },
  ];
  const rows = display(models, aliases);

  const modelRow = rows.find((row) => row.key === "model:openai/gpt-5");
  const aliasRow = rows.find((row) => row.key === "alias:OPENAI/gpt-5");
  assert.equal(modelRow.masking_alias, null);
  assert.ok(aliasRow, "the differently cased virtual model keeps its own row");

  const exact = display(models, [{ ...aliases[0], name: " openai/gpt-5 " }]);
  const exactRow = exact.find((row) => row.key === "model:openai/gpt-5");
  assert.equal(exactRow.masking_alias.name, " openai/gpt-5 ");
  assert.equal(exact.filter((row) => row.is_alias).length, 0);
});

test("parseTimeoutSeconds accepts blank or whole seconds from 1 to 86400", () => {
  const cases = [
    { input: "", want: null },
    { input: null, want: null },
    { input: undefined, want: null },
    { input: "  ", want: null },
    { input: 1, want: 1 },
    { input: "30", want: 30 },
    { input: 86400, want: 86400 },
    { input: 0, want: NaN },
    { input: -5, want: NaN },
    { input: 86401, want: NaN },
    { input: 1.5, want: NaN },
    { input: "abc", want: NaN },
  ];
  for (const { input, want } of cases) {
    assert.equal(parseTimeoutSeconds(input), want, `input ${JSON.stringify(input)}`);
  }
});

test("default form leaves timeouts empty so they inherit", () => {
  const form = defaultVirtualModelForm();
  assert.equal(form.timeout, "");
  assert.equal(form.response_header_timeout, "");
});

test("save payload carries timeouts only when set", () => {
  const configured = buildVirtualModelSavePayload(
    {
      source: "extract",
      target_model: "openai/gpt-4o",
      targets: [],
      timeout: 600,
      response_header_timeout: "120",
      enabled: true,
    },
    "",
    "create",
  );
  assert.equal(configured.payload.timeout, 600);
  assert.equal(configured.payload.response_header_timeout, 120);

  const inherited = buildVirtualModelSavePayload(
    {
      source: "extract",
      target_model: "openai/gpt-4o",
      targets: [],
      timeout: "",
      response_header_timeout: null,
      enabled: true,
    },
    "",
    "create",
  );
  assert.equal(Object.hasOwn(inherited.payload, "timeout"), false);
  assert.equal(Object.hasOwn(inherited.payload, "response_header_timeout"), false);

  const policy = buildVirtualModelSavePayload(
    { source: "openai/text-embedding-3-small", target_model: "", timeout: 10, enabled: true },
    "",
    "create",
  );
  assert.equal(policy.payload.timeout, 10);
});

test("save payload drops timeouts on provider-wide and global policies", () => {
  for (const source of ["openai/", "/"]) {
    const { payload } = buildVirtualModelSavePayload(
      { source, target_model: "", timeout: 30, response_header_timeout: 10, enabled: true },
      "",
      "create",
    );
    assert.equal(Object.hasOwn(payload, "timeout"), false, source);
    assert.equal(Object.hasOwn(payload, "response_header_timeout"), false, source);
  }
});

test("retryRuleFormRows converts API nanoseconds into editable milliseconds", () => {
  assert.deepEqual(
    retryRuleFormRows([
      { status: 429, max_retries: 0, delay: 1000000000 },
      { status: 503, max_retries: 1, delay: 250000000 },
      { status: 500, max_retries: 2, delay: 1 },
      { status: 502, max_retries: 3 },
    ]),
    [
      { status: "429", max_retries: "0", delay_ms: "1000" },
      { status: "503", max_retries: "1", delay_ms: "250" },
      { status: "500", max_retries: "2", delay_ms: "0.000001" },
      { status: "502", max_retries: "3", delay_ms: "" },
    ],
  );
  assert.deepEqual(retryRuleFormRows(null), []);
});

test("parseRetryRuleRows accepts zero retries and converts milliseconds to nanoseconds", () => {
  assert.deepEqual(
    parseRetryRuleRows([
      { status: "429", max_retries: "0", delay_ms: "250" },
      { status: 503, max_retries: 1, delay_ms: "" },
      { status: 500, max_retries: 2, delay_ms: "0.000001" },
    ]),
    [
      { status: 429, max_retries: 0, delay: 250000000 },
      { status: 503, max_retries: 1 },
      { status: 500, max_retries: 2, delay: 1 },
    ],
  );
});

test("parseRetryRuleRows rejects invalid or duplicate rules", () => {
  const cases = [
    [{ status: 399, max_retries: 1 }],
    [{ status: 600, max_retries: 1 }],
    [{ status: 429, max_retries: -1 }],
    [{ status: 429, max_retries: 11 }],
    [{ status: 429, max_retries: 1.5 }],
    [{ status: 429, max_retries: 1, delay_ms: "abc" }],
    [{ status: 429, max_retries: 1, delay_ms: -1 }],
    [{ status: 429, max_retries: 1, delay_ms: 3600001 }],
    [
      { status: 429, max_retries: 1 },
      { status: "429", max_retries: 2 },
    ],
    [{ status: "", max_retries: 1 }],
    [{ status: 429, max_retries: "" }],
  ];
  for (const rows of cases) {
    assert.equal(parseRetryRuleRows(rows), null, JSON.stringify(rows));
  }
});

test("save payload sends edited retry rules and can remove them all", () => {
  const form = {
    source: "extract",
    target_model: "openai/gpt-4o",
    targets: [],
    retry_rules: [
      { status: "429", max_retries: "0", delay_ms: "1000" },
      { status: "503", max_retries: "1", delay_ms: "250" },
    ],
    enabled: true,
  };
  const { payload } = buildVirtualModelSavePayload(form, "", "create");
  assert.deepEqual(payload.retry_rules, [
    { status: 429, max_retries: 0, delay: 1000000000 },
    { status: 503, max_retries: 1, delay: 250000000 },
  ]);

  const cleared = buildVirtualModelSavePayload({ ...form, retry_rules: [] }, "", "create");
  assert.equal(Object.hasOwn(cleared.payload, "retry_rules"), false, "omitting the full-row field clears stored rules");
});

test("retry rule validation applies on models and redirects but not hidden scopes", () => {
  const invalid = [{ status: 399, max_retries: 1 }];
  assert.equal(
    vmFormRetryRulesValid({ source: "fast", target_model: "openai/gpt-4o", retry_rules: invalid }),
    false,
  );
  assert.equal(
    vmFormRetryRulesValid({ source: "openai/gpt-4o", target_model: "", retry_rules: invalid }),
    false,
  );
  assert.equal(
    vmFormRetryRulesValid({ source: "openai/", target_model: "", retry_rules: invalid }),
    true,
  );
  assert.equal(
    vmFormRetryRulesValid({
      source: "fast",
      target_model: "openai/gpt-4o",
      retry_rules: [{ status: 429, max_retries: 0 }],
    }),
    true,
  );
});

test("save payload drops retry rules on provider-wide and global policies", () => {
  for (const source of ["openai/", "/"]) {
    const { payload } = buildVirtualModelSavePayload(
      {
        source,
        target_model: "",
        retry_rules: [{ status: 429, max_retries: 1 }],
        enabled: true,
      },
      "",
      "create",
    );
    assert.equal(Object.hasOwn(payload, "retry_rules"), false, source);
  }
});

test("toggle payloads preserve configured retry rules", () => {
  const retryRules = [{ status: 429, max_retries: 0, delay: 1000000000 }];
  const alias = buildAliasTogglePayload({
    name: "fast",
    target_model: "openai/gpt-4o",
    retry_rules: retryRules,
    enabled: true,
  });
  assert.deepEqual(alias.retry_rules, retryRules);

  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false, retry_rules: retryRules },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.deepEqual(payload.retry_rules, retryRules);
});

test("vmFormTimeoutsValid rejects out-of-range timeouts on models and redirects only", () => {
  const cases = [
    { form: { source: "fast", target_model: "openai/gpt-4o", timeout: 30 }, want: true },
    { form: { source: "fast", target_model: "openai/gpt-4o", timeout: "" }, want: true },
    { form: { source: "fast", target_model: "openai/gpt-4o", timeout: 0 }, want: false },
    {
      form: { source: "fast", target_model: "openai/gpt-4o", response_header_timeout: 86401 },
      want: false,
    },
    { form: { source: "openai/gpt-4o", target_model: "", timeout: 2.5 }, want: false },
    // Hidden on provider-wide policies, so a stale value never blocks a save.
    { form: { source: "openai/", target_model: "", timeout: 0 }, want: true },
  ];
  for (const { form, want } of cases) {
    assert.equal(vmFormTimeoutsValid(form), want, JSON.stringify(form));
  }
});

test("splitVirtualModelViews parses timeouts on redirects and policies", () => {
  const { aliases, policies } = splitVirtualModelViews([
    { kind: "redirect", source: "fast", target: { model: "gpt-4o" }, timeout: 15 },
    {
      kind: "policy",
      source: "openai/gpt-4o",
      response_header_timeout: 20,
    },
  ]);
  assert.equal(aliases[0].timeout, 15);
  assert.equal(aliases[0].response_header_timeout, null);
  assert.equal(policies[0].timeout, null);
  assert.equal(policies[0].response_header_timeout, 20);
});

test("toggle payloads preserve configured timeouts", () => {
  const alias = buildAliasTogglePayload({
    name: "fast",
    target_model: "openai/gpt-4o",
    timeout: 15,
    response_header_timeout: null,
    enabled: true,
  });
  assert.equal(alias.timeout, 15);
  assert.equal(Object.hasOwn(alias, "response_header_timeout"), false);

  const { method, payload } = buildModelTogglePayload(
    "openai/gpt-4o",
    { selector: "openai/gpt-4o", user_paths: [], enabled: false, response_header_timeout: 20 },
    { selector: "openai/gpt-4o", default_enabled: true, effective_enabled: false },
  );
  assert.equal(method, "PUT");
  assert.equal(payload.enabled, true);
  assert.equal(payload.response_header_timeout, 20);
});

test("rowUpstreamTimeouts shows a masking redirect's timeouts before the model's policies", () => {
  const modelPolicy = { source: "gpt-4o", timeout: 120, response_header_timeout: 30 };
  const elsewhere = { name: "openai/gpt-4o", targets: [{ provider: "azure", model: "gpt-4o" }] };
  const failover = {
    name: "openai/gpt-4o",
    strategy: "failover",
    targets: [{ provider: "openai", model: "gpt-4o" }, { provider: "azure", model: "gpt-4o" }],
  };
  const none = { timeout_source: "", response_header_timeout_source: "" };
  const cases = [
    {
      name: "alias row",
      row: { is_alias: true, alias: { timeout: 30, response_header_timeout: null } },
      want: { ...none, timeout: 30, response_header_timeout: null },
    },
    {
      name: "a redirect elsewhere replaces the model's own policies",
      row: {
        masking_alias: { ...elsewhere, timeout: 30 },
        access: { override: { timeout: 60, response_header_timeout: 10 }, model_policy: modelPolicy },
      },
      want: { ...none, timeout: 30, response_header_timeout: null },
    },
    {
      name: "a failover redirect that serves the model keeps its policies",
      row: {
        masking_alias: { ...failover, timeout: 30 },
        access: { override: {}, model_policy: modelPolicy },
      },
      want: {
        timeout: 30,
        timeout_source: "",
        response_header_timeout: 30,
        response_header_timeout_source: "gpt-4o",
      },
    },
    {
      name: "exact policy without a masking redirect",
      row: { access: { override: { timeout: 60, response_header_timeout: 10 } } },
      want: { ...none, timeout: 60, response_header_timeout: 10 },
    },
    {
      name: "the model-wide policy fills what the exact policy leaves unset",
      row: { access: { override: { timeout: 60 }, model_policy: modelPolicy } },
      want: {
        timeout: 60,
        timeout_source: "",
        response_header_timeout: 30,
        response_header_timeout_source: "gpt-4o",
      },
    },
    {
      name: "model-wide policy alone",
      row: { access: { model_policy: modelPolicy } },
      want: {
        timeout: 120,
        timeout_source: "gpt-4o",
        response_header_timeout: 30,
        response_header_timeout_source: "gpt-4o",
      },
    },
    {
      name: "nothing configured",
      row: { access: {} },
      want: { ...none, timeout: null, response_header_timeout: null },
    },
  ];
  for (const { name, row, want } of cases) {
    assert.deepEqual(rowUpstreamTimeouts(row), want, name);
  }
});

test("rowSlowdown shows a masking redirect's slowdown before the model's policies", () => {
  const modelPolicy = { source: "gpt-4o", slowdown: 0.5 };
  const elsewhere = { name: "openai/gpt-4o", targets: [{ provider: "azure", model: "gpt-4o" }] };
  const failover = {
    name: "openai/gpt-4o",
    strategy: "failover",
    targets: [{ provider: "openai", model: "gpt-4o" }, { provider: "azure", model: "gpt-4o" }],
  };
  const cases = [
    { name: "alias row", row: { is_alias: true, alias: { slowdown: 2 } }, want: { value: 2, source: "" } },
    {
      name: "masking redirect",
      row: { masking_alias: { ...elsewhere, slowdown: 1 }, access: { override: { slowdown: 2 } } },
      want: { value: 1, source: "" },
    },
    {
      name: "a redirect elsewhere replaces the model's own policies",
      row: { masking_alias: elsewhere, access: { override: { slowdown: 2 }, model_policy: modelPolicy } },
      want: { value: null, source: "" },
    },
    {
      name: "a failover redirect that serves the model keeps its policies",
      row: { masking_alias: failover, access: { override: {}, model_policy: modelPolicy } },
      want: { value: 0.5, source: "gpt-4o" },
    },
    {
      name: "exact policy",
      row: { access: { override: { slowdown: 2 }, model_policy: modelPolicy } },
      want: { value: 2, source: "" },
    },
    {
      name: "an exact zero disables the model-wide slowdown",
      row: { access: { override: { slowdown: 0 }, model_policy: modelPolicy } },
      want: { value: 0, source: "" },
    },
    {
      name: "model-wide policy",
      row: { access: { override: {}, model_policy: modelPolicy } },
      want: { value: 0.5, source: "gpt-4o" },
    },
    { name: "nothing configured", row: { access: {} }, want: { value: null, source: "" } },
  ];
  for (const { name, row, want } of cases) {
    assert.deepEqual(rowSlowdown(row), want, name);
  }
});

test("slowdownLabel names the policy an inherited factor comes from", () => {
  assert.equal(slowdownLabel({ value: null, source: "" }), "");
  assert.equal(slowdownLabel({ value: 0, source: "" }), "");
  assert.equal(slowdownLabel({ value: 2, source: "" }), "+2× inference time");
  assert.equal(slowdownLabel({ value: 0.5, source: "gpt-4o" }), "+0.5× inference time (from gpt-4o)");
});

test("upstreamTimeoutsLabel lists only configured timeouts", () => {
  assert.equal(upstreamTimeoutsLabel({ timeout: null, response_header_timeout: null }), "");
  assert.equal(
    upstreamTimeoutsLabel({ timeout: 30, response_header_timeout: 10 }),
    "30s per attempt · 10s to headers",
  );
  assert.equal(upstreamTimeoutsLabel({ timeout: null, response_header_timeout: 10 }), "10s to headers");
  assert.equal(
    upstreamTimeoutsLabel({
      timeout: 120,
      timeout_source: "gpt-4o",
      response_header_timeout: 10,
      response_header_timeout_source: "",
    }),
    "120s per attempt (from gpt-4o) · 10s to headers",
  );
});
