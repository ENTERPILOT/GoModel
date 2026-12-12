import test from "node:test";
import assert from "node:assert/strict";

import { extensionManifest as defaultManifest } from "../src/lib/extensions/default.js";
import {
  mergeNavItems,
  mergePageComponents,
  mergePageRequirements,
  mergePages,
  normalizeExtensionManifest,
  resolveLabelText,
  resolveStrategyMeta,
} from "../src/lib/extensions/merge.js";
import { pageVisible, parseAccessScope } from "../src/lib/stores/accessScope.js";
import {
  buildAliasTogglePayload,
  buildVirtualModelSavePayload,
  defaultVirtualModelForm,
  vmFormEngineStrategyPending,
  vmFormStrategyOptionPending,
  vmFormStrategyPending,
  vmFormStrategySelectPending,
  vmFormShowWeights,
} from "../src/pages/models/vmForm.js";
import {
  proSavedPercent,
  proSavedPercentText,
} from "../src/pages/usage/usage-cost-format.js";
import {
  aliasSearchText,
  aliasTargetLabel,
  mapRedirectView,
  maskingRoutingLabel,
  strategyLabel,
  strategyOptions,
} from "../src/pages/models/routing.js";

test("default extensionManifest is empty and frozen", () => {
  assert.deepEqual(defaultManifest.pages, []);
  assert.deepEqual(defaultManifest.vmStrategies, {});
  assert.equal(defaultManifest.RequestTraceComponent, null);
  assert.equal(defaultManifest.PlaygroundBadgeComponent, null);
  assert.deepEqual(defaultManifest.settingsSections, []);
  assert.equal(Object.isFrozen(defaultManifest), true);
});

test("merge helpers safely integrate extension pages, nav items, access rules, and components", () => {
  const FakePage = () => {};
  const extPages = [
    {
      id: "ext-routing",
      label: "Custom Routing",
      after: "models",
      icon: "icon-ref",
      access: { permission: "models:read", global: true },
      Component: FakePage,
    },
    {
      id: "ext-routing-2",
      label: "Second Routing",
      after: "models",
      icon: "icon-ref-second",
      Component: FakePage,
    },
    {
      id: "audit-logs",
      label: "Reserved Alias",
      Component: FakePage,
    },
    {
      id: "overview",
      label: "Shadow Attempt",
      Component: FakePage,
    },
    {
      id: "ext-extra",
      label: () => "Extra Page",
      icon: "icon-ref-2",
      Component: FakePage,
    },
    {
      id: "reports/detail",
      label: "Invalid Slash ID",
      Component: FakePage,
    },
    {
      id: "__proto__",
      label: "Proto Pollution Attempt",
      access: { permission: "settings:write", global: true },
      Component: FakePage,
    },
  ];

  assert.deepEqual(mergePages(["overview", "models", "settings"], extPages), [
    "overview",
    "models",
    "settings",
    "ext-routing",
    "ext-routing-2",
    "ext-extra",
  ]);

  const nav = mergeNavItems(
    [
      { page: "overview", label: () => "Overview" },
      { page: "models", label: () => "Models" },
      { page: "settings", label: () => "Settings" },
    ],
    extPages,
  );
  assert.deepEqual(
    nav.map((item) => item.page),
    ["overview", "models", "ext-routing", "ext-routing-2", "ext-extra", "settings"],
  );
  assert.equal(nav[2].label(), "Custom Routing");
  assert.equal(nav[3].label(), "Second Routing");
  assert.equal(nav[4].label(), "Extra Page");

  const extraReqs = mergePageRequirements({}, [
    ...extPages,
    { id: "toString", access: { permission: "settings:write", global: true } },
    { id: "constructor", access: { permission: "settings:write", global: true } },
    { id: "settings", access: { permission: "workflows:write", global: true } },
    { id: "overview", access: { permission: "workflows:write", global: true } },
    { id: "playground", access: { permission: "workflows:write", global: true } },
  ]);
  const globalCred = parseAccessScope({ scope: "global", permissions: { "models:read": "/" } });
  const scopedCred = parseAccessScope({ scope: "user_path", user_path: "/team", permissions: { "models:read": "/team" } });
  assert.equal(pageVisible("ext-routing", globalCred, extraReqs), true);
  assert.equal(pageVisible("ext-routing", scopedCred, extraReqs), false);
  assert.equal(pageVisible("ext-extra", scopedCred, extraReqs), true);
  assert.equal(Object.hasOwn(extraReqs, "toString"), false);
  assert.equal(pageVisible("constructor", globalCred, extraReqs), false);
  assert.equal(pageVisible("settings", scopedCred, extraReqs), true);
  assert.equal(pageVisible("overview", scopedCred, extraReqs), true);
  assert.equal(pageVisible("playground", scopedCred, extraReqs), true);

  const components = mergePageComponents({ overview: "CoreOverview" }, extPages);
  assert.equal(components["ext-routing"], FakePage);
  assert.equal(components.overview, "CoreOverview");
  assert.equal(Object.hasOwn(components, "audit-logs"), false);
  assert.equal(Object.hasOwn(components, "reports/detail"), false);
  assert.equal(Object.hasOwn(components, "__proto__"), false);
  assert.equal(Object.getPrototypeOf(components), Object.prototype);
  assert.equal(Object.getPrototypeOf(extraReqs), Object.prototype);
});

