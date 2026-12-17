<script>
  // Models page — grouped model inventory with virtual models (redirects /
  // load balancers / access policies), pricing overrides and rate limit
  // entry points.
  import LoadingState from "$lib/components/molecules/LoadingState.svelte";
  import AuthBanner from "$lib/components/organisms/AuthBanner.svelte";
  import { untrack } from "svelte";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { router } from "$lib/stores/router.svelte.js";
  import { modelsStore } from "$lib/stores/models.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import FilterInput from "$lib/components/molecules/FilterInput.svelte";
  import SegmentedControl from "$lib/components/atoms/SegmentedControl.svelte";
  import { virtualModels } from "./virtualModels.svelte.js";
  import { virtualModelEditor } from "./virtualModelEditor.svelte.js";
  import { pricingOverrides } from "./pricingOverrides.svelte.js";
  import { modelDetailsState } from "./modelDetails.svelte.js";
  import ModelTable from "./ModelTable.svelte";
  import VirtualModelEditor from "./VirtualModelEditor.svelte";
  import PricingOverrideEditor from "./PricingOverrideEditor.svelte";
  import RateLimitEditor from "$pages/rate-limits/RateLimitEditor.svelte";
  import RateLimitInspector from "$pages/rate-limits/RateLimitInspector.svelte";
  import { rateLimits } from "$pages/rate-limits/rateLimits.svelte.js";
  import { providerGroups } from "./providerGroups.svelte.js";
  import { ChevronsDownUp, ChevronsUpDown, Plus } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const PAGE = "models";

  let lastAuthGeneration = auth.generation;

  // Page data: virtual models and pricing overrides are gateway-wide and load
  // only when the credential holds models:read over the whole gateway. Clear
  // cached global data and close editors on credential switches or whenever a
  // loaded scope lacks global read access; preserve open drafts across
  // same-credential background reloads while access is momentarily in flight.
  $effect(() => {
    void auth.refreshTick;
    const generationChanged = auth.generation !== lastAuthGeneration;
    lastAuthGeneration = auth.generation;
    if (generationChanged || (access.loaded && !access.canGlobally("models:read"))) {
      virtualModels.clear();
      virtualModelEditor.closeVirtualModelForm();
      pricingOverrides.clear();
      pricingOverrides.closeModelPricingOverrideForm();
    }
    if (!access.loaded || !access.canGlobally("models:read")) {
      return;
    }
    if (router.page !== PAGE) return;
    virtualModels.fetchVirtualModels();
    pricingOverrides.fetchModelPricingOverrides();
  });

  // Rate limit rules feed the gauge buttons, so they are fetched on entering
  // both the rate-limits and models pages. The gauges show provider and
  // model rules, which are gateway-wide, so they need rate_limits:read over
  // the whole gateway: wait for the access scope and skip the request
  // without it.
  $effect(() => {
    void auth.refreshTick;
    if (router.page !== PAGE || !access.loaded || !access.canGlobally("rate_limits:read")) return;
    rateLimits.fetchRateLimitsPage();
  });

  // Bounded incremental rendering: whenever the visible rows change (model
  // refetch, category switch, filter typing, virtual-model mutations),
  // restart the batched render window so a large catalog paints the loader
  // first and rows stream in. untrack keeps the window bookkeeping
  // (modelRenderLimit, modelsRendering) out of this effect's dependencies —
  // the batch loop writes them, and tracking them would restart forever.
  // Rows read FAILOVER_ENABLED to describe a virtual model's routing.
  $effect(() => {
    runtimeConfig.ensureLoaded();
  });

  // A refetched inventory means the registry may have re-enriched, so the
  // metadata layers cached for open detail panels are stale.
  $effect(() => {
    void modelsStore.models;
    untrack(() => modelDetailsState.clearLayers());
  });

  $effect(() => {
    const total = virtualModels.filteredDisplayModels.length;
    untrack(() => virtualModels.restartModelRendering(total));
    return () => virtualModels.stopModelRendering();
  });

  const authError = $derived(auth.needsAuth);

  const categoryLabels = {
    all: m.models_category_all,
    text_generation: m.models_category_text_generation,
    embedding: m.models_category_embedding,
    image: m.models_category_image,
    audio: m.models_category_audio,
    video: m.models_category_video,
    ocr: m.models_category_ocr,
    utility: m.models_category_utility,
  };

  const statusOptions = $derived([
    { value: "all", label: m.models_status_all() },
    { value: "enabled", label: m.models_enabled() },
    { value: "disabled", label: m.models_disabled() },
  ]);

  function categoryLabel(category) {
    return categoryLabels[category.category]?.() || category.display_name;
  }

  // One toggle for the groups the table shows (filters apply): it expands
  // them once all are collapsed, and collapses them otherwise.
  const allGroupsCollapsed = $derived(
    providerGroups.allCollapsed(virtualModels.filteredDisplayModelGroups),
  );
  const groupToggleLabel = $derived(
    allGroupsCollapsed ? m.models_expand_all_groups() : m.models_collapse_all_groups(),
  );
</script>

