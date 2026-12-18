import test from "node:test";
import assert from "node:assert/strict";

import {
  apiAccessEntryPrivileged,
  apiAccessGroupState,
  authKeyActive,
  authKeyDeactivated,
  authKeyExpired,
  authKeyMCPSelectorOptions,
  authKeyUnderPath,
  authKeyUserPathValidationError,
  apiAccessLimitsTitle,
  buildAPIAccess,
  buildCreateAuthKeyPayload,
  countInactiveAuthKeys,
  defaultAuthKeyForm,
  duplicateNameWarning,
  filterAuthKeys,
  grantableAPIAccessGroups,
  labelChipStyle,
  lastUsedCellState,
  labelColor,
  listedAuthKeys,
  normalizeAuthKeyUserPath,
  parseAuthKeyAllowedMCP,
  parseAuthKeyAllowedModels,
  parseAuthKeyLabels,
  retentionDaysFromConfig,
  sortAuthKeys,
  splitAPIAccess,
} from "../src/pages/auth-keys/authKeysLogic.js";

const NOW = Date.parse("2026-07-25T12:00:00Z");

function authKey(overrides) {
  return {
    id: "k1",
    name: "ci-deploy",
    description: "",
    user_path: "",
    labels: [],
    redacted_value: "sk_gom_...abcd",
    enabled: true,
    active: true,
    ...overrides,
  };
}

test("buildCreateAuthKeyPayload serializes date-only expirations to the end of the selected UTC day", () => {
  const { payload, error } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
    expires_at: "2026-04-01",
  });
  assert.equal(error, undefined);
  assert.equal(payload.expires_at, "2026-04-01T23:59:59Z");
});

test("buildCreateAuthKeyPayload omits expires_at when no date is selected", () => {
  const { payload } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
  });
  assert.equal("expires_at" in payload, false);
});

test("buildCreateAuthKeyPayload sends the API access the form selects", () => {
  const standard = buildCreateAuthKeyPayload({ ...defaultAuthKeyForm(), name: "ci-deploy" });
  assert.deepEqual(standard.payload.api_access, ["standard"]);
  assert.equal("dashboard_access" in standard.payload, false);
  assert.equal("passthrough_access" in standard.payload, false);

  const seat = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "seat",
    api_access_groups: [],
    api_access_patterns: "post  /p/openrouter/v1/chat/completions\n",
  });
  assert.deepEqual(seat.payload.api_access, ["post /p/openrouter/v1/chat/completions"]);

  const empty = buildCreateAuthKeyPayload({ ...defaultAuthKeyForm(), name: "none", api_access_groups: [] });
  assert.equal(empty.payload, undefined);
  assert.match(empty.error, /at least one group/);
});

test("buildAPIAccess orders groups, drops what standard covers, and keeps patterns as written", () => {
  assert.deepEqual(buildAPIAccess(["admin", "openai", "standard", "passthrough"], "").access, [
    "standard",
    "passthrough",
    "admin",
  ]);
  assert.deepEqual(buildAPIAccess(["info", "openai"], " /v1/files/* \n\nGET /v1/batches/*\n/v1/files/*").access, [
    "openai",
    "/v1/files/*",
    "GET /v1/batches/*",
  ]);
  assert.deepEqual(buildAPIAccess(["info"], "/v1/files/*").access, ["info", "/v1/files/*"]);
  assert.deepEqual(buildAPIAccess(undefined, "/v1/embeddings").access, ["/v1/embeddings"]);
});

test("buildAPIAccess rejects a line that is not a pattern, so a group cannot be typed in", () => {
  for (const line of ["admin", "passthrough", "v1/models", "GET", "POST /v1/a b", "GET POST /v1/models"]) {
    const built = buildAPIAccess(["standard"], line);
    assert.equal(built.access, undefined, line);
    assert.match(built.error, /is not an endpoint pattern/, line);
  }
});

test("buildAPIAccess takes an empty list only where one is optional", () => {
  assert.match(buildAPIAccess([], "").error, /Select at least one group/);
  assert.deepEqual(buildAPIAccess([], " \n", { optional: true }), { access: [] });
  assert.match(buildAPIAccess([], "embeddings", { optional: true }).error, /is not an endpoint pattern/);
});

