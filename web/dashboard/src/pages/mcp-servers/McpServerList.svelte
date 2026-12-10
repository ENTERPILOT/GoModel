<script>
  // MCP server table: status pills, tool counts, and row actions
  // (edit / inspect catalog / reconnect / delete). Managed (config-declared)
  // rows are read-only: no edit or delete buttons.
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import HighlightText from "$lib/components/atoms/HighlightText.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import { timezone } from "$lib/stores/timezone.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { formatNumber } from "$lib/utils/format.js";
  import { mcpServers } from "./mcpServers.svelte.js";
  import {
    mcpServerEndpointLabel,
    mcpServerSlug,
    mcpServerStatus,
    mcpServerStatusLabel,
    mcpServerStatusClass,
    mcpServerStatusTitle,
    mcpServerSubCountsLabel,
    mcpServerCanSignIn,
    mcpServerOAuthClass,
    mcpServerOAuthLabel,
    mcpServerOAuthState,
  } from "./mcp-servers.js";
  import { List, LogIn, LogOut, Pencil, RefreshCw, X } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  // Everything but browsing a server's tool catalog changes the server.
  const canWrite = $derived(access.canGlobally("mcp:write"));

  function statusTitle(server) {
    return mcpServerStatusTitle(server, (ts) => timezone.formatTimestamp(ts));
  }
</script>

<div class="table-wrapper mcp-server-table-wrapper">
  <table class="data-table">
    <thead>
      <tr>
        <th>{m.mcp_name()}</th>
        <th>{m.mcp_column_transport()}</th>
        <th>{m.mcp_column_endpoint()}</th>
        <th>{m.mcp_column_status()}</th>
        <th>{m.mcp_column_tools()}</th>
        <th>{m.mcp_column_enabled()}</th>
        <th class="col-actions">{m.mcp_column_actions()}</th>
      </tr>
    </thead>
    <tbody>
      {#each mcpServers.filtered as server (mcpServerSlug(server))}
        <tr>
          <td>
            <span class="font-size-md"><HighlightText text={server.name} needle={mcpServers.filter} /></span>
            {#if server.managed}
              <span
                class="alias-kind-badge"
                title={m.mcp_managed()}
                >{m.common_config()}</span
              >
            {/if}
            <div class="mcp-server-sub-counts mono"><HighlightText text={mcpServerSlug(server)} needle={mcpServers.filter} /></div>
          </td>
          <td><span class="budget-source mono"><HighlightText text={server.transport || "http"} needle={mcpServers.filter} /></span></td>
          <td class="mono font-size-md" title={mcpServerEndpointLabel(server)}
            ><HighlightText text={mcpServerEndpointLabel(server)} needle={mcpServers.filter} /></td
          >
          <td>
            <span
              class="request-log-status-badge {mcpServerStatusClass(server)}"
              title={statusTitle(server)}>{mcpServerStatusLabel(server)}</span
            >
            {#if mcpServerOAuthState(server)}
              <span
                class="request-log-status-badge {mcpServerOAuthClass(mcpServerOAuthState(server))}"
                title={server.oauth?.last_error || server.oauth?.issuer || ""}
                >{mcpServerOAuthLabel(mcpServerOAuthState(server))}</span
              >
            {/if}
            {#if mcpServerStatus(server) === "degraded" && server.last_error}
              <div class="mcp-server-sub-counts" title={server.last_error}>{server.last_error}</div>
            {/if}
            {#if server.oauth?.last_error}
              <div class="mcp-server-sub-counts" title={server.oauth.last_error}>{server.oauth.last_error}</div>
            {/if}
          </td>
          <td>
            <span>{formatNumber(server.tool_count || 0)}</span>
            {#if server.excluded_tool_count > 0}
              <span class="mcp-server-excluded-count"
                >{m.mcp_tools_excluded_count({ count: formatNumber(server.excluded_tool_count) })}</span
              >
            {/if}
            <div class="mcp-server-sub-counts">{mcpServerSubCountsLabel(server)}</div>
          </td>
          <td>
            <span
              class={[
                "auth-key-status-badge",
                server.enabled ? "auth-key-status-active" : "auth-key-status-inactive",
              ]}
              >{server.enabled ? m.common_enabled() : m.common_disabled()}</span
            >
          </td>
          <td class="col-actions">
            <div class="alias-actions-cell model-list-actions">
              {#if !server.managed && canWrite}
                <TableActionButton
                  label={m.mcp_edit_action({ name: server.name })}
                  class="table-icon-btn"
                  onclick={() => mcpServers.openEdit(server)}
                >
                  <Icon icon={Pencil} class="table-icon-svg" />
                </TableActionButton>
              {/if}
              <TableActionButton
                label={m.mcp_catalog_action({ name: server.name })}
                class="table-icon-btn"
                onclick={() => mcpServers.openCatalog(server)}
              >
                <Icon icon={List} class="form-action-icon" />
              </TableActionButton>
              {#if mcpServerCanSignIn(server) && canWrite}
                <TableActionButton
                  label={m.mcp_oauth_sign_in_action({ name: server.name })}
                  class="table-icon-btn"
                  onclick={() => mcpServers.openSignIn(server)}
                >
                  <Icon icon={LogIn} class="form-action-icon" />
                </TableActionButton>
              {/if}
              {#if server.oauth?.signed_in_at && canWrite}
                <TableActionButton
                  label={m.mcp_oauth_sign_out_action({ name: server.name })}
                  class="table-icon-btn"
                  onclick={() => mcpServers.signOut(server)}
                  disabled={Boolean(mcpServers.signingOutName)}
                >
                  <Icon icon={LogOut} class="form-action-icon" />
                </TableActionButton>
              {/if}
              {#if canWrite}
              <TableActionButton
                label={mcpServers.reconnectingName === mcpServerSlug(server)
                  ? m.mcp_reconnecting_action({ name: server.name })
                  : m.mcp_reconnect_action({ name: server.name })}
                class="table-icon-btn"
                onclick={() => mcpServers.reconnectServer(server)}
                disabled={mcpServers.reconnectingName === mcpServerSlug(server)}
              >
                <Icon icon={RefreshCw} class="form-action-icon" />
              </TableActionButton>
              {/if}
              {#if !server.managed && canWrite}
                <TableActionButton
                  label={mcpServers.deletingName === mcpServerSlug(server)
                    ? m.mcp_deleting_action({ name: server.name })
                    : m.mcp_delete_action({ name: server.name })}
                  class="table-action-btn-danger table-icon-btn"
                  onclick={() => mcpServers.deleteServer(server)}
                  disabled={mcpServers.deletingName === mcpServerSlug(server)}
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

<style>
  /* MCP servers: secondary line under a table cell (prompt/resource counts,
     inline last_error for degraded servers). */
  .mcp-server-sub-counts {
    margin-top: 4px;
    color: var(--text-muted);
    font-size: 11px;
    max-width: 280px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .mcp-server-excluded-count {
    margin-left: 6px;
    color: var(--text-muted);
    font-size: 12px;
  }

  /* The server table has seven information-dense columns. Preserve readable
     cells on narrow screens and let the wrapper scroll instead of squeezing
     them. */
  .mcp-server-table-wrapper :global(.data-table) {
    min-width: 860px;
  }
</style>
