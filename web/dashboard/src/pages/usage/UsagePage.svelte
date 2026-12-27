<script>
  // Usage Analytics page. Route sub "costs" selects the costs mode
  // (deep link /admin/dashboard/usage/costs).
  import { untrack } from "svelte";
  import DatePicker from "$lib/components/molecules/DatePicker.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import SegmentedControl from "$lib/components/atoms/SegmentedControl.svelte";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { router } from "$lib/stores/router.svelte.js";
  import { liveLogs } from "../requests/liveLogs.svelte.js";
  import { usagePage } from "./usage.svelte.js";
  import { usageFacets } from "./usageFacets.svelte.js";
  import { restoreUsageUrl } from "./usage-view.js";
  import FacetFilters from "./FacetFilters.svelte";
  import UsageStatCards from "./UsageStatCards.svelte";
  import UsageBreakdownChart from "./UsageBreakdownChart.svelte";
  import UsagePivot from "./UsagePivot.svelte";
  import UsageBenchmark from "./UsageBenchmark.svelte";
  import UsageLog from "./UsageLog.svelte";
  import ExportInvoiceButton from "./ExportInvoiceButton.svelte";
  import { invoiceExportVisible } from "./usage-invoice.js";
  import {
    usageRetentionHighlight,
    usageRetentionPrefix,
    usageRetentionText,
  } from "./usage-helpers.js";
  import * as m from "$lib/paraglide/messages.js";

  const PAGE = "usage";
  let seenHistoryTick = 0;

  const retentionRaw = $derived(
    runtimeConfig.config && runtimeConfig.config.USAGE_RETENTION_DAYS,
  );

  // Re-fetch when the page becomes active, the API key changes or the user
  // goes back/forward (the URL then holds another view). Live
  // request-log previews stream in via the shared liveLogs singleton
  // (ensureLiveLogs is a no-op when the stream is already running).
  $effect(() => {
    void auth.refreshTick;
    const historyTick = router.historyTick;
    if (router.page === PAGE) {
      // untrack: restoring and fetching read the filters, which must not
      // become dependencies (a filter change would re-run the restore).
      untrack(() => {
        restoreUsageUrl({ fromHistory: historyTick !== seenHistoryTick });
        seenHistoryTick = historyTick;
        usagePage.fetchUsagePage({ reload: true });
        usageFacets.fetchAuthKeyNames();
        usageFacets.fetchKnownUserPaths();
        liveLogs.ensureLiveLogs();
      });
    }
  });

  // Keep the mode in sync with the route (deep links, back/forward).
  $effect(() => {
    if (router.page === PAGE) {
      usagePage.usageMode = router.sub === "costs" ? "costs" : "tokens";
    }
  });
</script>

<div class="page-with-sticky-date">
  <div class="page-header date-range-page-header">
    <div class="inline-help-section">
      <h2>{m.usage_title()}</h2>
      {#if usageRetentionText(retentionRaw)}
        <InlineHelpSection
          copyId="usage-retention-help-copy"
          label={m.usage_retention_help_label()}
          text={m.usage_retention_help()}
        >
          {#snippet title()}
            <p class="usage-retention-note">
              {usageRetentionPrefix(retentionRaw)}<span
                class="usage-retention-highlight"
                >{usageRetentionHighlight(retentionRaw)}</span
              >.
            </p>
          {/snippet}
        </InlineHelpSection>
      {/if}
    </div>
  </div>
  <!-- The mode toggle lives in the sticky bar so it stays reachable while
       scrolling, like the date range it changes the meaning of. -->
  <div class="sticky-date-range usage-sticky-controls">
    <SegmentedControl
      ariaLabel={m.usage_mode_label()}
      options={[
        { value: "tokens", label: m.overview_tokens() },
        { value: "costs", label: m.overview_costs() },
      ]}
      value={usagePage.usageMode}
      onchange={(mode) => usagePage.toggleUsageMode(mode)}
    />
    <DatePicker onchange={() => usagePage.fetchUsagePage()} />
    {#if invoiceExportVisible(runtimeConfig)}
      <ExportInvoiceButton />
    {/if}
  </div>

  <!-- Page-level data filters: every widget below follows them -->
  <FacetFilters />

  <!-- Period totals for the active filters -->
  <UsageStatCards />

  <!-- Usage charts: two per row, a chart alone in its row stretches to full width -->
  <div class="usage-charts-grid">
    <UsageBreakdownChart kind="model" />
    <UsageBreakdownChart kind="userPath" />
    <UsageBreakdownChart kind="label" />
    <UsageBreakdownChart kind="type" />
  </div>

  <!-- Two-dimension breakdown (e.g. cost per month by user path). -->
  <UsagePivot />

  <!-- Cost per active user of a group, per month. -->
  <UsageBenchmark />

  <!-- Session cardinality and identifiers need the full page width. -->
  <div class="usage-session-breakdown-wrap">
    <UsageBreakdownChart kind="session" />
  </div>

  <UsageLog />
</div>

<style>
  .usage-retention-note {
    color: var(--text-muted);
    font-size: 13px;
  }

  .usage-retention-highlight {
    color: var(--text);
    font-weight: 600;
  }

  /* Usage page: the Tokens/Costs toggle shares the sticky bar with the date
     picker so both stay reachable while scrolling. */
  .usage-sticky-controls {
    display: flex;
    align-items: center;
    justify-content: flex-end;
    flex-wrap: wrap;
    gap: 12px;
  }

  /* Usage Mode Toggle */
  /* Usage charts flow two per row; a section alone in its row (odd count,
     or neighbors hidden by x-show) grows to fill the full width. */
  .usage-charts-grid {
    display: flex;
    flex-wrap: wrap;
    gap: var(--space-stack);
    margin-bottom: var(--space-stack);
  }

  .usage-charts-grid :global(.model-chart-section) {
    flex: 1 1 calc(50% - 24px);
    min-width: 420px;
    margin-bottom: 0;
  }

  .usage-session-breakdown-wrap {
    margin-bottom: var(--space-stack);
  }

  .usage-session-breakdown-wrap :global(.session-usage-breakdown) {
    width: 100%;
    margin-bottom: 0;
  }

  /* Mobile: one chart per row. Two 130px-wide charts leave no room for a
     title, the view toggle, or the axis labels. */
  @media (max-width: 768px) {
    .usage-charts-grid :global(.model-chart-section) {
        flex: 1 1 100%;
        min-width: 0;
      }
  }
</style>
