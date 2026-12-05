<script>
  // API access control shared by the create form and the edit dialog: one
  // checkbox per endpoint group and a textarea of endpoint patterns.
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import { API_ACCESS_GROUPS, apiAccessGroupState } from "./authKeysLogic.js";
  import * as m from "$lib/paraglide/messages.js";

  let {
    id,
    groups = $bindable([]),
    patterns = $bindable(""),
    // The list the key holds now; empty for a new key.
    held = [],
    // What the credential may grant; see apiAccessGroupState.
    grants = {},
  } = $props();

  const groupLabels = {
    standard: m.api_keys_api_access_group_standard,
    openai: m.api_keys_api_access_group_openai,
    anthropic: m.api_keys_api_access_group_anthropic,
    gemini: m.api_keys_api_access_group_gemini,
    mcp: m.api_keys_api_access_group_mcp,
    info: m.api_keys_api_access_group_info,
    passthrough: m.api_keys_api_access_group_passthrough,
    admin: m.api_keys_api_access_group_admin,
  };

  const offered = $derived(
    API_ACCESS_GROUPS.map((group) => ({ group, state: apiAccessGroupState(group, groups, held, grants) })).filter(
      (one) => one.state !== "hidden",
    ),
  );

  function toggle(group, checked) {
    groups = checked ? [...groups.filter((one) => one !== group), group] : groups.filter((one) => one !== group);
  }
</script>

<div class="form-field">
  <InlineHelpSection copyId="{id}-help-copy" label={m.api_keys_api_access_help_label()}>
    {#snippet title()}
      <span class="form-field-label" id="{id}-label">{m.api_keys_api_access()}</span>
    {/snippet}
    {#snippet help()}
      {m.api_keys_api_access_help()}
    {/snippet}
  </InlineHelpSection>
  <div class="auth-key-api-access-groups" role="group" aria-labelledby="{id}-label">
    {#each offered as { group, state } (group)}
      <label class="auth-key-api-access-group" class:auth-key-api-access-group-fixed={state !== "open"}>
        <input
          id="{id}-{group}"
          type="checkbox"
          checked={state === "covered" || groups.includes(group)}
          disabled={state !== "open"}
          onchange={(event) => toggle(group, event.currentTarget.checked)}
        />
        <span>{groupLabels[group]()}</span>
      </label>
    {/each}
  </div>
  <label class="form-field-label" for="{id}-patterns">
    {m.api_keys_api_access_patterns()}
  </label>
  <textarea
    id="{id}-patterns"
    class="auth-key-api-access-patterns"
    rows="2"
    spellcheck="false"
    autocomplete="off"
    placeholder="ex. POST /v1/embeddings"
    aria-describedby="{id}-patterns-help"
    bind:value={patterns}
  ></textarea>
  <p class="form-hint" id="{id}-patterns-help">{m.api_keys_api_access_patterns_help()}</p>
</div>

<style>
  .auth-key-api-access-groups {
    display: grid;
    gap: 6px;
  }

  .auth-key-api-access-group {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    cursor: pointer;
  }

  .auth-key-api-access-group-fixed {
    color: var(--text-muted);
    cursor: default;
  }

  .auth-key-api-access-patterns {
    font-family: "SF Mono", Menlo, Consolas, monospace;
  }
</style>