test("apiAccessLimitsTitle lists each limiting path with its entries", () => {
  assert.equal(apiAccessLimitsTitle(undefined), "");
  assert.equal(
    apiAccessLimitsTitle([
      { user_path: "/", api_access: ["standard"] },
      { user_path: "/team", api_access: ["openai", "POST /v1beta/models/*"] },
    ]),
    "/: standard\n/team: openai, POST /v1beta/models/*",
  );
});

test("splitAPIAccess is the inverse of buildAPIAccess for a canonical list", () => {
  const access = ["standard", "admin", "POST /p/openrouter/v1/chat/completions", "/v1/files/*"];
  const { groups, patterns } = splitAPIAccess(access);
  assert.deepEqual(groups, ["standard", "admin"]);
  assert.equal(patterns, "POST /p/openrouter/v1/chat/completions\n/v1/files/*");
  assert.deepEqual(buildAPIAccess(groups, patterns).access, access);
  assert.deepEqual(splitAPIAccess(undefined), { groups: [], patterns: "" });
});

test("apiAccessEntryPrivileged marks the admin and passthrough groups and patterns below /p", () => {
  for (const entry of ["admin", "passthrough", "/p/*", "POST /p/openrouter/v1/chat/completions", "/p"]) {
    assert.equal(apiAccessEntryPrivileged(entry), true, entry);
  }
  for (const entry of ["standard", "openai", "info", "/v1/files/*", "GET /proxy/x", "/v1/p/x"]) {
    assert.equal(apiAccessEntryPrivileged(entry), false, entry);
  }
});

test("apiAccessGroupState offers the privileged groups only to a credential that may grant them", () => {
  const none = {};
  const onPath = { onPath: true };
  const global = { onPath: true, global: true };

  // Ordinary groups are always offered; standard ticks the ones it covers.
  assert.equal(apiAccessGroupState("openai", [], [], none), "open");
  assert.equal(apiAccessGroupState("standard", ["standard"], [], none), "open");
  assert.equal(apiAccessGroupState("openai", ["standard"], [], none), "covered");
  assert.equal(apiAccessGroupState("passthrough", ["standard"], [], none), "hidden");

  // Admin takes keys:grant_access over the key's path, to add or to remove.
  assert.equal(apiAccessGroupState("admin", [], [], none), "hidden");
  assert.equal(apiAccessGroupState("admin", [], [], onPath), "open");
  assert.equal(apiAccessGroupState("admin", ["admin"], ["admin"], none), "locked");
  assert.equal(apiAccessGroupState("admin", ["admin"], ["admin"], onPath), "open");

  // Passthrough takes the whole gateway to add, the key's path to remove.
  assert.equal(apiAccessGroupState("passthrough", [], [], onPath), "hidden");
  assert.equal(apiAccessGroupState("passthrough", [], [], global), "open");
  assert.equal(apiAccessGroupState("passthrough", ["passthrough"], ["passthrough"], none), "locked");
  assert.equal(apiAccessGroupState("passthrough", ["passthrough"], ["passthrough"], onPath), "open");
});

test("grantableAPIAccessGroups drops privileged groups the credential may not hand out", () => {
  const ticked = ["standard", "passthrough", "admin"];
  assert.deepEqual(grantableAPIAccessGroups(ticked, [], {}), ["standard"]);
  assert.deepEqual(grantableAPIAccessGroups(ticked, [], { onPath: true }), ["standard", "admin"]);
  assert.deepEqual(grantableAPIAccessGroups(ticked, [], { onPath: true, global: true }), ticked);
  // What the key already holds is kept, so saving does not take it away.
  assert.deepEqual(grantableAPIAccessGroups(ticked, ["passthrough", "admin"], {}), ticked);
});

test("buildCreateAuthKeyPayload normalizes user paths before sending them", () => {
  const { payload, error } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
    user_path: " team//alpha/service/ ",
  });
  assert.equal(error, undefined);
  assert.equal(payload.user_path, "/team/alpha/service");
});

test("buildCreateAuthKeyPayload parses comma-separated labels and omits them when empty", () => {
  const withLabels = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
    labels: " team-a , batch,, team-a ",
  });
  assert.deepEqual(withLabels.payload.labels, ["team-a", "batch"]);

  const noLabels = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
    labels: " , ",
  });
  assert.equal(noLabels.payload.labels, undefined);
});

