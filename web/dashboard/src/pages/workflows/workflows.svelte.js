// Workflows page state: list fetch, editor form, CRUD against
// /admin/workflows. Pure form/scope/payload rules live in workflowsLogic.js;
// runtime feature gates come from the shared runtimeConfig store. The
// request guard ladder (stale → unavailable → error) lives in
// $lib/api/adminCrud.js.

import { loadAdminList, sendAdminMutation } from "$lib/api/adminCrud.js";
import { flash } from "$lib/stores/flash.svelte.js";
import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
import { modelsStore } from "$lib/stores/models.svelte.js";
import * as m from "$lib/paraglide/messages.js";
import { normalizeWorkflowPhase, phasesSupport } from "$lib/utils/pluginPhases.js";
import { guardrailsStore } from "../guardrails/guardrails.svelte.js";
import {
  defaultWorkflowForm,
  emptyHydratedScope,
  defaultWorkflowGuardrailStep,
  nextWorkflowGuardrailStep,
  workflowNormalizedFeatures,
  workflowSourceFeatures,
  workflowSourceGuardrails,
  workflowGuardrailRefOptions,
  workflowScopeProviderValue,
  workflowProviderOptions,
  workflowModelOptions,
  workflowActiveScopeMatch,
  workflowDisplayName,
  workflowPreview,
  filterWorkflows,
  buildWorkflowRequest,
  validateWorkflowRequest,
  canDeactivateWorkflow,
} from "./workflowsLogic.js";

class WorkflowsStore {
  workflows = $state([]);
  available = $state(true);
  loading = $state(false);
  // Load failures only; mutation feedback goes through the flash store.
  error = $state("");
  filter = $state("");

  formOpen = $state(false);
  submitting = $state(false);
  deactivatingID = $state("");
  formError = $state("");
  // Set once a submit failed validation, so rows outline their bad fields.
  formValidated = $state(false);
  formHydrated = $state(false);
  hydratedScope = $state(emptyHydratedScope());
  guardrailRefs = $state([]);
  form = $state(defaultWorkflowForm());

  #listController = null;

  // ─── Feature gates ───

  // FAILOVER_ENABLED has no dedicated helper on the runtimeConfig store.
  failoverVisible() {
    return runtimeConfig.booleanFlag("FAILOVER_ENABLED", true);
  }

  featureCaps() {
    return {
      cache: runtimeConfig.cacheVisible(),
      request_logs: runtimeConfig.requestLogsVisible(),
      usage: runtimeConfig.usageVisible(),
      budget: runtimeConfig.budgetsVisible(),
      guardrails: runtimeConfig.guardrailsVisible(),
      failover: this.failoverVisible(),
    };
  }

  // ─── Derived views ───

  get filteredWorkflows() {
    return filterWorkflows(this.workflows, this.filter);
  }

  providerOptions() {
    return workflowProviderOptions(modelsStore.models, this.hydratedScope);
  }

  modelOptions(providerName) {
    return workflowModelOptions(modelsStore.models, providerName, this.hydratedScope);
  }

  activeScopeMatch() {
    return workflowActiveScopeMatch(this.workflows, this.form, this.formHydrated);
  }

  submitMode() {
    return this.activeScopeMatch() ? "save" : "create";
  }

  submitLabel() {
    return this.submitMode() === "save" ? m.workflows_save() : m.workflows_create();
  }

  submittingLabel() {
    return this.submitMode() === "save" ? m.workflows_saving() : m.workflows_creating();
  }

  preview() {
    return workflowPreview(this.form, this.featureCaps());
  }

  // refOptions lists the guardrail instances a step row may pick for its
  // phase, keeping the row's current ref selectable.
  refOptions(phase, current) {
    return workflowGuardrailRefOptions(this.guardrailRefs, phase, current);
  }

  // ─── Editor form ───

