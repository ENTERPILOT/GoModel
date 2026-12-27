// Access scope of the dashboard credential, from GET /admin/access. A
// managed key bound to a user path only administers that subtree: pages that
// expose gateway-wide configuration are hidden (see navigation.js), lists
// arrive filtered from the server, and editors default their user path to
// the scope root. A missing endpoint means global, so older backends keep the
// full dashboard. Pages that must not fire global-only
// requests wait for `loaded` before fetching.
//
// A credential with a role also carries per-permission grants (see
// accessScope.js). Every method below takes an optional permission
// ("keys:write"): with one it answers for the subtree that permission is held
// over, without one for the credential scope. This is presentation only; the
// server decides and answers 403 `admin_permission_denied`.

import { getJSON } from "$lib/api/client.js";
import { extensionManifest } from "$ext";
import { mergePageRequirements } from "$lib/extensions/merge.js";
import { auth } from "$lib/stores/auth.svelte.js";
import {
  PENDING_ACCESS,
  accessAllows,
  accessAllowsListed,
  accessAllowsListedSubject,
  accessCan,
  accessCanAttemptGlobally,
  accessCanGlobally,
  accessIsGrantRoot,
  accessScopeFor,
  pageVisible,
  parseAccessScope,
} from "./accessScope.js";

const EXTRA_PAGE_REQUIREMENTS = mergePageRequirements(
  {},
  extensionManifest.pages,
);

// How long to wait before asking again after a load that got no answer.
const RETRY_DELAY_MS = 5000;

class AccessStore {
  // Until the first answer arrives, and again while a new credential's is
  // loading, no permission is held (PENDING_ACCESS).
  #state = $state.raw(PENDING_ACCESS);
  loaded = $state(false);
  #inflight = null;
  // The last answer the server gave, with the key generation it was for.
  #answered = null;
  // The last load ended without an answer and without one to fall back on.
  #unanswered = false;
  #retryTimer = null;
  // Callers of ensureLoaded() held until the next load ends.
  #waiting = [];

  get scope() {
    return this.#state.scope;
  }

  get userPath() {
    return this.#state.userPath;
  }

  // role is the name of the credential's role, "" when it has none.
  get role() {
    return this.#state.role;
  }

  get scoped() {
    return this.scope === "user_path";
  }

  // can reports whether the permission is held at all.
  can(permission) {
    return accessCan(this.#state, permission);
  }

  // canGlobally reports whether the permission covers the whole gateway.
  canGlobally(permission) {
    return accessCanGlobally(this.#state, permission);
  }

  // canAttemptGlobally is canGlobally for the gateway-wide actions the
  // dashboard has always offered to scoped keys too: only a credential with
  // a permission map is held to it.
  canAttemptGlobally(permission) {
    return accessCanAttemptGlobally(this.#state, permission);
  }

  // scopeFor returns the subtree root the permission is limited to, "" when
  // it is gateway-wide.
  scopeFor(permission) {
    return accessScopeFor(this.#state, permission);
  }

  // scopedFor is `scoped` for one permission: it does not cover the whole
  // gateway (limited to a subtree, or not held).
  scopedFor(permission) {
    return !this.canGlobally(permission);
  }

  // allows reports whether a user path lies inside the scope.
  allows(path, permission) {
    return accessAllows(this.#state, path, permission);
  }

  // isScopeRoot reports whether a user path is the root of the subtree the
  // permission is limited to; see accessIsGrantRoot.
  isScopeRoot(path, permission) {
    return accessIsGrantRoot(this.#state, path, permission);
  }

  // allowsListed reports whether a row the server listed is within the
  // permission's reach; see accessAllowsListed.
  allowsListed(path, permission) {
    return accessAllowsListed(this.#state, path, permission);
  }

  // allowsListedSubject is allowsListed for a budget or rate-limit rule,
  // whose scope decides whether its subject is a user path.
  allowsListedSubject(isUserPath, subject, permission) {
    return accessAllowsListedSubject(this.#state, isUserPath, subject, permission);
  }

  // defaultPath returns the value to prefill a user-path field with: the
  // scope root when limited to a subtree, the given fallback otherwise.
  defaultPath(fallback = "", permission) {
    return this.scopeFor(permission) || fallback;
  }

  // pageVisible reports whether a route id is usable by this credential.
  pageVisible(page) {
    return pageVisible(page, this.#state, EXTRA_PAGE_REQUIREMENTS);
  }

  fetch() {
    if (this.#inflight) {
      return this.#inflight;
    }
    this.loaded = false;
    this.#state = PENDING_ACCESS;
    this.#inflight = this.#load().finally(() => {
      this.#inflight = null;
    });
    return this.#inflight;
  }

  // ensureLoaded resolves once the server has answered for the credential.
  // A load that got no answer keeps the caller waiting for the retry: going
  // on would read "no permission" off a failed request, and a page that
  // skipped its fetch for that would stay empty after the answer came.
  async ensureLoaded() {
    while (!this.loaded) {
      if (this.#inflight) {
        await this.#inflight;
      } else if (this.#unanswered) {
        await new Promise((resolve) => this.#waiting.push(resolve));
      } else {
        await this.fetch();
      }
    }
  }

  // #standIn is the state to show when the request failed for a passing
  // reason: the last answer for this same key, or, when there is none, no
  // permission at all. That is not an answer, so the store stays not
  // loaded (nothing is redirected or decided on it) and asks again.
  #standIn(generation) {
    if (this.#answered && this.#answered.generation === generation) {
      return this.#answered.state;
    }
    this.#unanswered = true;
    this.#retryLater();
    return PENDING_ACCESS;
  }

  // #retryLater asks again after a pause while nothing else has answered:
  // no page would ask on its own, and without an answer the dashboard
  // offers nothing. It asks for whichever key is current by then.
  #retryLater() {
    clearTimeout(this.#retryTimer);
    this.#retryTimer = setTimeout(() => {
      if (this.#unanswered && !this.#inflight) {
        this.fetch();
      }
    }, RETRY_DELAY_MS);
  }

  async #load() {
    // A server that answers without the endpoint (an older backend) or
    // refuses the key means global, and that is an answer too. A request
    // that fails for a passing reason says nothing new, so the last answer
    // for this same key stands: a restricted role is not shown the whole
    // dashboard over a network blip.
    const generation = auth.generation;
    this.#unanswered = false;
    let parsed = parseAccessScope(null);
    try {
      const result = await getJSON("/admin/access", { label: "access scope" });
      if (result.stale) {
        // The key changed while this request was in flight: the answer
        // belongs to the old credential, so load again for the new one.
        return this.#load();
      }
      if (result.ok) {
        parsed = parseAccessScope(result.data);
      }
      if (result.ok || [401, 403, 404].includes(result.status)) {
        this.#answered = { generation, state: parsed };
      } else {
        // Throttled, timed out, or a server error: nothing new was said.
        parsed = this.#standIn(generation);
      }
    } catch (e) {
      console.error("Failed to fetch access scope:", e);
      if (auth.generation !== generation) {
        // The key changed while the request was failing: ask for the new one.
        return this.#load();
      }
      parsed = this.#standIn(generation);
    }
    this.#state = parsed;
    this.loaded = !this.#unanswered;
    // Wake the callers waiting on the retry; they look at `loaded` again.
    for (const resolve of this.#waiting.splice(0)) {
      resolve();
    }
  }
}

export const access = new AccessStore();
