import test from "node:test";
import assert from "node:assert/strict";

import {
  PAGE_REQUIREMENTS,
  PENDING_ACCESS,
  accessAllows,
  accessAllowsListed,
  accessAllowsListedSubject,
  accessCan,
  accessCanAttemptGlobally,
  accessCanGlobally,
  accessScopeFor,
  normalizeScopePath,
  accessIsGrantRoot,
  pageVisible,
  parseAccessScope,
  scopeAllows,
  scopedSubjectAllowed,
} from "../src/lib/stores/accessScope.js";

// Every dashboard route id (the keys of pageComponents in App.svelte).
const ALL_PAGES = [
  "overview",
  "usage",
  "budgets",
  "rate-limits",
  "models",
  "playground",
  "workflows",
  "requests",
  "guardrails",
  "mcp-servers",
  "providers-config",
  "auth-keys",
  "users",
  "settings",
];

// The pages hidden from a scoped key before permissions existed.
const LEGACY_GLOBAL_ONLY_PAGES = ["providers-config", "models", "workflows", "guardrails", "mcp-servers"];

const globalKey = parseAccessScope({ scope: "global" });
const scopedKey = parseAccessScope({ scope: "user_path", user_path: "/team/alpha" });
const auditor = parseAccessScope({
  scope: "user_path",
  user_path: "/users/alice@example.com",
  role: "auditor",
  permissions: {
    "usage:read": "/",
    "request_logs:read": "/",
    "keys:read": "/",
    "keys:write": "/users/alice@example.com",
  },
});

test("parseAccessScope treats anything but a scoped payload as global", () => {
  const global = { scope: "global", userPath: "", role: "", permissions: null };
  assert.deepEqual(parseAccessScope(null), global);
  assert.deepEqual(parseAccessScope("nope"), global);
  assert.deepEqual(parseAccessScope([]), global);
  assert.deepEqual(parseAccessScope({}), global);
  assert.deepEqual(parseAccessScope({ scope: "global" }), global);
  assert.deepEqual(parseAccessScope({ scope: "user_path" }), global);
  assert.deepEqual(parseAccessScope({ scope: "user_path", user_path: "/" }), global);
  assert.deepEqual(parseAccessScope({ scope: "user_path", user_path: "/a/../b" }), global);
});

test("parseAccessScope canonicalizes a scoped payload", () => {
  assert.deepEqual(parseAccessScope({ scope: "user_path", user_path: "team/alpha/" }), {
    scope: "user_path",
    userPath: "/team/alpha",
    role: "",
    permissions: null,
  });
});

test("parseAccessScope reads the role and the permission map", () => {
  assert.deepEqual(auditor, {
    scope: "user_path",
    userPath: "/users/alice@example.com",
    role: "auditor",
    permissions: {
      "usage:read": "/",
      "request_logs:read": "/",
      "keys:read": "/",
      "keys:write": "/users/alice@example.com",
    },
  });
  assert.equal(parseAccessScope({ scope: "global", role: "  admin " }).role, "admin");
  assert.equal(parseAccessScope({ scope: "global", role: 7 }).role, "");
  assert.equal(parseAccessScope({ scope: "global", role: null }).role, "");
});

test("parseAccessScope treats a malformed permissions field as absent", () => {
  for (const permissions of [undefined, null, "all", 1, true, ["usage:read"]]) {
    assert.equal(parseAccessScope({ scope: "global", permissions }).permissions, null, String(permissions));
  }
  // An empty map is a present field: every permission is denied.
  assert.deepEqual(parseAccessScope({ scope: "global", permissions: {} }).permissions, {});
});

test("parseAccessScope normalizes permission scopes and drops unusable ones", () => {
  const parsed = parseAccessScope({
    scope: "global",
    permissions: {
      "usage:read": " team/alpha/ ",
      "keys:read": "",
      "keys:write": "/a/../b",
      "users:read": null,
      "users:write": 3,
      "budgets:read": { path: "/" },
      "  ": "/",
      "settings:read": "/",
    },
  });
  assert.deepEqual(parsed.permissions, { "usage:read": "/team/alpha", "settings:read": "/" });
});

