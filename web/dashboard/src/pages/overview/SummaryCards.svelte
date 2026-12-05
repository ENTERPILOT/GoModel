<script>
  // Overview summary cards: token totals, requests, cache hits, cost, the
  // prompt-cache gauge, and the provider/MCP status flags.
  import ChartCanvas from "$lib/components/molecules/ChartCanvas.svelte";
  import Spinner from "$lib/components/atoms/Spinner.svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { usageData } from "$lib/stores/usageData.svelte.js";
  import {
    formatNumber,
    formatCost,
    formatTokensShort,
    tokenCountTitle,
  } from "$lib/utils/format.js";
  import {
    summaryTotalTokens,
    summaryTotalRequests,
    summaryTotalRequestsTitle,
    cacheOverviewTotalTokens,
  } from "./cacheMeterLogic.js";
  import {
    promptCacheRate,
    promptCacheRateText,
    promptCacheGaugeConfig,
  } from "./overviewChartLogic.js";
  import {
    providerStatusSummaryClass,
    providerStatusRatioText,
    providerStatusHasIssues,
    providerStatusSummaryText,
  } from "./providersLogic.js";
  import {
    mcpOverviewVisible,
    mcpOverviewRatioText,
    mcpOverviewSummaryClass,
    mcpOverviewSummaryText,
  } from "./mcpOverviewLogic.js";
  import { providerStatusState, mcpServersState } from "./overviewState.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { resolveCssColor as resolveColor } from "$lib/utils/chartTheme.js";
  import * as m from "$lib/paraglide/messages.js";

  const summary = $derived(usageData.summary);
  const cacheOverview = $derived(usageData.cacheOverview);
  // The cache overview and the provider and MCP status are gateway-wide, so
  // each needs its own permission over the whole gateway. Without it the
  // card is left out rather than showing zeros or another credential's data.
  const cacheEnabled = $derived(
    usageData.cacheAnalyticsEnabled() && access.canAttemptGlobally("usage:read"),
  );
  const usageVisible = $derived(access.can("usage:read"));
  const providersVisible = $derived(access.canGlobally("providers:read"));
  const mcpVisible = $derived(access.canGlobally("mcp:read"));
  const providerSummary = $derived(providerStatusState.status.summary);
  const loading = $derived(usageData.loading);
  const cacheLoading = $derived(usageData.cacheLoading);
  const billedVisible = $derived(runtimeConfig.billedCostVisible());
  // Total Requests folds cache hits in when cache analytics is on, so that
  // card must also wait for the cache overview or it briefly shows a total
  // computed from the still-pending cache data.
  const requestsLoading = $derived(loading || (cacheEnabled && cacheLoading));

  function scrollToProviderStatusSection() {
    const section = document.getElementById("provider-status-section");
    if (!section) return;
    section.scrollIntoView({ behavior: "smooth", block: "start" });
    section.focus({ preventScroll: true });
  }
</script>

