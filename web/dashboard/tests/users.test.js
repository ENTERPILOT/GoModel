import test from "node:test";
import assert from "node:assert/strict";

import {
  buildUpsertUserPayload,
  countInactiveUserNodes,
  defaultUserForm,
  filterUserNodes,
  parentEffectiveModels,
  previewEffectiveModels,
  previewLeavesNoModels,
  selectorMatchesModel,
  sortUserNodes,
  userNodeInactive,
  userNodeKind,
  userAPIAccessLimits,
  userFormFromNode,
  userNodeRestricted,
  userPathDepth,
  userPathLeaf,
  userPathValidationError,
  userRequestPolicyItems,
  userSelectorOptions,
} from "../src/pages/users/usersLogic.js";
import {
  displayModelSelector,
  formatModelSelectors,
  parseModelSelectors,
} from "../src/lib/utils/modelSelectors.js";

function node(overrides) {
  return {
    user_path: "/acme",
    allowed_models: [],
    inherited_from: [],
    configured: false,
    key_count: 0,
    active_key_count: 0,
    ...overrides,
  };
}

test("parseModelSelectors accepts an array of entries", () => {
  assert.deepEqual(parseModelSelectors(["anthropic/*", " gpt-4o, anthropic/*"]), ["anthropic/*", "gpt-4o"]);
});

test("parseModelSelectors splits on commas and newlines, trims, and de-duplicates", () => {
  assert.deepEqual(
    parseModelSelectors(" anthropic/* ,openai/gpt-4o\n\n gpt-4o, anthropic/*"),
    ["anthropic/*", "openai/gpt-4o", "gpt-4o"],
  );
  assert.deepEqual(parseModelSelectors(""), []);
  assert.deepEqual(parseModelSelectors(null), []);
});

test("displayModelSelector renders canonical wildcards the way operators type them", () => {
  assert.equal(displayModelSelector("/"), "*");
  assert.equal(displayModelSelector("anthropic/"), "anthropic/*");
  assert.equal(displayModelSelector("openai/gpt-4o"), "openai/gpt-4o");
  assert.equal(formatModelSelectors(["anthropic/", "gpt-4o"]), "anthropic/*\ngpt-4o");
  assert.equal(formatModelSelectors(undefined), "");
});

test("userPathDepth and userPathLeaf describe the tree position", () => {
  assert.equal(userPathDepth("/"), 0);
  assert.equal(userPathDepth("/acme"), 1);
  assert.equal(userPathDepth("/acme/eng/alice"), 3);
  assert.equal(userPathLeaf("/"), "/");
  assert.equal(userPathLeaf("/acme/eng/alice"), "alice");
});

test("userNodeKind treats nodes with keys as users and containers as groups", () => {
  const nodes = [
    node({ user_path: "/acme" }),
    node({ user_path: "/acme/eng" }),
    node({ user_path: "/acme/eng/alice", key_count: 2 }),
    node({ user_path: "/acme/ops", configured: true }),
  ];
  assert.equal(userNodeKind(nodes[0], nodes), "group");
  assert.equal(userNodeKind(nodes[1], nodes), "group");
  assert.equal(userNodeKind(nodes[2], nodes), "user");
  // A configured leaf without keys or children reads as a user.
  assert.equal(userNodeKind(nodes[3], nodes), "user");
});

test("userNodeRestricted is true for own or inherited allowlists only", () => {
  assert.equal(userNodeRestricted(node()), false);
  assert.equal(userNodeRestricted(node({ allowed_models: ["anthropic/"] })), true);
  assert.equal(userNodeRestricted(node({ inherited_from: ["/acme"] })), true);
});

test("filterUserNodes matches path, description, and selectors; sortUserNodes orders by path", () => {
  const nodes = [
    node({ user_path: "/zeta" }),
    node({ user_path: "/acme/eng", allowed_models: ["anthropic/"], description: "Engineering" }),
    node({ user_path: "/acme" }),
  ];
  assert.deepEqual(
    sortUserNodes(nodes).map((n) => n.user_path),
    ["/acme", "/acme/eng", "/zeta"],
  );
  assert.equal(filterUserNodes(nodes, "engineer").length, 1);
  assert.equal(filterUserNodes(nodes, "anthropic").length, 1);
  assert.equal(filterUserNodes(nodes, "acme").length, 2);
  assert.equal(filterUserNodes(nodes, "").length, 3);
});

