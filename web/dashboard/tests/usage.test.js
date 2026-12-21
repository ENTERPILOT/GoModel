// Pure-logic tests for the Usage page, ported from the legacy
// usage.test.cjs (query building, facet exclusion, summary shaping,
// entry helpers, chart series).

import test from "node:test";
import assert from "node:assert/strict";

import {
  emptySessionUsage,
  emptyUsagePageSummary,
  shortSessionID,
  usageRetentionHighlight,
  usageRetentionPrefix,
  usageRetentionText,
} from "../src/pages/usage/usage-helpers.js";
import { parseUsageRetentionDays } from "../src/lib/utils/usageRetention.js";
import {
  authKeyDisplayName,
  authKeyInactiveIDs,
  authKeyNameMap,
  authKeyOptionList,
  facetOptionList,
  hiddenAuthKeyCount,
  hiddenUserPathCount,
  knownUserPaths,
  usageLogHasAuthKeys,
  userPathOptionList,
} from "../src/pages/usage/usage-filter-options.js";
import { buildUserPathTree } from "../src/pages/usage/user-path-tree.js";
import { labelColor, usageLogHasLabels } from "../src/pages/usage/usage-labels.js";
import {
  billedCostTitle,
  cachedCostTitle,
  costSourceTooltip,
  hasProviderCache,
  proSavedPercent,
  proSavedPercentText,
  proSavedTitle,
  proSavedValueText,
  providerCacheLabel,
  providerCacheTitle,
  rewriteCostSaved,
  rewriteSavingsVisible,
  rewriteTokenEstimateMethodText,
  rewriteTokensSaved,
  usageEntryCached,
  usageEntryCacheLabel,
  usagePageCostTitle,
  usagePageRequestsTitle,
  usagePageTotalRequests,
  usesResponseCostPricing,
} from "../src/pages/usage/usage-cost-format.js";
import {
  chartWrapHeight,
  divergingDataFrom,
  usageRowsBySelectedValue,
  usageRowTotalTokens,
  userPathUsageChartVisible,
} from "../src/pages/usage/usage-chart-rows.js";
import {
  endpointListSummary,
  endpointOptionsWithSelection,
  endpointsSelected,
  endpointUsageRows,
  foldEndpointUsageByType,
  toggleEndpointSelection,
  usageEndpointOptions,
  usageTypeForOperation,
} from "../src/pages/usage/usage-endpoints.js";
import { horizontalUsageChartConfig } from "../src/pages/usage/usage-chart-config.js";
import {
  emptyUsageFilters,
  sessionUsageQueryParams,
  usageFiltersEmpty,
  usageLogQueryParams,
  usageQuery,
} from "../src/pages/usage/usage-query.js";

test("usesResponseCostPricing detects provider-reported costs", () => {
  assert.equal(usesResponseCostPricing({ cost_source: "openrouter_credits" }), true);
  assert.equal(usesResponseCostPricing({ cost_source: "xai_cost_in_usd_ticks" }), true);
  assert.equal(usesResponseCostPricing({ cost_source: "model_pricing" }), false);
  assert.equal(usesResponseCostPricing({}), false);
});

test("session usage helpers shape bounded pages and compact long ids", () => {
  assert.deepEqual(emptySessionUsage(), { entries: [], total: 0, limit: 50, offset: 0 });
  assert.equal(sessionUsageQueryParams({ limit: 50, offset: 100 }), "&limit=50&offset=100");
  assert.equal(shortSessionID("short-session"), "short-session");
  assert.equal(
    shortSessionID("scoped-0123456789abcdef0123456789abcdef"),
    "scoped-01234567…89abcdef",
  );
});

test("costSourceTooltip explains provider-reported costs", () => {
  assert.equal(
    costSourceTooltip({ cost_source: "openrouter_credits" }),
    "Costs from OpenRouter USD-based credits.",
  );
  assert.equal(
    costSourceTooltip({ cost_source: "xai_cost_in_usd_ticks" }),
    "Costs from xAI usage.cost_in_usd_ticks.",
  );
  assert.equal(costSourceTooltip({ cost_source: "model_pricing" }), "");
});

test("usageEntryCached detects exact and semantic cache types and ignores others", () => {
  assert.equal(usageEntryCached({ cache_type: "exact" }), true);
  assert.equal(usageEntryCached({ cache_type: " Semantic " }), true);
  assert.equal(usageEntryCached({ cache_type: "" }), false);
  assert.equal(usageEntryCached({}), false);
  assert.equal(usageEntryCached({ cache_type: "other" }), false);
});

test("billedCostTitle explains a non-billable row before any markup", () => {
  assert.equal(
    billedCostTitle({ billable: false, markup_percent: 20, markup_selector: "openai/" }),
    "Served by a non-billable provider: tracked and priced, but billed at $0 and not counted against user-path or label budgets",
  );
});

test("billedCostTitle names the markup rule a row was billed at", () => {
  assert.equal(
    billedCostTitle({ markup_percent: 20, markup_selector: "openai/" }),
    "Markup 20% (openai/)",
  );
  assert.equal(billedCostTitle({ markup_percent: 12.5, markup_selector: " " }), "Markup 12.5%");
  assert.equal(billedCostTitle({ markup_percent: 0, markup_selector: "/" }), "Markup 0% (/)");
  assert.equal(billedCostTitle({ billed_cost: 1 }), "No markup");
  assert.equal(billedCostTitle({ markup_percent: "n/a" }), "No markup");
  assert.equal(billedCostTitle(null), "No markup");
});

