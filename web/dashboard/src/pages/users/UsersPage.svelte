<script>
  // Users page: the user-path tree (groups and users derived from API keys
  // and stored policies) with per-node model allowlists.
  import LoadingState from "$lib/components/molecules/LoadingState.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import FilterInput from "$lib/components/molecules/FilterInput.svelte";
  import InactiveToggle from "$lib/components/molecules/InactiveToggle.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { virtualModels } from "$pages/models/virtualModels.svelte.js";
  import { usersStore as store } from "./users.svelte.js";
  import UserEditor from "./UserEditor.svelte";
  import UserList from "./UserList.svelte";
  import { Plus } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const PAGE = "users";

  // Re-fetch when the page becomes active or the API key changes.
  $effect(() => {
    void auth.refreshTick;
    if (router.page === PAGE) store.fetchUsers();
  });

  // The allowed-models picker offers the virtual models. Their endpoint is
  // global-only, so wait for the access scope and skip the request for a
  // credential that cannot read them.
  $effect(() => {
    void auth.refreshTick;
    if (router.page !== PAGE || !access.loaded || !access.canGlobally("models:read")) return;
    virtualModels.fetchVirtualModels();
  });
</script>

<div>
  <div class="page-header">
    <div>
      <InlineHelpSection copyId="users-help-copy" label={m.users_help_label()}>
        {#snippet title()}<h2>{m.users_title()}</h2>{/snippet}
        {#snippet help()}
          {m.users_help()}
        {/snippet}
      </InlineHelpSection>
    </div>
    <div class="page-header-controls">
      {#if store.available && !auth.authError && access.can("users:write")}
        <button
          type="button"
          class="btn btn-primary btn-with-icon"
          disabled={store.formSubmitting}
          onclick={() => store.openForm()}
        >
          <Icon icon={Plus} class="table-icon-svg" />
          <span>{m.users_create()}</span>
        </button>
      {/if}
    </div>
  </div>

  {#if !store.available && !auth.authError}
    <div class="alert alert-warning">{m.users_unavailable()}</div>
  {/if}
  {#if store.error && !auth.authError && !store.formOpen}
    <p class="form-error" role="alert" aria-live="assertive">{store.error}</p>
  {/if}

  <UserEditor />

  {#if store.loading && store.nodes.length === 0}
    <LoadingState label={m.users_loading()} />
  {/if}

  {#if store.nodes.length > 0 && store.available}
    <div class="table-toolbar">
      <div class="table-toolbar-main">
        <FilterInput
          placeholder={m.users_filter_placeholder()}
          label={m.users_filter_label()}
          bind:value={store.filter}
        />
      </div>
      <div class="table-toolbar-actions">
        <InactiveToggle
          bind:checked={store.showInactive}
          label={m.users_show_inactive()}
          count={store.inactiveCount}
        />
      </div>
    </div>
  {/if}

  {#if store.visibleNodes.length > 0 && store.available}
    <UserList />
  {/if}

  {#if store.nodes.length > 0 && store.visibleNodes.length === 0 && store.available}
    <p class="empty-state">
      {#if store.filter.trim()}
        {m.users_no_match()}{store.inactiveCount > 0 && !store.showInactive
          ? " " + m.users_hidden({ count: store.inactiveCount })
          : ""}
      {:else}
        {m.users_hidden({ count: store.inactiveCount })}
      {/if}
    </p>
  {/if}

  {#if store.nodes.length === 0 && !store.loading && !auth.authError && !store.error && store.available}
    <p class="empty-state">{m.users_empty()}</p>
  {/if}
</div>