test("buildCreateAuthKeyPayload trims the description and omits empty optional fields", () => {
  const { payload } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: " ci-deploy ",
    description: "  deploy key  ",
  });
  assert.equal(payload.name, "ci-deploy");
  assert.equal(payload.description, "deploy key");
  assert.equal(payload.user_path, undefined);
  assert.equal(payload.labels, undefined);
});

test("buildCreateAuthKeyPayload rejects a missing name", () => {
  const { payload, error } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "   ",
  });
  assert.equal(payload, undefined);
  assert.equal(error, "Name is required.");
});

test("duplicateNameWarning says when the name is taken and whether that key is active", () => {
  const live = authKey({ id: "live", name: "ci-deploy" });
  const retired = authKey({ id: "old", name: "batch", enabled: false, active: false, deactivated_at: "2026-07-01T00:00:00Z" });
  const expired = authKey({ id: "exp", name: "nightly", expires_at: "2026-07-01T00:00:00Z" });
  const keys = [live, retired, expired];

  assert.equal(duplicateNameWarning(keys, "fresh", "", NOW), "");
  assert.equal(duplicateNameWarning(keys, "   ", "", NOW), "");
  // Case is not folded, matching the backend.
  assert.equal(duplicateNameWarning(keys, "CI-deploy", "", NOW), "");
  assert.match(duplicateNameWarning(keys, "  ci-deploy ", "", NOW), /^An active API key is already named "ci-deploy"\./);
  assert.match(duplicateNameWarning(keys, "batch", "", NOW), /^An inactive API key is already named "batch"\./);
  assert.match(duplicateNameWarning(keys, "nightly", "", NOW), /^An inactive API key/);
  // An active match wins over an inactive one.
  assert.match(
    duplicateNameWarning([...keys, authKey({ id: "live2", name: "batch" })], "batch", "", NOW),
    /^An active API key/,
  );
  // Renaming a key to its own name is not a collision.
  assert.equal(duplicateNameWarning(keys, "ci-deploy", "live", NOW), "");
});

test("buildCreateAuthKeyPayload still builds a payload for a name already in use", () => {
  const { payload, error } = buildCreateAuthKeyPayload({ ...defaultAuthKeyForm(), name: "ci-deploy" });
  assert.equal(error, undefined);
  assert.equal(payload.name, "ci-deploy");
});

test("buildCreateAuthKeyPayload rejects invalid user paths before sending the request", () => {
  const { payload, error } = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci-deploy",
    user_path: "/team/../alpha",
  });
  assert.equal(payload, undefined);
  assert.equal(error, 'User path cannot contain "." or ".." segments.');
});

test("authKeyUserPathValidationError flags dot and colon segments only", () => {
  assert.equal(authKeyUserPathValidationError(""), "");
  assert.equal(authKeyUserPathValidationError("/team/alpha"), "");
  assert.equal(
    authKeyUserPathValidationError("/team/./alpha"),
    'User path cannot contain "." or ".." segments.',
  );
  assert.equal(
    authKeyUserPathValidationError("team/a:b"),
    'User path cannot contain ":" segments.',
  );
});

test("normalizeAuthKeyUserPath canonicalizes paths and drops invalid ones", () => {
  assert.equal(normalizeAuthKeyUserPath(""), "");
  assert.equal(normalizeAuthKeyUserPath("team-a"), "/team-a");
  assert.equal(normalizeAuthKeyUserPath(" /team / alpha "), "/team/alpha");
  assert.equal(normalizeAuthKeyUserPath(" team//alpha/service/ "), "/team/alpha/service");
  assert.equal(normalizeAuthKeyUserPath("/team/../alpha"), "");
});

test("parseAuthKeyLabels trims, de-duplicates, and preserves order", () => {
  assert.deepEqual(parseAuthKeyLabels(" team-a , batch,, team-a "), ["team-a", "batch"]);
  assert.deepEqual(parseAuthKeyLabels(" , "), []);
  assert.deepEqual(parseAuthKeyLabels(""), []);
  assert.deepEqual(parseAuthKeyLabels(null), []);
});


