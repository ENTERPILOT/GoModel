<script>
  // Unified virtual-model editor (redirect/alias, load balancer, or access
  // policy) on the shared EditorDialog shell.
  import EditorDialog from "$lib/components/organisms/EditorDialog.svelte";
  import EnabledToggle from "$lib/components/atoms/EnabledToggle.svelte";
  import FormField from "$lib/components/molecules/FormField.svelte";
  import InlineHelpSection from "$lib/components/molecules/InlineHelpSection.svelte";
  import Icon from "$lib/components/atoms/Icon.svelte";
  import SchemaFields from "$lib/components/molecules/SchemaFields.svelte";
  import { extensionManifest } from "$ext";
  import { resolveLabelText, resolveStrategyMeta } from "$lib/extensions/merge.js";
  import { pluginsStore } from "$lib/stores/plugins.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { virtualModelEditor } from "./virtualModelEditor.svelte.js";
  import {
    vmFormEngineStrategyPending,
    vmFormHasPrimaryTarget,
    vmFormShowFailoverOption,
    vmFormStrategyOptionPending,
    vmFormStrategyPending,
    vmFormStrategySelectPending,
    vmFormTargetColumns,
    vmFormSupportsSlowdown,
    parseParamsJSON,
    parseTimeoutSeconds,
    vmFormRetryRulesValid,
    RETRY_RULE_DELAY_MAX_MS,
    RETRY_RULE_MAX_RETRIES,
    RETRY_RULE_STATUS_MAX,
    RETRY_RULE_STATUS_MIN,
    REASONING_EFFORT_LEVELS,
    TIMEOUT_MAX_SECONDS,
    TIMEOUT_MIN_SECONDS,
  } from "./vmForm.js";
  import VmTargetRow from "./VmTargetRow.svelte";
  import TableActionButton from "$lib/components/atoms/TableActionButton.svelte";
  import { Plus, Save, Trash2 } from "lucide";
  import * as m from "$lib/paraglide/messages.js";

  const vm = virtualModelEditor;

  // The handle shows only when there is more than one populated row to
  // reorder; blank placeholder rows do not count.
  const canReorder = $derived(vm.vmPopulatedTargetCount() > 1 && !vm.vmFormManaged);
  // Row indices must match the flattened target list the move logic operates
  // on: an empty primary row is not in that list, so extras start at 0 then.
  const hasPrimary = $derived(vmFormHasPrimaryTarget(vm.vmForm));
  const columns = $derived(
    vmFormTargetColumns(vm.vmForm, extensionManifest.vmStrategies),
  );
  const extStrategy = $derived(
    resolveStrategyMeta(extensionManifest.vmStrategies, vm.vmForm.strategy),
  );
  const extTargetColumnLabel = $derived(
    extStrategy?.TargetBadgeComponent
      ? resolveLabelText(extStrategy.targetColumnLabel)
      : "",
  );
  // Parameter maps are edited as JSON text; a malformed map shows its error
  // inline and the store refuses to save until it parses.
  const paramsInvalid = $derived(parseParamsJSON(vm.vmForm.params) === null);
  const defaultParamsInvalid = $derived(
    parseParamsJSON(vm.vmForm.default_params) === null,
  );
  const timeoutInvalid = $derived(
    Number.isNaN(parseTimeoutSeconds(vm.vmForm.timeout)),
  );
  const responseHeaderTimeoutInvalid = $derived(
    Number.isNaN(parseTimeoutSeconds(vm.vmForm.response_header_timeout)),
  );
  const retryRulesInvalid = $derived(!vmFormRetryRulesValid(vm.vmForm));

  // The strategy dropdown is server-driven (VIRTUAL_MODEL_STRATEGIES); make
  // sure the runtime config is loaded by the time the editor shows it. The
  // plugin catalog supplies the route fields of "plugin:<name>" strategies;
  // it is fetched once and shared with the Guardrails page.
  $effect(() => {
    if (vm.vmFormOpen) {
      runtimeConfig.ensureLoaded();
      pluginsStore.ensureLoaded();
    }
  });
</script>

