// Overview page state: provider status (with the "Starting" poll loop and
// card expand preferences), request stats, the MCP servers summary, and the
// activity-calendar data.

import { getJSON, isAbortError } from "$lib/api/client.js";
import * as m from "$lib/paraglide/messages.js";
import { dateRange } from "$lib/stores/dateRange.svelte.js";
import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
import {
  emptyProviderStatus,
  providerStatusNeedsPolling,
  providerCardExpanded,
  loadProviderPreferences,
  saveDetailsPreference,
  saveCardOverrides,
  PROVIDER_STATUS_POLL_MS,
} from "./providersLogic.js";
import { emptyRequestStats, normalizeRequestStats } from "./requestStatsLogic.js";
import { browserStorage } from "$lib/utils/storage.js";
import { timezone } from "$lib/stores/timezone.svelte.js";
import { auth } from "$lib/stores/auth.svelte.js";
import {
  calendarLoadKey,
  calendarNeedsLoad,
  calendarWindowDays,
  calendarWindowRows,
} from "./calendarLogic.js";

class ProviderStatusState {
  status = $state(emptyProviderStatus());
  loading = $state(false);
  loadedOnce = $state(false);
  detailsExpanded = $state(false);
  cardOverrides = $state({});
  #controller = null;
  #pollTimer = null;
  #prefsLoaded = false;

  initPreferences() {
    if (this.#prefsLoaded) return;
    this.#prefsLoaded = true;
    const prefs = loadProviderPreferences(browserStorage());
    this.detailsExpanded = prefs.detailsExpanded;
    this.cardOverrides = prefs.cardOverrides;
  }

  cardExpanded(provider) {
    return providerCardExpanded(this.cardOverrides, this.detailsExpanded, provider);
  }

  toggleCard(provider) {
    const name = provider && provider.name ? String(provider.name) : "";
    if (!name) return;
    const overrides = { ...this.cardOverrides };
    overrides[name] = !this.cardExpanded(provider);
    this.cardOverrides = overrides;
    saveCardOverrides(browserStorage(), this.cardOverrides);
  }

  toggleDetails() {
    this.detailsExpanded = !this.detailsExpanded;
    // The section-wide switch acts as a master control: drop any per-card
    // overrides so every card follows it again.
    this.cardOverrides = {};
    saveDetailsPreference(browserStorage(), this.detailsExpanded);
    saveCardOverrides(browserStorage(), this.cardOverrides);
  }

  detailsToggleLabel() {
    return this.detailsExpanded
      ? m.overview_hide_details()
      : m.overview_show_details();
  }

  async fetch() {
    this.initPreferences();
    if (this.#controller) this.#controller.abort();
    const controller = new AbortController();
    this.#controller = controller;
    this.loading = true;
    try {
      const result = await getJSON("/admin/providers/status", {
        label: "provider status",
        signal: controller.signal,
      });
      if (result.stale || controller.signal.aborted) return;
      if (!result.ok) {
        this.status = emptyProviderStatus();
        this.#clearPoll();
        return;
      }
      const payload =
        result.data && typeof result.data === "object"
          ? result.data
          : emptyProviderStatus();
      if (!payload.summary) {
        payload.summary = emptyProviderStatus().summary;
      }
      if (!Array.isArray(payload.providers)) {
        payload.providers = [];
      }
      this.status = payload;
      this.#schedulePoll();
    } catch (e) {
      if (isAbortError(e)) return;
      console.error("Failed to fetch provider status:", e);
      this.status = emptyProviderStatus();
      this.#clearPoll();
    } finally {
      if (this.#controller === controller) {
        this.#controller = null;
        this.loading = false;
        this.loadedOnce = true;
      }
    }
  }

  // Re-probe every 3s while any provider is still "Starting", so the cards
  // settle without a manual refresh.
  #schedulePoll() {
    this.#clearPoll();
    if (!providerStatusNeedsPolling(this.status.providers)) {
      return;
    }
    this.#pollTimer = setTimeout(() => {
      this.#pollTimer = null;
      this.fetch();
    }, PROVIDER_STATUS_POLL_MS);
  }

  #clearPoll() {
    if (this.#pollTimer) {
      clearTimeout(this.#pollTimer);
      this.#pollTimer = null;
    }
  }

  // Also aborts an in-flight fetch, so its completion cannot schedule the
  // next poll after the page that started it is gone.
  stopPolling() {
    this.#clearPoll();
    if (this.#controller) this.#controller.abort();
  }
}

class RequestStatsState {
  stats = $state(emptyRequestStats());
  loading = $state(false);
  #fetchToken = 0;

