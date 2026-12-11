<script>
  // API keys table.
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import HighlightText from "$lib/components/atoms/HighlightText.svelte";
  import { access } from "$lib/stores/access.svelte.js";
  import { timezone } from "$lib/stores/timezone.svelte.js";
  import { formatDateUTC, formatTimestampUTC } from "$lib/utils/format.js";
  import { displayModelSelector } from "$lib/utils/modelSelectors.js";
  import {
    apiAccessEntryPrivileged,
    apiAccessLimitsTitle,
    authKeyDeactivated,
    authKeyExpired,
    labelChipStyle,
    lastUsedCellState,
  } from "./authKeysLogic.js";
  import { authKeysStore as store } from "./authKeys.svelte.js";
  import { Boxes, Info, Pencil, Power, ShieldCheck, TextCursorInput, Trash2, TriangleAlert, Wrench } from "lucide";
  import * as m from "$lib/paraglide/messages.js";
</script>

<div class="table-wrapper auth-keys-table-wrapper">
  <table class="data-table">
    <thead>
      <tr>
        <th>{m.api_keys_name()}</th>
        <th>{m.api_keys_column_description()}</th>
        <th>{m.api_keys_column_user_path()}</th>
        <th>{m.api_keys_column_labels()}</th>
        <th>{m.api_keys_column_allowed_models()}</th>
        <th>
          <span class="auth-key-th-help" title={m.api_keys_effective_models_help()}>
            {m.api_keys_column_effective_models()}
            <Icon icon={Info} width="13" height="13" />
          </span>
        </th>
        {#if store.mcpVisible}
          <th>{m.api_keys_column_allowed_mcp()}</th>
        {/if}
        <th>{m.api_keys_column_token()}</th>
        <th>
          <span class="auth-key-th-help" title={m.api_keys_api_access_column_help()}>
            {m.api_keys_api_access()}
            <Icon icon={Info} width="13" height="13" />
          </span>
        </th>
        <th>{m.api_keys_expires()}</th>
        <th>{m.api_keys_column_created()}</th>
        <th>{m.api_keys_column_last_used()}</th>
        <th class="col-actions" aria-label={m.api_keys_actions()}></th>
      </tr>
    </thead>
    <tbody>
      {#each store.visibleKeys as key (key.id)}
        {@const canWrite = access.allowsListed(key.user_path, "keys:write")}
        <tr class:auth-key-row-deactivated={authKeyDeactivated(key)}>
          <td><HighlightText text={key.name} needle={store.filter} /></td>
          <td class="auth-key-description"><HighlightText text={key.description || "—"} needle={store.filter} /></td>
          <td><HighlightText text={key.user_path || "—"} needle={store.filter} /></td>
          <td>
            {#if (key.labels || []).length > 0}
              <div class="usage-label-chips">
                {#each key.labels || [] as label (label)}
                  <span
                    class="usage-label-chip usage-label-chip-static"
                    style={labelChipStyle(label)}
                  ><HighlightText text={label} needle={store.filter} /></span>
                {/each}
              </div>
            {:else}
              <span>&mdash;</span>
            {/if}
          </td>
          <td>
            {#if (key.allowed_models || []).length > 0}
              <div class="auth-key-selector-list">
                {#each key.allowed_models || [] as selector (selector)}
                  <code class="auth-key-selector"><HighlightText text={displayModelSelector(selector)} needle={store.filter} /></code>
                {/each}
              </div>
            {:else}
              <span class="auth-key-unrestricted">{m.api_keys_allowed_models_all()}</span>
            {/if}
          </td>
          <td>
            {#if !key.restricted}
              <span class="auth-key-unrestricted">{m.api_keys_effective_all()}</span>
            {:else if !Array.isArray(key.effective_models)}
              <span class="auth-key-unrestricted">&mdash;</span>
            {:else if key.effective_models.length === 0}
              <span class="auth-key-effective-none">
                <Icon icon={TriangleAlert} class="table-icon-svg" />
                {m.api_keys_effective_none()}
              </span>
            {:else}
              <span class="auth-key-effective" title={key.effective_models.join("\n")}>
                {m.api_keys_effective_count({ count: key.effective_models.length })}
              </span>
            {/if}
          </td>
          {#if store.mcpVisible}
            <td>
              {#if (key.allowed_mcp || []).length > 0}
                <div class="auth-key-selector-list">
                  {#each key.allowed_mcp || [] as selector (selector)}
                    <code class="auth-key-selector"><HighlightText text={selector} needle={store.filter} /></code>
                  {/each}
                </div>
              {:else}
                <span class="auth-key-unrestricted">{m.api_keys_allowed_mcp_all()}</span>
              {/if}
            </td>
          {/if}
          <td><code class="auth-key-redacted"><HighlightText text={key.redacted_value} needle={store.filter} /></code></td>
          <td>
            {#if (key.api_access || []).length > 0}
              <div class="auth-key-selector-list">
                {#each key.api_access as entry (entry)}
                  <code
                    class="auth-key-selector"
                    class:auth-key-access-privileged={apiAccessEntryPrivileged(entry)}
                  >{entry}</code>
                {/each}
              </div>
            {:else}
              <span class="auth-key-status-badge auth-key-status-inactive">{m.api_keys_api_access_none()}</span>
            {/if}
            {#if (key.api_access_limits || []).length > 0}
              <span class="auth-key-access-limited" title={apiAccessLimitsTitle(key.api_access_limits)}>
                {m.api_keys_api_access_limited_by({
                  path: key.api_access_limits[key.api_access_limits.length - 1].user_path,
                })}
              </span>
            {/if}
          </td>
          <td title={key.expires_at ? formatTimestampUTC(key.expires_at) : ""}>
            {#if key.expires_at}
              <span class="auth-key-expiry">
                <span>{formatDateUTC(key.expires_at)}</span>
                {#if authKeyExpired(key)}
                  <span class="auth-key-status-badge auth-key-status-inactive">{m.api_keys_expired()}</span>
                {/if}
              </span>
            {:else}
              &mdash;
            {/if}
          </td>
          <td>{timezone.formatTimestamp(key.created_at)}</td>
          <td>
            {#if key.last_used_at}
              {timezone.formatTimestamp(key.last_used_at)}
            {:else if lastUsedCellState(key.last_used_at, store.retentionDays, key.last_used_available) === "unavailable"}
              <span
                class="auth-key-unrestricted"
                title={m.api_keys_last_used_unknown_help()}
              >{m.api_keys_last_used_unknown()}</span>
            {:else if lastUsedCellState(key.last_used_at, store.retentionDays, key.last_used_available) === "never"}
              <span
                class="auth-key-unrestricted"
                title={m.api_keys_last_used_help({ days: 0 })}
              >{m.api_keys_last_used_never()}</span>
            {:else if lastUsedCellState(key.last_used_at, store.retentionDays, key.last_used_available) === "outside"}
              <span
                class="auth-key-unrestricted"
                title={m.api_keys_last_used_help({ days: store.retentionDays })}
              >{m.api_keys_last_used_outside_retention({ days: store.retentionDays })}</span>
            {:else}
              <span class="auth-key-unrestricted">{m.api_keys_last_used_no_records()}</span>
            {/if}
          </td>
          <td class="auth-key-actions-cell col-actions">
            <div class="auth-key-row-actions">
              <!-- Renaming stays available on inactive keys, so an old key
                   can give up its name to a new one. -->
              {#if canWrite}
                <TableActionButton
                  label={m.api_keys_edit_name_action({ name: store.displayName(key) })}
                  class="table-icon-btn"
                  onclick={() => store.openNameEditor(key)}
                >
                  <Icon icon={TextCursorInput} class="table-icon-svg" />
                </TableActionButton>
              {/if}
              {#if key.active}
                {#if canWrite}
                <TableActionButton
                  label={m.api_keys_edit_labels_action({ name: store.displayName(key) })}
                  class="table-icon-btn"
                  onclick={() => store.openLabelsEditor(key)}
                >
                  <Icon icon={Pencil} class="table-icon-svg" />
                </TableActionButton>
                <TableActionButton
                  label={m.api_keys_edit_allowed_models_action({ name: store.displayName(key) })}
                  class="table-icon-btn"
                  onclick={() => store.openAllowedModelsEditor(key)}
                >
                  <Icon icon={Boxes} class="table-icon-svg" />
                </TableActionButton>
                {#if store.mcpVisible}
                  <TableActionButton
                    label={m.api_keys_edit_allowed_mcp_action({ name: store.displayName(key) })}
                    class="table-icon-btn"
                    onclick={() => store.openAllowedMCPEditor(key)}
                  >
                    <Icon icon={Wrench} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
                <!-- The dialog offers the privileged groups only to a
                     credential that may grant them. -->
                <TableActionButton
                  label={m.api_keys_edit_api_access_action({ name: store.displayName(key) })}
                  class="table-icon-btn"
                  onclick={() => store.openAPIAccessEditor(key)}
                >
                  <Icon icon={ShieldCheck} class="table-icon-svg" />
                </TableActionButton>
                {#if !store.hardDelete}
                  <TableActionButton
                    label={store.deactivatingID === key.id
                      ? m.api_keys_deactivating_action({ name: store.displayName(key) })
                      : m.api_keys_deactivate_action({ name: store.displayName(key) })}
                    class="table-action-btn-danger table-icon-btn"
                    onclick={() => store.deactivateKey(key)}
                    disabled={store.deactivatingID === key.id}
                  >
                    <Icon icon={Power} class="table-icon-svg" />
                  </TableActionButton>
                {/if}
                {/if}
              {:else if authKeyDeactivated(key)}
                <span
                  class="auth-key-status-badge auth-key-status-inactive"
                  title={key.deactivated_at
                    ? m.api_keys_deactivated_on({ date: formatTimestampUTC(key.deactivated_at) })
                    : m.api_keys_deactivated()}
                >{m.api_keys_deactivated()}</span>
              {/if}
              <!-- Under the "hard" deletion policy every key, inactive ones
                   included, can be removed for good. -->
              {#if store.hardDelete && canWrite}
                <TableActionButton
                  label={store.deactivatingID === key.id
                    ? m.api_keys_deleting_action({ name: store.displayName(key) })
                    : m.api_keys_delete_action({ name: store.displayName(key) })}
                  class="table-action-btn-danger table-icon-btn"
                  onclick={() => store.deactivateKey(key)}
                  disabled={store.deactivatingID === key.id}
                >
                  <Icon icon={Trash2} class="table-icon-svg" />
                </TableActionButton>
              {/if}
            </div>
          </td>
        </tr>
      {/each}
    </tbody>
  </table>
</div>

<style>
  /* The key table carries many columns (Last used included); scroll sideways
     on narrow windows instead of clipping the trailing columns. Same
     approach as the usage log. */
  .auth-keys-table-wrapper {
    overflow-x: auto;
  }

  /* Read-only chip variant (e.g. API key labels) — same look, no affordance. */
  .usage-label-chip-static, .usage-label-chip-static:hover {
    cursor: default;
    background: color-mix(in srgb, var(--label-color, var(--accent)) 14%, var(--bg));
  }

  .auth-key-redacted {
    color: var(--text-muted);
    font-size: 13px;
  }

  .auth-key-selector-list {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
  }

  .auth-key-selector {
    font-size: 12px;
    padding: 2px 6px;
    border-radius: var(--radius);
    background: color-mix(in srgb, var(--accent) 10%, var(--bg));
    white-space: nowrap;
  }

  /* Entries that open the admin API or reach a provider account directly. */
  .auth-key-access-privileged {
    background: color-mix(in srgb, var(--warning, #b7791f) 18%, var(--bg));
  }

  .auth-key-unrestricted {
    color: var(--text-muted);
    font-size: 13px;
  }

  .auth-key-effective {
    cursor: help;
    text-decoration: underline dotted;
    text-underline-offset: 3px;
  }

  /* The user paths above the key bound it too; the tooltip lists them. */
  .auth-key-access-limited {
    display: block;
    margin-top: 2px;
    color: var(--text-muted);
    font-size: 12px;
    cursor: help;
  }

  .auth-key-effective-none {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    color: var(--danger, #c0392b);
    font-weight: 600;
  }

  .auth-key-actions-cell {
    white-space: nowrap;
  }

  /* Deactivated keys are kept for the record only — recede them, but leave
     the actions cell at full strength so its "Deactivated" pill stays legible. */
  .auth-key-row-deactivated td:not(.auth-key-actions-cell) {
    opacity: 0.55;
  }

  .auth-key-expiry {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    white-space: nowrap;
  }

  .auth-key-th-help {
    display: inline-flex;
    align-items: center;
    gap: 4px;
    cursor: help;
  }

  .auth-key-row-actions {
    display: inline-flex;
    align-items: center;
    gap: 6px;
  }
</style>
