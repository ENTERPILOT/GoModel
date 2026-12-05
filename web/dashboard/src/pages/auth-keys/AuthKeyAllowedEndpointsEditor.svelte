<script>
  // Edit-allowed-endpoints modal for an existing API key (EditorDialog shell).
  import EditorDialog from "$lib/components/organisms/EditorDialog.svelte";
  import FormField from "$lib/components/molecules/FormField.svelte";
  import { authKeysStore as store } from "./authKeys.svelte.js";
  import * as m from "$lib/paraglide/messages.js";
</script>

<EditorDialog
  open={store.allowedEndpointsEditor.open}
  title={m.api_keys_edit_allowed_endpoints()}
  ariaLabel={m.api_keys_allowed_endpoints_editor()}
  error={store.allowedEndpointsEditor.error}
  submitting={store.allowedEndpointsEditor.submitting}
  submitLabel={m.api_keys_save_allowed_endpoints()}
  cancel={false}
  dialogClass="auth-key-editor"
  onclose={() => store.closeAllowedEndpointsEditor()}
  onsubmit={() => store.submitAllowedEndpointsEditor()}
>
  {#snippet headerHint()}
    <p class="form-hint">{store.allowedEndpointsEditor.name}</p>
  {/snippet}

  <FormField id="auth-key-allowed-endpoints-edit" label={m.api_keys_allowed_endpoints_field()}>
    <textarea
      id="auth-key-allowed-endpoints-edit"
      class="mono"
      rows="4"
      placeholder={"POST /v1/chat/completions\n/v1/models"}
      autocomplete="off"
      spellcheck="false"
      data-modal-autofocus
      aria-describedby="auth-key-allowed-endpoints-edit-help"
      bind:value={store.allowedEndpointsEditor.value}
    ></textarea>
    <p class="form-hint" id="auth-key-allowed-endpoints-edit-help">
      {m.api_keys_allowed_endpoints_edit_help()}
    </p>
  </FormField>
</EditorDialog>
