// Shared runtime-config flags from GET /admin/runtime/config. Feature gates
// (sidebar visibility, page sections) read these flags; ensureLoaded() shares
// the in-flight request so parallel page fetches never duplicate the GET, and
// a failed load leaves the store unloaded so the next caller retries instead
// of trusting an empty config.

import { getJSON } from "$lib/api/client.js";

const CONFIG_KEYS = [
  "DEMO_MODE",
  "FAILOVER_ENABLED",
  "LOGGING_ENABLED",
  "LOGGING_RETENTION_DAYS",
  "USAGE_ENABLED",
  "USAGE_RETENTION_DAYS",
  "BUDGETS_ENABLED",
  "RATE_LIMITS_ENABLED",
  "PER_CHILD_QUOTAS_ENABLED",
  "INVOICE_EXPORT_ENABLED",
  "BILLED_BUDGETS_ENABLED",
  "GUARDRAILS_ENABLED",
  "PLUGINS_ENABLED",
  "CACHE_ENABLED",
  "REDIS_URL",
  "SEMANTIC_CACHE_ENABLED",
  "USAGE_PRICING_RECALCULATION_ENABLED",
  "PRICING_MARKUPS_ENABLED",
  "DASHBOARD_LIVE_LOGS_ENABLED",
  "MCP_ENABLED",
  "MCP_TOOL_DISCOVERY",
  "VIRTUAL_MODEL_STRATEGIES",
  "EXTENSION_CAPABILITIES",
  "USER_PATH_HEADER",
  "API_KEY_DELETION_POLICY",
  "LICENSE_BADGE",
  "LICENSE_TRIAL",
  "LICENSE_EXPIRES_AT",
  "LICENSE_VALID_UNTIL",
  "LICENSE_NOTICE_DAYS",
  "LICENSE_WARNING_DAYS",
];

// Strategies every gateway supports; used when the backend predates the
// VIRTUAL_MODEL_STRATEGIES key.
const DEFAULT_VM_STRATEGIES = ["round_robin", "cost", "failover"];

class RuntimeConfigStore {
  config = $state({});
  loaded = $state(false);
  #inflight = null;

  flag(name) {
    const value = this.config && this.config[name];
    return String(value || "")
      .trim()
      .toLowerCase();
  }

  booleanFlag(name, defaultValue) {
    const value = this.flag(name);
    if (value === "") {
      return !!defaultValue;
    }
    return value === "on" || value === "true" || value === "1";
  }

  // virtualModelStrategies lists the load-balancing strategies this
  // deployment supports (comma-separated server-side). The backend is the
  // source of truth so extension-provided strategies only show up where
  // they actually do something.
  virtualModelStrategies() {
    const list = this.flag("VIRTUAL_MODEL_STRATEGIES")
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
    return list.length > 0 ? list : DEFAULT_VM_STRATEGIES;
  }

  // extensionCapabilities lists active runtime capabilities reported by
  // registered extensions (comma-separated server-side), preserving case.
  extensionCapabilities() {
    const raw =
      this.config && this.config.EXTENSION_CAPABILITIES != null
        ? String(this.config.EXTENSION_CAPABILITIES)
        : "";
    return raw
      .split(",")
      .map((s) => s.trim())
      .filter(Boolean);
  }

  hasExtensionCapability(name) {
    const needle = String(name || "")
      .trim()
      .toLowerCase();
    return (
      needle !== "" &&
      this.extensionCapabilities().some((cap) => cap.toLowerCase() === needle)
    );
  }

  // userPathHeader is the canonical header name the gateway reads user paths
  // from (USER_PATH_HEADER), or "" when the backend predates the key or the
  // config has not loaded; callers fall back to the default name.
  userPathHeader() {
    return String((this.config && this.config.USER_PATH_HEADER) || "").trim();
  }

  // cacheVisible is a tri-source gate: an explicit CACHE_ENABLED wins;
  // otherwise Redis/semantic-cache presence decides.
  cacheVisible() {
    const explicit = this.flag("CACHE_ENABLED");
    if (explicit !== "") {
      return this.booleanFlag("CACHE_ENABLED", false);
    }
    const redis = this.flag("REDIS_URL");
    const semantic = this.flag("SEMANTIC_CACHE_ENABLED");
    if (redis === "" && semantic === "") {
      return true;
    }
    return (
      this.booleanFlag("REDIS_URL", false) ||
      this.booleanFlag("SEMANTIC_CACHE_ENABLED", false)
    );
  }