{#snippet tokenCard(label, inputTokens, outputTokens, totalTokens, busy)}
  <div class="card card-wide">
    <div class="card-label">{label}</div>
    <div class="card-value cache-token-value">
      {#if busy}
        <Spinner size={18} label={m.usage_loading()} />
      {:else}
      <span
        class="cache-token-part"
        title={tokenCountTitle(m.overview_input_tokens(), inputTokens)}
      >
        <span>{formatTokensShort(inputTokens)}</span><span
          class="cache-token-marker">i</span>
      </span>
      <span class="cache-token-operator">+</span>
      <span
        class="cache-token-part"
        title={tokenCountTitle(m.overview_output_tokens(), outputTokens)}
      >
        <span>{formatTokensShort(outputTokens)}</span><span
          class="cache-token-marker">o</span>
      </span>
      <span class="cache-token-operator">=</span>
      <span
        class="cache-token-part"
        title={tokenCountTitle(m.overview_total_tokens(), totalTokens)}
      >{formatTokensShort(totalTokens)}</span>
      {/if}
    </div>
  </div>
{/snippet}

{#snippet statusCard(flagClass, statusClass, label, ratio, text, link)}
  <div class="card provider-status-flag {flagClass} {statusClass}">
    <div class="card-label">{label}</div>
    <div class="card-value provider-status-value">
      {ratio}
    </div>
    {#if link}
      <button
        type="button"
        class="provider-status-card-link"
        aria-label={link.title}
        title={link.title}
        onclick={link.onclick}
      >{text}</button>
    {:else}
      <span class="provider-status-card-note">{text}</span>
    {/if}
  </div>
{/snippet}

<div class="cards">
  {#if usageVisible}
  {@render tokenCard(
    m.overview_tokens(),
    summary.total_input_tokens,
    summary.total_output_tokens,
    summaryTotalTokens(summary),
    loading,
  )}
  <div class="card">
    <div class="card-label">{m.overview_total_requests()}</div>
    <div
      class="card-value"
      title={summaryTotalRequestsTitle(summary, cacheOverview, cacheEnabled)}
    >
      {#if requestsLoading}
        <Spinner size={18} label={m.usage_loading()} />
      {:else}
        {formatNumber(summaryTotalRequests(summary, cacheOverview, cacheEnabled))}
      {/if}
    </div>
  </div>
  {#if cacheEnabled}
    <div class="card">
      <div class="card-label">{m.overview_cache_hits()}</div>
      <div class="card-value">
        {#if cacheLoading}
          <Spinner size={18} label={m.usage_loading()} />
        {:else}
          {formatNumber(cacheOverview.summary.total_hits)}
        {/if}
      </div>
    </div>
  {/if}
  <div class="card">
    <div class="card-label">{m.overview_estimated_cost()}</div>
    <div class="card-value">
      {#if loading}
        <Spinner size={18} label={m.usage_loading()} />
      {:else}
        {formatCost(summary.total_cost)}
      {/if}
    </div>
  </div>
  {#if billedVisible}
    <div class="card">
      <div class="card-label">{m.usage_billed_cost()}</div>
      <div class="card-value" title={m.usage_billed_cost_help()}>
        {#if loading}
          <Spinner size={18} label={m.usage_loading()} />
        {:else}
          {formatCost(summary.total_billed_cost)}
        {/if}
      </div>
    </div>
  {/if}
  {#if cacheEnabled}
    {@render tokenCard(
      m.overview_local_cache(),
      cacheOverview.summary.total_input_tokens,
      cacheOverview.summary.total_output_tokens,
      cacheOverviewTotalTokens(cacheOverview),
      cacheLoading,
    )}
  {/if}
  <div
    class="card prompt-cache-card"
    title={m.overview_prompt_cache_rate_help()}
  >
    <div class="card-label">{m.overview_prompt_cache_rate()}</div>
    {#if loading}
      <div class="prompt-cache-gauge prompt-cache-gauge-loading">
        <Spinner size={18} label={m.usage_loading()} />
      </div>
    {:else}
    <div
      class="prompt-cache-gauge"
      role="img"
      aria-label={m.overview_prompt_cache_rate_label({
        rate: promptCacheRateText(summary),
      })}
    >
      <ChartCanvas
        build={() =>
          promptCacheGaugeConfig(
            promptCacheRate(summary),
            resolveColor("var(--token-prompt)"),
            resolveColor("var(--bg-surface-hover)"),
          )}
      />
      <span class="prompt-cache-gauge-value">{promptCacheRateText(summary)}</span>
    </div>
    {/if}
  </div>
  {/if}
  {#if providersVisible && providerSummary.total > 0}
    {@render statusCard(
      "provider-status-overview-card",
      providerStatusSummaryClass(providerSummary),
      m.overview_provider_status(),
      providerStatusRatioText(providerSummary),
      providerStatusSummaryText(providerSummary),
      providerStatusHasIssues(providerSummary)
        ? { title: m.overview_view_providers(), onclick: scrollToProviderStatusSection }
        : null,
    )}
  {/if}
  {#if mcpVisible && mcpOverviewVisible(mcpServersState.available, mcpServersState.servers)}
    {@render statusCard(
      "mcp-servers-flag",
      mcpOverviewSummaryClass(mcpServersState.servers),
      m.navigation_mcp_servers(),
      mcpOverviewRatioText(mcpServersState.servers),
      mcpOverviewSummaryText(mcpServersState.servers),
      { title: m.overview_view_mcp_servers(), onclick: () => router.navigate("mcp-servers") },
    )}
  {/if}
</div>

<style>
  .provider-status-flag {
    grid-column: span 2;
  }

  .provider-status-overview-card {
    grid-column: span 1;
  }

  .provider-status-flag.is-healthy {
    border-color: color-mix(in srgb, var(--success) 45%, var(--border));
    background: color-mix(in srgb, var(--success) 10%, var(--bg-surface));
  }

  .provider-status-flag.is-degraded {
    border-color: color-mix(in srgb, var(--warning) 48%, var(--border));
    background: color-mix(in srgb, var(--warning) 26%, var(--bg-surface));
  }

  .provider-status-flag.is-unhealthy {
    border-color: color-mix(in srgb, var(--danger) 45%, var(--border));
    background: color-mix(in srgb, var(--danger) 10%, var(--bg-surface));
  }

  .provider-status-value {
    margin-bottom: 8px;
  }

  .provider-status-card-link {
    margin: 0;
    padding: 0;
    background: transparent;
    border: 0;
    color: var(--accent-strong, var(--accent));
    font: inherit;
    font-size: 13px;
    font-weight: 600;
    text-align: left;
    cursor: pointer;
  }

  .provider-status-card-link:hover {
    color: var(--text);
    text-decoration: underline;
  }

  .provider-status-card-link:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--accent) 32%, transparent);
    outline-offset: 3px;
    border-radius: 4px;
  }

  .provider-status-card-note {
    display: block;
    font-size: 13px;
    color: var(--text-muted);
  }

  @media (min-width: 720px) {
    .card-wide {
        grid-column: span 2;
      }
  }

  .cache-token-value {
    align-items: center;
    display: flex;
    flex-wrap: wrap;
    gap: 6px;
    line-height: 1;
  }

  .cache-token-part {
    align-items: center;
    display: inline-flex;
  }

  .cache-token-operator {
    color: var(--text-muted);
    font-size: 24px;
    font-weight: 600;
    letter-spacing: 0;
    line-height: 1;
  }

  .cache-token-marker {
    color: var(--text-muted);
    font-size: 14px;
    font-weight: 700;
    letter-spacing: 0;
    margin-left: 2px;
    text-transform: uppercase;
  }

  /* Prompt cache rate gauge (compact half-circle in a stat card). A 180° doughnut's
     natural box is 2:1, so the container is 2:1 and Chart.js sizes the canvas to it
     — the semicircle fills it exactly and stays round. */
  .prompt-cache-gauge {
    position: relative;
    width: 120px;
    height: 60px;
    margin: 8px auto 0;
    overflow: hidden;
  }

  .prompt-cache-gauge :global(canvas) {
    display: block;
  }

  .prompt-cache-gauge-loading {
    display: flex;
    align-items: center;
    justify-content: center;
  }

  .prompt-cache-gauge-value {
    position: absolute;
    left: 0;
    right: 0;
    bottom: 4px;
    text-align: center;
    font-size: 18px;
    font-weight: 700;
    line-height: 1;
    color: var(--text);
  }

  @media (max-width: 768px) {
    .provider-status-flag {
        grid-column: span 1;
      }
  }

  /* MCP overview card: reuses the provider status flag accents (is-healthy /
     is-degraded) but stays a single-column card. */
  .mcp-servers-flag {
    grid-column: span 1;
  }
</style>
