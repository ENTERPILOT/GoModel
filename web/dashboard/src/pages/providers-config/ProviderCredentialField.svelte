<script>
  // One credential field of the provider editor, rendered from the schema the
  // gateway serves for the selected provider type: label and hint from the
  // field's presentation, control from its shape (key list, enumeration,
  // multi-line secret, model list, plain text), and an inline message when it
  // is at fault. `collapsed` (the Advanced section) folds the hint and docs
  // link behind a "?" toggle beside the label so the section stays scannable.
  import EnabledToggle from "$lib/components/atoms/EnabledToggle.svelte";
  import SegmentedControl from "$lib/components/atoms/SegmentedControl.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import ProviderModelsControl from "./ProviderModelsControl.svelte";
  import { providersConfig } from "./providersConfig.svelte.js";
  import { providerCredentialProxyPerKey } from "./providersConfigLogic.js";
  import { Plus, Trash2 } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  let { field, collapsed = false } = $props();

  let helpOpen = $state(false);

  const id = $derived("provider-credential-" + field.name);
  const error = $derived(providersConfig.fieldErrors[field.name] || "");
  const hasHelp = $derived(Boolean(field.hint || field.docsUrl));
  const showHelp = $derived(hasHelp && (!collapsed || helpOpen));
  const describedBy = $derived(
    error ? id + "-error" : showHelp && field.hint ? id + "-hint" : undefined,
  );

  // The schema lists a field's canonical values, not every value its provider
  // accepts (`openai_compatible` and `compat` mean the same thing to Gemini).
  // A stored value outside the list joins it rather than being dropped: a
  // select with no matching option renders blank, and saving that would
  // silently clear a working setting.
  const options = $derived.by(() => {
    const stored = String(providersConfig.form[field.name] || "").trim();
    if (!stored || field.options.includes(stored)) {
      return field.options;
    }
    return [...field.options, stored];
  });

  // The proxy field is one proxy for the provider, or one per API key once
  // there are several keys to tell apart.
  const proxyPerKey = $derived(providerCredentialProxyPerKey(providersConfig.form));
  const proxyModeOptions = $derived([
    { value: "all", label: m.providers_proxy_url_mode_all() },
    { value: "keys", label: m.providers_proxy_url_mode_keys() },
  ]);

  function onInput() {
    providersConfig.clearFieldError(field.name);
  }

  function optionLabel(option) {
    return (field.optionLabels && field.optionLabels[option]) || option;
  }
</script>

