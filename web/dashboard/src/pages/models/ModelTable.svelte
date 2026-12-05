<script>
  // Grouped models table for the active category — one component that
  // switches its columns per category.
  import Icon from "$lib/components/atoms/Icon.svelte";
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import { access } from "$lib/stores/access.svelte.js";
  import { modelsStore } from "$lib/stores/models.svelte.js";
  import { virtualModels } from "./virtualModels.svelte.js";
  import { virtualModelEditor } from "./virtualModelEditor.svelte.js";
  import { pricingOverrides } from "./pricingOverrides.svelte.js";
  import { rateLimits } from "$pages/rate-limits/rateLimits.svelte.js";
  import {
  hasAccessOverride,
  modelOverrideEditButtonClass,
  modelOverrideEditButtonLabel,
} from "./displayRows.js";
  import AccessToggle from "./AccessToggle.svelte";
  import ModelGlobalActions from "./ModelGlobalActions.svelte";
  import ModelRow from "./ModelRow.svelte";
  import { providerGroups } from "./providerGroups.svelte.js";
  import { categoryColumns, categoryColspan } from "./categoryColumns.js";
  import { ChevronRight, CircleDollarSign, Gauge, Pencil } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const category = $derived(modelsStore.activeCategory || "all");
  const columns = $derived(categoryColumns(category));
  const groupColspan = $derived(categoryColspan(category));

  // A click on the header's empty space toggles the group, so the whole row
  // is a tap target on phones. The row's own controls and text selection keep
  // their normal behaviour.
  function onGroupRowClick(event, group) {
    if (event.target.closest("button, a, input, select, textarea, label")) return;
    if (window.getSelection?.()?.toString()) return;
    providerGroups.toggle(group);
  }
</script>

