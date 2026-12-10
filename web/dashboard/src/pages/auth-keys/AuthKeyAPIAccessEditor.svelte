<script>
  // Edit-API-access modal for an existing API key (EditorDialog shell).
  import EditorDialog from "$lib/components/organisms/EditorDialog.svelte";
  import { authKeysStore as store } from "./authKeys.svelte.js";
  import AuthKeyAPIAccessField from "./AuthKeyAPIAccessField.svelte";
  import * as m from "$lib/paraglide/messages.js";
</script>

<EditorDialog
  open={store.apiAccessEditor.open}
  title={m.api_keys_edit_api_access()}
  ariaLabel={m.api_keys_api_access_editor()}
  error={store.apiAccessEditor.error}
  submitting={store.apiAccessEditor.submitting}
  submitLabel={m.api_keys_save_api_access()}
  cancel={false}
  dialogClass="auth-key-editor"
  onclose={() => store.closeAPIAccessEditor()}
  onsubmit={() => store.submitAPIAccessEditor()}
>
  {#snippet headerHint()}
    <p class="form-hint">{store.apiAccessEditor.name}</p>
  {/snippet}

  <AuthKeyAPIAccessField
    id="auth-key-api-access-edit"
    bind:groups={store.apiAccessEditor.groups}
    bind:patterns={store.apiAccessEditor.patterns}
    held={store.apiAccessEditor.held}
    grants={store.apiAccessEditor.grants}
  />
  {#each store.apiAccessEditor.limits as limit (limit.user_path)}
    <p class="form-hint">
      {m.api_keys_api_access_limit_hint({ path: limit.user_path, entries: (limit.api_access || []).join(", ") })}
    </p>
  {/each}
</EditorDialog>