<div class="form-field">
  <div class="form-field-label-row">
    <label class="form-field-label" for={field.control === "model-filter" ? id + "-include" : id}>
      {field.label}
      {#if field.required}<span class="form-field-required" aria-hidden="true">*</span>{/if}
    </label>
    {#if collapsed && hasHelp}
      <InlineHelpSection
        copyId={id + "-hint"}
        label={field.label + " help"}
        external
        bind:open={helpOpen}
      />
    {:else if field.docsUrl}
      <a
        class="inline-help-toggle form-field-docs-help"
        href={field.docsUrl}
        target="_blank"
        rel="noopener noreferrer"
        aria-label={field.docsLabel}
        title={field.docsLabel}
      >
        <span class="inline-help-toggle-icon" aria-hidden="true">?</span>
      </a>
    {/if}
  </div>

  {#if field.control === "keys"}
    <div class="vm-target-list">
      {#each providersConfig.form.api_keys as key, index (index)}
        <div class="vm-target-row">
          <input
            id={index === 0 ? id : id + "-" + index}
            type="text"
            class="mono vm-target-model"
            placeholder="sk-..."
            aria-label={m.providers_api_key({ number: index + 1 })}
            aria-invalid={error ? "true" : undefined}
            aria-describedby={index === 0 ? describedBy : undefined}
            bind:value={key.value}
            oninput={onInput}
          />
          <TableActionButton
            label={m.providers_remove_api_key({ number: index + 1 })}
            class="table-action-btn-danger table-icon-btn vm-target-remove"
            onclick={() => providersConfig.removeApiKeyRow(index)}
          >
            <Icon icon={Trash2} class="table-icon-svg" />
          </TableActionButton>
        </div>
      {/each}
    </div>
    <div class="failover-target-actions">
      <button
        type="button"
        id={providersConfig.form.api_keys.length === 0 ? id : undefined}
        class="btn btn-with-icon"
        onclick={() => providersConfig.addApiKeyRow()}
      >
        <Icon icon={Plus} class="form-action-icon" />
        <span>{m.providers_add_key()}</span>
      </button>
    </div>
  {:else if field.control === "proxy"}
    {#if proxyPerKey}
      <div class="vm-target-list">
        {#each providersConfig.form.api_keys as key, index (index)}
          <div class="vm-target-row">
            <span class="mono provider-proxy-key" title={key.value.trim()}>
              {key.value.trim() || m.providers_api_key({ number: index + 1 })}
            </span>
            <input
              id={index === 0 ? id : id + "-" + index}
              type="text"
              class="mono vm-target-model"
              placeholder={field.placeholder || ""}
              aria-label={m.providers_proxy_url_for_key({ number: index + 1 })}
              aria-invalid={error ? "true" : undefined}
              aria-describedby={index === 0 ? describedBy : undefined}
              bind:value={key.proxy}
              oninput={onInput}
            />
          </div>
        {/each}
      </div>
    {:else}
      <input
        {id}
        type="text"
        class="mono"
        placeholder={field.placeholder || ""}
        aria-invalid={error ? "true" : undefined}
        aria-describedby={describedBy}
        bind:value={providersConfig.form.proxy_url}
        oninput={onInput}
      />
    {/if}
    {#if proxyPerKey || providersConfig.form.api_keys.length > 1}
      <div class="failover-target-actions">
        <SegmentedControl
          options={proxyModeOptions}
          value={proxyPerKey ? "keys" : "all"}
          ariaLabel={m.providers_proxy_url_mode()}
          onchange={(mode) => providersConfig.setProxyPerKey(mode === "keys")}
        />
      </div>
    {/if}
  {:else if field.control === "models"}
    <ProviderModelsControl {id} invalid={Boolean(error)} {describedBy} />
  {:else if field.control === "model-filter"}
    <div class="provider-model-filter-fields">
      <label class="form-field-label" for={id + "-include"}>{m.providers_model_filter_include()}</label>
      <textarea
        id={id + "-include"}
        aria-describedby={id + "-patterns-hint"}
        rows="3"
        class="mono"
        placeholder="*:free"
        bind:value={providersConfig.form.model_filter.include}
        oninput={onInput}
      ></textarea>
      <small class="form-hint" id={id + "-patterns-hint"}>{m.providers_model_filter_patterns_hint()}</small>
      <label class="form-field-label" for={id + "-exclude"}>{m.providers_model_filter_exclude()}</label>
      <textarea
        id={id + "-exclude"}
        aria-describedby={id + "-patterns-hint"}
        rows="3"
        class="mono"
        placeholder="*-preview:free"
        bind:value={providersConfig.form.model_filter.exclude}
        oninput={onInput}
      ></textarea>
      <label class="form-field-label" for={id}>{m.providers_model_filter_max_price()}</label>
      <input
        {id}
        type="text"
        inputmode="decimal"
        bind:value={providersConfig.form.model_filter.max_price_per_mtok}
        aria-invalid={error ? "true" : undefined}
        aria-describedby={describedBy}
        oninput={onInput}
      />
    </div>
  {:else if field.control === "select"}
    <select
      {id}
      class="form-select"
      aria-invalid={error ? "true" : undefined}
      aria-describedby={describedBy}
      bind:value={providersConfig.form[field.name]}
      onchange={onInput}
    >
      <option value="">{field.defaultOptionLabel || m.providers_default()}</option>
      {#each options as option (option)}
        <option value={option}>{optionLabel(option)}</option>
      {/each}
    </select>
  {:else if field.control === "checkbox"}
    <div class="form-field-switch">
      <EnabledToggle
        {id}
        enabled={Boolean(providersConfig.form[field.name])}
        label={field.label}
        text={providersConfig.form[field.name] ? m.common_enabled() : m.common_disabled()}
        aria-describedby={describedBy}
        onclick={() => {
          providersConfig.form[field.name] = !providersConfig.form[field.name];
          onInput();
        }}
      />
    </div>
  {:else if field.control === "textarea"}
    <textarea
      {id}
      rows="4"
      class="mono"
      placeholder={field.placeholder || ""}
      aria-invalid={error ? "true" : undefined}
      aria-describedby={describedBy}
      bind:value={providersConfig.form[field.name]}
      oninput={onInput}
    ></textarea>
  {:else}
    <input
      {id}
      type="text"
      class="mono"
      placeholder={field.placeholder || ""}
      aria-invalid={error ? "true" : undefined}
      aria-describedby={describedBy}
      bind:value={providersConfig.form[field.name]}
      oninput={onInput}
    />
  {/if}

  {#if error}
    <small class="form-field-error" id={id + "-error"} role="alert">{error}</small>
  {/if}
  <!-- Collapsed help stays in the DOM (hidden) so the toggle's aria-controls
       resolves, and an opened toggle shows it even beside an error. -->
  {#if hasHelp && (collapsed || !error)}
    <small class="form-hint" id={id + "-hint"} hidden={!showHelp}>
      {field.hint}
      {#if collapsed && field.docsUrl}
        <a href={field.docsUrl} target="_blank" rel="noopener noreferrer">{field.docsLabel}</a>
      {/if}
    </small>
  {/if}
</div>

<style>
  /* Keeps the docs "?" beside the label: .form-field stacks its children. */
  .form-field-label-row {
    display: flex;
    align-items: center;
    gap: 6px;
  }

  /* .form-field stretches its children; keep the switch at its own width. */
  .form-field-switch {
    display: flex;
  }

  .form-field-docs-help {
    text-decoration: none;
  }

  /* Names the key a proxy row belongs to; a long key is cut, not wrapped. */
  .provider-proxy-key {
    flex: 0 0 11rem;
    overflow: hidden;
    color: var(--text-muted);
    font-size: 12px;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .provider-model-filter-fields {
    display: grid;
    gap: 8px;
  }
</style>