test("usageEntryCacheLabel returns capitalized cache type or dash", () => {
  assert.equal(usageEntryCacheLabel({ cache_type: "exact" }), "Exact");
  assert.equal(usageEntryCacheLabel({ cache_type: "SEMANTIC" }), "Semantic");
  assert.equal(usageEntryCacheLabel({}), "-");
  assert.equal(usageEntryCacheLabel({ cache_type: "other" }), "-");
});

test("hasProviderCache detects positive cached_input_tokens", () => {
  assert.equal(hasProviderCache({ cached_input_tokens: 100 }), true);
  assert.equal(hasProviderCache({ cached_input_tokens: 0 }), false);
  assert.equal(hasProviderCache({}), false);
  assert.equal(hasProviderCache(null), false);
});

test("providerCacheLabel renders percentage with one decimal", () => {
  assert.equal(providerCacheLabel({ cached_input_tokens: 50, cached_input_ratio: 0.25 }), "25.0%");
  assert.equal(providerCacheLabel({ cached_input_tokens: 1, cached_input_ratio: 0.1234 }), "12.3%");
  assert.equal(providerCacheLabel({}), "");
});

test("providerCacheTitle reports cached and total input tokens, with cache write when present", () => {
  assert.equal(
    providerCacheTitle({ cached_input_tokens: 90, uncached_input_tokens: 50, cache_write_input_tokens: 0 }),
    "90 cached / 140 input tokens",
  );
  assert.equal(
    providerCacheTitle({ cached_input_tokens: 90, uncached_input_tokens: 50, cache_write_input_tokens: 30 }),
    "90 cached / 170 input tokens\n30 cache write",
  );
  assert.equal(providerCacheTitle({}), "");
});

test("cachedCostTitle prepends savings note for cached entries and passes through otherwise", () => {
  assert.equal(
    cachedCostTitle({ cache_type: "exact" }, "12 tokens"),
    "Saved by cache — not charged\n12 tokens",
  );
  assert.equal(cachedCostTitle({ cache_type: "semantic" }, ""), "Saved by cache — not charged");
  assert.equal(cachedCostTitle({}, "12 tokens"), "12 tokens");
  assert.equal(cachedCostTitle({}, ""), "");
});

// --- Query building ---

test("usageQuery includes every active filter, URL-encoded", () => {
  const qs = usageQuery({
    filters: {
      models: ["gpt-5"],
      providers: ["openai"],
      labels: ["env:prod"],
      userPaths: ["/team"],
      session: "session/a",
      authKeys: ["key-a"],
      endpoints: ["/v1/chat/completions", "/v1/messages"],
    },
  });
  assert.equal(
    qs,
    "model=gpt-5&provider=openai&label=env%3Aprod&user_path=%2Fteam&auth_key_id=key-a" +
      "&endpoint=%2Fv1%2Fchat%2Fcompletions&endpoint=%2Fv1%2Fmessages&session_id=session%2Fa",
  );
});

test("usageQuery repeats multi-value filters and skips empty ones", () => {
  const qs = usageQuery({
    filters: { models: ["gpt-5", "claude"], labels: ["env:dev,local", "pr"], userPaths: ["/team/a", "/ops"], authKeys: [], session: "" },
  });
  assert.equal(qs, "model=gpt-5&model=claude&label=env%3Adev%2Clocal&label=pr&user_path=%2Fteam%2Fa&user_path=%2Fops");
  assert.equal(usageQuery({ filters: emptyUsageFilters() }), "");
  assert.equal(usageQuery({ filters: { labels: ["team alpha"] } }), "label=team%20alpha");
});

test("usageQuery honors every filter except the excluded facet", () => {
  const filters = { models: ["gpt-5"], providers: ["openai"], labels: ["env:prod"], userPaths: ["/team"], session: "session-a" };
  const withoutModel = usageQuery({ filters, excludeParam: "model" });
  assert.doesNotMatch(withoutModel, /model=/);
  assert.match(withoutModel, /provider=openai/);
  assert.match(withoutModel, /label=env%3Aprod/);
  assert.match(withoutModel, /user_path=%2Fteam/);

  const withoutSession = usageQuery({ filters, excludeParam: "session_id" });
  assert.doesNotMatch(withoutSession, /session_id=/);
  assert.match(withoutSession, /model=gpt-5/);
});

test("usageFiltersEmpty checks every filter in the table", () => {
  assert.equal(usageFiltersEmpty(emptyUsageFilters()), true);
  assert.equal(usageFiltersEmpty({ ...emptyUsageFilters(), session: "s" }), false);
  assert.equal(usageFiltersEmpty({ ...emptyUsageFilters(), endpoints: ["/v1/messages"] }), false);
});

// --- Request types ---

