<script>
  import * as m from "$lib/paraglide/messages.js";
  // Providers page: dashboard-managed provider credentials
  // (/admin/provider-credentials).
  import LoadingState from "$lib/components/molecules/LoadingState.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import FilterInput from "$lib/components/molecules/FilterInput.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { providersConfig } from "./providersConfig.svelte.js";
  import ProviderCredentialList from "./ProviderCredentialList.svelte";
  import ProviderCredentialEditor from "./ProviderCredentialEditor.svelte";
  import { sendJSON } from "$lib/api/client.js";
  import { flash } from "$lib/stores/flash.svelte.js";
  import { modelsStore } from "$lib/stores/models.svelte.js";
  import { Plus, RefreshCw } from "lucide";

  const PAGE = "providers-config";

  let refreshingAll = $state(false);
  const hasEnabledProviders = $derived(providersConfig.rows.some((row) => row.enabled));

  async function refreshAllModels() {
    if (refreshingAll) return;
    refreshingAll = true;
    try {
      const result = await sendJSON(
        "/admin/providers/refresh", "POST", undefined,
        { label: "provider models refresh" },
      );
      if (result.stale) return;
      if (access.can("models:read")) {
        void modelsStore.fetchModels();
        void modelsStore.fetchCategories();
      }
      if (!result.ok) {
        flash.error(m.providers_refresh_all_failed());
        return;
      }
      const { providers = 0, added = 0, removed = 0, failed_providers: failed = 0 } = result.data ?? {};
      if (failed > 0) {
        flash.error(m.providers_refresh_all_partial({ providers, added, removed, failed }));
        return;
      }
      flash.success(m.providers_refresh_all_done({ providers, added, removed }));
    } catch {
      flash.error(m.providers_refresh_all_failed());
    } finally {
      refreshingAll = false;
    }
  }

  // Re-fetch when the page becomes active or the API key changes.
  $effect(() => {
    void auth.refreshTick;
    if (router.page === PAGE) providersConfig.fetchPage();
  });
</script>

<div>
  <div class="page-header">
    <div>
      <InlineHelpSection copyId="providers-config-help-copy" label="model providers help">
        {#snippet title()}<h2>{m.providers_title()}</h2>{/snippet}
        {#snippet help()}
          Configure LLM provider credentials here instead of setting API keys as
          environment variables. Providers declared in config.yaml or env vars
          are read-only (Config badge) and cannot be edited or deleted from the
          dashboard. Keys are masked after saving.
        {/snippet}
      </InlineHelpSection>
    </div>
    <div class="page-header-controls">
      {#if providersConfig.available && !auth.needsAuth && access.canGlobally("providers:write")}
        {#if hasEnabledProviders}
          <button
            type="button"
            class="btn btn-secondary btn-with-icon"
            class:is-refreshing={refreshingAll}
            disabled={refreshingAll}
            aria-busy={refreshingAll ? "true" : "false"}
            onclick={refreshAllModels}
          >
            <Icon icon={RefreshCw} class="form-action-icon" />
            <span>{m.providers_refresh_all_action()}</span>
          </button>
        {/if}
        <button
          type="button"
          class="btn btn-primary btn-with-icon"
          disabled={providersConfig.formSubmitting}
          onclick={() => providersConfig.openCreate()}
        >
          <Icon icon={Plus} class="form-action-icon" />
          <span>{m.providers_add()}</span>
        </button>
      {/if}
    </div>
  </div>

  {#if !providersConfig.available && !auth.needsAuth}
    <div class="alert alert-warning">{m.providers_unavailable()}</div>
  {/if}
  {#if providersConfig.error && !auth.needsAuth && !providersConfig.formOpen}
    <p class="form-error" role="alert" aria-live="assertive">{providersConfig.error}</p>
  {/if}
  {#if providersConfig.loading && !auth.needsAuth}
    <LoadingState label="Loading providers..." />
  {/if}

  {#if (providersConfig.rows.length > 0 || providersConfig.filter) && providersConfig.available && !auth.needsAuth}
    <div class="table-toolbar">
      <div class="table-toolbar-main">
        <FilterInput
          id="provider-credential-filter"
          placeholder={m.providers_filter_placeholder()}
          label={m.providers_filter_label()}
          bind:value={providersConfig.filter}
        />
      </div>
    </div>
  {/if}

  <ProviderCredentialEditor />

  {#if providersConfig.filteredRows.length > 0 && providersConfig.available && !auth.needsAuth}
    <ProviderCredentialList />
  {/if}

  {#if providersConfig.rows.length === 0 && !providersConfig.filter && !providersConfig.loading && !auth.needsAuth && !providersConfig.error && providersConfig.available}
    <p class="empty-state">
      {m.providers_empty()}
    </p>
  {/if}
  {#if providersConfig.rows.length > 0 && providersConfig.filteredRows.length === 0 && providersConfig.filter && !providersConfig.loading && !auth.needsAuth && providersConfig.available}
    <p class="empty-state">{m.providers_no_match()}</p>
  {/if}
</div>
