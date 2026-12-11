<script>
  import * as m from "$lib/paraglide/messages.js";
  // Provider credential table. Managed rows (declared in config.yaml or env
  // vars) show a Config badge and expose no edit/delete actions. The Status
  // column shows each provider's live status from /admin/providers/status.
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import { timezone } from "$lib/stores/timezone.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import HighlightText from "$lib/components/atoms/HighlightText.svelte";
  import { providersConfig } from "./providersConfig.svelte.js";
  import {
    providerCredentialAuthLabel,
    providerCredentialModelsLabel,
    providerRowNonBillable,
    providerRowsHaveActions,
  } from "./providersConfigLogic.js";
  import {
    providerRowNoStatusTitle,
    providerRowStatus,
    providerStatusByName,
  } from "./providerRowStatus.js";
  import { providerStatusState } from "../overview/overviewState.svelte.js";
  import ProviderStatusPill from "../overview/ProviderStatusPill.svelte";
  import { formatNumber } from "$lib/utils/format.js";
  import { Pencil, X } from "lucide";

  // Editing and deleting need providers:write; without it there is no
  // actions column at all.
  const showActions = $derived(
    access.canGlobally("providers:write") && providerRowsHaveActions(providersConfig.filteredRows),
  );
  const statusByName = $derived(providerStatusByName(providerStatusState.status.providers));
</script>

<div class="table-wrapper">
  <table class="data-table">
    <thead>
      <tr>
        <th>{m.providers_name()}</th>
        <th>{m.providers_status()}</th>
        <th>{m.providers_type()}</th>
        <th>{m.overview_base_url()}</th>
        <th>{m.providers_auth()}</th>
        <th>{m.providers_models()}</th>
        <th>{m.providers_enabled()}</th>
        <th>{m.providers_updated()}</th>
        {#if showActions}
          <th class="col-actions">{m.providers_actions()}</th>
        {/if}
      </tr>
    </thead>
    <tbody>
      {#each providersConfig.filteredRows as row (row.name)}
        {@const status = providerRowStatus(row, statusByName)}
        <tr>
          <td>
            <span class="font-size-md"><HighlightText text={row.name} needle={providersConfig.filter} /></span>
            {#if row.managed}
              <span
                class="alias-kind-badge"
                title={m.providers_managed()}
                >{m.common_config()}</span>
            {/if}
            {#if providerRowNonBillable(row)}
              <span
                class="alias-kind-badge"
                title={m.providers_not_billable_title()}
                >{m.providers_not_billable()}</span>
            {/if}
          </td>
          <td>
            {#if status}
              <div class="provider-row-status">
                <ProviderStatusPill provider={status.provider} />
                <span class="provider-row-status-models"
                >{m.providers_status_models({ count: formatNumber(status.modelCount) })}</span>
              </div>
              {#if status.lastError}
                <div class="provider-row-status-error" title={status.lastError}>{status.lastError}</div>
              {/if}
            {:else}
              <span class="provider-row-status-none" title={providerRowNoStatusTitle(row)}>—</span>
            {/if}
          </td>
          <td><span class="budget-source mono"><HighlightText text={row.type} needle={providersConfig.filter} /></span></td>
          <td class="mono font-size-md" title={row.base_url || ""}><HighlightText text={row.base_url || "—"} needle={providersConfig.filter} /></td>
          <td>{providerCredentialAuthLabel(row)}</td>
          <td>{providerCredentialModelsLabel(row)}</td>
          <td>
            <span
              class="auth-key-status-badge"
              class:auth-key-status-active={row.enabled}
              class:auth-key-status-inactive={!row.enabled}
              >{row.enabled ? m.common_enabled() : m.common_disabled()}</span>
          </td>
          <td>{timezone.formatTimestamp(row.updated_at)}</td>
          {#if showActions}
            <td class="col-actions">
              <div class="alias-actions-cell model-list-actions">
                {#if !row.managed}
                  <TableActionButton
                    label={m.providers_edit_action({ name: row.name })}
                    class="table-icon-btn"
                    onclick={() => providersConfig.openEdit(row)}
                  >
                    <Icon icon={Pencil} class="table-icon-svg" />
                  </TableActionButton>
                  <TableActionButton
                    label={providersConfig.deletingName === row.name
                      ? m.providers_deleting_action({ name: row.name })
                      : m.providers_delete_action({ name: row.name })}
                    class="table-action-btn-danger table-icon-btn"
                    onclick={() => providersConfig.requestDelete(row.name)}
                    disabled={providersConfig.deletingName === row.name}
                  >
                    <Icon icon={X} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
              </div>
            </td>
          {/if}
        </tr>
      {/each}
    </tbody>
  </table>
</div>

<style>
  .provider-row-status {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 8px;
  }

  .provider-row-status-models,
  .provider-row-status-none {
    font-size: 12px;
    color: var(--text-muted);
    white-space: nowrap;
  }

  /* One line of the last error; the full text is in the tooltip. */
  .provider-row-status-error {
    max-width: 280px;
    margin-top: 4px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
    font-size: 12px;
    color: var(--danger);
  }
</style>
