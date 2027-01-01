// Interactions drawer state. Pure transcript and branch shaping lives in
// conversation-helpers.js.

import { apiFetch, getJSON, isAbortError } from "$lib/api/client.js";
import { isGatewayAuthError } from "$lib/api/errors.js";
import { auth } from "$lib/stores/auth.svelte.js";
import * as m from "$lib/paraglide/messages.js";
import { untrack } from "svelte";
import { liveLogs } from "./liveLogs.svelte.js";
import { conversationCanFollowScroll, conversationPinnedAfterScroll } from "./conversation-panel.js";
import {
  requestLogRecordChangesAfter,
  requestLogRecordKey,
  isLiveRequestLogRecordChange,
} from "./request-log-records.js";
import {
  REQUEST_STEP_FINAL,
  buildConversationView,
  buildFollowUpHeaders,
  buildFollowUpRequest,
  canBuildFollowUpRequest,
  canShowConversation,
  conversationEntryByRequestID,
  conversationEntryIsLatest,
  conversationFollowUpEntry,
  conversationRequestStepBodyMissing,
  conversationRequestSteps,
  followUpEndpointKind,
  formatJSON,
  latestRenderableConversationEntry,
  matchLiveConversationEntry,
  mergedConversationEntryIDs,
  normalizedConversationRequestStep,
  renderBodyWithConversationHighlights,
  shouldHydrateConversation,
  unchangedConversationEntries,
} from "./conversation-helpers.js";

const FOLLOW_UP_TIMEOUT_MS = 10 * 60 * 1000;
const FOLLOW_UP_PERSISTENCE_TIMEOUT_MS = 15 * 1000;
const FOLLOW_UP_POLL_INTERVAL_MS = 250;

class ConversationDrawerStore {
  conversationOpen = $state(false);
  conversationLoading = $state(false);
  conversationError = $state("");
  conversationAnchorID = $state("");
  conversationEntryIDs = $state([]);
  conversationSessionID = $state("");
  conversationTruncated = $state(false);
  conversationFollowLatest = $state(false);
  conversationOpenedFromID = $state("");
  // Which request step of the previewed (anchor) entry the transcript renders.
  // Defaults to the final shape — the request actually sent to the provider.
  conversationRequestStep = $state(REQUEST_STEP_FINAL);
  followUpText = $state("");
  followUpSending = $state(false);
  followUpError = $state("");
  followUpRequestID = "";
  followUpAbort = null;

  conversationRequestToken = 0;
  conversationReturnFocusEl = null;
  bodyPointerStart = null;
  revisionDetailRequested = new Set();
  // The entry whose last revision-detail fetch failed, so the drawer can say
  // its rewritten body is not shown instead of waiting for it.
  revisionDetailFailedID = $state("");

  conversationDialogEl = $state(null);
  conversationCloseBtnEl = $state(null);
  // An imperative DOM ref, not render state: outgoing fullscreen transitions
  // can tear down in an older render batch after the new node has mounted.
  conversationContentEl = null;
  conversationScrollEpoch = 0;
  conversationPinned = true;
  conversationLastScrollTop = null;

  get conversationThreadEl() {
    return this.conversationContentEl?.querySelector(".conversation-thread") ?? null;
  }

  // The record cache is replaced on every live event of every request. The
  // list keeps its identity while this conversation's own records are
  // unchanged, so only its own events rebuild the transcript.
  _conversationEntries = [];
  conversationEntries = $derived.by(() => {
    this._conversationEntries = unchangedConversationEntries(
      this._conversationEntries,
      (this.conversationEntryIDs || [])
        .map((id) => liveLogs.requestLogRecord(id))
        .filter(Boolean),
    );
    return this._conversationEntries;
  });

  conversationView = $derived.by(() =>
    buildConversationView(this.conversationEntries, this.conversationAnchorID, {
      anchorRequestStep: this.conversationRequestStep,
    }));

  get conversationMessages() {
    return this.conversationView.messages;
  }

  get conversationBranchEntryIDs() {
    return this.conversationView.entryIDs;
  }

  _setConversationEntryIDs(ids) {
    this.conversationEntryIDs = [...new Set((Array.isArray(ids) ? ids : []).filter(Boolean))];
    liveLogs.pinRequestLogRecords(this.conversationEntryIDs);
  }