test("normalizeScopePath canonicalizes and rejects unsafe segments", () => {
  assert.equal(normalizeScopePath(""), "");
  assert.equal(normalizeScopePath("/"), "/");
  assert.equal(normalizeScopePath(" team / alpha "), "/team/alpha");
  assert.equal(normalizeScopePath("/team//alpha/"), "/team/alpha");
  assert.equal(normalizeScopePath("/team/../alpha"), "");
  assert.equal(normalizeScopePath("/team/a:b"), "");
});

test("scopeAllows mirrors the backend subtree rule", () => {
  assert.equal(scopeAllows("", "/anything"), true);
  assert.equal(scopeAllows("/", "/anything"), true);
  assert.equal(scopeAllows("/team/alpha", "/team/alpha"), true);
  assert.equal(scopeAllows("/team/alpha", "team/alpha/service"), true);
  assert.equal(scopeAllows("/team/alpha", "/team/alpha-2"), false);
  assert.equal(scopeAllows("/team/alpha", "/team"), false);
  assert.equal(scopeAllows("/team/alpha", "/team/beta"), false);
  assert.equal(scopeAllows("/team/alpha", ""), false);
  assert.equal(scopeAllows("/team/alpha", "/"), false);
});

test("without a permission map every permission is held over the credential scope", () => {
  for (const permission of [undefined, "keys:write", "settings:write", "made:up"]) {
    assert.equal(accessCan(globalKey, permission), true);
    assert.equal(accessCanGlobally(globalKey, permission), true);
    assert.equal(accessCanAttemptGlobally(globalKey, permission), true);
    assert.equal(accessScopeFor(globalKey, permission), "");
    assert.equal(accessAllows(globalKey, "/anything", permission), true);

    assert.equal(accessCan(scopedKey, permission), true);
    assert.equal(accessCanGlobally(scopedKey, permission), false);
    assert.equal(accessCanAttemptGlobally(scopedKey, permission), true, "left to the server, as before");
    assert.equal(accessScopeFor(scopedKey, permission), "/team/alpha");
    assert.equal(accessAllows(scopedKey, "/team/alpha/svc", permission), true);
    assert.equal(accessAllows(scopedKey, "/team/beta", permission), false);
  }
});

test("with a permission map a missing permission is denied", () => {
  assert.equal(accessCan(auditor, "usage:read"), true);
  assert.equal(accessCan(auditor, "keys:write"), true);
  assert.equal(accessCan(auditor, "keys:grant_access"), false);
  assert.equal(accessCan(auditor, "request_bodies:read"), false);
  assert.equal(accessCan(auditor, "toString"), false, "inherited object keys are not grants");

  assert.equal(accessCanGlobally(auditor, "usage:read"), true);
  assert.equal(accessCanGlobally(auditor, "keys:write"), false);
  assert.equal(accessCanGlobally(auditor, "settings:read"), false);
  assert.equal(accessCanAttemptGlobally(auditor, "usage:read"), true);
  assert.equal(accessCanAttemptGlobally(auditor, "keys:write"), false);
  assert.equal(accessCanAttemptGlobally(auditor, "usage:write"), false);

  const nothing = parseAccessScope({ scope: "global", permissions: {} });
  assert.equal(accessCan(nothing, "usage:read"), false);
  assert.equal(accessCanGlobally(nothing, "usage:read"), false);
  assert.equal(accessAllows(nothing, "/anything", "usage:read"), false);
});