<div class="table-wrapper">
  <table class="data-table">
    <thead>
      <tr>
        <th>{m.models_column_model()}</th>
        {#each columns as col, i (i)}
          <th class={col.class}>
            {#each col.headerLines as line, li (li)}
              {#if li > 0}<br />{/if}{line}
            {/each}
          </th>
        {/each}
        <th class="model-actions-header col-actions"><ModelGlobalActions /></th>
      </tr>
    </thead>
    {#each virtualModels.filteredDisplayModelGroups as group (group.key)}
      {@const collapsed = providerGroups.isCollapsed(group)}
      <tbody>
        <!-- The chevron button is the keyboard control; the row click only
             widens the hit area for touch. -->
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
        <tr class="provider-group-row" onclick={(event) => onGroupRowClick(event, group)}>
          <td colspan={groupColspan}>
            <div class="provider-group-header">
              <div class="provider-group-meta">
                <div class="provider-group-title">
                  <button
                    type="button"
                    class="provider-group-toggle"
                    class:is-expanded={!collapsed}
                    aria-expanded={!collapsed}
                    title={collapsed
                      ? m.models_expand_provider_group({ name: group.display_name })
                      : m.models_collapse_provider_group({ name: group.display_name })}
                    onclick={() => providerGroups.toggle(group)}
                  >
                    <Icon icon={ChevronRight} class="provider-group-toggle-icon" />
                    <span class="mono font-size-md">{group.display_name}</span>
                  </button>
                  {#if group.type_label}
                    <span class="provider-group-type">{"(" + group.type_label + ")"}</span>
                  {/if}
                  {#if group.item_count_label}
                    <span class="provider-group-count">{group.item_count_label}</span>
                  {/if}
                </div>
                {#if group.access_summary}
                  <div class="provider-group-summary">{group.access_summary}</div>
                {/if}
              </div>
              <div class="alias-actions-cell model-list-actions">
                {#if group.access.selector}
                  <AccessToggle row={group} />
                {/if}
                {#if pricingOverrides.editable && group.provider_name}
                  <TableActionButton
                    label={pricingOverrides.modelPricingButtonLabel(m.models_provider_pricing_for({ name: group.display_name }), pricingOverrides.hasProviderPricingOverride(group))}
                    class="table-icon-btn {pricingOverrides.modelPricingButtonClass(pricingOverrides.hasProviderPricingOverride(group))}"
                    onclick={() => pricingOverrides.openProviderPricingOverrideEdit(group)}
                  >
                    <Icon icon={CircleDollarSign} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
                {#if rateLimits.rateLimitsEnabled() && access.canGlobally("rate_limits:read") && group.provider_name}
                  <TableActionButton
                    label={rateLimits.rateLimitGaugeTitle( "provider " + group.display_name, rateLimits.rateLimitGaugeClassForProvider(group), )}
                    class="table-icon-btn {rateLimits.rateLimitGaugeClassForProvider(group)}"
                    onclick={() => rateLimits.openRateLimitInspectorForProvider(group)}
                  >
                    <Icon icon={Gauge} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
                {#if virtualModels.editable && group.access.selector}
                  <TableActionButton
                    label={modelOverrideEditButtonLabel(m.models_provider_access_for({ name: group.display_name }), hasAccessOverride(group.access))}
                    class="table-icon-btn {modelOverrideEditButtonClass(hasAccessOverride(group.access))}"
                    onclick={() => virtualModelEditor.openProviderOverrideEdit(group)}
                  >
                    <Icon icon={Pencil} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
              </div>
            </div>
          </td>
        </tr>
        {#if !collapsed}
          {#each group.rows as row (row.key)}
            <ModelRow {row} {columns} colspan={groupColspan} />
          {/each}
        {/if}
      </tbody>
    {/each}
  </table>
</div>

<style>
  .provider-group-row :global(td) {
    background: color-mix(in srgb, var(--accent) 6%, var(--bg));
    padding-top: 12px;
    padding-bottom: 12px;
  }

  .provider-group-row {
    cursor: pointer;
  }

  .provider-group-row:hover :global(td) {
    background: color-mix(in srgb, var(--accent) 8%, var(--bg));
  }

  .provider-group-header {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 16px;
  }

  .provider-group-meta {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 4px;
  }

  .provider-group-title {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }

  .provider-group-toggle {
    appearance: none;
    display: inline-flex;
    align-items: center;
    gap: 6px;
    /* Padding grows the hit area; the negative margin keeps the layout. */
    margin: -6px -8px;
    padding: 6px 8px;
    min-height: 32px;
    border: 0;
    border-radius: 6px;
    background: none;
    color: inherit;
    font: inherit;
    text-align: left;
    cursor: pointer;
  }

  .provider-group-toggle:hover {
    color: var(--accent);
  }

  .provider-group-toggle:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--accent) 32%, transparent);
    outline-offset: 0;
  }

  /* Touch screens get the recommended 44px minimum target. */
  @media (pointer: coarse) {
    .provider-group-toggle {
      min-height: 44px;
      margin: -12px -8px;
      padding: 12px 8px;
    }

    .provider-group-toggle :global(.provider-group-toggle-icon) {
      width: 18px;
      height: 18px;
    }
  }

  /* The class rides on the Icon child's own <svg>, so it needs :global. */
  .provider-group-toggle :global(.provider-group-toggle-icon) {
    flex: 0 0 auto;
    width: 14px;
    height: 14px;
    color: var(--text-muted);
    transition: transform 0.2s ease;
  }

  .provider-group-toggle.is-expanded :global(.provider-group-toggle-icon) {
    transform: rotate(90deg);
  }

  .provider-group-type, .provider-group-count, .provider-group-summary {
    color: var(--text-muted);
  }

  .provider-group-type, .provider-group-count {
    font-size: 12px;
  }

  .provider-group-summary {
    font-size: 12px;
  }

  @media (max-width: 768px) {
    .provider-group-header {
        flex-direction: column;
        align-items: flex-start;
      }
  }
</style>