test("usageTypeForOperation folds operations into the request log's request types", () => {
  assert.equal(usageTypeForOperation("chat_completions"), "chat");
  assert.equal(usageTypeForOperation("audio_transcriptions"), "audio");
  assert.equal(usageTypeForOperation("conversations"), "responses");
  assert.equal(usageTypeForOperation("files"), "batches");
  assert.equal(usageTypeForOperation(""), "other");
  assert.equal(usageTypeForOperation(undefined), "other");
});

test("usageEndpointOptions orders endpoints by request type and describes each", () => {
  const options = usageEndpointOptions([
    { endpoint: "/legacy" },
    { endpoint: "/v1/responses", operation: "responses" },
    { endpoint: "/v1/messages", operation: "chat_completions" },
    { endpoint: "/v1/chat/completions", operation: "chat_completions" },
    { endpoint: "/v1/messages", operation: "chat_completions" },
    null,
  ]);
  assert.deepEqual(
    options.map((option) => [option.value, option.description]),
    [
      ["/v1/chat/completions", "Chat"],
      ["/v1/messages", "Chat"],
      ["/v1/responses", "Responses"],
      ["/legacy", "Other"],
    ],
  );
  assert.equal(options[0].label, "/v1/chat/completions");
  assert.deepEqual(usageEndpointOptions(undefined), []);
});

test("endpointOptionsWithSelection keeps selected endpoints without traffic listed", () => {
  const options = [{ value: "/v1/messages", label: "/v1/messages", description: "Chat" }];
  assert.deepEqual(endpointOptionsWithSelection(options, ["/v1/messages", "/v1/embeddings"]), [
    { value: "/v1/messages", label: "/v1/messages", description: "Chat" },
    { value: "/v1/embeddings", label: "/v1/embeddings" },
  ]);
  assert.deepEqual(endpointOptionsWithSelection(options, []), options);
  assert.deepEqual(endpointOptionsWithSelection(undefined, ["/v1/responses"]), [
    { value: "/v1/responses", label: "/v1/responses" },
  ]);
});

test("toggleEndpointSelection adds missing endpoints and removes a fully selected group", () => {
  const chat = ["/v1/chat/completions", "/v1/messages"];
  assert.deepEqual(toggleEndpointSelection([], chat), chat);
  assert.deepEqual(toggleEndpointSelection(["/v1/messages", "/v1/responses"], chat), [
    "/v1/messages",
    "/v1/responses",
    "/v1/chat/completions",
  ]);
  assert.deepEqual(toggleEndpointSelection([...chat, "/v1/responses"], chat), ["/v1/responses"]);
  assert.deepEqual(toggleEndpointSelection(["/v1/responses"], ["/v1/responses"]), []);
  assert.deepEqual(toggleEndpointSelection(undefined, []), []);

  assert.equal(endpointsSelected(["/v1/messages"], chat), false);
  assert.equal(endpointsSelected([...chat], chat), true);
  assert.equal(endpointsSelected(chat, []), false);
});

test("endpointUsageRows keeps each endpoint separate and tags its type", () => {
  const rows = endpointUsageRows([
    { endpoint: "/v1/messages", operation: "chat_completions", requests: 2 },
    { endpoint: "/v1/chat/completions", operation: "chat_completions", requests: 1 },
    null,
  ]);
  assert.deepEqual(
    rows.map((row) => [row.label, row.type, row.type_label, row.requests]),
    [
      ["/v1/messages", "chat", "Chat", 2],
      ["/v1/chat/completions", "chat", "Chat", 1],
    ],
  );
});

test("foldEndpointUsageByType sums endpoint rows per request type", () => {
  const folded = foldEndpointUsageByType([
    { endpoint: "/v1/messages", operation: "chat_completions", requests: 2, input_tokens: 20, output_tokens: 5, total_tokens: 25, total_cost: null, billed_cost: 0.25 },
    { endpoint: "/v1/chat/completions", operation: "chat_completions", requests: 1, input_tokens: 10, output_tokens: 5, total_tokens: 15, total_cost: 0.5, billed_cost: 0.6, cached_input_tokens: 4 },
    { endpoint: "/v1/audio/speech", operation: "audio_speech", requests: 3, input_tokens: 0, output_tokens: 9, total_tokens: 9, total_cost: null },
    { endpoint: "/legacy", requests: 1, total_tokens: 1 },
    null,
  ]);
  const byType = Object.fromEntries(folded.map((row) => [row.type, row]));

  assert.deepEqual(Object.keys(byType), ["chat", "audio", "other"]);
  assert.deepEqual(byType.chat.endpoints, ["/v1/chat/completions", "/v1/messages"]);
  assert.equal(byType.chat.label, "Chat");
  assert.equal(byType.chat.requests, 3);
  assert.equal(byType.chat.total_tokens, 40);
  assert.equal(byType.chat.cached_input_tokens, 4);
  assert.equal(byType.chat.total_cost, 0.5, "a null cost does not erase priced rows");
  assert.equal(byType.chat.billed_cost, 0.85);
  assert.equal(byType.audio.total_cost, null, "all-unpriced types stay unpriced");
  assert.equal(byType.audio.billed_cost, null);
  assert.equal(byType.other.label, "Other");
  assert.deepEqual(foldEndpointUsageByType(undefined), []);
});

