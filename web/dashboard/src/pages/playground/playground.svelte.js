// Playground state: the editable conversation, the endpoint/model selection
// and the in-flight request. Requests go straight to the gateway's public API
// (/v1/chat/completions, /v1/responses, /v1/messages) with the dashboard key,
// so they show up in Requests and Usage like any other client's traffic.

import { apiFetch, isAbortError } from "$lib/api/client.js";
import { errorPayloadMessage, isGatewayAuthError } from "$lib/api/errors.js";
import { consumeEventStream } from "$lib/api/eventStream.js";
import { access } from "$lib/stores/access.svelte.js";
import { auth } from "$lib/stores/auth.svelte.js";
import { modelsStore } from "$lib/stores/models.svelte.js";
import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
import { readStored, writeStored } from "$lib/utils/storage.js";
import { moveItem } from "$lib/utils/sortable.js";
import * as m from "$lib/paraglide/messages.js";
import {
  abortable,
  buildPlaygroundRequest,
  createStreamAccumulator,
  defaultUserPathForModel,
  effectiveUserPathHeaderName,
  endpointById,
  extractResponseText,
  extractUsage,
  initialJsonPanelOpen,
  normalizeEndpoint,
  normalizeRole,
  playgroundUserPathHeader,
  syncedUserPath,
} from "./playgroundLogic.js";
import { normalizeMode } from "./playgroundMedia.js";
import { virtualModels as virtualModelsStore } from "../models/virtualModels.svelte.js";

const STORAGE = {
  mode: "gomodel_playground_mode",
  endpoint: "gomodel_playground_endpoint",
  model: "gomodel_playground_model",
  stream: "gomodel_playground_stream",
  panel: "gomodel_playground_json_panel",
};

// Each mode remembers its own model: chat keeps the original key, media modes
// (see playgroundMedia.js) get a suffixed one.
function modelStorageKey(mode) {
  return mode === "chat" ? STORAGE.model : STORAGE.model + "_" + mode;
}

class PlaygroundStore {
  // "chat" (the conversation below) or a media mode run by playgroundMedia.
  mode = $state(normalizeMode(readStored(STORAGE.mode, "")));
  endpoint = $state(normalizeEndpoint(readStored(STORAGE.endpoint, "")));
  model = $state(readStored(modelStorageKey(this.mode), "") || "");
  // Session-only: the user path to send on the user-path header (see
  // userPathHeaderName). Defaults to the selected model's first allowed path
  // when setModel picks a restricted model; never persisted to localStorage.
  userPath = $state("");
  stream = $state(readStored(STORAGE.stream, "true") !== "false");
  // [{ id, role, content, pending }] — the conversation the user edits.
  messages = $state([]);
  draft = $state("");
  sending = $state(false);
  // Whether the in-flight request asked for a stream (the toggle may change
  // while it runs).
  sendingStream = $state(false);
  error = $state("");
  // Last response body (assembled from events when streaming) and its
  // {status, durationMs, streamed, events, usage} summary.
  response = $state(null);
  responseMeta = $state(null);
  panelOpen = $state(
    initialJsonPanelOpen(
      readStored(STORAGE.panel, "true"),
      typeof window === "undefined" ? Infinity : window.innerWidth,
    ),
  );
  panelTab = $state("request");

  requestBody = $derived(
    buildPlaygroundRequest(this.endpoint, {
      model: this.model,
      messages: this.messages,
      stream: this.stream,
    }),
  );

  #abort = null;
  #nextID = 1;
  // Whether userPath was entered by the user rather than prefilled from the
  // selected model.
  #userPathEntered = false;

  get endpointPath() {
    return endpointById(this.endpoint)?.path || "";
  }

  get canSend() {
    return !this.sending && (this.draft.trim() !== "" || this.messages.length > 0);
  }

  // Virtual models the picker lists next to the inventory. Their endpoint is
  // gateway-wide, so a credential without models:read over the whole gateway
  // gets none and types the name instead.
  get virtualModels() {
    return access.loaded && access.canGlobally("models:read") ? virtualModelsStore.aliases : [];
  }

  // Header name the selected user path is sent under: the deployment's
  // USER_PATH_HEADER when customized, otherwise X-GoModel-User-Path.
  get userPathHeaderName() {
    return effectiveUserPathHeaderName(runtimeConfig.userPathHeader());
  }

  // Switches mode and restores the model last used in it; an empty model lets
  // the page pick the first one the new mode's picker offers.
  setMode(id) {
    const mode = normalizeMode(id);
    if (mode === this.mode) return;
    this.mode = mode;
    writeStored(STORAGE.mode, mode);
    this.model = readStored(modelStorageKey(mode), "") || "";
    this.#resetUserPath();
  }

  setEndpoint(id) {
    this.endpoint = normalizeEndpoint(id);
    writeStored(STORAGE.endpoint, this.endpoint);
  }

  setModel(model) {
    this.model = String(model || "");
    writeStored(modelStorageKey(this.mode), this.model);
    this.#resetUserPath();
  }