  requestLogsVisible() {
    return this.booleanFlag("LOGGING_ENABLED", true);
  }

  usageVisible() {
    return this.booleanFlag("USAGE_ENABLED", true);
  }

  // usageRetentionDays is how far back the gateway keeps usage rows, 0 when
  // it keeps them forever (or the backend predates the key). Callers clamp
  // queries to this so they never ask for a range the database cannot hold.
  usageRetentionDays() {
    const raw = String((this.config && this.config.USAGE_RETENTION_DAYS) || "").trim();
    if (raw === "") return 0;
    const days = Number(raw);
    return Number.isFinite(days) && days > 0 ? Math.floor(days) : 0;
  }

  budgetsVisible() {
    return this.booleanFlag("BUDGETS_ENABLED", true);
  }

  rateLimitsVisible() {
    return this.booleanFlag("RATE_LIMITS_ENABLED", true);
  }

  quotaTemplatesVisible() {
    return this.booleanFlag("PER_CHILD_QUOTAS_ENABLED", false);
  }

  // invoiceExportVisible gates the Usage page's invoice export, which a
  // GoModel Pro invoice_export entitlement unlocks.
  invoiceExportVisible() {
    return this.booleanFlag("INVOICE_EXPORT_ENABLED", false);
  }

  guardrailsVisible() {
    return this.booleanFlag("GUARDRAILS_ENABLED", true);
  }

  pluginsVisible() {
    return this.booleanFlag("PLUGINS_ENABLED", true);
  }

  mcpVisible() {
    return this.booleanFlag("MCP_ENABLED", true);
  }

  // mcpToolDiscovery is the gateway's default MCP tool discovery mode:
  // "search" or "off" (also for backends that predate the key).
  mcpToolDiscovery() {
    return this.flag("MCP_TOOL_DISCOVERY") === "search" ? "search" : "off";
  }

  // billedCostVisible gates the billed-cost columns and cards: they show
  // once markups are enabled, and stay hidden on backends that predate the
  // key.
  billedCostVisible() {
    return this.booleanFlag("PRICING_MARKUPS_ENABLED", false);
  }

  // billedBudgetsVisible gates the budget cost-basis control: budgets on
  // billed cost need the billed_budgets capability and markups enabled.
  billedBudgetsVisible() {
    return (
      this.booleanFlag("BILLED_BUDGETS_ENABLED", false) &&
      this.billedCostVisible()
    );
  }

  liveLogsVisible() {
    return this.booleanFlag("DASHBOARD_LIVE_LOGS_ENABLED", true);
  }

  fetch() {
    if (this.#inflight) {
      return this.#inflight;
    }
    this.#inflight = this.#load().finally(() => {
      this.#inflight = null;
    });
    return this.#inflight;
  }

  // ensureLoaded resolves once the flags have loaded successfully at least
  // once, so gated callers never fall back to defaults by accident.
  async ensureLoaded() {
    if (this.#inflight) {
      await this.#inflight;
      return;
    }
    if (this.loaded) {
      return;
    }
    await this.fetch();
  }

  async #load() {
    const controller =
      typeof AbortController === "function" ? new AbortController() : null;
    const timeoutID = controller
      ? setTimeout(() => controller.abort(), 10000)
      : null;
    try {
      const result = await getJSON("/admin/runtime/config", {
        label: "dashboard config",
        signal: controller ? controller.signal : undefined,
      });
      if (result.stale) {
        return;
      }
      if (!result.ok) {
        this.config = {};
        this.loaded = false;
        return;
      }
      const payload = result.data;
      const next = {};
      for (const key of CONFIG_KEYS) {
        if (
          payload &&
          typeof payload === "object" &&
          !Array.isArray(payload) &&
          payload[key] !== undefined &&
          payload[key] !== null
        ) {
          next[key] = String(payload[key]).trim();
        }
      }
      this.config = next;
      this.loaded = true;
    } catch (e) {
      console.error("Failed to fetch dashboard config:", e);
      this.config = {};
      this.loaded = false;
    } finally {
      if (timeoutID !== null) {
        clearTimeout(timeoutID);
      }
    }
  }
}

export const runtimeConfig = new RuntimeConfigStore();
