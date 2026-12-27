<script>
  import * as m from "$lib/paraglide/messages.js";
  // Provider credential table. Managed rows (declared in config.yaml or env
  // vars) show a Config badge and expose no edit/delete actions.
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
  import { Pencil, RefreshCw, X } from "lucide";
  import { sendJSON } from "$lib/api/client.js";
  import { flash } from "$lib/stores/flash.svelte.js";
  import { modelsStore } from "$lib/stores/models.svelte.js";

  let refreshing = $state({});
  async function refreshModels(name) {
    if (Object.hasOwn(refreshing, name)) return;
    refreshing = { ...refreshing, [name]: true };
    try {
      const result = await sendJSON(
        `/admin/providers/${encodeURIComponent(name)}/refresh`, "POST", undefined,
        { label: "provider model refresh" },
      );
      if (result.stale) return;
      // A failed discovery can also change which models are advertised.
      if (access.can("models:read")) {
        void modelsStore.fetchModels();
        void modelsStore.fetchCategories();
      }
      if (!result.ok) {
        flash.error(m.providers_refresh_failed({ name }));
        return;
      }
      flash.success(m.providers_refresh_done({ name, added: result.data.added, removed: result.data.removed }));
    } catch {
      flash.error(m.providers_refresh_failed({ name }));
    } finally {
      const { [name]: _removed, ...rest } = refreshing;
      refreshing = rest;
    }
  }

  // Editing and deleting need providers:write; without it there is no
  // actions column at all.
  const showActions = $derived(
    access.canGlobally("providers:write") && (providerRowsHaveActions(providersConfig.filteredRows) || providersConfig.filteredRows.some((row) => row.enabled)),
  );
</script>

<div class="table-wrapper">
  <table class="data-table">
    <thead>
      <tr>
        <th>{m.providers_name()}</th>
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
                {#if row.enabled}
                  <TableActionButton
                    label={m.providers_refresh_action({ name: row.name })}
                    class="table-icon-btn"
                    onclick={() => refreshModels(row.name)}
                    disabled={Object.hasOwn(refreshing, row.name)}
                  >
                    <Icon icon={RefreshCw} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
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