  openCreate(workflow) {
    this.formOpen = true;
    this.submitting = false;
    this.formError = "";
    this.formValidated = false;
    // The guardrail editor stacked on this form needs the type catalog and
    // full definitions, which the ref list does not carry.
    if (runtimeConfig.guardrailsVisible()) {
      void guardrailsStore.fetchPage();
    }

    if (!workflow) {
      this.formHydrated = false;
      this.hydratedScope = emptyHydratedScope();
      this.form = defaultWorkflowForm();
      return;
    }

    this.formHydrated = true;
    this.hydratedScope = {
      scope_provider: workflowScopeProviderValue(workflow.scope),
      scope_model: String((workflow.scope && workflow.scope.scope_model) || "").trim(),
      scope_user_path: String(
        (workflow.scope && workflow.scope.scope_user_path) || "",
      ).trim(),
    };
    const storedFeatures =
      workflow.workflow_payload && workflow.workflow_payload.features
        ? workflowNormalizedFeatures(workflow.workflow_payload.features)
        : workflowSourceFeatures(workflow, this.featureCaps());
    // Accepts both v2 `steps` and legacy `guardrails` (mapped to prompt).
    const storedGuardrails = workflowSourceGuardrails(workflow);
    this.form = {
      scope_provider: workflowScopeProviderValue(workflow.scope),
      scope_model: String((workflow.scope && workflow.scope.scope_model) || ""),
      scope_user_path: String((workflow.scope && workflow.scope.scope_user_path) || ""),
      name: String(workflow.name || ""),
      description: String(workflow.description || ""),
      features: {
        cache: !!storedFeatures.cache,
        request_logs: !!storedFeatures.request_logs,
        usage: !!storedFeatures.usage,
        budget: !!storedFeatures.budget,
        guardrails: !!storedFeatures.guardrails,
        failover: !!storedFeatures.failover,
      },
      guardrails: storedGuardrails.map((step) => ({
        ref: String((step && step.ref) || ""),
        phase: normalizeWorkflowPhase(step && step.phase),
        step: Number.isFinite(step && step.step) ? step.step : 10,
        on_request: !!(step && step.on_request),
      })),
    };
  }

  closeForm() {
    this.formOpen = false;
    this.submitting = false;
    this.formError = "";
    this.formValidated = false;
    this.formHydrated = false;
    this.hydratedScope = emptyHydratedScope();
    this.form = defaultWorkflowForm();
  }

  setProvider(provider) {
    this.form.scope_provider = String(provider || "").trim();
    if (!this.form.scope_provider) {
      this.form.scope_model = "";
      return;
    }
    const modelOptions = this.modelOptions(this.form.scope_provider);
    if (!modelOptions.includes(String(this.form.scope_model || "").trim())) {
      this.form.scope_model = "";
    }
  }

  // addGuardrailStep appends a row to one phase's section, ordered after
  // that phase's existing rows.
  addGuardrailStep(phase) {
    const steps = Array.isArray(this.form.guardrails) ? this.form.guardrails : [];
    this.form.guardrails.push(
      defaultWorkflowGuardrailStep(nextWorkflowGuardrailStep(steps, phase), phase),
    );
  }

  // ─── Guardrail instances (stacked guardrail editor) ───

  // guardrailDefinition finds the full stored definition behind a ref, or
  // null when the ref is unknown (unregistered, or not loaded yet).
  guardrailDefinition(ref) {
    const name = String(ref || "").trim();
    if (!name) return null;
    return guardrailsStore.guardrails.find((entry) => entry && entry.name === name) || null;
  }

  // openGuardrailCreate opens the guardrail editor over this form; the new
  // instance fills the row it was started from when it supports the row's
  // phase. Without a row it only refreshes the ref list.
  openGuardrailCreate(index = null) {
    guardrailsStore.onSaved = async (name) => {
      await this.fetchGuardrailRefs();
      const step =
        Number.isInteger(index) && Array.isArray(this.form.guardrails)
          ? this.form.guardrails[index]
          : null;
      if (!step || step.ref) return;
      const entry = (this.guardrailRefs || []).find((item) =>
        typeof item === "string" ? item.trim() === name : item && item.name === name,
      );
      const phases = typeof entry === "string" ? null : entry && entry.phases;
      if (entry && phasesSupport(phases, step.phase)) {
        step.ref = name;
      }
    };
    guardrailsStore.openCreate();
  }

  openGuardrailEdit(ref) {
    const definition = this.guardrailDefinition(ref);
    if (!definition) return;
    guardrailsStore.onSaved = () => {
      void this.fetchGuardrailRefs();
    };
    guardrailsStore.openEdit(definition);
  }