  // The conversation is built from request bodies, so it is offered only to
  // a credential that may read them.
  canShowConversation(entry) {
    return liveLogs.canReadBodies(entry) && canShowConversation(entry);
  }

  startBodyInteraction(event) {
    this.bodyPointerStart = {
      x: event.clientX,
      y: event.clientY,
    };
  }

  _isBodyDrag(event) {
    if (!this.bodyPointerStart) return false;
    const dx = Math.abs(event.clientX - this.bodyPointerStart.x);
    const dy = Math.abs(event.clientY - this.bodyPointerStart.y);
    return dx > 4 || dy > 4;
  }

  _hasActiveSelection() {
    const selection = window.getSelection ? window.getSelection() : null;
    if (!selection) return false;
    if (selection.isCollapsed) return false;
    return String(selection.toString() || "").trim().length > 0;
  }

  handleBodyConversationClick(event, entry, requestStep) {
    const wasDrag = this._isBodyDrag(event);
    this.bodyPointerStart = null;
    if (wasDrag) return;
    if (this._hasActiveSelection()) return;
    if (!this.canShowConversation(entry)) return;
    const el = event.target && event.target.closest ? event.target.closest('[data-conversation-trigger="1"]') : null;
    if (!el) return;
    event.preventDefault();
    event.stopPropagation();
    this.openConversation(entry, el, requestStep);
  }

  handleErrorConversationClick(event, entry) {
    const wasDrag = this._isBodyDrag(event);
    this.bodyPointerStart = null;
    if (wasDrag) return;
    if (this._hasActiveSelection()) return;
    if (!this.canShowConversation(entry)) return;
    event.preventDefault();
    event.stopPropagation();
    this.openConversation(entry, event.currentTarget);
  }

  formatJSON(value) {
    return formatJSON(value);
  }

  renderBodyWithConversationHighlights(entry, value, options) {
    return renderBodyWithConversationHighlights(entry, value, {
      formatJSON: (v) => this.formatJSON(v),
      canShowConversation: (e) => this.canShowConversation(e),
      promptCacheHighlight: options && options.promptCacheHighlight,
    });
  }

  async openConversation(entry, triggerEl, requestStep) {
    if (!entry || !entry.id || !this.canShowConversation(entry)) return;

    const activeEl = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    if (triggerEl instanceof HTMLElement) {
      this.conversationReturnFocusEl = triggerEl;
    } else if (activeEl && activeEl !== document.body) {
      this.conversationReturnFocusEl = activeEl;
    }

    const requestToken = ++this.conversationRequestToken;
    this.conversationScrollEpoch++;
    this.conversationPinned = true;
    this.conversationLastScrollTop = null;
    this.conversationOpen = true;
    this.conversationError = "";
    this.conversationAnchorID = entry.id;
    this.conversationOpenedFromID = entry.id;
    this.conversationSessionID = String(entry.session_id || "").trim();
    this._setConversationEntryIDs([]);
    this.conversationTruncated = false;
    this.conversationFollowLatest = false;
    // Opening from a specific request log pane (original request or one rewrite)
    // previews that step; every other entry point defaults to the final
    // shape sent to the provider.
    this.conversationRequestStep =
      normalizedConversationRequestStep(entry, requestStep);
    this.revisionDetailRequested = new Set();
    this.revisionDetailFailedID = "";
    this.followUpText = "";
    this.followUpError = "";
    this.followUpRequestID = "";
    requestAnimationFrame(() => this._focusConversationDrawer());

    // A live entry has no persisted row to fetch yet — render it from the
    // live preview data and keep re-rendering as the shared record cache
    // receives stream events.
    if (this._conversationEntryLivePending(entry)) {
      this.conversationFollowLatest = true;
      this.conversationLoading = false;
      this._addConversationRecord(
        liveLogs.upsertRequestLogRecord(entry, "conversation.live"),
        true,
      );
      return;
    }
    this.conversationLoading = true;
    await this.fetchConversation(entry.id, requestToken, true, true);
  }

  _conversationEntryLivePending(entry) {
    return typeof liveLogs.requestEntryLiveDetailPending === "function" &&
      liveLogs.requestEntryLiveDetailPending(entry);
  }

