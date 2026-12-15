// Usage page state shapes: empty results for the summaries, the usage log
// and the session breakdown, and the short session id display.
// Kept free of Svelte/DOM dependencies so node:test can exercise it.

import * as m from "../../lib/paraglide/messages.js";

// emptyUsagePageSummary: the filtered usage-page summaries carry the cache
// split and rewrite-savings fields on top of the shared totals.
export function emptyUsagePageSummary() {
  return {
    total_requests: 0,
    total_input_tokens: 0,
    total_output_tokens: 0,
    total_tokens: 0,
    uncached_input_tokens: 0,
    cached_input_tokens: 0,
    cache_write_input_tokens: 0,
    total_input_cost: null,
    total_output_cost: null,
    total_cost: null,
    total_billed_cost: null,
    rewrite_tokens_saved: 0,
    rewrite_cost_saved: null,
    routing_cost_saved: null,
  };
}

export function emptyUsageLog() {
  return { entries: [], total: 0, limit: 50, offset: 0 };
}

export function emptySessionUsage() {
  return { entries: [], total: 0, limit: 50, offset: 0 };
}

export function shortSessionID(value) {
  const sessionID = String(value || "").trim();
  if (sessionID.length <= 26) return sessionID || "-";
  return sessionID.slice(0, 15) + "…" + sessionID.slice(-8);
}

// --- Retention note ---------------------------------------------------------
// `raw` is the raw USAGE_RETENTION_DAYS runtime-config value.

function usageRetentionDays(raw) {
  if (raw === undefined || raw === null || String(raw).trim() === "")
    return null;

  const days = Number(raw);
  if (!Number.isInteger(days) || days < 0) return null;
  return days;
}

export function usageRetentionText(raw) {
  const days = usageRetentionDays(raw);
  if (days === null) return "";
  return usageRetentionPrefix(raw) + usageRetentionHighlight(raw) + ".";
}

export function usageRetentionPrefix(raw) {
  const days = usageRetentionDays(raw);
  if (days === null) return "";
  return days === 0
    ? m.usage_retention_prefix_indefinite()
    : m.usage_retention_prefix_days();
}

export function usageRetentionHighlight(raw) {
  const days = usageRetentionDays(raw);
  if (days === null) return "";
  if (days === 0) return m.usage_retention_indefinitely();
  return m.usage_retention_days({ count: days });
}