<div>
  <div class="page-header">
    <h2>{m.models_title()}</h2>
    {#if virtualModels.displayModels.length > 0}
      <div class="model-count">
        {m.models_total_count({
          count: virtualModels.filtersActive()
            ? virtualModels.filteredDisplayModels.length + " / " + virtualModels.displayModels.length
            : virtualModels.displayModels.length,
        })}
      </div>
    {/if}
  </div>

  <AuthBanner />
  {#if !virtualModels.virtualModelsAvailable && !authError}
    <div class="alert alert-warning">{m.models_unavailable()}</div>
  {/if}
  {#if virtualModels.aliasError && !authError}
    <div class="alert alert-warning">{virtualModels.aliasError}</div>
  {/if}
  {#if pricingOverrides.modelPricingOverrideError && !authError && !pricingOverrides.modelPricingOverrideFormOpen}
    <div class="alert alert-warning">{pricingOverrides.modelPricingOverrideError}</div>
  {/if}

  {#if modelsStore.categories.length > 0}
    <div class="category-tabs">
      {#each modelsStore.categories as cat (cat.category)}
        <button
          type="button"
          class="category-tab"
          class:active={modelsStore.activeCategory === cat.category}
          onclick={() => modelsStore.selectCategory(cat.category)}
        >
          <span>{categoryLabel(cat)}</span>
          <span class="tab-count">{cat.count}</span>
        </button>
      {/each}
    </div>
  {/if}

  {#if virtualModels.displayModels.length > 0 || modelsStore.filter || virtualModels.virtualModelsAvailable}
    <div class="table-toolbar">
      <div class="table-toolbar-main">
        <FilterInput
          placeholder={m.models_filter_placeholder()}
          label={m.models_filter_label()}
          bind:value={modelsStore.filter}
        />
      </div>
      <SegmentedControl
        options={statusOptions}
        value={virtualModels.statusFilter}
        ariaLabel={m.models_status_filter_label()}
        onchange={(value) => (virtualModels.statusFilter = value)}
      />
      <div class="table-toolbar-actions models-toolbar-actions">
        {#if virtualModels.filteredDisplayModelGroups.length > 1}
          <button
            type="button"
            class="btn btn-with-icon"
            aria-label={groupToggleLabel}
            title={groupToggleLabel}
            onclick={() =>
              providerGroups.setAll(virtualModels.filteredDisplayModelGroups, !allGroupsCollapsed)}
          >
            <Icon
              icon={allGroupsCollapsed ? ChevronsUpDown : ChevronsDownUp}
              class="alias-create-icon"
            />
            <span>{groupToggleLabel}</span>
          </button>
        {/if}
        {#if virtualModels.editable}
          <button
            type="button"
            class="btn btn-primary btn-with-icon alias-create-btn"
            aria-label={m.models_new_virtual_label()}
            title={m.models_alias()}
            onclick={() => virtualModelEditor.openVirtualModelCreate()}
          >
            <Icon icon={Plus} class="alias-create-icon" />
            <span>{m.models_new_virtual()}</span>
          </button>
        {/if}
      </div>
    </div>
  {/if}

  {#if virtualModels.modelsBusy() && !authError}
    <LoadingState label={virtualModels.modelLoadingText()} class="models-loading-state" />
  {/if}

  <VirtualModelEditor />
  <PricingOverrideEditor />

  {#if virtualModels.displayModels.length > 0 || modelsStore.filter}
    <ModelTable />
  {/if}

  {#if virtualModels.displayModels.length === 0 && !modelsStore.loading && !authError && !modelsStore.filter && (modelsStore.activeCategory === "all" || !modelsStore.activeCategory)}
    <p class="empty-state">{m.models_empty()}</p>
  {/if}
  {#if virtualModels.displayModels.length === 0 && !modelsStore.loading && !authError && !modelsStore.filter && modelsStore.activeCategory && modelsStore.activeCategory !== "all"}
    <p class="empty-state">{m.models_empty_category()}</p>
  {/if}
  {#if virtualModels.displayModels.length > 0 && virtualModels.filteredDisplayModels.length === 0 && virtualModels.filtersActive()}
    <p class="empty-state">{m.models_no_match()}</p>
  {/if}

  <RateLimitInspector />
  <RateLimitEditor />
</div>

<style>
.models-toolbar-actions {
    gap: 8px;
  }

.category-tabs {
    display: flex;
    align-items: center;
    gap: 4px;
    margin-bottom: 16px;
    overflow-x: auto;
    -webkit-overflow-scrolling: touch;
    padding-bottom: 2px;
  }

.category-tab {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    padding: 6px 14px;
    background: var(--bg-surface);
    border: 1px solid var(--border);
    border-radius: 6px;
    color: var(--text-muted);
    font-size: 13px;
    font-family: inherit;
    font-weight: 500;
    cursor: pointer;
    transition: all 0.15s;
    white-space: nowrap;
    flex-shrink: 0;
  }

.category-tab:hover {
    color: var(--text);
    background: var(--bg-surface-hover);
  }

.category-tab.active {
    background: var(--accent);
    color: #fff;
    border-color: var(--accent);
  }

.category-tab .tab-count {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    min-width: 20px;
    height: 18px;
    padding: 0 5px;
    background: rgba(255, 255, 255, 0.15);
    border-radius: 9px;
    font-size: 11px;
    font-weight: 600;
    line-height: 1;
  }

.category-tab:not(.active) .tab-count {
    background: var(--bg);
  }

@media (max-width: 768px) {
  /* Category tabs mobile */
  .category-tabs {
          gap: 4px;
        }

  .category-tab {
          padding: 5px 10px;
          font-size: 12px;
        }
}
</style>