  _applyConversationView() {
    const entries = this.conversationEntries;
    // Which entries belong to the branch does not depend on the previewed
    // request step, so the view the drawer renders answers that as well.
    const view = this.conversationView;
    if (this.conversationFollowLatest) {
      const latest = latestRenderableConversationEntry(entries, view.entryIDs);
      if (latest && latest.id && String(latest.id) !== this.conversationAnchorID) {
        this._setConversationAnchor(String(latest.id));
      }
    }
    void this._ensureAnchorRevisionBodies();
  }

  // Request-step preview (ingress rewrites, e.g. token compression).

  // A step selection addresses one entry's rewrite chain. When the anchor
  // moves to a different entry (follow-latest, a persisted follow-up), the
  // new anchor renders its own final shape until the operator picks again.
  _setConversationAnchor(id) {
    const next = String(id || "");
    if (next === this.conversationAnchorID) return;
    this.conversationAnchorID = next;
    this.conversationRequestStep = REQUEST_STEP_FINAL;
  }

  conversationRequestSteps() {
    return conversationRequestSteps(this.selectedConversationEntry());
  }

  selectRequestStep(stepID) {
    this.conversationRequestStep = String(stepID || REQUEST_STEP_FINAL);
    void this._ensureAnchorRevisionBodies();
  }

  // The selected step rewrote the request but its body was not stored, so
  // the transcript shows the original request under that step's name.
  requestStepBodyMissing() {
    const entry = this.selectedConversationEntry();
    return conversationRequestStepBodyMissing(
      entry,
      this.conversationRequestStep,
      !!entry && String(entry.id || "") === this.revisionDetailFailedID,
    );
  }

  // Conversation entries arrive with revision bodies stripped (metadata
  // only). When the previewed entry has rewrite steps whose bodies are
  // missing, load the full record once from the detail endpoint so the step
  // preview — including the default final shape — can render them.
  async _ensureAnchorRevisionBodies() {
    const entry = this.selectedConversationEntry();
    const entryID = String(entry && entry.id || "").trim();
    if (!entryID || entry._detail_loaded) return;
    const steps = conversationRequestSteps(entry);
    if (!steps.some((step) => step.seq > 0 && !step.hasBody)) return;
    // Capture the guard set: openConversation replaces it per drawer
    // session, and a request finishing after a reopen must not unpin the new
    // session's guard for the same entry. The success path is session-safe
    // as-is — it only enriches the shared, monotonic record cache.
    const requested = this.revisionDetailRequested;
    if (requested.has(entryID)) return;
    requested.add(entryID);
    try {
      const result = await getJSON(
        "/admin/request-logs/detail?log_id=" + encodeURIComponent(entryID),
        { label: "request log detail" },
      );
      // A request that produced no usable detail must not pin the guard, or
      // a transient failure would lock the preview to the original request
      // until the drawer is reopened. The next record change or step
      // selection retries.
      if (!result.ok || result.stale || !result.data) {
        requested.delete(entryID);
        if (!result.stale) this._markRevisionDetailFailed(requested, entryID);
        return;
      }
      if (this.revisionDetailFailedID === entryID) this.revisionDetailFailedID = "";
      liveLogs.upsertRequestLogRecord(
        { ...result.data, _detail_loaded: true },
        "request_log.detail",
      );
    } catch (e) {
      requested.delete(entryID);
      this._markRevisionDetailFailed(requested, entryID);
      console.error("Failed to fetch request log detail for request steps:", e);
    }
  }

  // A fetch started before the drawer was reopened must not mark the new
  // session's entry as failed.
  _markRevisionDetailFailed(requested, entryID) {
    if (requested === this.revisionDetailRequested) this.revisionDetailFailedID = entryID;
  }

  // Re-render an open conversation when its normalized request log record changes.
  // Once the selected anchor is persisted, hydrate prior turns from storage.
  handleRequestLogRecordChange(entry, eventType) {
    if (!this.conversationOpen || !entry) return;
    const entryID = String(entry.id || "").trim();
    const match = matchLiveConversationEntry(this.conversationEntries, this.conversationAnchorID,
      this.conversationSessionID, this.followUpRequestID, entry);
    if (!match.accepted) return;
    this.followUpRequestID = match.followUpRequestID;

    if (entryID && match.submittedChild) {
      this._setConversationAnchor(entryID);
      this.conversationFollowLatest = true;
    }

    this._addConversationRecord(entry, match.submittedChild);
    const state = String(eventType || entry._live_state || "").trim();
    // A sibling flush says nothing about whether the mutable selected anchor
    // is queryable. Hydrate only when that anchor itself is persisted.
    if (shouldHydrateConversation(state, entryID, this.conversationAnchorID)) {
      if (this.conversationMessages.length === 0) this.conversationLoading = true;
      const requestToken = ++this.conversationRequestToken;
      void this.fetchConversation(entryID, requestToken, false);
    }
  }