  async fetch() {
    const requestToken = ++this.#fetchToken;
    this.loading = true;
    try {
      const result = await getJSON("/admin/request-logs/stats?" + dateRange.queryStr(), {
        label: "request stats",
      });
      if (result.stale) return;
      if (requestToken !== this.#fetchToken) return;
      if (!result.ok) {
        this.stats = emptyRequestStats();
        return;
      }
      this.stats = normalizeRequestStats(result.data);
    } catch (e) {
      console.error("Failed to fetch request stats:", e);
      if (requestToken !== this.#fetchToken) return;
      this.stats = emptyRequestStats();
    } finally {
      if (requestToken === this.#fetchToken) {
        this.loading = false;
      }
    }
  }
}

// The overview MCP card only needs the server list for its connected/total
// summary; the MCP module waits for runtime config and skips the request when
// the feature is disabled.
class McpServersState {
  servers = $state([]);
  available = $state(false);
  loading = $state(false);

  async fetch() {
    await runtimeConfig.ensureLoaded();
    if (!runtimeConfig.mcpVisible()) {
      this.available = false;
      this.servers = [];
      return;
    }
    this.loading = true;
    try {
      const result = await getJSON("/admin/mcp-servers", { label: "mcp servers" });
      if (result.stale) return;
      if (result.status === 503 || result.status === 404) {
        this.available = false;
        this.servers = [];
        return;
      }
      this.available = true;
      if (!result.ok) {
        this.servers = [];
        return;
      }
      this.servers = Array.isArray(result.data) ? result.data : [];
    } catch (e) {
      console.error("Failed to fetch MCP servers:", e);
      this.servers = [];
    } finally {
      this.loading = false;
    }
  }
}

// Activity calendar data: the trailing year, clamped to usage retention,
// regardless of the selected reporting window. That series only changes when
// the day rolls over, the effective timezone changes, the credential changes
// or retention changes, so switching the reporting window must not ask for it
// again. When the reporting window already covers the calendar range, the
// chart's daily series is reused instead of fetching the same days twice.
class CalendarState {
  data = $state([]);
  mode = $state("tokens");
  loading = $state(false);
  // The scope the loaded series belongs to: credential, timezone and day.
  loadedKey = $state(null);
  #controller = null;
  #pendingKey = null;

  #currentKey(windowDays) {
    return calendarLoadKey(
      auth.generation,
      timezone.effectiveTimezone(),
      timezone.todayKey || timezone.currentDateKey(),
      windowDays,
    );
  }

  #isCurrent(key) {
    return (
      this.#currentKey(
        calendarWindowDays(runtimeConfig.usageRetentionDays()),
      ) === key
    );
  }

  #clearOtherScope(key) {
    if (this.loadedKey === key) return;
    this.data = [];
    this.loadedKey = null;
  }

  // cancelStale drops rows from another scope and aborts an in-flight request
  // whose scope no longer matches, so stale rows disappear immediately and a
  // late response cannot overwrite valid rows.
  cancelStale(key) {
    this.#clearOtherScope(key);
    if (!this.#controller || this.#pendingKey === key) return;
    this.#controller.abort();
    this.#controller = null;
    this.#pendingKey = null;
    this.loading = false;
  }

  // ensureLoaded fetches the calendar only when its data is missing or
  // belongs to another scope.
  async ensureLoaded(windowDays, { force = false } = {}) {
    const key = this.#currentKey(windowDays);
    this.cancelStale(key);
    if (!force && !calendarNeedsLoad(this.loadedKey, key)) return;
    await this.load(key, windowDays);
  }

  // adopt marks a series that already covers the calendar window as loaded,
  // so a visible calendar never fetches a window the page just fetched.
  adopt(data, windowDays) {
    if (!Array.isArray(data)) return;
    // A fresh reused series supersedes a calendar request that is still in
    // flight; its late result must not overwrite the adopted rows.
    if (this.#controller) {
      this.#controller.abort();
      this.#controller = null;
      this.#pendingKey = null;
    }
    this.loading = false;
    const dayKey = timezone.todayKey || timezone.currentDateKey();
    this.data = calendarWindowRows(data, windowDays, dayKey);
    this.loadedKey = calendarLoadKey(
      auth.generation,
      timezone.effectiveTimezone(),
      dayKey,
      windowDays,
    );
  }

  async load(key, windowDays) {
    if (this.#controller) this.#controller.abort();
    const controller = new AbortController();
    this.#controller = controller;
    this.#pendingKey = key;
    this.loading = true;
    try {
      const result = await getJSON(
        "/admin/usage/daily?days=" + windowDays + "&interval=daily",
        {
          label: "calendar",
          signal: controller.signal,
        },
      );
      if (result.stale || controller.signal.aborted || !this.#isCurrent(key)) {
        return;
      }
      if (!result.ok) {
        this.#clearOtherScope(key);
        return;
      }
      const dailyRows = Array.isArray(result.data) ? result.data : null;
      if (!dailyRows) {
        this.#clearOtherScope(key);
        return;
      }
      this.data = dailyRows;
      this.loadedKey = key;
    } catch (e) {
      if (isAbortError(e)) return;
      if (!this.#isCurrent(key)) return;
      console.error("Failed to fetch calendar data:", e);
      this.#clearOtherScope(key);
    } finally {
      if (this.#controller === controller) {
        this.#controller = null;
        this.#pendingKey = null;
        this.loading = false;
      }
    }
  }
}

export const providerStatusState = new ProviderStatusState();
export const requestStatsState = new RequestStatsState();
export const mcpServersState = new McpServersState();
export const calendarState = new CalendarState();