  #modelUserPath() {
    return defaultUserPathForModel(modelsStore.models, this.model.trim(), this.virtualModels);
  }

  #resetUserPath() {
    this.#userPathEntered = false;
    this.userPath = this.#modelUserPath();
  }

  // Follows the selected model's default user path when the inventory or the
  // virtual models arrive or change, without replacing a path the user entered.
  syncUserPath() {
    this.userPath = syncedUserPath(this.userPath, this.#userPathEntered, this.#modelUserPath());
  }

  setUserPath(value) {
    this.userPath = String(value || "");
    this.#userPathEntered = this.userPath !== "";
  }

  setStream(enabled) {
    this.stream = Boolean(enabled);
    writeStored(STORAGE.stream, this.stream);
  }

  togglePanel() {
    this.panelOpen = !this.panelOpen;
    writeStored(STORAGE.panel, this.panelOpen);
  }

  // Appends a message and returns its reactive proxy so callers can keep
  // mutating it (the streaming assistant bubble does).
  addMessage(role, content = "") {
    this.messages.push({
      id: this.#nextID++,
      role: normalizeRole(role),
      content: String(content),
      pending: false,
    });
    return this.messages[this.messages.length - 1];
  }

  removeMessage(id) {
    this.messages = this.messages.filter((message) => message.id !== id);
  }

  moveMessage(from, to) {
    this.messages = moveItem(this.messages, from, to);
  }

  // Keyboard counterpart of drag-to-reorder: shift one message by `delta`.
  nudgeMessage(id, delta) {
    const from = this.messages.findIndex((message) => message.id === id);
    if (from < 0) return;
    this.moveMessage(from, Math.max(0, Math.min(this.messages.length - 1, from + delta)));
  }

  clear() {
    this.stop();
    // Detach the aborted send: its teardown must not write its response
    // summary back over the state reset here.
    this.#abort = null;
    this.sending = false;
    this.messages = [];
    this.error = "";
    this.response = null;
    this.responseMeta = null;
  }

  stop() {
    if (this.#abort) this.#abort.abort();
  }

  // Replaces the conversation with a logged request (a playgroundSnapshot.js
  // snapshot) so Send replays it. A snapshot without a model keeps the
  // current selection.
  loadSnapshot(snapshot) {
    this.clear();
    this.setMode("chat");
    this.setEndpoint(snapshot.endpoint);
    if (snapshot.model) this.setModel(snapshot.model);
    this.setStream(snapshot.stream);
    this.draft = "";
    for (const message of snapshot.messages) this.addMessage(message.role, message.content);
    this.panelTab = "request";
  }

  async send() {
    if (!this.canSend) return;
    const draft = this.draft.trim();
    if (draft) {
      this.addMessage("user", draft);
      this.draft = "";
    }
    if (!String(this.model || "").trim()) {
      this.error = m.playground_model_required();
      return;
    }
    const endpoint = endpointById(this.endpoint);
    const body = this.requestBody;
    if (!endpoint || !body) return;

    const controller = new AbortController();
    this.#abort = controller;
    this.sending = true;
    this.sendingStream = body.stream === true;
    this.error = "";
    this.response = null;
    this.responseMeta = null;
    const generation = auth.generation;
    const started = performance.now();
    const assistant = this.addMessage("assistant", "");
    assistant.pending = true;
    const meta = { status: 0, durationMs: 0, streamed: false, events: 0, usage: null };

    try {
      // The selected path only reaches the gateway under the configured
      // USER_PATH_HEADER, so never guess the name: a scoped send needs the
      // runtime config and fails (retryably) when it cannot be loaded. Stop
      // aborts the wait like any other phase of the request.
      if (String(this.userPath || "").trim()) {
        await abortable(runtimeConfig.ensureLoaded(), controller.signal);
        if (!runtimeConfig.loaded) {
          this.error = m.playground_config_unavailable();
          return;
        }
      }
      const options = {
        method: "POST",
        body: JSON.stringify(body),
        headers: playgroundUserPathHeader(this.userPath, this.userPathHeaderName),
        signal: controller.signal,
      };
      const res = await apiFetch(endpoint.path, options);
      meta.status = res.status;
      const routeHeaders = {};
      if (res.headers && typeof res.headers.forEach === "function") {
        res.headers.forEach((value, key) => {
          const lower = String(key || "").toLowerCase();
          if (lower.startsWith("x-gomodel-route-")) {
            routeHeaders[lower] = value;
          }
        });
      }
      if (Object.keys(routeHeaders).length > 0) {
        assistant.routeHeaders = routeHeaders;
        meta.routeHeaders = routeHeaders;
      }
      if (!res.ok) {
        let payload = null;
        try {
          payload = await res.json();
        } catch {
          payload = null;
        }
        this.response = payload;
        // A provider rejecting its own key is an ordinary request error;
        // only the gateway rejecting the dashboard key reopens the dialog.
        if (res.status === 401 && isGatewayAuthError(payload)) {
          auth.handleUnauthorized(generation);
          this.error = m.common_authentication_required();
          return;
        }
        this.error = errorPayloadMessage(payload, m.playground_request_failed());
        return;
      }
      const streamed = body.stream === true && res.body &&
        String(res.headers.get("Content-Type") || "").includes("text/event-stream");
      if (streamed) {
        meta.streamed = true;
        const accumulator = createStreamAccumulator(endpoint.id);
        await consumeEventStream(res.body.getReader(), (event) => {
          const delta = accumulator.push(event);
          if (delta) assistant.content += delta;
        });
        meta.events = accumulator.events;
        this.response = accumulator.result();
        if (accumulator.error) this.error = accumulator.error;
      } else {
        const data = await res.json();
        this.response = data;
        assistant.content = extractResponseText(endpoint.id, data);
      }
      meta.usage = extractUsage(this.response);
      if (!assistant.content && !this.error) this.error = m.playground_empty_response();
    } catch (error) {
      if (!isAbortError(error) && !controller.signal.aborted) {
        console.error("Playground request failed:", error);
        this.error = m.playground_request_failed();
      }
    } finally {
      meta.durationMs = Math.round(performance.now() - started);
      assistant.pending = false;
      if (!assistant.content) this.removeMessage(assistant.id);
      if (this.#abort === controller) {
        this.#abort = null;
        this.sending = false;
        this.responseMeta = meta;
        if (this.response !== null || this.error) this.panelTab = "response";
      }
    }
  }
}

export const playgroundStore = new PlaygroundStore();