test("endpointListSummary caps the visible endpoints", () => {
  assert.equal(endpointListSummary([]), "-");
  assert.equal(endpointListSummary(["/a", "/b"]), "/a, /b");
  assert.equal(endpointListSummary(["/a", "/b", "/c", "/d", "/e"]), "/a, /b, /c +2");
});

// --- API key filter and column ---

test("authKeyNameMap maps ids to names, falling back to the id", () => {
  assert.deepEqual(
    authKeyNameMap([{ id: "k1", name: "CI" }, { id: "k2", name: " " }, { name: "no id" }, null]),
    { k1: "CI", k2: "k2" },
  );
  assert.deepEqual(authKeyNameMap(null), {});
});

test("same-name keys stay distinguishable in the API key filter and log column", () => {
  const names = authKeyNameMap([
    { id: "k1", name: "ci-deploy", redacted_value: "sk_gom_...abcd" },
    { id: "k2", name: "ci-deploy", redacted_value: "sk_gom_...wxyz" },
    { id: "k3", name: "batch", redacted_value: "sk_gom_...q1q1" },
  ]);
  assert.deepEqual(
    authKeyOptionList(names, []).map((option) => option.label),
    ["batch", "ci-deploy (sk_gom_...abcd)", "ci-deploy (sk_gom_...wxyz)"],
  );
  assert.equal(authKeyDisplayName("k2", names), "ci-deploy (sk_gom_...wxyz)");
  assert.equal(authKeyDisplayName("k3", names), "batch");
});

test("authKeyDisplayName prefers the key name, then a short id", () => {
  const names = { k1: "CI" };
  assert.equal(authKeyDisplayName("k1", names), "CI");
  assert.equal(
    authKeyDisplayName("0f8b2c1e-5d4a-4b7e-9c3f-8a6d2e1b7c90", names),
    shortSessionID("0f8b2c1e-5d4a-4b7e-9c3f-8a6d2e1b7c90"),
  );
  assert.equal(authKeyDisplayName("", names), "-");
});

test("authKeyOptionList sorts by name and keeps an unknown active key", () => {
  const names = { k2: "Zeta", k1: "Alpha" };
  assert.deepEqual(authKeyOptionList(names, []), [
    { id: "k1", name: "Alpha", value: "k1", label: "Alpha" },
    { id: "k2", name: "Zeta", value: "k2", label: "Zeta" },
  ]);
  assert.deepEqual(
    authKeyOptionList(names, ["gone", "k1"]).map((option) => option.id),
    ["k1", "gone", "k2"],
  );
  assert.deepEqual(authKeyOptionList({}, []), []);
});

test("authKeyInactiveIDs marks deactivated and expired keys", () => {
  const now = Date.parse("2026-06-01T00:00:00Z");
  const keys = [
    { id: "live", active: true },
    { id: "off", active: false, deactivated_at: "2026-05-01T00:00:00Z" },
    { id: "old", active: true, expires_at: "2026-05-31T00:00:00Z" },
    { id: "later", active: true, expires_at: "2026-07-01T00:00:00Z" },
  ];
  assert.deepEqual(authKeyInactiveIDs(keys, now), { off: true, old: true });
  assert.deepEqual(authKeyInactiveIDs(null, now), {});
});

test("authKeyOptionList hides inactive keys unless shown or selected", () => {
  const names = { k1: "Alpha", k2: "Beta", k3: "Gamma" };
  const inactive = { k2: true, k3: true };
  const ids = (active, options) => authKeyOptionList(names, active, options).map((option) => option.id);

  assert.deepEqual(ids([], { inactive }), ["k1"]);
  assert.deepEqual(ids([], { inactive, showInactive: true }), ["k1", "k2", "k3"]);
  assert.deepEqual(ids(["k3"], { inactive }), ["k1", "k3"]);
  assert.deepEqual(ids([]), ["k1", "k2", "k3"]);

  assert.equal(hiddenAuthKeyCount(names, [], inactive), 2);
  assert.equal(hiddenAuthKeyCount(names, ["k3"], inactive), 1);
  assert.equal(hiddenAuthKeyCount(names, [], {}), 0);
});

test("knownUserPaths keeps paths with a policy or an active key", () => {
  const known = knownUserPaths([
    { user_path: "/team", configured: false, key_count: 0, active_key_count: 0 },
    { user_path: "/team/alice", configured: true, key_count: 0, active_key_count: 0 },
    { user_path: "/team/bob", configured: false, key_count: 2, active_key_count: 1 },
    { user_path: "/team/carol", configured: false, key_count: 1, active_key_count: 0 },
  ]);
  assert.deepEqual([...known].sort(), ["/team/alice", "/team/bob"]);
});

test("userPathOptionList hides unknown paths unless shown or selected", () => {
  const paths = ["/team/alice", "/team/alice/laptop", "/team/carol", "/old"];
  const known = new Set(["/team/alice"]);

  assert.deepEqual(userPathOptionList(paths, [], { known }), ["/team/alice"]);
  assert.deepEqual(userPathOptionList(paths, [], { known, showInactive: true }), paths);
  assert.deepEqual(userPathOptionList(paths, ["/old"], { known }), ["/team/alice", "/old"]);
  assert.equal(hiddenUserPathCount(paths, [], known), 3);
  assert.equal(hiddenUserPathCount(paths, ["/old"], known), 2);
});