test("each permission carries its own scope, replacing the credential scope", () => {
  // Wider than the credential scope: the top-level user path does not narrow it.
  assert.equal(accessScopeFor(auditor, "usage:read"), "");
  assert.equal(accessAllows(auditor, "/team/beta", "usage:read"), true);
  // Narrower than another permission of the same identity.
  assert.equal(accessScopeFor(auditor, "keys:write"), "/users/alice@example.com");
  assert.equal(accessAllows(auditor, "/users/alice@example.com/laptop", "keys:write"), true);
  assert.equal(accessAllows(auditor, "/users/bob@example.com", "keys:write"), false);
  assert.equal(accessAllows(auditor, "/", "keys:write"), false);
  // A denied permission admits nothing, even though its scope reads as "".
  assert.equal(accessScopeFor(auditor, "users:write"), "");
  assert.equal(accessAllows(auditor, "/users/alice@example.com", "users:write"), false);
  // No permission asks about the credential scope.
  assert.equal(accessScopeFor(auditor), "/users/alice@example.com");

  const narrowed = parseAccessScope({ scope: "global", permissions: { "budgets:write": "/team/alpha" } });
  assert.equal(accessCanGlobally(narrowed), true);
  assert.equal(accessScopeFor(narrowed, "budgets:write"), "/team/alpha");
});

test("accessAllowsListed limits rows only under a permission map", () => {
  // Legacy credentials: the server already filtered the list.
  assert.equal(accessAllowsListed(globalKey, "", "keys:write"), true);
  assert.equal(accessAllowsListed(scopedKey, "", "keys:write"), true);
  assert.equal(accessAllowsListed(scopedKey, "/team/alpha/svc", "keys:write"), true);

  assert.equal(accessAllowsListed(auditor, "/users/alice@example.com/laptop", "keys:write"), true);
  assert.equal(accessAllowsListed(auditor, "/users/bob@example.com", "keys:write"), false);
  assert.equal(accessAllowsListed(auditor, "", "keys:write"), false, "a row without a path is the gateway's");
  assert.equal(accessAllowsListed(auditor, undefined, "usage:read"), true);
  assert.equal(accessAllowsListed(auditor, "/users/alice@example.com", "keys:grant_access"), false);
});

test("accessAllowsListedSubject treats non-user-path rules as gateway-wide", () => {
  assert.equal(accessAllowsListedSubject(scopedKey, false, "openai", "rate_limits:write"), true);
  assert.equal(accessAllowsListedSubject(scopedKey, true, "/elsewhere", "rate_limits:write"), true);

  const role = parseAccessScope({
    scope: "global",
    permissions: { "budgets:write": "/team/alpha", "rate_limits:write": "/" },
  });
  assert.equal(accessAllowsListedSubject(role, true, "/team/alpha/svc", "budgets:write"), true);
  assert.equal(accessAllowsListedSubject(role, true, "/team/beta", "budgets:write"), false);
  assert.equal(accessAllowsListedSubject(role, false, "team", "budgets:write"), false);
  assert.equal(accessAllowsListedSubject(role, false, "openai", "rate_limits:write"), true);
  assert.equal(accessAllowsListedSubject(role, true, "/team/beta", "rate_limits:write"), true);
  assert.equal(accessAllowsListedSubject(role, true, "/team/alpha", "users:write"), false);
});

test("an absent permissions field reproduces the scope-only visibility for every page", () => {
  for (const page of ALL_PAGES) {
    assert.equal(pageVisible(page, globalKey), true, page);
    assert.equal(pageVisible(page, scopedKey), !LEGACY_GLOBAL_ONLY_PAGES.includes(page), page);
    // A malformed field is an absent one.
    const malformed = parseAccessScope({ scope: "user_path", user_path: "/team/alpha", permissions: "all" });
    assert.equal(pageVisible(page, malformed), !LEGACY_GLOBAL_ONLY_PAGES.includes(page), page);
  }
  assert.equal(pageVisible("no-such-page", scopedKey), true);
});

test("the requirement table only names real pages", () => {
  for (const page of Object.keys(PAGE_REQUIREMENTS)) {
    assert.ok(ALL_PAGES.includes(page), page);
  }
  for (const page of LEGACY_GLOBAL_ONLY_PAGES) {
    assert.equal(PAGE_REQUIREMENTS[page].global, true, page);
  }
});