  removeGuardrailStep(index) {
    if (!Array.isArray(this.form.guardrails)) return;
    this.form.guardrails.splice(index, 1);
  }

  buildRequest() {
    return buildWorkflowRequest({
      form: this.form,
      caps: this.featureCaps(),
      workflows: this.workflows,
      formHydrated: this.formHydrated,
      hydratedScope: this.hydratedScope,
    });
  }

  // ─── Fetching ───

  async fetchWorkflows() {
    if (this.#listController) this.#listController.abort();
    const controller = new AbortController();
    this.#listController = controller;
    this.loading = true;
    this.error = "";
    // 10s watchdog: a hung request surfaces a timeout error.
    const timeoutID = setTimeout(() => controller.abort(), 10000);
    const outcome = await loadAdminList("/admin/workflows", {
      label: "workflows",
      options: { signal: controller.signal },
    });
    clearTimeout(timeoutID);
    // A newer fetch superseded (and aborted) this one: keep state untouched.
    if (this.#listController !== controller) return;
    this.#listController = null;
    this.loading = false;
    if (outcome.status === "stale") return;
    if (outcome.status === "unavailable") {
      this.available = false;
      this.workflows = [];
      return;
    }
    // Only a real gateway response proves the feature is back — a thrown
    // request (offline, watchdog abort) must not undo an earlier 503.
    if (outcome.result) {
      this.available = true;
    }
    if (outcome.status === "error") {
      this.workflows = [];
      this.error = controller.signal.aborted
        ? m.workflows_timeout()
        : outcome.error;
      return;
    }
    this.workflows = outcome.items;
  }

  async fetchGuardrailRefs() {
    const outcome = await loadAdminList("/admin/workflows/guardrails", {
      label: "workflow guardrails",
    });
    if (outcome.status === "stale") return;
    this.guardrailRefs = outcome.items;
  }

  async fetchPage() {
    await Promise.all([
      runtimeConfig.ensureLoaded(),
      this.fetchWorkflows(),
      this.fetchGuardrailRefs(),
    ]);
  }

  // ─── CRUD ───

  async submitForm() {
    if (this.submitting) {
      return;
    }
    this.formError = "";

    const payload = this.buildRequest();
    const validationError = validateWorkflowRequest(payload, {
      models: modelsStore.models,
      hydratedScope: this.hydratedScope,
    });
    if (validationError) {
      this.formError = validationError;
      this.formValidated = true;
      return;
    }

    this.submitting = true;
    try {
      const outcome = await sendAdminMutation("/admin/workflows", "POST", payload, {
        label: "create workflow",
        // 503 carries a server-provided message; surface it like any error.
        unavailableStatuses: [],
      });
      // 401 stays silent here: the global auth dialog owns it.
      if (outcome.status === "stale" || (outcome.result && outcome.result.status === 401)) {
        return;
      }
      if (outcome.status === "error") {
        this.formError = outcome.error;
        return;
      }

      flash.success(m.workflows_created());
      this.closeForm();
      void this.fetchPage();
    } finally {
      this.submitting = false;
    }
  }

  async deactivate(workflow) {
    const workflowID = String((workflow && workflow.id) || "").trim();
    if (!workflowID || this.deactivatingID || !canDeactivateWorkflow(workflow)) {
      return;
    }
    const workflowName = workflowDisplayName(workflow);
    if (
      !confirm(
        m.workflows_deactivate_confirm({ name: workflowName }),
      )
    ) {
      return;
    }

    this.deactivatingID = workflowID;
    try {
      const outcome = await sendAdminMutation(
        "/admin/workflows/" + encodeURIComponent(workflowID) + "/deactivate",
        "POST",
        undefined,
        {
          label: "deactivate workflow",
          // 503 carries a server-provided message; surface it like any error.
          unavailableStatuses: [],
        },
      );
      // 401 stays silent here: the global auth dialog owns it.
      if (outcome.status === "stale" || (outcome.result && outcome.result.status === 401)) {
        return;
      }
      if (outcome.status === "error") {
        flash.error(outcome.error);
        return;
      }

      flash.success(m.workflows_deactivated());
      void this.fetchPage();
    } finally {
      this.deactivatingID = "";
    }
  }
}

export const workflowsStore = new WorkflowsStore();
