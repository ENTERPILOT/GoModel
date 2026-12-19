// parseUsageRetentionDays normalizes the USAGE_RETENTION_DAYS runtime-config
// value: null when the key is absent or invalid, 0 when usage is kept forever,
// or the finite retention window in days.
export function parseUsageRetentionDays(raw) {
  if (raw === undefined || raw === null || String(raw).trim() === "") {
    return null;
  }

  const days = Number(raw);
  if (!Number.isInteger(days) || days < 0) return null;
  return days;
}
