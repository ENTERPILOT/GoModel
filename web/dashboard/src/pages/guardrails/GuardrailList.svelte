<script>
  // Guardrail instances panel: create button, filter toolbar, and the
  // definitions table.
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import LoadingState from "$lib/components/molecules/LoadingState.svelte";
  import FilterInput from "$lib/components/molecules/FilterInput.svelte";
  import HighlightText from "$lib/components/atoms/HighlightText.svelte";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { guardrailsStore as store } from "./guardrails.svelte.js";
  import { guardrailDegraded } from "./guardrails-logic.js";
  import { phaseLabel } from "$lib/utils/pluginPhases.js";
  import { formatNumber } from "$lib/utils/format.js";
  import { Pencil, Plus, ShieldCheck, X } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const canWrite = $derived(access.canGlobally("guardrails:write"));
</script>

<section class="settings-panel settings-guardrails-list">
  <div class="editor-header">
    <div>
      <h3 class="settings-section-title">
        {m.guardrails_instances()}
        <span class="provider-badge">{formatNumber(store.guardrails.length)}</span>
      </h3>
      <p class="form-hint">
        {m.guardrails_instances_help()}
      </p>
    </div>
    {#if canWrite}
    <button
      type="button"
      class="btn btn-primary btn-with-icon guardrail-create-btn"
      disabled={store.typesLoading || store.formSubmitting || !store.available}
      onclick={() => store.openCreate()}
    >
      <Icon icon={Plus} class="form-action-icon" />
      <span>{m.guardrails_create()}</span>
    </button>
    {/if}
  </div>

  {#if store.available}
    <div class="table-toolbar">
      <div class="table-toolbar-main">
        <FilterInput
          id="guardrail-filter"
          placeholder={m.guardrails_filter_placeholder()}
          label={m.guardrails_filter_label()}
          bind:value={store.filter}
        />
      </div>
    </div>
  {/if}

  {#if store.loading && store.filtered.length === 0}
    <LoadingState label={m.guardrails_loading()} />
  {/if}

  {#if store.filtered.length > 0}
    <div class="table-wrapper">
      <table class="data-table settings-guardrails-table">
        <thead>
          <tr>
            <th>{m.guardrails_name()}</th>
            <th>{m.guardrails_type()}</th>
            <th>{m.guardrails_user_path()}</th>
            <th>{m.guardrails_summary()}</th>
            <th class="col-actions">{m.guardrails_actions()}</th>
          </tr>
        </thead>
        <tbody>
          {#each store.filtered as guardrail (guardrail.name)}
            <tr>
              <td class="mono font-size-md">
                <HighlightText text={guardrail.name} needle={store.filter} />
                {#if guardrailDegraded(guardrail)}
                  <span
                    class="settings-guardrail-health is-degraded"
                    title={guardrail.health_error || m.guardrails_health_degraded()}
                    >{m.guardrails_health_degraded()}</span
                  >
                {/if}
              </td>
              <td>
                <span class="settings-guardrail-type-pill">
                  {#if guardrail.guardrail}
                    <span class="settings-guardrail-shield" role="img" title={m.plugins_guardrail()} aria-label={m.plugins_guardrail()}>
                      <Icon icon={ShieldCheck} class="form-action-icon" />
                    </span>
                  {/if}
                  {store.typeLabel(guardrail.type)}
                </span>
                <div class="settings-guardrail-phases" aria-label={m.guardrails_phases()}>
                  {#each store.phases(guardrail) as phase (phase)}
                    <span class="settings-guardrail-phase">{phaseLabel(phase)}</span>
                  {/each}
                </div>
              </td>
              <td class="mono font-size-md"><HighlightText text={guardrail.user_path || "—"} needle={store.filter} /></td>
              <td>
                <div class="settings-guardrail-summary">
                  <HighlightText text={guardrail.summary || guardrail.description || m.guardrails_no_summary()} needle={store.filter} />
                </div>
                {#if guardrail.description}
                  <div class="settings-guardrail-description">
                    <HighlightText text={guardrail.description} needle={store.filter} />
                  </div>
                {/if}
              </td>
              <td class="col-actions">
                <div class="alias-actions-cell model-list-actions">
                  {#if canWrite}
                  <TableActionButton
                    label={m.guardrails_edit_action({ name: guardrail.name })}
                    class="table-icon-btn"
                    onclick={() => store.openEdit(guardrail)}
                  >
                    <Icon icon={Pencil} class="table-icon-svg" />
                  </TableActionButton>
                  <TableActionButton
                    label={store.deletingName === guardrail.name
                      ? m.guardrails_deleting_action({ name: guardrail.name })
                      : m.guardrails_delete_action({ name: guardrail.name })}
                    class="table-action-btn-danger table-icon-btn"
                    onclick={() => store.deleteGuardrail(guardrail)}
                    disabled={store.deletingName === guardrail.name}
                  >
                    <Icon icon={X} class="table-icon-svg" />
                  </TableActionButton>
                  {/if}
                </div>
              </td>
            </tr>
          {/each}
        </tbody>
      </table>
    </div>
  {/if}

  {#if store.filtered.length === 0 && !store.loading && store.available && !store.error && !auth.authError}
    <p class="empty-state">{m.guardrails_empty()}</p>
  {/if}
</section>

<style>
  .settings-guardrail-health {
    margin-left: 6px;
    font-family: var(--font-sans, inherit);
    font-size: 11px;
    font-weight: 600;
    letter-spacing: 0.3px;
    text-transform: uppercase;
    white-space: nowrap;
  }

  .settings-guardrail-health.is-degraded {
    color: var(--danger);
  }

  .settings-guardrails-list {
    min-width: 0;
  }

  .settings-section-title {
    display: inline-flex;
    align-items: center;
    gap: 8px;
  }

  .settings-guardrail-shield {
    display: inline-flex;
    margin-right: 4px;
    color: var(--accent);
  }

  .settings-guardrail-type-pill {
    display: inline-flex;
    align-items: center;
    padding: 6px 10px;
    border: 1px solid color-mix(in srgb, var(--accent) 18%, var(--border));
    border-radius: 999px;
    background: color-mix(in srgb, var(--accent) 12%, transparent);
    color: var(--text);
    font-size: 12px;
    font-weight: 600;
    white-space: nowrap;
  }

  .settings-guardrail-phases {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
    margin-top: 6px;
  }

  .settings-guardrail-phase {
    display: inline-flex;
    align-items: center;
    padding: 2px 7px;
    border: 1px solid var(--border);
    border-radius: var(--radius);
    background: var(--bg);
    color: var(--text-muted);
    font-size: 9px;
    font-weight: 800;
    letter-spacing: 0.06em;
    text-transform: uppercase;
    white-space: nowrap;
    line-height: 1.5;
  }

  .settings-guardrail-summary {
    color: var(--text);
    font-size: 14px;
    line-height: 1.45;
  }

  .settings-guardrail-description {
    margin-top: 6px;
    color: var(--text-muted);
    font-size: 12px;
  }
</style>