test("userNodeInactive is true only when a node has keys and none are active", () => {
  assert.equal(userNodeInactive(node({ key_count: 2, active_key_count: 1 })), false);
  assert.equal(userNodeInactive(node({ key_count: 2, active_key_count: 0 })), true);
  assert.equal(userNodeInactive(node({ key_count: 1 })), true);
  // Zero-key nodes are groups or configured policies and never hide.
  assert.equal(userNodeInactive(node({ key_count: 0 })), false);
  assert.equal(userNodeInactive(null), false);
});

test("filterUserNodes hides all-inactive-key users unless showInactive; groups stay visible", () => {
  const nodes = [
    node({ user_path: "/friends", key_count: 0 }),
    node({ user_path: "/friends/tom", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/friends/anna", key_count: 1, active_key_count: 1 }),
    node({ user_path: "/policies", configured: true }),
  ];
  assert.deepEqual(
    filterUserNodes(nodes, "").map((n) => n.user_path),
    ["/friends", "/friends/anna", "/policies"],
  );
  assert.deepEqual(
    filterUserNodes(nodes, "", { showInactive: true }).map((n) => n.user_path),
    ["/friends", "/friends/tom", "/friends/anna", "/policies"],
  );
  assert.deepEqual(
    filterUserNodes(nodes, "tom", { showInactive: true }).map((n) => n.user_path),
    ["/friends/tom"],
  );
});

test("countInactiveUserNodes counts the rows the default view hides", () => {
  const nodes = [
    node({ user_path: "/friends" }),
    node({ user_path: "/friends/tom", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/friends/anna", key_count: 2, active_key_count: 0 }),
    node({ user_path: "/friends/bob", key_count: 1, active_key_count: 1 }),
  ];
  assert.equal(countInactiveUserNodes(nodes), 2);
  assert.equal(countInactiveUserNodes([]), 0);
  assert.equal(countInactiveUserNodes(undefined), 0);
});

test("userPathValidationError mirrors the backend rules", () => {
  assert.notEqual(userPathValidationError(""), "");
  assert.notEqual(userPathValidationError("/acme/../eng"), "");
  assert.notEqual(userPathValidationError("/acme/a:b"), "");
  assert.equal(userPathValidationError("acme/eng"), "");
});

test("buildUpsertUserPayload prefixes the slash, parses selectors, and drops an empty description", () => {
  assert.deepEqual(defaultUserForm().allowed_models, []);
  const { payload, error } = buildUpsertUserPayload({
    ...defaultUserForm(),
    user_path: "acme/eng",
    allowed_models: ["anthropic/*", "openai/gpt-4o, anthropic/*"],
    description: "  ",
  });
  assert.equal(error, undefined);
  assert.deepEqual(payload, {
    user_path: "/acme/eng",
    allowed_models: ["anthropic/*", "openai/gpt-4o"],
    default_model: "",
    max_reasoning_effort: "",
    max_output_tokens: 0,
    api_access: [],
    description: undefined,
  });
  assert.ok(buildUpsertUserPayload({ ...defaultUserForm(), user_path: "" }).error);
});

test("buildUpsertUserPayload carries the request policy and rejects a bad token ceiling", () => {
  const { payload } = buildUpsertUserPayload({
    ...defaultUserForm(),
    user_path: "/acme",
    default_model: " team-model ",
    max_reasoning_effort: "medium",
    max_output_tokens: "4096",
  });
  assert.equal(payload.default_model, "team-model");
  assert.equal(payload.max_reasoning_effort, "medium");
  assert.equal(payload.max_output_tokens, 4096);
  // A number input hands back a number, not a string.
  assert.equal(buildUpsertUserPayload({ ...defaultUserForm(), user_path: "/acme", max_output_tokens: 512 }).payload.max_output_tokens, 512);
  assert.equal(buildUpsertUserPayload({ ...defaultUserForm(), user_path: "/acme", max_output_tokens: " " }).payload.max_output_tokens, 0, "an empty field clears the ceiling, which the endpoint needs spelled out");
  for (const bad of ["-1", "1.5", "many", "0", 0, "1e20", "9007199254740992"]) {
    assert.ok(buildUpsertUserPayload({ ...defaultUserForm(), user_path: "/acme", max_output_tokens: bad }).error, bad);
  }
});

// The PUT replaces the whole row, so editing a node must round-trip every
// field it has, or saving an unrelated change would clear its policy.
test("userFormFromNode round-trips the node's own policy through the payload", () => {
  const stored = node({
    user_path: "/acme/eng",
    allowed_models: ["anthropic/"],
    default_model: "team-model",
    max_reasoning_effort: "low",
    max_output_tokens: 2048,
    api_access: ["openai", "POST /p/openrouter/v1/chat/completions"],
    api_access_limits: [{ user_path: "/acme", api_access: ["standard"] }],
    description: "eng",
    request_policy: { max_output_tokens: 1024, max_output_tokens_from: "/acme" },
  });
  const form = userFormFromNode(stored, displayModelSelector);
  assert.equal(form.max_output_tokens, "2048", "the form shows the node's own ceiling, not the inherited one");
  assert.deepEqual(buildUpsertUserPayload(form).payload, {
    user_path: "/acme/eng",
    allowed_models: ["anthropic/*"],
    default_model: "team-model",
    max_reasoning_effort: "low",
    max_output_tokens: 2048,
    api_access: ["openai", "POST /p/openrouter/v1/chat/completions"],
    description: "eng",
  });
  assert.deepEqual(userFormFromNode(null), defaultUserForm());
});

test("buildUpsertUserPayload sends the API access limit, an empty list when nothing is ticked", () => {
  const build = (fields) => buildUpsertUserPayload({ ...defaultUserForm(), user_path: "/acme", ...fields });
  assert.deepEqual(build({}).payload.api_access, [], "an empty list clears the limit, which the endpoint needs spelled out");
  assert.deepEqual(build({ api_access_groups: ["gemini", "openai"], api_access_patterns: "post  /v1/embeddings\n" }).payload.api_access, [
    "openai",
    "gemini",
    "post /v1/embeddings",
  ]);
  assert.match(build({ api_access_patterns: "embeddings" }).error, /is not an endpoint pattern/);
});

test("userAPIAccessLimits lists the lists in force and names the ancestor each is inherited from", () => {
  assert.deepEqual(userAPIAccessLimits(node({})), []);
  assert.deepEqual(
    userAPIAccessLimits(node({
      user_path: "/acme/eng",
      api_access_limits: [
        { user_path: "/acme", api_access: ["standard"] },
        { user_path: "/acme/eng", api_access: ["openai"] },
      ],
    })),
    [
      { path: "/acme", entries: ["standard"], from: "/acme" },
      { path: "/acme/eng", entries: ["openai"], from: "" },
    ],
  );
});

test("userRequestPolicyItems lists the policy in force with where each value comes from", () => {
  assert.deepEqual(userRequestPolicyItems(node({})), []);
  const items = userRequestPolicyItems(node({
    user_path: "/acme/eng/alice",
    request_policy: {
      default_model: "team-model",
      default_model_from: "/acme/eng",
      max_reasoning_effort: "medium",
      max_reasoning_effort_from: "/acme",
      max_output_tokens: 4096,
      max_output_tokens_from: "/acme/eng/alice",
    },
  }));
  assert.deepEqual(items.map((item) => [item.key, item.from]), [
    ["default_model", "/acme/eng"],
    ["max_reasoning_effort", "/acme"],
    ["max_output_tokens", "/acme/eng/alice"],
  ]);
  assert.match(items[0].label, /team-model/);
  assert.match(items[1].label, /medium/);
  assert.match(items[2].label, /4096/);
});

test("userSelectorOptions lists provider wildcards first, then concrete selectors, de-duplicated", () => {
  const options = userSelectorOptions([
    { provider_name: "openai", access: { selector: "openai/gpt-4o" } },
    { provider_name: "anthropic", access: { selector: "anthropic/claude-sonnet-4-6" } },
    { provider_name: "openai", access: { selector: "openai/gpt-4o" } },
    { provider_name: "", selector: "" },
  ]);
  assert.deepEqual(
    options.map((option) => option.value),
    ["anthropic/*", "openai/*", "anthropic/claude-sonnet-4-6", "openai/gpt-4o"],
  );
  assert.ok(options[0].description.includes("anthropic"));
  assert.equal(options[2].description, "");
  assert.deepEqual(userSelectorOptions(undefined), []);
});

test("selectorMatchesModel mirrors the backend matcher", () => {
  assert.equal(selectorMatchesModel("*", "openai/gpt-4o"), true);
  assert.equal(selectorMatchesModel("openai/*", "openai/gpt-4o"), true);
  assert.equal(selectorMatchesModel("openai/", "openai/gpt-4o"), true);
  assert.equal(selectorMatchesModel("openai/*", "anthropic/claude"), false);
  assert.equal(selectorMatchesModel("openai/gpt-4o", "openai/gpt-4o"), true);
  assert.equal(selectorMatchesModel("openai/gpt-4o", "openai/gpt-4o-mini"), false);
  assert.equal(selectorMatchesModel("gpt-4o", "azure/gpt-4o"), true);
  assert.equal(selectorMatchesModel("gpt-4o", "openai/gpt-4o-mini"), false);
  assert.equal(selectorMatchesModel("", "openai/gpt-4o"), false);
});

test("parentEffectiveModels finds the nearest ancestor with a computed list", () => {
  const nodes = [
    node({ user_path: "/", effective_models: ["openai/gpt-4o", "anthropic/claude"] }),
    node({ user_path: "/sales", effective_models: ["anthropic/claude"] }),
    node({ user_path: "/sales/john", effective_models: [] }),
  ];
  assert.deepEqual(parentEffectiveModels(nodes, "/sales/john"), ["anthropic/claude"]);
  assert.deepEqual(parentEffectiveModels(nodes, "sales/new"), ["anthropic/claude"]);
  assert.deepEqual(parentEffectiveModels(nodes, "/eng/alice"), ["openai/gpt-4o", "anthropic/claude"]);
  assert.equal(parentEffectiveModels([], "/sales/john"), null);
});

test("userSelectorOptions lists virtual models between the wildcards and the concrete selectors", () => {
  const options = userSelectorOptions(
    [
      { provider_name: "openai", selector: "openai/gpt-4o" },
      { provider_name: "openai", selector: "openai/smart" },
    ],
    [{ name: "team/cheap" }, { name: "smart" }, { name: "openai/smart" }, { name: " " }, { name: "smart" }],
  );
  assert.deepEqual(
    options.map((option) => option.value),
    ["openai/*", "openai/smart", "smart", "team/cheap", "openai/gpt-4o"],
  );
  // The description tags the virtual models, including one named like a concrete selector.
  const tagged = options.filter((option) => option.description && !option.value.endsWith("/*"));
  assert.deepEqual(
    tagged.map((option) => option.value),
    ["openai/smart", "smart", "team/cheap"],
  );
});

test("previewEffectiveModels keeps a virtual model both lists pass", () => {
  const parent = ["anthropic/opus", "anthropic/sonnet"];
  const virtual = [
    { name: "smart", targets: [{ provider: "anthropic", model: "opus" }] },
    { name: "bare", targets: [{ model: "sonnet" }] },
    { name: "elsewhere", targets: [{ provider: "openai", model: "gpt-4o" }] },
    { name: "outer", targets: [{ model: "elsewhere" }] },
    { name: "chained", targets: [{ model: "smart" }] },
    { name: "off", enabled: false, targets: [{ provider: "anthropic", model: "opus" }] },
    { name: "broken", valid: false, targets: [{ provider: "anthropic", model: "opus" }] },
    { name: "through-off", targets: [{ model: "off" }] },
  ];
  // The edited list names it; the parent allows a target.
  assert.deepEqual(previewEffectiveModels(parent, ["smart"], virtual), ["smart"]);
  assert.deepEqual(previewEffectiveModels(parent, ["bare", "anthropic/opus"], virtual), ["anthropic/opus", "bare"]);
  // No target the parent allows: the name would never be usable.
  assert.deepEqual(previewEffectiveModels(parent, ["elsewhere"], virtual), []);
  // A chained virtual model is followed to its concrete targets.
  assert.deepEqual(previewEffectiveModels(parent, ["chained"], virtual), ["chained"]);
  assert.deepEqual(previewEffectiveModels(parent, ["outer"], virtual), []);
  // The parent names it; the edited list names it or matches a target.
  assert.deepEqual(previewEffectiveModels(["elsewhere"], ["elsewhere"], virtual), ["elsewhere"]);
  assert.deepEqual(previewEffectiveModels(["elsewhere"], ["openai/*"], virtual), ["elsewhere"]);
  assert.deepEqual(previewEffectiveModels(["elsewhere"], ["anthropic/*"], virtual), []);
  // A disabled or invalid virtual model serves nothing, also inside a chain.
  assert.deepEqual(previewEffectiveModels(parent, ["off", "broken", "through-off"], virtual), []);
  // A name that is not a virtual model is an ordinary selector.
  assert.deepEqual(previewEffectiveModels(parent, ["smart"], []), []);
});

test("previewLeavesNoModels warns only when the outcome is known to be empty", () => {
  const parent = ["anthropic/opus"];
  const virtual = [{ name: "smart", targets: [{ provider: "anthropic", model: "opus" }] }];
  assert.equal(previewLeavesNoModels(parent, ["openai/*"], virtual), true);
  assert.equal(previewLeavesNoModels(parent, ["smart"], virtual), false);
  assert.equal(previewLeavesNoModels(parent, ["anthropic/*"], virtual), false);
  assert.equal(previewLeavesNoModels(parent, [], virtual), false);
  assert.equal(previewLeavesNoModels(null, ["openai/*"], virtual), false);
  // Virtual models unknown: a typed name may be one, a wildcard cannot.
  assert.equal(previewLeavesNoModels(parent, ["smart"], null), false);
  assert.equal(previewLeavesNoModels(parent, ["openai/*", "*x"], null), false);
  assert.equal(previewLeavesNoModels(parent, ["openai/*", "groq/"], null), true);
});

test("previewEffectiveModels intersects the parent's models with the typed selectors", () => {
  const parent = ["anthropic/claude", "anthropic/opus"];
  assert.deepEqual(previewEffectiveModels(parent, ["openai/*"]), []);
  assert.deepEqual(previewEffectiveModels(parent, ["anthropic/opus"]), ["anthropic/opus"]);
  assert.deepEqual(previewEffectiveModels(parent, []), parent);
});

test("filterUserNodes keeps inactive ancestor when descendant is visible, and countInactiveUserNodes excludes it", () => {
  // Inactive parent (/acme) with active child → parent stays visible and is NOT counted hidden.
  // Child /acme/eng/deep is inactive, no active descendants → hidden and counted.
  const nodes = [
    node({ user_path: "/acme", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/acme/eng", key_count: 1, active_key_count: 1 }),
    node({ user_path: "/acme/eng/deep", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/policies", key_count: 0 }),
  ];
  const filtered = filterUserNodes(nodes, "");
  assert.deepEqual(
    filtered.map((n) => n.user_path),
    ["/acme", "/acme/eng", "/policies"],
  );
  // /acme is retained (anchors visible /acme/eng); /acme/eng/deep is hidden.
  assert.equal(countInactiveUserNodes(nodes), 1);
});

test("countInactiveUserNodes counts fully inactive subtrees", () => {
  const nodes = [
    node({ user_path: "/teams", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/teams/old", key_count: 1, active_key_count: 0 }),
  ];
  assert.equal(countInactiveUserNodes(nodes), 2);
  assert.deepEqual(
    filterUserNodes(nodes, ""),
    [],
  );
});

test("filterUserNodes retains inactive ancestors only when query matches an active descendant", () => {
  // /acme is inactive; /acme/eng is active but does NOT match query "xyz".
  // Retained inactive ancestors must be scoped to query-matching active nodes,
  // so /acme must NOT be retained and visibleNodes must be empty.
  const nodes = [
    node({ user_path: "/acme", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/acme/eng", key_count: 1, active_key_count: 1 }),
  ];
  const filtered = filterUserNodes(nodes, "xyz");
  assert.deepEqual(filtered, []);
  assert.equal(countInactiveUserNodes(nodes, "xyz"), 1);
});

test("filterUserNodes retains inactive ancestor when query matches an active descendant", () => {
  // /acme is inactive; /acme/eng is active AND matches "eng".
  // /acme must be retained to anchor the visible descendant.
  const nodes = [
    node({ user_path: "/acme", key_count: 1, active_key_count: 0 }),
    node({ user_path: "/acme/eng", key_count: 1, active_key_count: 1 }),
  ];
  const filtered = filterUserNodes(nodes, "eng");
  assert.deepEqual(
    filtered.map((n) => n.user_path),
    ["/acme", "/acme/eng"],
  );
  assert.equal(countInactiveUserNodes(nodes, "eng"), 0);
});

test("an inactive node's substring hit does not hide an active node's fuzzy match", () => {
  // The default view hides inactive nodes, so the fallback bucket has to be
  // decided among the rows it can show. Otherwise a hidden node answering by
  // substring empties the list.
  const nodes = [
    { user_path: "/team/zz-provider", active_key_count: 0, key_count: 1 },
    { user_path: "/team/p-r-o-vi-d-e-r" },
  ];
  assert.deepEqual(
    filterUserNodes(nodes, "provider").map((node) => node.user_path),
    ["/team/p-r-o-vi-d-e-r"],
  );
});
