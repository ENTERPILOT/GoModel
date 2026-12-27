<script>
  // API access control shared by the key forms and the user-path editor:
  // one checkbox per endpoint group, and a last one that opens a textarea of
  // endpoint patterns.
  import { untrack } from "svelte";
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
    // Groups the list cannot hold: a user path's never names "admin".
    omit = [],
    label = m.api_keys_api_access(),
    helpLabel = m.api_keys_api_access_help_label(),
    helpText = m.api_keys_api_access_help(),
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
    API_ACCESS_GROUPS.filter((group) => !omit.includes(group))
      .map((group) => ({ group, state: apiAccessGroupState(group, groups, held, grants) }))
      .filter((one) => one.state !== "hidden"),
  );

  // Ticked for a key that holds patterns. Unticking it drops them, and keeps
  // the text in case it is ticked again.
  let custom = $state(untrack(() => patterns.trim() !== ""));
  let dropped = "";

  function toggle(group, checked) {
    groups = checked ? [...groups.filter((one) => one !== group), group] : groups.filter((one) => one !== group);
  }

  function toggleCustom(checked) {
    custom = checked;
    if (checked) {
      patterns = dropped;
    } else {
      dropped = patterns;
      patterns = "";
    }
  }
</script>

<div class="form-field">
  <InlineHelpSection copyId="{id}-help-copy" label={helpLabel}>
    {#snippet title()}
      <span class="form-field-label" id="{id}-label">{label}</span>
    {/snippet}
    {#snippet help()}
      {helpText}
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
    <label class="auth-key-api-access-group">
      <input
        id="{id}-custom"
        type="checkbox"
        checked={custom}
        onchange={(event) => toggleCustom(event.currentTarget.checked)}
      />
      <span>{m.api_keys_api_access_patterns()}</span>
    </label>
  </div>
  {#if custom}
    <textarea
      id="{id}-patterns"
      class="auth-key-api-access-patterns"
      rows="2"
      spellcheck="false"
      autocomplete="off"
      placeholder="ex. POST /p/openrouter/v1/chat/completions"
      aria-label={m.api_keys_api_access_patterns()}
      aria-describedby="{id}-patterns-help"
      bind:value={patterns}
    ></textarea>
    <p class="form-hint" id="{id}-patterns-help">
      {m.api_keys_api_access_patterns_help()}
      {#if groups.length}{m.api_keys_api_access_patterns_added()}{/if}
    </p>
  {/if}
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