test("userPathOptionList fails open without a known path set", () => {
  const paths = ["/team/alice", "/old"];
  assert.deepEqual(userPathOptionList(paths, [], { known: null }), paths);
  assert.deepEqual(userPathOptionList(paths, []), paths);
  assert.equal(hiddenUserPathCount(paths, [], null), 0);
});

test("hidden user paths keep the ancestors and scope root of known paths", () => {
  const paths = ["/team", "/team/alice/laptop", "/team/carol"];
  const visible = userPathOptionList(paths, [], { known: new Set(["/team/alice/laptop"]) });
  const tree = buildUserPathTree(visible, "/team");
  assert.equal(tree[0].path, "/team");
  assert.deepEqual(tree[0].children.map((node) => node.path), ["/team/alice"]);
  assert.deepEqual(tree[0].children[0].children.map((node) => node.path), ["/team/alice/laptop"]);
});

test("usageLogHasAuthKeys shows the column for keyed entries or an active filter", () => {
  assert.equal(usageLogHasAuthKeys("", [{ id: "u1" }]), false);
  assert.equal(usageLogHasAuthKeys("", [{ id: "u1", auth_key_id: "k1" }]), true);
  assert.equal(usageLogHasAuthKeys(["k1"], []), true);
  assert.equal(usageLogHasAuthKeys([], [{ id: "u1" }]), false);
});

test("usageLogQueryParams includes cache_mode=all by default so cached records are returned", () => {
  const qs = usageLogQueryParams({ limit: 50, offset: 0, hideCached: false, search: "" });
  assert.match(qs, /limit=50/);
  assert.match(qs, /offset=0/);
  assert.match(qs, /cache_mode=all/);
  assert.doesNotMatch(qs, /cache_mode=uncached/);
  assert.doesNotMatch(qs, /search=/);
});

test("usageLogQueryParams switches to cache_mode=uncached when hide-cached is on", () => {
  const qs = usageLogQueryParams({ limit: 50, offset: 100, hideCached: true, search: "" });
  assert.match(qs, /cache_mode=uncached/);
  assert.match(qs, /offset=100/);
});

test("usageLogQueryParams URL-encodes the search term", () => {
  const qs = usageLogQueryParams({ limit: 50, offset: 0, hideCached: false, search: "team alpha" });
  assert.match(qs, /search=team%20alpha/);
});

// --- Facet options ---

test("facetOptionList sorts choices and keeps a stale selection listed", () => {
  assert.deepEqual(facetOptionList(["prod", "alpha"], ""), ["alpha", "prod"]);
  assert.deepEqual(facetOptionList(["gpt-5"], ""), ["gpt-5"]);
  assert.deepEqual(facetOptionList(["prod", "alpha"], "removed"), ["alpha", "prod", "removed"]);
  assert.deepEqual(facetOptionList(["prod", "alpha"], "prod"), ["alpha", "prod"]);
  assert.deepEqual(facetOptionList(["prod"], ["gone", "prod"]), ["gone", "prod"]);
});

// --- Stat cards ---

test("usage page stat cards follow the log cache scope and derive hits from the two summaries", () => {
  const uncached = { total_requests: 90, total_cost: 1.5, total_input_cost: 1.0, total_output_cost: 0.5 };
  const all = { total_requests: 100 };

  // Default log view shows cached rows, so the card counts all rows.
  assert.equal(usagePageTotalRequests(uncached, all, false), 100);
  assert.equal(usagePageRequestsTitle(uncached, all, false), "90 to providers + 10 from cache");
  assert.equal(usagePageCostTitle(uncached), "$1.00 input + $0.50 output");

  // Hiding cached rows narrows the card to provider requests, like the log.
  assert.equal(usagePageTotalRequests(uncached, all, true), 90);
  assert.equal(usagePageRequestsTitle(uncached, all, true), "10 cached requests hidden");

  // No cached traffic: plain count, no tooltip.
  assert.equal(usagePageTotalRequests(uncached, { total_requests: 90 }, false), 90);
  assert.equal(usagePageRequestsTitle(uncached, { total_requests: 90 }, false), "");

  assert.equal(usagePageCostTitle({}), "");
});

test("usage page Pro Saved card shows only when rewriters saved tokens", () => {
  // No savings reported: card hidden, zero-safe values.
  assert.equal(rewriteSavingsVisible({ total_requests: 10 }), false);
  assert.equal(rewriteTokensSaved({ total_requests: 10 }), 0);
  assert.equal(rewriteCostSaved({ total_requests: 10 }), null);
  assert.equal(proSavedTitle({ total_requests: 10 }, "tokens"), "");

  // Savings with pricing: card visible, tokens and cost both available.
  const withSavings = { rewrite_tokens_saved: 4200, rewrite_cost_saved: 0.0125 };
  assert.equal(rewriteSavingsVisible(withSavings), true);
  assert.equal(rewriteTokensSaved(withSavings), 4200);
  assert.equal(rewriteCostSaved(withSavings), 0.0125);
  assert.equal(
    rewriteTokenEstimateMethodText(),
    "Estimated at 4 net characters removed per token",
  );
  assert.match(
    proSavedTitle(withSavings, "tokens"),
    /^4,200 estimated prompt token-transmissions removed across provider requests\nEstimated at 4 net characters removed per token\nSavings are summed per provider request; resent conversation history is counted again\n\$0\.0125 estimated gross input cost avoided\nPrompt-cache changes caused by rewriting are not included/,
  );

  // Savings without pricing: tokens still surface, cost stays null.
  assert.equal(rewriteSavingsVisible({ rewrite_tokens_saved: 100, rewrite_cost_saved: null }), true);
  assert.equal(rewriteCostSaved({ rewrite_tokens_saved: 100, rewrite_cost_saved: null }), null);

  // Defensive: negative or garbage totals never surface.
  assert.equal(rewriteSavingsVisible({ rewrite_tokens_saved: -5 }), false);
  assert.equal(rewriteSavingsVisible({ rewrite_tokens_saved: "NaN?" }), false);
});