  _addConversationRecord(entry, forceScroll = false) {
    const id = requestLogRecordKey(entry);
    if (id && !this.conversationEntryIDs.includes(id)) {
      this._setConversationEntryIDs([...this.conversationEntryIDs, id]);
    }
    if (!this.conversationSessionID && entry.session_id) {
      this.conversationSessionID = String(entry.session_id).trim();
    }
    this._applyConversationView();
    if (this.conversationFollowLatest) this._scheduleLatestScroll(forceScroll);
  }

  // conversationLiveWaiting reports whether the open live conversation is
  // still waiting on the in-flight request (drives the drawer's spinner).
  conversationLiveWaiting() {
    if (!this.conversationOpen) return false;
    const branchIDs = new Set(this.conversationBranchEntryIDs || []);
    return (this.conversationEntries || []).some((entry) => branchIDs.has(String(entry && entry.id || "")) && entry._live &&
      (typeof liveLogs.liveRequestLogStateSettled !== "function" ||
        !liveLogs.liveRequestLogStateSettled(entry._live_state)));
  }

  conversationLiveStatusText() {
    return (this.conversationMessages || []).length > 0
      ? m.interaction_model_responding()
      : m.requests_waiting_request_data();
  }

  closeConversation() {
    if (this.followUpAbort) this.followUpAbort.abort();
    this.conversationOpen = false;
    this.conversationScrollEpoch++;
    this.conversationRequestToken++;
    this.conversationSessionID = "";
    this._setConversationEntryIDs([]);
    this.conversationFollowLatest = false;
    this.conversationOpenedFromID = "";
    this.followUpRequestID = "";
    this.followUpSending = false;
    const returnFocusEl = this.conversationReturnFocusEl;
    this.conversationReturnFocusEl = null;
    if (returnFocusEl && typeof returnFocusEl.focus === "function" && document.contains(returnFocusEl)) {
      requestAnimationFrame(() => returnFocusEl.focus());
    }
  }

  _focusConversationDrawer() {
    if (!this.conversationOpen) return;
    const closeBtn = this.conversationCloseBtnEl;
    if (closeBtn && typeof closeBtn.focus === "function") {
      closeBtn.focus();
      return;
    }
    const drawer = this.conversationDialogEl;
    if (drawer && typeof drawer.focus === "function") {
      drawer.focus();
    }
  }

  async fetchConversation(logID, requestToken, scrollToAnchor = true, detectFollowLatest = false) {
    try {
      const qs = "log_id=" + encodeURIComponent(logID) + "&limit=120";
      const result = await getJSON("/admin/request-logs/conversation?" + qs, {
        label: "request log conversation",
      });

      if (requestToken !== this.conversationRequestToken) return;
      if (result.stale) return;

      if (!result.ok) {
        this.conversationError = m.interaction_load_unavailable();
        return;
      }

      const payload = result.data || {};
      const responseAnchorID = payload.anchor_id || logID;
      const incoming = Array.isArray(payload.entries) ? payload.entries : [];
      const stored = liveLogs.upsertRequestLogRecords(incoming, "conversation.hydrated");
      const ids = mergedConversationEntryIDs(this.conversationEntryIDs, stored);
      if (ids.length > this.conversationEntryIDs.length) {
        this._setConversationEntryIDs(ids);
      }
      if (detectFollowLatest) {
        this.conversationFollowLatest = conversationEntryIsLatest(stored, responseAnchorID);
      }
      this._setConversationAnchor(responseAnchorID);
      const anchor = this.conversationEntries.find((entry) => entry.id === this.conversationAnchorID);
      if (anchor && anchor.session_id) this.conversationSessionID = String(anchor.session_id).trim();
      this.conversationTruncated = !!payload.truncated;
      this._applyConversationView();
      if (this.conversationFollowLatest) this._scheduleLatestScroll(scrollToAnchor);
      else if (scrollToAnchor) this._scheduleAnchorScroll();
    } catch (e) {
      if (requestToken !== this.conversationRequestToken) return;
      console.error("Failed to fetch request log conversation:", e);
      this.conversationError = m.interaction_load_failed();
    } finally {
      if (requestToken === this.conversationRequestToken) {
        this.conversationLoading = false;
      }
    }
  }

