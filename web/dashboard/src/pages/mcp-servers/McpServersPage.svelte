<script>
  // MCP Servers page: list, filter, create/edit, reconnect, delete, the
  // per-server catalog inspector, and the all-tools view. The server list is fetched when this page
  // is active (the overview card does its own count fetch) and again
  // whenever the API key changes.
  import LoadingState from "$lib/components/molecules/LoadingState.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import FilterInput from "$lib/components/molecules/FilterInput.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { router } from "$lib/stores/router.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import McpCatalogModal from "./McpCatalogModal.svelte";
  import McpConnectPanel from "./McpConnectPanel.svelte";
  import McpOAuthDialog from "./McpOAuthDialog.svelte";
  import McpServerEditor from "./McpServerEditor.svelte";
  import McpServerList from "./McpServerList.svelte";
  import McpToolCatalogModal from "./McpToolCatalogModal.svelte";
  import McpVirtualServerEditor from "./McpVirtualServerEditor.svelte";
  import McpVirtualServerList from "./McpVirtualServerList.svelte";
  import { mcpServers } from "./mcpServers.svelte.js";
  import { List, Plus } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const PAGE = "mcp-servers";
  const HELP_TEXT = m.mcp_help();

  // Re-fetch when the page becomes active or the API key changes, and stop
  // the connect poll loop when navigating away.
  $effect(() => {
    void auth.refreshTick;
    if (router.page !== PAGE) return;
    mcpServers.showOAuthOutcome();
    mcpServers.fetchServers();
    return () => {
      mcpServers.stopPolling();
      // Catalogs loaded with the previous API key must not stay on screen.
      mcpServers.closeToolCatalog();
    };
  });
</script>

<div>
  <div class="page-header">
    <div>
      <InlineHelpSection copyId="mcp-servers-help-copy" label={m.mcp_help_label()} text={HELP_TEXT}>
        {#snippet title()}<h2>{m.mcp_title()}</h2>{/snippet}
      </InlineHelpSection>
    </div>
    <div class="page-header-controls">
      {#if mcpServers.available && !auth.authError && mcpServers.servers.length > 0}
        <button
          type="button"
          class="btn btn-with-icon"
          onclick={() => mcpServers.openToolCatalog()}
        >
          <Icon icon={List} class="form-action-icon" />
          <span>{m.mcp_all_tools_action()}</span>
        </button>
      {/if}
      {#if mcpServers.available && !auth.authError && access.canGlobally("mcp:write")}
        <button
          type="button"
          class="btn btn-primary btn-with-icon"
          disabled={mcpServers.formSubmitting}
          onclick={() => mcpServers.openCreate()}
        >
          <Icon icon={Plus} class="form-action-icon" />
          <span>{m.mcp_add()}</span>
        </button>
      {/if}
    </div>
  </div>

  {#if !mcpServers.available && !auth.authError}
    <div class="alert alert-warning">{m.mcp_unavailable()}</div>
  {/if}
  {#if mcpServers.error && !auth.authError && !mcpServers.formOpen}
    <p class="form-error" role="alert" aria-live="assertive">{mcpServers.error}</p>
  {/if}
  {#if mcpServers.loading && !auth.authError}
    <LoadingState label={m.mcp_loading()} />
  {/if}

  <!-- Waits for runtime config so the panel never shows a fallback default. -->
  {#if runtimeConfig.loaded && mcpServers.available && !auth.authError}
    <McpConnectPanel />
  {/if}

  {#if (mcpServers.servers.length > 0 || mcpServers.filter) && mcpServers.available && !auth.authError}
    <div class="table-toolbar">
      <div class="table-toolbar-main">
        <FilterInput
          id="mcp-server-filter"
          placeholder={m.mcp_filter_placeholder()}
          label={m.mcp_filter_label()}
          bind:value={mcpServers.filter}
        />
      </div>
    </div>
  {/if}

  <McpServerEditor />
  <McpCatalogModal />
  <McpToolCatalogModal />
  <McpOAuthDialog />

  {#if mcpServers.filtered.length > 0 && mcpServers.available && !auth.authError}
    <McpServerList />
  {/if}

  {#if mcpServers.available && !auth.authError && !mcpServers.loading && !mcpServers.error}
    <McpVirtualServerList />
  {/if}
  <McpVirtualServerEditor />

  {#if mcpServers.servers.length === 0 && !mcpServers.filter && !mcpServers.loading && !auth.authError && !mcpServers.error && mcpServers.available}
    <p class="empty-state">
      {m.mcp_empty()}
    </p>
  {/if}
  {#if mcpServers.servers.length > 0 && mcpServers.filtered.length === 0 && mcpServers.filter && !mcpServers.loading && !auth.authError && mcpServers.available}
    <p class="empty-state">{m.mcp_no_match()}</p>
  {/if}
</div>