<EditorDialog
  open={vm.vmFormOpen}
  ariaLabel={m.models_editor_label()}
  error={vm.vmFormError}
  submitting={vm.vmSubmitting}
  submitDisabled={vm.vmDeleting || vm.vmFormManaged}
  submitLabel={vm.vmFormMode === "edit" ? m.models_save() : m.models_create()}
  submitIcon={vm.vmFormMode !== "edit" ? Plus : Save}
  onclose={() => vm.closeVirtualModelForm()}
  onsubmit={() => vm.submitVirtualModelForm()}
>
  {#snippet header()}
    <InlineHelpSection
      copyId="virtual-model-help-copy"
      label={m.models_help_label()}
      bind:open={vm.vmFormHelpOpen}
    >
      {#snippet title()}
        <h3>{vm.vmFormDisplayName || vm.vmForm.source || m.models_virtual_model()}</h3>
      {/snippet}
      {#snippet help()}
        {m.models_help()}
      {/snippet}
    </InlineHelpSection>
  {/snippet}

  {#if vm.vmFormManaged}
    <p class="form-hint" role="status">
      {m.models_managed_help()}
    </p>
  {/if}

  <FormField id="virtual-model-source" label={m.models_source()}>
    <input
      id="virtual-model-source"
      type="text"
      class="mono"
      placeholder="smart"
      bind:value={vm.vmForm.source}
      disabled={vm.vmFormSourceLocked || vm.vmFormManaged}
      data-modal-autofocus
    />
  </FormField>

  <!-- Every target renders the same; two or more turn the redirect into a load balancer.
       Rows carry their position in the flattened list (primary first) so the drag
       handle can reorder across the primary/extra boundary. -->
  <div class="form-field">
    <div class="vm-target-head">
      <span class="form-field-label vm-target-model">{m.models_targets()}</span>
      {#if columns.effort}
        <span class="form-field-label vm-target-effort">{m.models_target_effort_column()}</span>
      {/if}
      {#if columns.weight}
        <span class="form-field-label vm-target-weight">{m.models_weight()}</span>
      {/if}
      {#if extTargetColumnLabel}
        <span class="form-field-label vm-target-ext">{extTargetColumnLabel}</span>
      {/if}
      {#if columns.effort || columns.weight || Boolean(extStrategy?.TargetBadgeComponent)}
        <span class="vm-target-remove-space" aria-hidden="true"></span>
      {/if}
    </div>
    <VmTargetRow
      id="virtual-model-target"
      index={hasPrimary ? 0 : undefined}
      draggable={canReorder && hasPrimary}
      bind:provider={vm.vmForm.target_provider}
      bind:model={vm.vmForm.target_model}
      bind:weight={vm.vmForm.target_weight}
      bind:reasoningEffort={vm.vmForm.target_reasoning_effort}
      bind:meta={vm.vmForm.target_meta}
      showRemove={vmFormHasPrimaryTarget(vm.vmForm)}
      onremove={() => vm.removePrimaryTarget()}
    />
    {#each vm.vmForm.targets as target, index (index)}
      <VmTargetRow
        placeholder="groq/llama"
        index={(hasPrimary ? 1 : 0) + index}
        draggable={canReorder && String(target.model || "").trim() !== ""}
        bind:provider={target.provider}
        bind:model={target.model}
        bind:weight={target.weight}
        bind:reasoningEffort={target.reasoning_effort}
        bind:meta={target.meta}
        onremove={() => vm.removeVmTarget(index)}
      />
    {/each}
    <div>
      <button
        type="button"
        class="btn btn-with-icon"
        disabled={vm.vmFormManaged}
        onclick={() => vm.addVmTarget()}
      >
        <Icon icon={Plus} class="form-action-icon" />
        <span>{m.models_add_target()}</span>
      </button>
    </div>
  </div>

  {@const summary = vm.vmRoutingSummary()}
  {#if summary.text}
    <p class="form-hint vm-routing-summary" class:vm-routing-replaces={summary.replaces} role="status">
      {summary.text}
    </p>
  {/if}

  <div class="form-field">
    <InlineHelpSection
      copyId="virtual-model-strategy-help"
      label={m.models_strategy_help_label()}
      bind:open={vm.vmFormStrategyHelpOpen}
    >
      {#snippet title()}
        <label class="form-field-label" for="virtual-model-strategy">{m.models_strategy()}</label>
      {/snippet}
      {#snippet help()}
        {m.models_strategy_pending_hint()}
      {/snippet}
    </InlineHelpSection>
    <select
      id="virtual-model-strategy"
      class="form-select"
      value={vm.vmStrategySelection()}
      disabled={vm.vmFormManaged ||
        vmFormStrategySelectPending(vm.vmForm, vm.vmStrategyOptions())}
      onchange={(event) => vm.setVmStrategy(event.currentTarget.value)}
    >
      {#each vm.vmStrategyOptions() as option (option.value)}
        <option
          value={option.value}
          disabled={vmFormStrategyOptionPending(vm.vmForm, option.value)}
        >{option.label}</option>
      {/each}
    </select>
  </div>
  {#if vm.vmForm.strategy === "plugin" && vm.vmRouteFields().length > 0}
    <div class="vm-strategy-fields">
      <p class="form-hint">
        {m.models_strategy_plugin_fields_help({ name: vm.vmForm.strategy_plugin })}
      </p>
      <SchemaFields
        fields={vm.vmRouteFields()}
        config={vm.vmForm.strategy_config}
        idPrefix="virtual-model-strategy-field"
        disabled={vm.vmFormManaged || vmFormStrategyPending(vm.vmForm)}
        onchange={(config) => vm.setVmStrategyConfig(config)}
      />
    </div>
  {:else if extStrategy?.EditorComponent}
    {@const StrategyEditor = extStrategy.EditorComponent}
    <div class="vm-strategy-fields">
      <StrategyEditor
        config={vm.vmForm.strategy_config}
        form={vm.vmForm}
        disabled={vm.vmFormManaged || vmFormEngineStrategyPending(vm.vmForm)}
        onchange={(config) => vm.setVmStrategyConfig(config)}
      />
    </div>
  {/if}
  <div class="form-field">
    <label class="vm-option-checkbox">
      <input
        type="checkbox"
        bind:checked={vm.vmForm.session_affinity}
        disabled={vm.vmFormManaged || vmFormStrategyPending(vm.vmForm)}
      />
      <span>{m.models_session_keeping()}</span>
    </label>
  </div>
  {#if vmFormShowFailoverOption(vm.vmForm)}
    <div class="form-field">
      <label class="vm-option-checkbox">
        <input
          type="checkbox"
          bind:checked={vm.vmForm.failover}
          disabled={vm.vmFormManaged || vmFormStrategyPending(vm.vmForm)}
        />
        <span>{m.models_failover_option()}</span>
      </label>
    </div>
  {/if}

  <div class="form-field">
    <InlineHelpSection
      copyId="virtual-model-user-paths-help"
      label={m.models_user_paths_help_label()}
      bind:open={vm.vmFormUserPathsHelpOpen}
    >
      {#snippet title()}
        <label class="form-field-label" for="virtual-model-user-paths">{m.models_user_paths()}</label>
      {/snippet}
      {#snippet help()}
        {m.models_user_paths_help()}
      {/snippet}
    </InlineHelpSection>
    <textarea
      id="virtual-model-user-paths"
      rows="4"
      class="mono"
      placeholder={"/\n/team/alpha\n/non-existing"}
      bind:value={vm.vmForm.user_paths}
      disabled={vm.vmFormManaged}
    ></textarea>
  </div>

  <FormField id="virtual-model-description" label={m.models_description()}>
    <textarea
      id="virtual-model-description"
      rows="3"
      placeholder={m.models_description_placeholder()}
      bind:value={vm.vmForm.description}
      disabled={vm.vmFormManaged}
    ></textarea>
  </FormField>

  {#if vmFormSupportsSlowdown(vm.vmForm)}
    <FormField id="virtual-model-slowdown" label={m.models_slowdown_field()}>
      <input
        id="virtual-model-slowdown"
        type="number"
        min="0"
        max="10"
        step="0.1"
        placeholder={m.models_off()}
        bind:value={vm.vmForm.slowdown}
        disabled={vm.vmFormManaged}
      />
      <span class="form-hint">
        {m.models_slowdown_help()}
      </span>
    </FormField>

    <div class="form-grid">
      <FormField id="virtual-model-timeout" label={m.models_timeout_field()}>
        <input
          id="virtual-model-timeout"
          type="number"
          min={TIMEOUT_MIN_SECONDS}
          max={TIMEOUT_MAX_SECONDS}
          step="1"
          placeholder={m.models_inherit()}
          bind:value={vm.vmForm.timeout}
          disabled={vm.vmFormManaged}
          aria-invalid={timeoutInvalid}
        />
      </FormField>
      <FormField
        id="virtual-model-response-header-timeout"
        label={m.models_response_header_timeout_field()}
      >
        <input
          id="virtual-model-response-header-timeout"
          type="number"
          min={TIMEOUT_MIN_SECONDS}
          max={TIMEOUT_MAX_SECONDS}
          step="1"
          placeholder={m.models_inherit()}
          bind:value={vm.vmForm.response_header_timeout}
          disabled={vm.vmFormManaged}
          aria-invalid={responseHeaderTimeoutInvalid}
        />
      </FormField>
    </div>
    {#if timeoutInvalid || responseHeaderTimeoutInvalid}
      <span class="form-error" role="alert">{m.models_timeout_invalid()}</span>
    {/if}
    <span class="form-hint">{m.models_timeouts_help()}</span>

    <div class="form-field">
      <span class="form-field-label">{m.models_retry_rules()}</span>
      {#if vm.vmForm.retry_rules.length > 0}
        <div class="vm-retry-grid vm-retry-head" aria-hidden="true">
          <span class="form-field-label">{m.models_retry_status()}</span>
          <span class="form-field-label">{m.models_retry_max_retries()}</span>
          <span class="form-field-label">{m.models_retry_delay_ms()}</span>
          <span></span>
        </div>
        {#each vm.vmForm.retry_rules as rule, index (index)}
          <div class="vm-retry-grid vm-retry-rule-row">
            <input
              type="number"
              min={RETRY_RULE_STATUS_MIN}
              max={RETRY_RULE_STATUS_MAX}
              step="1"
              class="mono"
              placeholder="429"
              bind:value={rule.status}
              disabled={vm.vmFormManaged}
              aria-label={m.models_retry_status()}
            />
            <input
              type="number"
              min="0"
              max={RETRY_RULE_MAX_RETRIES}
              step="1"
              class="mono"
              placeholder="2"
              bind:value={rule.max_retries}
              disabled={vm.vmFormManaged}
              aria-label={m.models_retry_max_retries()}
            />
            <input
              type="number"
              min="0"
              max={RETRY_RULE_DELAY_MAX_MS}
              step="0.000001"
              class="mono"
              placeholder="250"
              bind:value={rule.delay_ms}
              disabled={vm.vmFormManaged}
              aria-label={m.models_retry_delay_ms()}
            />
            <TableActionButton
              label={m.models_retry_rule_remove()}
              class="table-action-btn-danger table-icon-btn"
              onclick={() => vm.removeVmRetryRule(index)}
              disabled={vm.vmFormManaged}
            >
              <Icon icon={Trash2} class="table-icon-svg" />
            </TableActionButton>
          </div>
        {/each}
      {/if}
      <div>
        <button
          type="button"
          class="btn btn-with-icon"
          disabled={vm.vmFormManaged}
          onclick={() => vm.addVmRetryRule()}
        >
          <Icon icon={Plus} class="form-action-icon" />
          <span>{m.models_retry_rule_add()}</span>
        </button>
      </div>
      {#if retryRulesInvalid}
        <span class="form-error" role="alert">{m.models_retry_rules_invalid()}</span>
      {/if}
      <span class="form-hint">{m.models_retry_rules_help()}</span>
    </div>

    <FormField id="virtual-model-reasoning-effort" label={m.models_reasoning_effort_field()}>
      <select
        id="virtual-model-reasoning-effort"
        class="form-select"
        bind:value={vm.vmForm.reasoning_effort}
        disabled={vm.vmFormManaged}
      >
        <option value="">{m.models_reasoning_effort_client()}</option>
        {#each REASONING_EFFORT_LEVELS as level (level)}
          <option value={level}>{level}</option>
        {/each}
      </select>
      <span class="form-hint">
        {m.models_reasoning_effort_help()}
      </span>
    </FormField>

    <FormField id="virtual-model-params" label={m.models_params_field()}>
      <textarea
        id="virtual-model-params"
        rows="4"
        class="mono"
        placeholder={'{\n  "temperature": 0.2\n}'}
        bind:value={vm.vmForm.params}
        disabled={vm.vmFormManaged}
        aria-invalid={paramsInvalid}
      ></textarea>
      {#if paramsInvalid}
        <span class="form-error" role="alert">{m.models_params_invalid()}</span>
      {/if}
      <span class="form-hint">
        {m.models_params_help()}
      </span>
    </FormField>

    <FormField id="virtual-model-default-params" label={m.models_default_params_field()}>
      <textarea
        id="virtual-model-default-params"
        rows="4"
        class="mono"
        placeholder={'{\n  "top_p": 0.9\n}'}
        bind:value={vm.vmForm.default_params}
        disabled={vm.vmFormManaged}
        aria-invalid={defaultParamsInvalid}
      ></textarea>
      {#if defaultParamsInvalid}
        <span class="form-error" role="alert">{m.models_default_params_invalid()}</span>
      {/if}
      <span class="form-hint">
        {m.models_default_params_help()}
      </span>
    </FormField>
  {/if}

  <div class="vm-status-row">
    {#if vm.vmFormMode === "edit"}
      <span class="form-hint vm-status-summary">
        {m.models_status_summary({
          default: vm.vmFormDefaultEnabled ? m.models_yes() : m.models_no(),
          effective: vm.vmFormEffectiveEnabled ? m.models_yes() : m.models_no(),
        })}
      </span>
    {/if}
    <div class="vm-status-toggle">
      <EnabledToggle
        enabled={vm.vmForm.enabled}
        restricted={vm.vmFormToggleRestricted()}
        label={m.models_virtual_model_toggle()}
        disabled={vm.vmFormManaged}
        text={vm.vmFormToggleLabel()}
        onclick={() => {
          if (!vm.vmFormManaged) {
            vm.vmForm.enabled = !vm.vmForm.enabled;
          }
        }}
      />
    </div>
  </div>

  {#snippet extraActions()}
    {#if vm.vmFormHasExisting && !vm.vmFormManaged}
      <button
        type="button"
        class="btn btn-danger-outline"
        disabled={vm.vmDeleting || vm.vmSubmitting}
        onclick={() => vm.deleteVirtualModel()}
      >
        Remove
      </button>
    {/if}
  {/snippet}
</EditorDialog>

<style>
  .vm-option-checkbox {
    display: inline-flex;
    align-items: center;
    gap: 8px;
    font-size: 13px;
    color: var(--text);
    cursor: pointer;
    user-select: none;
  }

  .vm-option-checkbox input {
    accent-color: var(--accent);
    cursor: pointer;
  }

  .vm-routing-summary {
    margin: 0;
  }

  .vm-strategy-fields {
    display: flex;
    flex-direction: column;
    gap: 12px;
    padding: 10px 12px;
    border: 1px solid var(--border);
    border-radius: 10px;
    background: var(--bg);
  }

  .vm-strategy-fields > :global(p) {
    margin: 0;
  }

  .vm-retry-grid {
    display: grid;
    grid-template-columns: minmax(72px, 0.9fr) minmax(64px, 0.7fr) minmax(88px, 1fr) 32px;
    gap: 8px;
    align-items: center;
    margin-bottom: 8px;
  }

  .vm-retry-head {
    margin-bottom: 4px;
  }

  .vm-retry-rule-row input {
    width: 100%;
  }

  .vm-routing-replaces {
    color: var(--warning);
  }
</style>