test("authKeyExpired only fires for a parseable expiration in the past", () => {
  assert.equal(authKeyExpired(authKey(), NOW), false);
  assert.equal(authKeyExpired(authKey({ expires_at: "2026-07-24T23:59:59Z" }), NOW), true);
  assert.equal(authKeyExpired(authKey({ expires_at: "2026-07-26T23:59:59Z" }), NOW), false);
  assert.equal(authKeyExpired(authKey({ expires_at: "not-a-date" }), NOW), false);
});

test("authKeyDeactivated distinguishes deactivation from expiration", () => {
  assert.equal(authKeyDeactivated(authKey({ expires_at: "2020-01-01T00:00:00Z", active: false })), false);
  assert.equal(authKeyDeactivated(authKey({ deactivated_at: "2026-07-01T00:00:00Z", active: false })), true);
  assert.equal(authKeyDeactivated(authKey({ enabled: false })), true);
});

test("authKeyActive re-checks expiration locally on top of the backend flag", () => {
  assert.equal(authKeyActive(authKey(), NOW), true);
  assert.equal(authKeyActive(authKey({ active: false }), NOW), false);
  // Expired since the list was fetched, so the backend still reports active.
  assert.equal(authKeyActive(authKey({ active: true, expires_at: "2026-07-25T11:00:00Z" }), NOW), false);
});

test("authKeyActive never reports a deactivated key as active", () => {
  // A payload claiming active:true alongside deactivation would otherwise be
  // shown by the filter while sorting ranked it with the deactivated keys.
  const byTimestamp = authKey({ active: true, deactivated_at: "2026-07-01T00:00:00Z" });
  const byFlag = authKey({ active: true, enabled: false });
  assert.equal(authKeyActive(byTimestamp, NOW), false);
  assert.equal(authKeyActive(byFlag, NOW), false);

  const keys = [authKey({ id: "live", name: "live" }), byTimestamp, byFlag];
  assert.deepEqual(filterAuthKeys(keys, { now: NOW }).map((k) => k.name), ["live"]);
  assert.equal(countInactiveAuthKeys(keys, NOW), 2);
  assert.equal(sortAuthKeys(keys, NOW)[0].name, "live");
});

test("filterAuthKeys hides inactive keys unless they are requested", () => {
  const keys = [
    authKey({ id: "live", name: "live" }),
    authKey({ id: "dead", name: "dead", active: false, deactivated_at: "2026-07-01T00:00:00Z" }),
    authKey({ id: "old", name: "old", active: false, expires_at: "2026-07-01T00:00:00Z" }),
  ];
  assert.deepEqual(
    filterAuthKeys(keys, { now: NOW }).map((k) => k.id),
    ["live"],
  );
  assert.deepEqual(
    filterAuthKeys(keys, { showInactive: true, now: NOW }).map((k) => k.id),
    ["live", "dead", "old"],
  );
  assert.equal(countInactiveAuthKeys(keys, NOW), 2);
});

test("filterAuthKeys matches the query case-insensitively across searchable fields", () => {
  const keys = [
    authKey({ id: "a", name: "ci-deploy", labels: ["team-a"] }),
    authKey({ id: "b", name: "ops", description: "On-call rotation" }),
    authKey({ id: "c", name: "batch", user_path: "/team/alpha" }),
    authKey({ id: "d", name: "tokened", redacted_value: "sk_gom_...wxyz" }),
  ];
  const ids = (query) => filterAuthKeys(keys, { query, now: NOW }).map((k) => k.id);
  assert.deepEqual(ids("TEAM-A"), ["a"]);
  assert.deepEqual(ids("on-call"), ["b"]);
  assert.deepEqual(ids("/team/alpha"), ["c"]);
  assert.deepEqual(ids("wxyz"), ["d"]);
  assert.deepEqual(ids("  "), ["a", "b", "c", "d"]);
  assert.deepEqual(ids("nothing"), []);
});