  selectedConversationEntry() {
    return conversationFollowUpEntry(this.conversationEntries, this.conversationAnchorID);
  }

  followUpKind() {
    const selected = this.selectedConversationEntry();
    if (!canBuildFollowUpRequest(selected)) return "";
    return followUpEndpointKind(selected.path);
  }

  canSendFollowUp() {
    return !!this.followUpKind() && !!String(this.followUpText || "").trim() &&
      !this.followUpSending && !this.conversationLiveWaiting();
  }

  async sendFollowUp() {
    if (!this.canSendFollowUp()) return;
    const entry = this.selectedConversationEntry();
    const body = buildFollowUpRequest(entry, this.followUpText);
    if (!entry || !body) return;
    const parentID = this.conversationAnchorID;
    const requestID = createRequestID();
    const controller = new AbortController();
    let timedOut = false;
    const timeout = setTimeout(() => {
      timedOut = true;
      controller.abort();
    }, FOLLOW_UP_TIMEOUT_MS);

    this.followUpSending = true;
    this.followUpError = "";
    this.followUpRequestID = requestID;
    this.followUpAbort = controller;
    const generation = auth.generation;
    try {
      const headers = buildFollowUpHeaders(entry, parentID, requestID);
      const response = await apiFetch(entry.path, {
        method: "POST",
        headers,
        body: JSON.stringify(body),
        signal: controller.signal,
      });
      const responseRequestID = String(response.headers.get("X-Request-ID") || "").trim();
      if (responseRequestID && this.followUpRequestID) this.followUpRequestID = responseRequestID;
      if (!response.ok) {
        let payload = null;
        try {
          payload = await response.json();
        } catch { /* keep the generic message */ }
        // The gateway rejecting the dashboard key reopens the key dialog; a
        // provider rejecting its own key reads as a failed follow-up.
        if (response.status === 401 && isGatewayAuthError(payload)) {
          auth.handleUnauthorized(generation);
        }
        this.followUpError =
          (payload && payload.error && payload.error.message) || m.interaction_send_unavailable();
        if (this.followUpRequestID === requestID || this.followUpRequestID === responseRequestID) {
          this.followUpRequestID = "";
        }
        return;
      }
      this.followUpText = "";
      await drainResponse(response);
      if (!liveLogs.liveLogsStreaming && this.conversationOpen) {
        const requestToken = ++this.conversationRequestToken;
        await this._selectPersistedFollowUp(parentID, this.followUpRequestID, requestToken, controller.signal);
      }
    } catch (error) {
      if (isAbortError(error) || controller.signal.aborted) {
        if (timedOut && this.conversationOpen) {
          this.followUpError = m.interaction_request_timed_out();
        }
      } else {
        console.error("Failed to send interaction follow-up:", error);
        this.followUpError = m.interaction_send_failed();
      }
    } finally {
      clearTimeout(timeout);
      if (this.followUpAbort === controller) {
        this.followUpAbort = null;
        this.followUpSending = false;
      }
    }
  }

  async _selectPersistedFollowUp(parentID, requestID, requestToken, signal) {
    const deadline = Date.now() + FOLLOW_UP_PERSISTENCE_TIMEOUT_MS;
    while (this.conversationOpen && requestToken === this.conversationRequestToken && Date.now() < deadline) {
      const qs = "log_id=" + encodeURIComponent(parentID) + "&limit=120";
      const result = await getJSON("/admin/request-logs/conversation?" + qs, {
        label: "request log conversation",
        signal,
      });
      if (result.stale || requestToken !== this.conversationRequestToken) return;
      if (result.ok) {
        const payload = result.data || {};
        const entries = Array.isArray(payload.entries) ? payload.entries : [];
        const child = conversationEntryByRequestID(entries, requestID);
        if (child && child.id) {
          const stored = liveLogs.upsertRequestLogRecords(entries, "conversation.hydrated");
          this._setConversationEntryIDs(
            mergedConversationEntryIDs(this.conversationEntryIDs, stored),
          );
          this._setConversationAnchor(String(child.id));
          this.conversationFollowLatest = false;
          if (this.followUpRequestID === requestID) this.followUpRequestID = "";
          this.conversationTruncated = !!payload.truncated;
          if (child.session_id) this.conversationSessionID = String(child.session_id).trim();
          this._applyConversationView();
          this.conversationFollowLatest = true;
          this._scheduleLatestScroll(true);
          return;
        }
      }
      await waitFor(FOLLOW_UP_POLL_INTERVAL_MS, signal);
    }
    if (this.conversationOpen && requestToken === this.conversationRequestToken) {
      this.followUpError = m.interaction_saved_unavailable();
    }
  }