test("Pro Saved value and share follow the Tokens/Costs mode", () => {
  const summary = {
    total_input_tokens: 8000,
    total_output_tokens: 4000,
    total_tokens: 12000,
    total_cost: 0.08,
    rewrite_tokens_saved: 2000,
    rewrite_cost_saved: 0.02,
  };

  // Tokens mode: removed prompt tokens in the overview's short form,
  // 2000 / (8000 input + 2000 saved) = 20%. Output is deliberately ignored.
  assert.equal(proSavedValueText(summary, "tokens"), "2K");
  assert.equal(proSavedPercentText(summary, "tokens"), "20.0% less");

  // Short form scales like the overview cards; exact counts live in the title.
  assert.equal(proSavedValueText({ rewrite_tokens_saved: 2186 }, "tokens"), "2.2K");
  assert.equal(proSavedValueText({ rewrite_tokens_saved: 3_400_000 }, "tokens"), "3.4M");
  assert.equal(proSavedValueText({ rewrite_tokens_saved: 840 }, "tokens"), "840");
  assert.match(
    proSavedTitle({ rewrite_tokens_saved: 2186 }, "tokens"),
    /^2,186 estimated prompt token-transmissions/,
  );

  // Costs mode: priced savings against the recorded spend, same 20%.
  assert.equal(proSavedValueText(summary, "costs"), "$0.02");
  assert.equal(proSavedPercentText(summary, "costs"), "20.0% less");

  // Tiny but non-zero shares stay visible rather than rounding to 0.0%.
  assert.equal(
    proSavedPercentText(
      { total_input_tokens: 10_000_000, rewrite_tokens_saved: 1 },
      "tokens",
    ),
    "<0.1% less",
  );

  // No pricing in costs mode: the value renders, the share is suppressed.
  const unpriced = {
    total_input_tokens: 900,
    total_cost: null,
    rewrite_tokens_saved: 100,
  };
  assert.equal(proSavedValueText(unpriced, "costs"), "---");
  assert.equal(proSavedPercentText(unpriced, "costs"), "");
  assert.equal(proSavedPercent(unpriced, "costs"), null);
  assert.equal(proSavedPercentText(unpriced, "tokens"), "10.0% less");

  // Priced savings against an unpriced period: the baseline is unknown, not
  // zero, so the value still renders but the share must stay suppressed
  // rather than claim the period was all savings.
  const savedButUnpriced = {
    total_input_tokens: 900,
    total_cost: null,
    rewrite_tokens_saved: 100,
    rewrite_cost_saved: 0.02,
  };
  assert.equal(proSavedValueText(savedButUnpriced, "costs"), "$0.02");
  assert.equal(proSavedPercent(savedButUnpriced, "costs"), null);
  assert.equal(proSavedPercentText(savedButUnpriced, "costs"), "");

  // Same for a missing token baseline.
  assert.equal(proSavedPercentText({ rewrite_tokens_saved: 100 }, "tokens"), "");

  // A genuinely zero baseline is knowable, so the share still renders.
  assert.equal(
    proSavedPercentText({ total_input_tokens: 0, rewrite_tokens_saved: 100 }, "tokens"),
    "100.0% less",
  );

  // No savings at all: nothing to show in either mode.
  assert.equal(proSavedPercentText({ total_input_tokens: 500 }, "tokens"), "");
  assert.equal(proSavedPercentText({}, "costs"), "");
});

test("emptyUsagePageSummary carries the cache split and rewrite fields", () => {
  const summary = emptyUsagePageSummary();
  assert.equal(summary.total_requests, 0);
  assert.equal(summary.uncached_input_tokens, 0);
  assert.equal(summary.cached_input_tokens, 0);
  assert.equal(summary.cache_write_input_tokens, 0);
  assert.equal(summary.total_cost, null);
  assert.equal(summary.total_billed_cost, null);
  assert.equal(summary.rewrite_tokens_saved, 0);
  assert.equal(summary.rewrite_cost_saved, null);
  assert.equal(summary.routing_cost_saved, null);
});