test("sortAuthKeys puts live keys first by remaining lifetime, deactivated last", () => {
  const keys = [
    authKey({ id: "1", name: "expires-soon", expires_at: "2026-07-26T00:00:00Z" }),
    authKey({ id: "2", name: "deactivated-old", active: false, deactivated_at: "2026-01-01T00:00:00Z" }),
    authKey({ id: "3", name: "never-expires" }),
    authKey({ id: "4", name: "expired", active: false, expires_at: "2026-07-01T00:00:00Z" }),
    authKey({ id: "5", name: "expires-later", expires_at: "2027-01-01T00:00:00Z" }),
    authKey({ id: "6", name: "deactivated-recent", active: false, deactivated_at: "2026-07-01T00:00:00Z" }),
    authKey({ id: "7", name: "expired-earlier", active: false, expires_at: "2026-02-01T00:00:00Z" }),
  ];
  assert.deepEqual(
    sortAuthKeys(keys, NOW).map((k) => k.name),
    [
      "never-expires",
      "expires-later",
      "expires-soon",
      "expired",
      "expired-earlier",
      "deactivated-recent",
      "deactivated-old",
    ],
  );
});

test("sortAuthKeys breaks ties by name and leaves the input untouched", () => {
  const keys = [authKey({ id: "1", name: "zeta" }), authKey({ id: "2", name: "alpha" })];
  assert.deepEqual(sortAuthKeys(keys, NOW).map((k) => k.name), ["alpha", "zeta"]);
  assert.deepEqual(keys.map((k) => k.name), ["zeta", "alpha"]);
  assert.deepEqual(sortAuthKeys(undefined, NOW), []);
});

test("filterAuthKeys tolerates a missing list", () => {
  assert.deepEqual(filterAuthKeys(undefined, { now: NOW }), []);
  assert.equal(countInactiveAuthKeys(null, NOW), 0);
});

test("labelColor is deterministic and feeds the chip style custom property", () => {
  assert.equal(labelColor("team-a"), labelColor("team-a"));
  assert.match(labelColor("team-a"), /^#[0-9a-f]{6}$/);
  assert.equal(labelChipStyle("x"), "--label-color: " + labelColor("x"));
});

test("buildCreateAuthKeyPayload sends allowed_models only when the field lists selectors", () => {
  const empty = buildCreateAuthKeyPayload({ ...defaultAuthKeyForm(), name: "ci" });
  assert.equal(empty.payload.allowed_models, undefined);

  const restricted = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "ci",
    allowed_models: "anthropic/*, openai/gpt-4o\nanthropic/*",
  });
  assert.deepEqual(restricted.payload.allowed_models, ["anthropic/*", "openai/gpt-4o"]);
  assert.deepEqual(parseAuthKeyAllowedModels(""), []);
  assert.deepEqual(defaultAuthKeyForm().allowed_models, []);
  assert.deepEqual(parseAuthKeyAllowedModels(["anthropic/*", "openai/gpt-4o, gpt-4o"]), ["anthropic/*", "openai/gpt-4o", "gpt-4o"]);
});

test("filterAuthKeys matches allowed model selectors", () => {
  const keys = [
    authKey({ id: "k1", name: "a", allowed_models: ["anthropic/"] }),
    authKey({ id: "k2", name: "b" }),
  ];
  assert.deepEqual(filterAuthKeys(keys, { query: "anthropic" }).map((k) => k.id), ["k1"]);
});

test("buildCreateAuthKeyPayload sends allowed_mcp only when the field lists selectors", () => {
  const empty = buildCreateAuthKeyPayload({ ...defaultAuthKeyForm(), name: "agent" });
  assert.equal(empty.payload.allowed_mcp, undefined);
  assert.deepEqual(defaultAuthKeyForm().allowed_mcp, []);

  const restricted = buildCreateAuthKeyPayload({
    ...defaultAuthKeyForm(),
    name: "agent",
    allowed_mcp: ["exa/web_search_exa", "github/*, exa/web_search_exa"],
  });
  assert.deepEqual(restricted.payload.allowed_mcp, ["exa/web_search_exa", "github/*"]);
  assert.deepEqual(parseAuthKeyAllowedMCP(""), []);
});

test("authKeyMCPSelectorOptions offers one whole-server selector per slug", () => {
  const options = authKeyMCPSelectorOptions(["github", "exa", "github", ""]);
  assert.deepEqual(options.map((option) => option.value), ["exa/*", "github/*"]);
  assert.ok(options.every((option) => option.description));
  assert.deepEqual(authKeyMCPSelectorOptions(undefined), []);
});

