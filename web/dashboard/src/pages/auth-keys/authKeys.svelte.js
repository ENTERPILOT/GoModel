// State module for the API Keys page: fetch/create/labels/deactivate flows
// on top of the shared admin API client (401s and stale-auth are handled by
// the client).


import { loadAdminList, sendAdminMutation } from "$lib/api/adminCrud.js";
import { flash } from "$lib/stores/flash.svelte.js";
import { router } from "$lib/stores/router.svelte.js";
import { access } from "$lib/stores/access.svelte.js";
import { normalizeScopePath } from "$lib/stores/accessScope.js";
import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
import * as m from "$lib/paraglide/messages.js";
import { createCopyState } from "$lib/utils/clipboard.svelte.js";
import { displayModelSelector } from "$lib/utils/modelSelectors.js";
import { authKeyLabels } from "$lib/utils/authKeyLabels.js";
import {
  buildCreateAuthKeyPayload,
  countInactiveAuthKeys,
  defaultAuthKeyForm,
  duplicateNameWarning,
  filterAuthKeys,
  parseAuthKeyAllowedEndpoints,
  parseAuthKeyAllowedModels,
  parseAuthKeyLabels,
  retentionDaysFromConfig,
  sortAuthKeys,
} from "./authKeysLogic.js";

function emptyNameEditor() {
  return { open: false, id: "", name: "", value: "", submitting: false, error: "" };
}

function emptyLabelsEditor() {
  return { open: false, id: "", name: "", value: "", submitting: false, error: "" };
}

function emptyAllowedModelsEditor() {
  return { open: false, id: "", name: "", value: [], submitting: false, error: "" };
}

function emptyAllowedEndpointsEditor() {
  return { open: false, id: "", name: "", value: "", submitting: false, error: "" };
}

class AuthKeysStore {
  keys = $state([]);
  available = $state(true);
  loading = $state(false);
  // Load and in-form errors only; row-action feedback goes through the
  // flash store.
  error = $state("");
  // Request log retention window in days, from the runtime-config store (0 means
  // retention is disabled and request log entries are kept forever, so a missing
  // entry really means the key was never used). null means unknown.
  retentionDays = $derived(retentionDaysFromConfig(runtimeConfig.config.LOGGING_RETENTION_DAYS));

  // Toolbar: inactive keys (deactivated or expired) are hidden by default.
  filter = $state("");
  showInactive = $state(false);
  // userPathFilter narrows the table to one user path and its subtree; it is
  // set when arriving from the Users page and cleared from the toolbar chip.
  userPathFilter = $state("");

  visibleKeys = $derived(
    sortAuthKeys(
      filterAuthKeys(this.keys, {
        query: this.filter,
        showInactive: this.showInactive,
        userPath: this.userPathFilter,
      }),
    ),
  );
  inactiveCount = $derived(countInactiveAuthKeys(this.keys));
  // Names by id, with the redacted token appended where two keys share a
  // name, for confirmations, flashes, and action labels.
  keyLabels = $derived(authKeyLabels(this.keys));

  formOpen = $state(false);
  formSubmitting = $state(false);
  issuedValue = $state("");
  deactivatingID = $state("");
  dashboardAccessID = $state("");
  passthroughAccessID = $state("");
  form = $state(defaultAuthKeyForm());
  // Non-blocking: a name already in use is allowed, the form only says so.
  formNameWarning = $derived(duplicateNameWarning(this.keys, this.form.name));
  nameEditor = $state(emptyNameEditor());
  nameEditorWarning = $derived(
    duplicateNameWarning(this.keys, this.nameEditor.value, this.nameEditor.id),
  );
  labelsEditor = $state(emptyLabelsEditor());
  allowedModelsEditor = $state(emptyAllowedModelsEditor());
  allowedEndpointsEditor = $state(emptyAllowedEndpointsEditor());

  copyState = createCopyState({ logPrefix: "Failed to copy auth key:" });