test("extension strategies integrate with vmForm payload persistence, target meta, and labels", () => {
  const extStrategies = {
    engine_x: {
      label: "Engine X (Smart)",
      shortLabel: "Engine X",
      usesWeights: false,
    },
  };

  assert.equal(resolveStrategyMeta(extStrategies, "ENGINE_X")?.shortLabel, "Engine X");
  assert.equal(resolveLabelText(() => "Dynamic", "fallback"), "Dynamic");
  assert.equal(strategyLabel("engine_x", "", extStrategies), "Engine X");

  const opts = strategyOptions(["round_robin", "engine_x"], "engine_x", extStrategies);
  assert.deepEqual(opts[1], { value: "engine_x", label: "Engine X (Smart)" });

  const form = defaultVirtualModelForm();
  form.source = "auto";
  form.target_model = "openai/gpt-4o-mini";
  form.target_meta = { tier: "standard" };
  form.targets = [{ model: "openai/gpt-5", weight: 2, meta: { tier: "expert" } }];
  form.strategy = "engine_x";
  form.strategy_config = { objective: "balanced", mode: "smart" };

  assert.equal(vmFormShowWeights(form, extStrategies), false);

  const { payload } = buildVirtualModelSavePayload(form, "", "create", extStrategies);
  assert.equal(payload.strategy, "engine_x");
  assert.deepEqual(payload.strategy_config, { objective: "balanced", mode: "smart" });
  assert.deepEqual(payload.targets, [
    { model: "openai/gpt-4o-mini", meta: { tier: "standard" } },
    { model: "openai/gpt-5", meta: { tier: "expert" } },
  ]);

  const mapped = mapRedirectView({
    kind: "redirect",
    source: "auto",
    strategy: "engine_x",
    strategy_config: { objective: "balanced" },
    targets: [
      { provider: "openai", model: "gpt-4o-mini", meta: { tier: "standard" } },
      { provider: "openai", model: "gpt-5", meta: { tier: "expert" } },
    ],
  });
  const togglePayload = buildAliasTogglePayload(mapped, extStrategies);
  assert.deepEqual(togglePayload.strategy_config, { objective: "balanced" });
  assert.deepEqual(togglePayload.targets[0].meta, { tier: "standard" });
  assert.deepEqual(togglePayload.targets[1].meta, { tier: "expert" });
  assert.equal(
    aliasTargetLabel(mapped, extStrategies),
    "openai/gpt-4o-mini, openai/gpt-5 · Engine X",
  );
  assert.equal(
    aliasSearchText(mapped, extStrategies),
    "openai/gpt-4o-mini, openai/gpt-5 · Engine X",
  );
  assert.equal(
    maskingRoutingLabel({ ...mapped, name: "openai/gpt-4o-mini" }, "balanced", extStrategies),
    "openai/gpt-5 · Engine X",
  );

  // Single-target engine virtual models preserve strategy, strategy_config, and opaque meta primitives (null, "", false).
  const singleForm = defaultVirtualModelForm();
  singleForm.source = "single-smart";
  singleForm.target_model = "openai/gpt-4o-mini";
  singleForm.target_meta = { sentinel: null, label: "", enabled: false };
  singleForm.strategy = "engine_x";
  singleForm.strategy_config = { objective: "cost" };
  assert.equal(vmFormStrategyPending(singleForm), true);
  assert.equal(vmFormEngineStrategyPending(singleForm), false);
  // Even while round_robin is currently selected, having an engine option in the dropdown
  // unlocks strategy selection as soon as one redirect target is set.
  const defaultSingleRedirect = { ...singleForm, strategy: "round_robin" };
  assert.equal(
    vmFormStrategySelectPending(defaultSingleRedirect, [{ value: "round_robin" }]),
    true,
  );
  assert.equal(
    vmFormStrategySelectPending(defaultSingleRedirect, [
      { value: "round_robin" },
      { value: "engine_x" },
    ]),
    false,
  );
  assert.equal(
    vmFormStrategySelectPending(
      { ...defaultSingleRedirect, target_model: "" },
      [{ value: "round_robin" }, { value: "engine_x" }],
    ),
    true,
  );
  // Plugin-selected 1-target forms remain pending so saving never silently discards a plugin strategy.
  assert.equal(
    vmFormStrategySelectPending(
      { ...defaultSingleRedirect, strategy: "plugin", strategy_plugin: "custom_route" },
      [{ value: "round_robin" }, { value: "engine_x" }, { value: "plugin:custom_route" }],
    ),
    true,
  );
  // Individual multi-target-only options are disabled on 1-target forms while round_robin and engine strategies remain selectable.
  assert.equal(vmFormStrategyOptionPending(defaultSingleRedirect, "round_robin"), false);
  assert.equal(vmFormStrategyOptionPending(defaultSingleRedirect, "engine_x"), false);
  assert.equal(vmFormStrategyOptionPending(defaultSingleRedirect, "cost"), true);
  assert.equal(vmFormStrategyOptionPending(defaultSingleRedirect, "failover"), true);
  assert.equal(vmFormStrategyOptionPending(defaultSingleRedirect, "plugin:custom_route"), true);
  const twoRowForm = {
    ...defaultSingleRedirect,
    targets: [{ model: "", weight: 1, provider: "", reasoning_effort: "" }],
  };
  assert.equal(vmFormStrategyOptionPending(twoRowForm, "plugin:custom_route"), false);
  assert.equal(vmFormStrategyOptionPending(twoRowForm, "cost"), false);

  const { payload: singlePayload } = buildVirtualModelSavePayload(
    singleForm,
    "",
    "create",
    extStrategies,
  );
  assert.equal(singlePayload.strategy, "engine_x");
  assert.deepEqual(singlePayload.strategy_config, { objective: "cost" });
  assert.deepEqual(singlePayload.targets, [
    {
      model: "openai/gpt-4o-mini",
      meta: { sentinel: null, label: "", enabled: false },
    },
  ]);

  const mappedSingle = mapRedirectView({
    kind: "redirect",
    source: "single-smart",
    strategy: "engine_x",
    strategy_config: { objective: "cost" },
    targets: [
      {
        provider: "openai",
        model: "gpt-4o-mini",
        meta: { sentinel: null, label: "", enabled: false },
      },
    ],
  });
  const singleToggle = buildAliasTogglePayload(mappedSingle, extStrategies);
  assert.equal(singleToggle.strategy, "engine_x");
  assert.deepEqual(singleToggle.strategy_config, { objective: "cost" });
  assert.deepEqual(singleToggle.targets[0].meta, {
    sentinel: null,
    label: "",
    enabled: false,
  });
  assert.equal(
    aliasTargetLabel(mappedSingle, extStrategies),
    "openai/gpt-4o-mini · Engine X",
  );
  assert.equal(
    aliasSearchText(mappedSingle, extStrategies),
    "openai/gpt-4o-mini · Engine X",
  );
  // Without an active extension strategy manifest entry (e.g. unlicensed OSS fallback),
  // a persisted 1-target row renders as a plain alias rather than presenting an inactive engine badge.
  assert.equal(aliasTargetLabel(mappedSingle, null), "openai/gpt-4o-mini");
  assert.equal(aliasSearchText(mappedSingle, null), "openai/gpt-4o-mini");

  // Single-target engine strategies with usesWeights: true preserve configured target weight on save and toggle.
  const weightedExt = {
    weighted_engine: { label: "Weighted Engine", usesWeights: true },
  };
  singleForm.strategy = "weighted_engine";
  singleForm.target_weight = 3;
  const { payload: weightedSingleSave } = buildVirtualModelSavePayload(
    singleForm,
    "",
    "create",
    weightedExt,
  );
  assert.equal(weightedSingleSave.targets[0].weight, 3);
  const weightedSingleToggle = buildAliasTogglePayload(
    mapRedirectView({
      kind: "redirect",
      source: "single-smart",
      strategy: "weighted_engine",
      targets: [{ provider: "openai", model: "gpt-4o-mini", weight: 3 }],
    }),
    weightedExt,
  );
  assert.equal(weightedSingleToggle.targets[0].weight, 3);

  // Usage savings percentage omits reconstructed baseline when model/provider/endpoint filters split /v1/decisions rows.
  const routedSummary = {
    total_cost: 1.0,
    rewrite_cost_saved: null,
    routing_cost_saved: 4.0,
  };
  assert.equal(proSavedPercent(routedSummary, null), 80);
  assert.equal(
    proSavedPercent(routedSummary, null, { models: ["gpt-4o-mini"] }),
    null,
  );
  assert.equal(
    proSavedPercentText(routedSummary, null, { models: ["gpt-4o-mini"] }),
    "",
  );
  assert.equal(
    proSavedPercent(
      { ...routedSummary, routing_baseline_cost: 5.0 },
      null,
      { models: ["gpt-4o-mini"] },
    ),
    80,
  );
});

test("normalizeExtensionManifest handles null and partial objects", () => {
  const empty = normalizeExtensionManifest(null);
  assert.deepEqual(empty.pages, []);
  assert.deepEqual(empty.vmStrategies, {});
  assert.equal(empty.RequestTraceComponent, null);
  assert.equal(empty.PlaygroundBadgeComponent, null);
  assert.deepEqual(empty.settingsSections, []);

  const TraceStub = () => {};
  const partial = normalizeExtensionManifest({
    pages: [{ id: "custom" }],
    RequestTraceComponent: TraceStub,
  });
  assert.deepEqual(partial.pages, [{ id: "custom" }]);
  assert.deepEqual(partial.vmStrategies, {});
  assert.equal(partial.RequestTraceComponent, TraceStub);
  assert.equal(partial.PlaygroundBadgeComponent, null);
  assert.deepEqual(partial.settingsSections, []);
});
