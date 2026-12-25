import test from "node:test";
import assert from "node:assert/strict";

import {
  GRANULARITIES,
  normalizeLiveTokensGranularity,
} from "../src/pages/overview/liveTokensLogic.js";

test("all configured live token bucket preferences round-trip", () => {
  for (const value of Object.keys(GRANULARITIES)) {
    assert.equal(normalizeLiveTokensGranularity(value), value);
  }
});

test("unknown, absent and inherited bucket preferences are rejected", () => {
  for (const value of [null, undefined, "", "day", "unknown", "__proto__", "constructor", "toString", 42, {}]) {
    assert.equal(normalizeLiveTokensGranularity(value), null);
  }
});