  async fetchKeys() {
    this.loading = true;
    this.error = "";
    try {
      const outcome = await loadAdminList("/admin/auth-keys", {
        label: "auth keys",
        errorFallback: m.api_keys_load_failed(),
      });
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        this.keys = [];
        return;
      }
      if (outcome.status === "error") {
        // Any load failure keeps the last-known rows next to the inline
        // error; only an answered request proves availability.
        if (outcome.result) {
          this.available = true;
        }
        this.error = outcome.error;
        return;
      }
      this.available = true;
      this.keys = outcome.items;
    } finally {
      this.loading = false;
    }
  }

  // Cross-page entry points used by the Users page: land on API Keys either
  // filtered to one user path (its subtree, since the filter is a substring
  // match) or with the create form open and that path prefilled.
  showForUserPath(userPath) {
    this.userPathFilter = String(userPath || "").trim();
    this.filter = "";
    this.showInactive = false;
    router.navigate("auth-keys");
  }

  clearUserPathFilter() {
    this.userPathFilter = "";
  }

  openFormForUserPath(userPath) {
    router.navigate("auth-keys");
    this.issuedValue = "";
    this.formOpen = false;
    this.openForm();
    this.form.user_path = String(userPath || "").trim();
  }

  openForm() {
    if (this.formSubmitting || this.formOpen) {
      return;
    }
    this.formOpen = true;
    this.error = "";
    if (!this.issuedValue) {
      this.copyState.reset();
      this.form = defaultAuthKeyForm();
      // A scoped key can only issue keys inside its own subtree: start there.
      this.form.user_path = access.defaultPath(this.form.user_path);
    }
  }

  closeForm() {
    if (!this.formOpen) {
      return;
    }
    this.formOpen = false;
    this.error = "";
    this.copyState.reset();
    if (!this.formSubmitting && !this.issuedValue) {
      this.form = defaultAuthKeyForm();
    }
  }

  copyIssuedValue() {
    return this.copyState.copy(this.issuedValue);
  }

  dismissIssuedKey() {
    this.issuedValue = "";
    this.copyState.reset();
    this.form = defaultAuthKeyForm();
  }

  async submitForm() {
    // The server rejects a path outside the key's scope; say so before the
    // round trip. An empty path binds to the scope root server-side.
    const userPath = normalizeScopePath(this.form.user_path);
    if (userPath && !access.allows(userPath)) {
      this.error = m.access_scope_path_outside({ root: access.userPath });
      return;
    }
    const built = buildCreateAuthKeyPayload(this.form);
    if (built.error) {
      this.error = built.error;
      return;
    }

    this.error = "";
    this.formSubmitting = true;
    try {
      const outcome = await sendAdminMutation("/admin/auth-keys", "POST", built.payload, {
        label: "create API key",
        errorFallback: m.api_keys_create_failed(),
        unavailableMessage: m.api_keys_feature_unavailable(),
      });
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        this.error = outcome.error;
        return;
      }
      if (outcome.status === "error") {
        this.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to create API key:", outcome.result.status, this.error);
        }
        return;
      }
      const issued = outcome.result.data || {};
      this.issuedValue = issued.value || "";
      // Reopen the editor if issuance finished after a manual close so the
      // one-time secret is always shown.
      this.formOpen = true;
      this.copyState.reset();
      this.form = defaultAuthKeyForm();
      void this.fetchKeys();
    } finally {
      this.formSubmitting = false;
    }
  }

  // displayName is the key's name, with its redacted token when another key
  // shares the name.
  displayName(key) {
    return (key && this.keyLabels[key.id]) || (key && key.name) || "";
  }

  openNameEditor(key) {
    if (!key || this.nameEditor.submitting) {
      return;
    }
    this.nameEditor = {
      open: true,
      id: key.id,
      name: this.displayName(key),
      value: key.name || "",
      submitting: false,
      error: "",
    };
  }

  closeNameEditor() {
    if (!this.nameEditor.open || this.nameEditor.submitting) {
      return;
    }
    this.nameEditor = emptyNameEditor();
  }

  async submitNameEditor() {
    const editor = this.nameEditor;
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    const name = String(editor.value || "").trim();
    if (!name) {
      editor.error = m.api_keys_name_required();
      return;
    }
    editor.submitting = true;
    editor.error = "";

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/name",
        "PUT",
        { name },
        {
          label: "rename API key",
          errorFallback: m.api_keys_name_update_failed(),
          unavailableMessage: m.api_keys_feature_unavailable(),
        },
      );
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        editor.error = outcome.error;
        return;
      }
      if (outcome.status === "error") {
        editor.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to rename auth key:", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(m.api_keys_name_updated({ name }));
      editor.submitting = false;
      this.closeNameEditor();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  openLabelsEditor(key) {
    if (!key || this.labelsEditor.submitting) {
      return;
    }
    this.labelsEditor = {
      open: true,
      id: key.id,
      name: this.displayName(key),
      value: (key.labels || []).join(", "),
      submitting: false,
      error: "",
    };
  }

  closeLabelsEditor() {
    if (!this.labelsEditor.open || this.labelsEditor.submitting) {
      return;
    }
    this.labelsEditor = emptyLabelsEditor();
  }

  async submitLabelsEditor() {
    const editor = this.labelsEditor;
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    editor.submitting = true;
    editor.error = "";
    const payload = { labels: parseAuthKeyLabels(editor.value) };

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/labels",
        "PUT",
        payload,
        {
          label: "update API key labels",
          errorFallback: m.api_keys_labels_update_failed(),
          unavailableMessage: m.api_keys_feature_unavailable(),
        },
      );
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        editor.error = outcome.error;
        return;
      }
      if (outcome.status === "error") {
        editor.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to update auth key labels:", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(m.api_keys_labels_updated({ name: editor.name }));
      editor.submitting = false;
      this.closeLabelsEditor();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  openAllowedModelsEditor(key) {
    if (!key || this.allowedModelsEditor.submitting) {
      return;
    }
    this.allowedModelsEditor = {
      open: true,
      id: key.id,
      name: this.displayName(key),
      value: (key.allowed_models || []).map(displayModelSelector),
      submitting: false,
      error: "",
    };
  }

  closeAllowedModelsEditor() {
    if (!this.allowedModelsEditor.open || this.allowedModelsEditor.submitting) {
      return;
    }
    this.allowedModelsEditor = emptyAllowedModelsEditor();
  }

  async submitAllowedModelsEditor() {
    const editor = this.allowedModelsEditor;
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    editor.submitting = true;
    editor.error = "";
    const payload = { allowed_models: parseAuthKeyAllowedModels(editor.value) };

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/allowed-models",
        "PUT",
        payload,
        {
          label: "update API key allowed models",
          errorFallback: m.api_keys_allowed_models_update_failed(),
          unavailableMessage: m.api_keys_feature_unavailable(),
        },
      );
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        editor.error = outcome.error;
        return;
      }
      if (outcome.status === "error") {
        editor.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to update auth key allowed models:", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(m.api_keys_allowed_models_updated({ name: editor.name }));
      editor.submitting = false;
      this.closeAllowedModelsEditor();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  openAllowedEndpointsEditor(key) {
    if (!key || this.allowedEndpointsEditor.submitting) {
      return;
    }
    this.allowedEndpointsEditor = {
      open: true,
      id: key.id,
      name: this.displayName(key),
      value: (key.allowed_endpoints || []).join("\n"),
      submitting: false,
      error: "",
    };
  }

  closeAllowedEndpointsEditor() {
    if (!this.allowedEndpointsEditor.open || this.allowedEndpointsEditor.submitting) {
      return;
    }
    this.allowedEndpointsEditor = emptyAllowedEndpointsEditor();
  }

  async submitAllowedEndpointsEditor() {
    const editor = this.allowedEndpointsEditor;
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    editor.submitting = true;
    editor.error = "";
    const payload = { allowed_endpoints: parseAuthKeyAllowedEndpoints(editor.value) };

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/allowed-endpoints",
        "PUT",
        payload,
        {
          label: "update API key allowed endpoints",
          errorFallback: m.api_keys_allowed_endpoints_update_failed(),
          unavailableMessage: m.api_keys_feature_unavailable(),
        },
      );
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        editor.error = outcome.error;
        return;
      }
      if (outcome.status === "error") {
        editor.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to update auth key allowed endpoints:", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(m.api_keys_allowed_endpoints_updated({ name: editor.name }));
      editor.submitting = false;
      this.closeAllowedEndpointsEditor();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  async toggleDashboardAccess(key) {
    if (!key || !key.active || this.dashboardAccessID) {
      return;
    }
    this.dashboardAccessID = key.id;
    try {
      await this.updateKeyAccess(key, "dashboard_access", "dashboard-access", {
        failed: m.api_keys_access_update_failed(),
        granted: m.api_keys_access_granted({ name: this.displayName(key) }),
        revoked: m.api_keys_access_revoked({ name: this.displayName(key) }),
      });
    } finally {
      this.dashboardAccessID = "";
    }
  }

  async togglePassthroughAccess(key) {
    if (!key || !key.active || this.passthroughAccessID) {
      return;
    }
    this.passthroughAccessID = key.id;
    try {
      await this.updateKeyAccess(key, "passthrough_access", "passthrough-access", {
        failed: m.api_keys_passthrough_update_failed(),
        granted: m.api_keys_passthrough_granted({ name: this.displayName(key) }),
        revoked: m.api_keys_passthrough_revoked({ name: this.displayName(key) }),
      });
    } finally {
      this.passthroughAccessID = "";
    }
  }

  // updateKeyAccess flips one boolean access field of key through its
  // PUT /admin/auth-keys/{id}/{endpoint} route.
  async updateKeyAccess(key, field, endpoint, messages) {
    const grant = !key[field];
    const outcome = await sendAdminMutation(
      "/admin/auth-keys/" + encodeURIComponent(key.id) + "/" + endpoint,
      "PUT",
      { [field]: grant },
      {
        label: "update API key " + endpoint,
        errorFallback: messages.failed,
        unavailableMessage: m.api_keys_feature_unavailable(),
      },
    );
    if (outcome.status === "stale") {
      return;
    }
    if (outcome.status === "unavailable") {
      this.available = false;
      flash.error(outcome.error);
      return;
    }
    if (outcome.status === "error") {
      if (outcome.result && outcome.result.status !== 401) {
        console.error(
          "Failed to update auth key " + endpoint + ":",
          outcome.result.status,
          outcome.error,
        );
      }
      flash.error(outcome.error);
      return;
    }
    flash.success(grant ? messages.granted : messages.revoked);
    void this.fetchKeys();
  }

  async deactivateKey(key) {
    if (!key || !key.active) {
      return;
    }
    if (!window.confirm(m.api_keys_deactivate_confirm({ name: this.displayName(key) }))) {
      return;
    }

    this.deactivatingID = key.id;
    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(key.id) + "/deactivate",
        "POST",
        undefined,
        {
          label: "deactivate API key",
          errorFallback: m.api_keys_deactivate_failed(),
          unavailableMessage: m.api_keys_feature_unavailable(),
        },
      );
      if (outcome.status === "stale") {
        return;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        flash.error(outcome.error);
        return;
      }
      if (outcome.status === "error") {
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to deactivate auth key:", outcome.result.status, outcome.error);
        }
        flash.error(outcome.error);
        return;
      }
      flash.success(m.api_keys_deactivate_success({ name: this.displayName(key) }));
      void this.fetchKeys();
    } finally {
      this.deactivatingID = "";
    }
  }
}

export const authKeysStore = new AuthKeysStore();
