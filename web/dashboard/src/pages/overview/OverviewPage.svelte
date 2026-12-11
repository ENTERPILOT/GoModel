<script>
  // Overview page: live token throughput, the first-run checklist, usage
  // summary over the shared reporting window, cache meter, usage chart,
  // activity calendar, request status/latency charts, and the providers
  // overview grid.
  import AuthBanner from "$lib/components/organisms/AuthBanner.svelte";
  import { untrack } from "svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { usageData } from "$lib/stores/usageData.svelte.js";
  import DatePicker from "$lib/components/molecules/DatePicker.svelte";
  import LiveTokens from "./LiveTokens.svelte";
  import SummaryCards from "./SummaryCards.svelte";
  import CacheMeter from "./CacheMeter.svelte";
  import UsageChart from "./UsageChart.svelte";
  import ContributionCalendar from "./ContributionCalendar.svelte";
  import RequestStatsCharts from "./RequestStatsCharts.svelte";
  import ProviderStatusSection from "./ProviderStatusSection.svelte";
  import GettingStarted from "./GettingStarted.svelte";
  import {
    providerStatusState,
    requestStatsState,
    mcpServersState,
    calendarState,
  } from "./overviewState.svelte.js";
  import { liveTokensState } from "./liveTokensState.svelte.js";
  import * as m from "$lib/paraglide/messages.js";

  const PAGE = "overview";

  // Each widget needs the read permission of the endpoints behind it. The
  // gateway-wide ones (cache overview, provider and MCP status, live
  // throughput) need it over the whole gateway, so they are skipped for a
  // key scoped to a user path: their endpoints answer 403 for it.
  const usage = $derived(access.can("usage:read"));
  const usageGlobal = $derived(access.canGlobally("usage:read"));
  const requestStats = $derived(access.can("request_logs:read"));
  const providers = $derived(access.canGlobally("providers:read"));
  const mcp = $derived(access.canGlobally("mcp:read"));

  function loadPage() {
    // The checklist judges this visit (and this key) by its own answers, not
    // by what the previous one left in the shared state.
    providerStatusState.loadSucceeded = false;
    calendarState.loadSucceeded = false;
    refetchWindow();
    if (usage) calendarState.fetch();
    if (providers) providerStatusState.fetch();
    if (mcp) mcpServersState.fetch();
  }

  // A reporting-window or interval change refetches usage, the cache
  // overview, and (on the overview) the request stats.
  function refetchWindow() {
    if (usage) usageData.fetchUsage();
    if (requestStats) requestStatsState.fetch();
    if (usageGlobal) usageData.fetchCacheOverview("");
  }

  function onDateRangeChange() {
    refetchWindow();
    if (usage) calendarState.fetch();
  }

  // Fetch when the page becomes active or the API key changes; stop the live
  // token engine (SSE + timers + buffers) and the provider-status poll loop
  // when navigating away.
  $effect(() => {
    void auth.refreshTick;
    if (router.page !== PAGE) return;
    // The access scope decides which widgets may fetch, so wait for it; the
    // effect re-runs once it lands (or lands again under a new key).
    if (!access.loaded) return;
    untrack(() => {
      loadPage();
      if (usageGlobal) liveTokensState.start();
    });
    return () => {
      liveTokensState.stop();
      providerStatusState.stopPolling();
    };
  });
</script>

<div class="page-with-sticky-date">
  {#if usageGlobal}
    <LiveTokens />
  {/if}

  <div class="page-header date-range-page-header">
    <h2>{m.overview_usage_title()}</h2>
  </div>
  <div class="sticky-date-range">
    <DatePicker onchange={onDateRangeChange} />
  </div>

  <AuthBanner />

  {#if access.loaded && !usage && !requestStats && !providers && !mcp}
    <p class="empty-state">{m.access_overview_denied()}</p>
  {/if}
  <!-- The checklist is built on the provider list, so it needs the same
       permission as the provider cards. -->
  {#if providers}
    <GettingStarted />
  {/if}
  <!-- The summary row carries the usage cards and the provider and MCP
       status cards; each shows under its own permission. -->
  {#if usage || providers || mcp}
    <SummaryCards />
  {/if}
  {#if usageGlobal}
    <CacheMeter />
  {/if}
  {#if usage}
    <UsageChart onintervalchange={refetchWindow} />
    <ContributionCalendar />
  {/if}
  {#if requestStats}
    <RequestStatsCharts />
  {/if}
  {#if providers}
    <ProviderStatusSection />
  {/if}
</div>
