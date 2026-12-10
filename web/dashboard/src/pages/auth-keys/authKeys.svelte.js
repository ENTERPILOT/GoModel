// State module for the API Keys page: fetch/create/labels/deactivate flows
// on top of the shared admin API client (401s and stale-auth are handled by
// the client).


import { loadAdminList, sendAdminMutation } from "$lib/api/adminCrud.js";
import { getJSON } from "$lib/api/client.js";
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
  buildAPIAccess,
  buildCreateAuthKeyPayload,
  countInactiveAuthKeys,
  listedAuthKeys,
  defaultAuthKeyForm,
  duplicateNameWarning,
  filterAuthKeys,
  parseAuthKeyAllowedMCP,
  grantableAPIAccessGroups,
  parseAuthKeyAllowedModels,
  parseAuthKeyLabels,
  retentionDaysFromConfig,
  sortAuthKeys,
  splitAPIAccess,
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

function emptyAllowedMCPEditor() {
  return { open: false, id: "", name: "", value: [], submitting: false, error: "" };
}

function emptyAPIAccessEditor() {
  return {
    open: false,
    id: "",
    name: "",
    held: [],
    // The lists of the user paths the key is under, which bound it too.
    limits: [],
    groups: [],
    patterns: "",
    grants: {},
    submitting: false,
    error: "",
  };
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

  // API_KEY_DELETION_POLICY: "soft-and-hide" keeps deactivated keys out of
  // the table, and "hard" turns deactivating into a permanent delete that is
  // also offered on keys that are already inactive.
  deletionPolicy = $derived(runtimeConfig.flag("API_KEY_DELETION_POLICY"));
  hardDelete = $derived(this.deletionPolicy === "hard");
  listedKeys = $derived(listedAuthKeys(this.keys, this.deletionPolicy));

  visibleKeys = $derived(
    sortAuthKeys(
      filterAuthKeys(this.listedKeys, {
        query: this.filter,
        showInactive: this.showInactive,
        userPath: this.userPathFilter,
      }),
    ),
  );
  inactiveCount = $derived(countInactiveAuthKeys(this.listedKeys));
  // Names by id, with the redacted token appended where two keys share a
  // name, for confirmations, flashes, and action labels.
  keyLabels = $derived(authKeyLabels(this.keys));

  formOpen = $state(false);
  formSubmitting = $state(false);
  issuedValue = $state("");
  deactivatingID = $state("");
  form = $state(defaultAuthKeyForm());
  // What the credential may put in the new key's API access. Handing out the
  // admin group needs keys:grant_access over the key's path (an empty path
  // lands on the keys:write root); passthrough reaches the whole provider
  // account, so it needs both permissions over the whole gateway.
  formGrants = $derived({
    onPath: access.allows(
      normalizeScopePath(this.form.user_path) || access.defaultPath("/", "keys:write"),
      "keys:grant_access",
    ),
    global: access.canGlobally("keys:write") && access.canGlobally("keys:grant_access"),
  });
  // Non-blocking: a name already in use is allowed, the form only says so.
  formNameWarning = $derived(duplicateNameWarning(this.keys, this.form.name));
  nameEditor = $state(emptyNameEditor());
  nameEditorWarning = $derived(
    duplicateNameWarning(this.keys, this.nameEditor.value, this.nameEditor.id),
  );
  labelsEditor = $state(emptyLabelsEditor());
  allowedModelsEditor = $state(emptyAllowedModelsEditor());
  allowedMCPEditor = $state(emptyAllowedMCPEditor());
  // MCP server slugs offered by the MCP access picker. Listing servers needs
  // a global credential, so scoped keys type selectors in by hand.
  mcpServerSlugs = $state([]);
  mcpVisible = $derived(runtimeConfig.mcpVisible());
  apiAccessEditor = $state(emptyAPIAccessEditor());

  copyState = createCopyState({ logPrefix: "Failed to copy auth key:" });

  // Resolves true only when the list was reloaded.
  async fetchKeys() {
    this.loading = true;
    this.error = "";
    try {
      const outcome = await loadAdminList("/admin/auth-keys", {
        label: "auth keys",
        errorFallback: m.api_keys_load_failed(),
      });
      if (outcome.status === "stale") {
        return false;
      }
      if (outcome.status === "unavailable") {
        this.available = false;
        this.keys = [];
        return false;
      }
      if (outcome.status === "error") {
        // Any load failure keeps the last-known rows next to the inline
        // error; only an answered request proves availability.
        if (outcome.result) {
          this.available = true;
        }
        this.error = outcome.error;
        return false;
      }
      this.available = true;
      this.keys = outcome.items;
      void this.fetchMCPServerSlugs();
      return true;
    } finally {
      this.loading = false;
    }
  }

  async fetchMCPServerSlugs() {
    if (access.scoped || !access.canAttemptGlobally("mcp:read") || !runtimeConfig.mcpVisible()) {
      this.mcpServerSlugs = [];
      return;
    }
    try {
      const result = await getJSON("/admin/mcp-servers", { label: "mcp servers" });
      if (result.stale) return;
      const servers = result.ok && Array.isArray(result.data) ? result.data : [];
      this.mcpServerSlugs = servers.map((server) => String(server?.slug || server?.name || "").trim()).filter(Boolean);
    } catch (e) {
      console.error("Failed to fetch MCP servers:", e);
      this.mcpServerSlugs = [];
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
      // A credential limited to a subtree can only issue keys inside it:
      // start there.
      this.form.user_path = access.defaultPath(this.form.user_path, "keys:write");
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
    // Take the lock before the first await, so a second click cannot start a
    // second submission and issue a second key.
    if (this.formSubmitting) {
      return;
    }
    this.formSubmitting = true;
    try {
      await this.#submitForm();
    } finally {
      this.formSubmitting = false;
    }
  }

  async #submitForm() {
    // What follows reads the credential's permissions, which a reload leaves
    // empty until it lands.
    await access.ensureLoaded();
    // The server rejects a path outside the key's scope; say so before the
    // round trip. An empty path binds to the scope root server-side.
    const userPath = normalizeScopePath(this.form.user_path);
    if (userPath && !access.allows(userPath, "keys:write")) {
      this.error = m.access_scope_path_outside({ root: access.scopeFor("keys:write") });
      return;
    }
    // A group ticked for a path the credential may grant on stays ticked
    // when the path changes to one it may not, where its checkbox is hidden:
    // drop it rather than send a request the server refuses.
    this.form.api_access_groups = grantableAPIAccessGroups(this.form.api_access_groups, [], this.formGrants);
    const built = buildCreateAuthKeyPayload(this.form);
    if (built.error) {
      this.error = built.error;
      return;
    }

    this.error = "";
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
    await this.submitSelectorEditor(this.allowedModelsEditor, {
      endpoint: "allowed-models",
      payload: (value) => ({ allowed_models: parseAuthKeyAllowedModels(value) }),
      failed: m.api_keys_allowed_models_update_failed(),
      updated: (name) => m.api_keys_allowed_models_updated({ name }),
      close: () => this.closeAllowedModelsEditor(),
    });
  }

  openAllowedMCPEditor(key) {
    if (!key || this.allowedMCPEditor.submitting) {
      return;
    }
    this.allowedMCPEditor = {
      open: true,
      id: key.id,
      name: this.displayName(key),
      value: [...(key.allowed_mcp || [])],
      submitting: false,
      error: "",
    };
  }

  closeAllowedMCPEditor() {
    if (!this.allowedMCPEditor.open || this.allowedMCPEditor.submitting) {
      return;
    }
    this.allowedMCPEditor = emptyAllowedMCPEditor();
  }

  async submitAllowedMCPEditor() {
    await this.submitSelectorEditor(this.allowedMCPEditor, {
      endpoint: "allowed-mcp",
      payload: (value) => ({ allowed_mcp: parseAuthKeyAllowedMCP(value) }),
      failed: m.api_keys_allowed_mcp_update_failed(),
      updated: (name) => m.api_keys_allowed_mcp_updated({ name }),
      close: () => this.closeAllowedMCPEditor(),
    });
  }

  // submitSelectorEditor saves one allowlist editor dialog through its
  // PUT /admin/auth-keys/{id}/{endpoint} route.
  async submitSelectorEditor(editor, { endpoint, payload, failed, updated, close }) {
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    editor.submitting = true;
    editor.error = "";

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/" + endpoint,
        "PUT",
        payload(editor.value),
        {
          label: "update API key " + endpoint,
          errorFallback: failed,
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
          console.error("Failed to update auth key " + endpoint + ":", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(updated(editor.name));
      editor.submitting = false;
      close();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  openAPIAccessEditor(key) {
    if (!key || this.apiAccessEditor.submitting) {
      return;
    }
    const held = key.api_access || [];
    // Adding or removing the admin group, and removing passthrough, need
    // keys:grant_access over the key's path; adding passthrough needs both
    // permissions over the whole gateway.
    const onPath = access.allowsListed(key.user_path, "keys:grant_access");
    this.apiAccessEditor = {
      ...emptyAPIAccessEditor(),
      ...splitAPIAccess(held),
      open: true,
      id: key.id,
      name: this.displayName(key),
      held,
      limits: key.api_access_limits || [],
      grants: {
        onPath,
        global: onPath && access.canAttemptGlobally("keys:write") && access.canAttemptGlobally("keys:grant_access"),
      },
    };
  }

  closeAPIAccessEditor() {
    if (!this.apiAccessEditor.open || this.apiAccessEditor.submitting) {
      return;
    }
    this.apiAccessEditor = emptyAPIAccessEditor();
  }

  async submitAPIAccessEditor() {
    const editor = this.apiAccessEditor;
    if (!editor.open || editor.submitting || !editor.id) {
      return;
    }
    const built = buildAPIAccess(editor.groups, editor.patterns);
    if (built.error) {
      editor.error = built.error;
      return;
    }
    editor.submitting = true;
    editor.error = "";

    try {
      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(editor.id) + "/api-access",
        "PUT",
        // The list is replaced as a whole: the one this editor opened with
        // goes along, so the save is refused instead of bringing back an
        // entry someone else removed in the meantime.
        { api_access: built.access, expected_api_access: editor.held },
        {
          label: "update API key API access",
          errorFallback: m.api_keys_api_access_update_failed(),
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
        if (outcome.result && outcome.result.status === 409) {
          editor.error = m.api_keys_api_access_changed();
          void this.fetchKeys();
          return;
        }
        editor.error = outcome.error;
        if (outcome.result && outcome.result.status !== 401) {
          console.error("Failed to update auth key API access:", outcome.result.status, editor.error);
        }
        return;
      }
      flash.success(m.api_keys_api_access_updated({ name: editor.name }));
      editor.submitting = false;
      this.closeAPIAccessEditor();
      void this.fetchKeys();
    } finally {
      editor.submitting = false;
    }
  }

  async deactivateKey(key) {
    if (!key || this.deactivatingID === key.id) {
      return;
    }
    // Set before the first await, so a second click while the policy loads
    // cannot queue a second confirmation and request.
    this.deactivatingID = key.id;
    try {
      // The gateway applies its deletion policy whatever this page believes,
      // so never confirm a "deactivate" before knowing it is not a permanent
      // delete.
      await runtimeConfig.ensureLoaded();
      if (!runtimeConfig.loaded) {
        flash.error(m.api_keys_deletion_policy_unknown());
        return;
      }
      // Captured up front so the confirmation, the request, and the flash agree.
      const hard = this.hardDelete;
      if (!key.active && !hard) {
        return;
      }
      const name = this.displayName(key);
      if (!window.confirm(hard ? m.api_keys_delete_confirm({ name }) : m.api_keys_deactivate_confirm({ name }))) {
        return;
      }

      const outcome = await sendAdminMutation(
        "/admin/auth-keys/" + encodeURIComponent(key.id) + "/deactivate",
        "POST",
        undefined,
        {
          label: hard ? "delete API key" : "deactivate API key",
          errorFallback: hard ? m.api_keys_delete_failed() : m.api_keys_deactivate_failed(),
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
            hard ? "Failed to delete auth key:" : "Failed to deactivate auth key:",
            outcome.result.status,
            outcome.error,
          );
        }
        flash.error(outcome.error);
        return;
      }
      const reloaded = await this.fetchKeys();
      // Without a master key the gateway keeps the record of a key it cannot
      // safely remove and only deactivates it, so claim a delete, or a kept
      // record, only when a fresh list shows which one happened.
      if (!hard) {
        flash.success(m.api_keys_deactivate_success({ name }));
      } else if (!reloaded) {
        flash.success(m.api_keys_revoke_success({ name }));
      } else if (this.keys.some((other) => other.id === key.id)) {
        flash.success(m.api_keys_deactivate_success({ name }));
      } else {
        flash.success(m.api_keys_delete_success({ name }));
      }
    } finally {
      this.deactivatingID = "";
    }
  }
}

export const authKeysStore = new AuthKeysStore();