test("filterAuthKeys matches MCP access selectors", () => {
  const keys = [
    authKey({ id: "k1", name: "a", allowed_mcp: ["exa/web_search_exa"] }),
    authKey({ id: "k2", name: "b" }),
  ];
  assert.deepEqual(filterAuthKeys(keys, { query: "web_search" }).map((k) => k.id), ["k1"]);
});

test("filterAuthKeys userPath keeps the path and its subtree on segment boundaries", () => {
  const keys = [
    authKey({ id: "root", user_path: "/acme" }),
    authKey({ id: "child", user_path: "/acme/eng/alice" }),
    authKey({ id: "sibling", user_path: "/acme-old" }),
    authKey({ id: "elsewhere", user_path: "/other/acme", description: "acme" }),
    authKey({ id: "unbound", user_path: "" }),
  ];
  assert.deepEqual(filterAuthKeys(keys, { userPath: "/acme" }).map((k) => k.id), ["root", "child"]);
  assert.deepEqual(filterAuthKeys(keys, { userPath: "acme/eng" }).map((k) => k.id), ["child"]);
  assert.equal(filterAuthKeys(keys, { userPath: "" }).length, 5);
  assert.equal(authKeyUnderPath(authKey({ user_path: "/x" }), "/"), true);
  assert.equal(authKeyUnderPath(authKey({ user_path: "" }), "/acme"), false);
});

test("lastUsedCellState shows the timestamp whenever a request log entry exists", () => {
  assert.equal(lastUsedCellState("2026-08-26T23:39:51Z", null, true), "used");
  assert.equal(lastUsedCellState("2026-08-26T23:39:51Z", 0, true), "used");
  assert.equal(lastUsedCellState("2026-08-26T23:39:51Z", 30, true), "used");
});

test("lastUsedCellState: retention disabled (0 days) means a missing entry is never-used", () => {
  assert.equal(lastUsedCellState(null, 0, true), "never");
});

test("lastUsedCellState: a retention window makes a missing entry possibly-outside", () => {
  assert.equal(lastUsedCellState(null, 30, true), "outside");
});

test("lastUsedCellState: unknown retention keeps the state no_records", () => {
  assert.equal(lastUsedCellState(null, null, true), "no_records");
  assert.equal(lastUsedCellState(null, undefined, true), "no_records");
  assert.equal(lastUsedCellState(null, -1, true), "no_records");
});

test("lastUsedCellState: an unavailable lookup stays unavailable at any retention", () => {
  assert.equal(lastUsedCellState(null, 0, false), "unavailable");
  assert.equal(lastUsedCellState(null, 30, false), "unavailable");
  assert.equal(lastUsedCellState(null, null, false), "unavailable");
});

test("retentionDaysFromConfig passes known windows and the forever marker through", () => {
  assert.equal(retentionDaysFromConfig("30"), 30);
  assert.equal(retentionDaysFromConfig("0"), 0);
  assert.equal(retentionDaysFromConfig(7), 7);
});

test("retentionDaysFromConfig yields null for unknown or invalid values", () => {
  assert.equal(retentionDaysFromConfig(undefined), null);
  assert.equal(retentionDaysFromConfig(null), null);
  assert.equal(retentionDaysFromConfig(""), null);
  assert.equal(retentionDaysFromConfig("abc"), null);
  assert.equal(retentionDaysFromConfig("-5"), null);
});

test("listedAuthKeys hides deactivated keys only under the soft-and-hide policy", () => {
  const keys = [
    authKey({ id: "live" }),
    authKey({ id: "expired", active: false, expires_at: "2026-07-01T00:00:00Z" }),
    authKey({ id: "revoked", active: false, enabled: false, deactivated_at: "2026-07-01T00:00:00Z" }),
  ];
  const ids = (policy) => listedAuthKeys(keys, policy).map((k) => k.id);

  assert.deepEqual(ids(""), ["live", "expired", "revoked"]);
  assert.deepEqual(ids("soft"), ["live", "expired", "revoked"]);
  assert.deepEqual(ids("hard"), ["live", "expired", "revoked"]);
  // An expired key was never deleted, so it stays behind "Show inactive".
  assert.deepEqual(ids("soft-and-hide"), ["live", "expired"]);
  assert.equal(countInactiveAuthKeys(listedAuthKeys(keys, "soft-and-hide"), NOW), 1);
  assert.deepEqual(listedAuthKeys(null, "soft-and-hide"), []);
});