  _scheduleAnchorScroll() {
    requestAnimationFrame(() => {
      const thread = this.conversationThreadEl;
      if (!thread) return;
      const anchors = thread.querySelectorAll('[data-conversation-anchor="true"]');
      const target = anchors[anchors.length - 1];
      if (target && typeof target.scrollIntoView === "function") {
        target.scrollIntoView({ block: "center" });
      }
    });
  }

  noteConversationScroll(content, force = false) {
    if (!content || content !== this.conversationContentEl) return;
    const target = this.conversationThreadEl?.lastElementChild;
    // The last message, rather than the status/spacing below it, is what
    // _scheduleLatestScroll brings into view. A very short viewport can be
    // entirely within the trailing status at the bottom; that still follows.
    const latestVisible = !target ||
      target.getBoundingClientRect().bottom <= content.getBoundingClientRect().bottom + 2;
    this.conversationPinned = conversationPinnedAfterScroll(
      this.conversationPinned, this.conversationLastScrollTop, content.scrollTop,
      latestVisible, force,
    );
    this.conversationLastScrollTop = content.scrollTop;
  }

  _scheduleLatestScroll(forceScroll = false) {
    const epoch = this.conversationScrollEpoch;
    requestAnimationFrame(() => {
      if (!this.conversationOpen || epoch !== this.conversationScrollEpoch) return;
      const content = this.conversationContentEl;
      const target = this.conversationThreadEl?.lastElementChild;
      if (!content || !target || !this.conversationFollowLatest) return;
      // Recheck at execution: a pending frame must not undo a reader's scroll,
      // even if its scroll event has not been delivered yet.
      if (!forceScroll && !conversationCanFollowScroll(
        this.conversationPinned, this.conversationLastScrollTop, content.scrollTop,
      )) return;
      if (typeof target.scrollIntoView === "function") {
        target.scrollIntoView({ block: "end" });
        this.noteConversationScroll(content, true);
      }
    });
  }
}

async function drainResponse(response) {
  const reader = response && response.body && typeof response.body.getReader === "function"
    ? response.body.getReader()
    : null;
  if (!reader) {
    await response.text();
    return;
  }
  while (!(await reader.read()).done) { /* drain without retaining the body */ }
}

function createRequestID() {
  if (globalThis.crypto && typeof globalThis.crypto.randomUUID === "function") {
    return globalThis.crypto.randomUUID();
  }
  return "dashboard-" + Date.now().toString(36) + "-" + Math.random().toString(36).slice(2);
}

function waitFor(milliseconds, signal) {
  return new Promise((resolve, reject) => {
    let timeout;
    const abort = () => {
      clearTimeout(timeout);
      reject(new DOMException("Aborted", "AbortError"));
    };
    const finish = () => {
      if (signal) signal.removeEventListener("abort", abort);
      resolve();
    };
    timeout = setTimeout(finish, milliseconds);
    if (!signal) return;
    if (signal.aborted) {
      abort();
      return;
    }
    signal.addEventListener("abort", abort, { once: true });
  });
}

export const conversationDrawer = new ConversationDrawerStore();

// The shared request-log record cache is the only handoff between the live stream
// and the drawer. React to its compact change marker instead of registering a
// mutable callback on the transport store.
let seenRequestLogRecordVersion = 0;
$effect.root(() => {
  $effect(() => {
    const changes = requestLogRecordChangesAfter(
      liveLogs.requestLogRecordChanges,
      seenRequestLogRecordVersion,
    );
    if (changes.length === 0) return;
    seenRequestLogRecordVersion = Number(changes[changes.length - 1].version || 0);
    untrack(() => {
      changes.forEach((change) => {
        if (!isLiveRequestLogRecordChange(change)) return;
        const entry = liveLogs.requestLogRecord(change.key);
        conversationDrawer.handleRequestLogRecordChange(entry, change.eventType);
      });
    });
  });
});