test("with a permission map a page needs its read permission", () => {
  const visible = (state) => ALL_PAGES.filter((page) => pageVisible(page, state)).sort();
  const always = ["overview", "playground", "settings"];

  assert.deepEqual(visible(auditor), [...always, "auth-keys", "requests", "usage"].sort());
  assert.deepEqual(visible(parseAccessScope({ scope: "global", permissions: {} })), always);

  // Write permissions open no page on their own.
  const writer = parseAccessScope({ scope: "global", permissions: { "keys:write": "/", "models:write": "/" } });
  assert.deepEqual(visible(writer), always);

  // Gateway-wide pages need the grant on "/"; the others any subtree.
  const subtree = parseAccessScope({
    scope: "global",
    permissions: {
      "models:read": "/team/alpha",
      "providers:read": "/team/alpha",
      "workflows:read": "/team/alpha",
      "guardrails:read": "/team/alpha",
      "mcp:read": "/team/alpha",
      "budgets:read": "/team/alpha",
      "rate_limits:read": "/team/alpha",
      "users:read": "/team/alpha",
    },
  });
  assert.deepEqual(visible(subtree), [...always, "budgets", "rate-limits", "users"].sort());

  const everything = Object.fromEntries(
    Object.values(PAGE_REQUIREMENTS).map((requirement) => [requirement.permission, "/"]),
  );
  assert.deepEqual(visible(parseAccessScope({ scope: "global", permissions: everything })), [...ALL_PAGES].sort());
});

test("scopedSubjectAllowed gates budget and rate-limit forms by scope", () => {
  assert.equal(scopedSubjectAllowed(false, "", "label", "team"), true);
  assert.equal(scopedSubjectAllowed(false, "", "provider", "openai"), true);
  // The rule on the scope root is the credential's own limit.
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "user_path", "/team/alpha"), false);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "user_path", "team/alpha/"), false);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "user_path", "/team/alpha/svc"), true);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "user_path", "/team/beta"), false);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "user_path", "/team/alpha-2"), false);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "label", "/team/alpha"), false);
  assert.equal(scopedSubjectAllowed(true, "/team/alpha", "provider", "openai"), false);
});

test("PENDING_ACCESS holds no permission and hides every gated page", () => {
  for (const permission of ["usage:read", "keys:write", "providers:write"]) {
    assert.equal(accessCan(PENDING_ACCESS, permission), false, permission);
    assert.equal(accessCanGlobally(PENDING_ACCESS, permission), false, permission);
    assert.equal(accessCanAttemptGlobally(PENDING_ACCESS, permission), false, permission);
  }
  for (const page of Object.keys(PAGE_REQUIREMENTS)) {
    assert.equal(pageVisible(page, PENDING_ACCESS), false, page);
  }
  for (const page of ["overview", "playground", "settings"]) {
    assert.equal(pageVisible(page, PENDING_ACCESS), true, page);
  }
});

test("accessIsGrantRoot marks the root of a limited grant", () => {
  const role = parseAccessScope({ scope: "global", permissions: { "users:write": "/team", "budgets:write": "/" } });
  assert.equal(accessIsGrantRoot(role, "/team", "users:write"), true);
  assert.equal(accessIsGrantRoot(role, "team/", "users:write"), true);
  assert.equal(accessIsGrantRoot(role, "/team/a", "users:write"), false);
  assert.equal(accessIsGrantRoot(role, "/", "budgets:write"), false);
  assert.equal(accessIsGrantRoot(role, "/team", "keys:write"), false);
  // Without a permission map the credential scope is the grant.
  const scopedKey = parseAccessScope({ scope: "user_path", user_path: "/team" });
  assert.equal(accessIsGrantRoot(scopedKey, "/team", "users:write"), true);
  assert.equal(accessIsGrantRoot(parseAccessScope(null), "/team", "users:write"), false);
});