test("Pro Saved card folds routing_cost_saved into visibility, totals, and tooltips", () => {
  const routingOnly = {
    total_cost: 0.30,
    total_input_tokens: 1000,
    routing_cost_saved: 0.10,
  };
  assert.equal(rewriteSavingsVisible(routingOnly), true);
  assert.equal(proSavedValueText(routingOnly, "costs"), "$0.10");
  assert.equal(proSavedValueText(routingOnly, "tokens"), "$0.10");
  assert.equal(proSavedPercentText(routingOnly, "costs"), "25.0% less");
  assert.match(proSavedTitle(routingOnly, "costs"), /\$0\.10 estimated cost avoided via model routing/);

  const combined = {
    total_cost: 0.60,
    total_input_tokens: 8000,
    rewrite_tokens_saved: 2000,
    rewrite_cost_saved: 0.10,
    routing_cost_saved: 0.30,
  };
  assert.equal(proSavedValueText(combined, "costs"), "$0.40");
  assert.equal(proSavedPercentText(combined, "costs"), "40.0% less");
  assert.equal(proSavedValueText(combined, "tokens"), "2K");
});

// --- Labels ---

test("usageLogHasLabels reflects aggregates, active filter, or labelled entries", () => {
  assert.equal(usageLogHasLabels([], "", [{ labels: null }, {}]), false);
  assert.equal(usageLogHasLabels([], "", [{ labels: ["alpha"] }]), true);
  assert.equal(usageLogHasLabels([], "alpha", []), true);
  assert.equal(usageLogHasLabels([], ["alpha"], []), true);
  assert.equal(usageLogHasLabels([], [], []), false);
  assert.equal(usageLogHasLabels([{ label: "alpha" }], "", []), true);
});

test("labelColor is deterministic and stays inside the palette", () => {
  assert.equal(labelColor("prod"), labelColor("prod"));
  assert.match(labelColor("prod"), /^#[0-9a-f]{6}$/);
  assert.match(labelColor(""), /^#[0-9a-f]{6}$/);
});

// --- Breakdown rows and chart series ---

test("usageRowTotalTokens uses total_tokens and falls back to input plus output", () => {
  assert.equal(usageRowTotalTokens({ total_tokens: 155, input_tokens: 120, output_tokens: 30 }), 155);
  assert.equal(usageRowTotalTokens({ input_tokens: 120, output_tokens: 30 }), 150);
  assert.equal(usageRowTotalTokens(null), 0);
});

test("usageRowsBySelectedValue orders by tokens or costs depending on mode", () => {
  const rows = [
    { model: "a", total_tokens: 10, total_cost: 5 },
    { model: "b", total_tokens: 30, total_cost: 1 },
  ];
  assert.deepEqual(
    usageRowsBySelectedValue(rows, false).map((r) => r.model),
    ["b", "a"],
  );
  assert.deepEqual(
    usageRowsBySelectedValue(rows, true).map((r) => r.model),
    ["a", "b"],
  );
});

test("userPathUsageChartVisible hides the chart for the sole root path", () => {
  assert.equal(userPathUsageChartVisible([]), false);
  assert.equal(userPathUsageChartVisible([{ user_path: "/" }]), false);
  assert.equal(userPathUsageChartVisible([{ user_path: "" }]), false);
  assert.equal(userPathUsageChartVisible([{ user_path: "/team" }]), true);
  assert.equal(userPathUsageChartVisible([{ user_path: "/" }, { user_path: "/team" }]), true);
});

test("divergingDataFrom splits paid input from cache series in tokens mode", () => {
  const rows = [
    {
      model: "a",
      input_tokens: 100,
      output_tokens: 40,
      uncached_input_tokens: 60,
      cached_input_tokens: 30,
      cache_write_input_tokens: 10,
      local_cached_input_tokens: 5,
      local_cached_output_tokens: 7,
    },
  ];
  const series = divergingDataFrom(rows, (r) => r.model, false);
  assert.deepEqual(series.labels, ["a"]);
  assert.deepEqual(series.inputs, [70]); // uncached + cache write
  assert.deepEqual(series.outputs, [40]);
  assert.deepEqual(series.prompts, [30]);
  assert.deepEqual(series.localIns, [5]);
  assert.deepEqual(series.localOuts, [7]);
});

test("divergingDataFrom falls back to full input when the cache split is absent", () => {
  const series = divergingDataFrom(
    [{ model: "a", input_tokens: 100, output_tokens: 40 }],
    (r) => r.model,
    false,
  );
  assert.deepEqual(series.inputs, [100]);
});

test("divergingDataFrom caps the prompt-cached cost at the recorded input cost", () => {
  const series = divergingDataFrom(
    [{ model: "a", input_cost: 1.0, output_cost: 0.4, cached_input_cost: 2.5 }],
    (r) => r.model,
    true,
  );
  assert.deepEqual(series.prompts, [1.0]);
  assert.deepEqual(series.inputs, [0]); // input cost minus capped prompt cost
  assert.deepEqual(series.outputs, [0.4]);
  assert.deepEqual(series.localIns, [0]); // no local cost series in costs mode
  assert.deepEqual(series.localOuts, [0]);
});

test("divergingDataFrom folds rows past the top 10 into Other", () => {
  const rows = [];
  for (let i = 0; i < 12; i++) {
    rows.push({ model: "m" + i, input_tokens: 100 - i, output_tokens: 1, total_tokens: 101 - i });
  }
  const series = divergingDataFrom(rows, (r) => r.model, false);
  assert.equal(series.labels.length, 11);
  assert.equal(series.labels[10], "Other");
  // The two smallest rows (input 90 + 89) folded together.
  assert.equal(series.inputs[10], 179);
  assert.equal(series.outputs[10], 2);
});

test("chartWrapHeight grows with the row count with a floor of 200", () => {
  assert.equal(chartWrapHeight(0), 200);
  assert.equal(chartWrapHeight(1), 200);
  assert.equal(chartWrapHeight(10), 10 * 32 + 72);
});

// --- Chart config ---

const chartTestColors = {
  grid: "#111",
  text: "#222",
  tooltipBg: "#333",
  tooltipBorder: "#444",
  tooltipText: "#555",
};

test("horizontalUsageChartConfig negates input-side series in the diverging view", () => {
  const series = {
    inputs: [70],
    outputs: [40],
    prompts: [30],
    localIns: [5],
    localOuts: [7],
  };
  const config = horizontalUsageChartConfig(chartTestColors, ["a"], series, {
    stacked: false,
    costs: false,
  });
  assert.equal(config.type, "bar");
  assert.equal(config.options.indexAxis, "y");
  const byLabel = Object.fromEntries(config.data.datasets.map((d) => [d.label, d.data]));
  assert.deepEqual(byLabel["Input Tokens"], [-70]);
  assert.deepEqual(byLabel["Output Tokens"], [40]);
  assert.deepEqual(byLabel["Prompt Cached"], [-30]);
  assert.deepEqual(byLabel["Locally Cached (Input)"], [-5]);
  assert.deepEqual(byLabel["Locally Cached (Output)"], [7]);
});

test("horizontalUsageChartConfig piles everything rightward in the stacked view", () => {
  const series = { inputs: [70], outputs: [40], prompts: [30], localIns: [0], localOuts: [0] };
  const config = horizontalUsageChartConfig(chartTestColors, ["a"], series, {
    stacked: true,
    costs: false,
  });
  const byLabel = Object.fromEntries(config.data.datasets.map((d) => [d.label, d.data]));
  assert.deepEqual(byLabel["Input Tokens"], [70]);
  assert.deepEqual(byLabel["Prompt Cached"], [30]);
  // Zero-valued cache series are dropped entirely.
  assert.equal(byLabel["Locally Cached (Input)"], undefined);
  assert.equal(byLabel["Locally Cached (Output)"], undefined);
});

test("horizontalUsageChartConfig uses cost labels and no local series in costs mode", () => {
  const series = { inputs: [0.6], outputs: [0.4], prompts: [0.1], localIns: [5], localOuts: [7] };
  const config = horizontalUsageChartConfig(chartTestColors, ["a"], series, {
    stacked: false,
    costs: true,
  });
  const labels = config.data.datasets.map((d) => d.label);
  assert.deepEqual(labels, ["Input Cost", "Output Cost", "Prompt Cached Cost"]);
  // Axis ticks format as dollars in costs mode.
  assert.equal(config.options.scales.x.ticks.callback(-1.5), "$1.50");
});

test("usageRetentionText describes finite and indefinite retention", () => {
  assert.equal(usageRetentionText("90"), "Usage logs are retained for 90 days.");
  assert.equal(usageRetentionText("1"), "Usage logs are retained for 1 day.");
  assert.equal(usageRetentionText("0"), "Usage logs are retained indefinitely.");
});

test("usageRetentionText hides missing or invalid retention values", () => {
  assert.equal(usageRetentionText(undefined), "");
  assert.equal(usageRetentionText("-1"), "");
  assert.equal(usageRetentionText("unknown"), "");
});

test("parseUsageRetentionDays separates indefinite retention from missing values", () => {
  assert.equal(parseUsageRetentionDays("90"), 90);
  assert.equal(parseUsageRetentionDays(" 30 "), 30);
  assert.equal(parseUsageRetentionDays("0"), 0);
  assert.equal(parseUsageRetentionDays(undefined), null);
  assert.equal(parseUsageRetentionDays(null), null);
  assert.equal(parseUsageRetentionDays(""), null);
  assert.equal(parseUsageRetentionDays("-1"), null);
  assert.equal(parseUsageRetentionDays("1.5"), null);
  assert.equal(parseUsageRetentionDays("unknown"), null);
});

test("usageRetentionPrefix and usageRetentionHighlight split finite and indefinite retention", () => {
  assert.equal(usageRetentionPrefix("90"), "Usage logs are retained for ");
  assert.equal(usageRetentionHighlight("90"), "90 days");

  assert.equal(usageRetentionPrefix("1"), "Usage logs are retained for ");
  assert.equal(usageRetentionHighlight("1"), "1 day");

  assert.equal(usageRetentionPrefix("0"), "Usage logs are retained ");
  assert.equal(usageRetentionHighlight("0"), "indefinitely");
});

test("usageRetentionPrefix and usageRetentionHighlight hide missing or invalid retention values", () => {
  assert.equal(usageRetentionPrefix(undefined), "");
  assert.equal(usageRetentionHighlight(undefined), "");
  assert.equal(usageRetentionPrefix("-1"), "");
  assert.equal(usageRetentionHighlight("-1"), "");
});
