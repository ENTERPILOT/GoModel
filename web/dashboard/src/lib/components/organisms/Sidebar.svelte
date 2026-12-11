<script>
  import Icon from "$lib/components/atoms/Icon.svelte";
  import GoModelLogo from "$lib/components/atoms/GoModelLogo.svelte";
  import ThemeToggle from "./ThemeToggle.svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { sidebar } from "$lib/stores/ui.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import {
    MAX_SIDEBAR_WIDTH,
    MIN_SIDEBAR_WIDTH,
    sidebarWidthFromPointer,
  } from "$lib/stores/sidebar-sizing.js";
  import { gomodelPath } from "$lib/api/paths.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { licenseIndicator } from "$lib/utils/licenseIndicator.js";
  import { classOnOverflow } from "$lib/utils/attachments.js";
  import * as m from "$lib/paraglide/messages.js";
  import { NAV_ITEMS, navItemVisible } from "./navigation.js";
  import { signOut } from "$lib/api/session.js";
  import { flash } from "$lib/stores/flash.svelte.js";
  import { LockKeyhole, LogOut, Route, ShieldUser, UserRound } from "lucide";

  // The footer button that opens the auth dialog asks for whichever
  // credential the dialog will.
  const unlockLabel = $derived(
    !auth.needsAuth
      ? m.sidebar_action_change_api_key()
      : auth.asksForPassword()
        ? m.auth_action_sign_in()
        : m.sidebar_action_enter_api_key(),
  );

  async function signOutOfDashboard() {
    try {
      if (await signOut()) return;
    } catch {
      // Reported below.
    }
    flash.error(m.auth_sign_out_failed());
  }

  // Visibility gates read the runtimeConfig and access stores, so this
  // re-filters when the flags or the access scope load.
  const navItems = $derived(NAV_ITEMS.filter(navItemVisible));

  // The countdown is in whole days, so an hourly tick keeps a dashboard left
  // open overnight from showing yesterday's number.
  let now = $state(Date.now());
  $effect(() => {
    const id = setInterval(() => (now = Date.now()), 60 * 60 * 1000);
    return () => clearInterval(id);
  });

  const license = $derived(licenseIndicator(runtimeConfig.config, now));
  const licenseChip = $derived.by(() => {
    const chip = license?.chip;
    if (!chip) return null;
    const over = chip.kind === "grace" || chip.kind === "expired";
    const text = over
      ? m.sidebar_license_days_over_short({ count: chip.days })
      : m.sidebar_license_days_short({ count: chip.days });
    let title;
    if (chip.kind === "trial") {
      title = m.sidebar_license_trial_left({ count: chip.days, date: chip.endDate });
    } else if (chip.kind === "expiring") {
      title = m.sidebar_license_expires_in({ count: chip.days, date: chip.endDate });
    } else if (chip.kind === "grace") {
      title = m.sidebar_license_grace({ count: chip.graceDays, date: chip.endDate });
    } else {
      title = m.sidebar_license_expired({ date: chip.endDate });
    }
    return { text, title, tone: chip.tone };
  });

  let resizePointerID = $state(null);
  let resizeStartX = 0;
  let resizeStartWidth = 0;
  let dragged = false;

  function startResize(event) {
    if (event.button !== 0) return;
    event.preventDefault();
    resizePointerID = event.pointerId;
    resizeStartX = event.clientX;
    resizeStartWidth = sidebar.width;
    dragged = false;
    event.currentTarget.setPointerCapture(event.pointerId);
    document.body.classList.add("sidebar-resizing");
  }

  function dragResize(event) {
    if (event.pointerId !== resizePointerID) return;
    if (!dragged && Math.abs(event.clientX - resizeStartX) <= 4) return;
    dragged = true;
    sidebar.setWidth(
      sidebarWidthFromPointer(resizeStartWidth, resizeStartX, event.clientX),
    );
  }

  function finishResize(event) {
    if (resizePointerID === null ||
        (event.pointerId !== undefined && event.pointerId !== resizePointerID)) return;
    resizePointerID = null;
    document.body.classList.remove("sidebar-resizing");
    sidebar.setWidth(sidebar.width, true);
  }

  function toggleSidebar() {
    if (dragged) {
      dragged = false;
      return;
    }
    sidebar.toggle();
  }

  function resizeWithKeyboard(event) {
    let width;
    if (event.key === "ArrowLeft") width = sidebar.width - 12;
    else if (event.key === "ArrowRight") width = sidebar.width + 12;
    else if (event.key === "Home") width = MIN_SIDEBAR_WIDTH;
    else if (event.key === "End") width = MAX_SIDEBAR_WIDTH;
    else if (event.key === "Enter" || event.key === " ") {
      event.preventDefault();
      sidebar.toggle();
      return;
    } else return;
    event.preventDefault();
    sidebar.setWidth(width, true);
  }
</script>

<aside
  class="sidebar"
  class:sidebar-collapsed={sidebar.collapsed}
  class:sidebar-resizing={resizePointerID !== null}
>
  <!-- The license labels give way to the dot whenever they do not fit beside
       the name: at any sidebar width and in any language. -->
  <div
    class="sidebar-header"
    title={licenseChip?.title}
    {@attach license ? classOnOverflow("license-compact") : undefined}
  >
    <div class="sidebar-logo">
      <GoModelLogo />
      {#if licenseChip}
        <span class="license-dot license-{licenseChip.tone}" aria-hidden="true"
        ></span>
      {/if}
    </div>
    <h1>GoModel</h1>
    {#if license}
      <span
        class="license-badge"
        title={m.sidebar_license_badge_title({ badge: license.badge })}
        >{license.badge}</span
      >
      {#if licenseChip}
        <span
          class="license-chip license-{licenseChip.tone}"
          title={licenseChip.title}
          aria-label={licenseChip.title}>{licenseChip.text}</span
        >
      {/if}
    {/if}
  </div>
  <nav class="sidebar-nav">
    {#each navItems as item (item.page)}
      <a
        href={gomodelPath("/admin/dashboard/" + item.page)}
        class="nav-item"
        class:active={router.page === item.page}
        title={item.label()}
        onclick={(event) => {
          event.preventDefault();
          router.navigate(item.page);
        }}
      >
        <Icon icon={item.icon} class="nav-icon" />
        <span class="nav-label">{item.label()}</span>
        {#if item.notify?.()}
          <span
            class="nav-notify"
            role="img"
            aria-label={m.sidebar_has_notice()}
          ></span>
        {/if}
      </a>
    {/each}
  </nav>
  <div class="sidebar-footer">
    <ThemeToggle compact={sidebar.collapsed} />
    {#if access.scoped}
      <div
        class="access-scope"
        role="status"
        title={m.sidebar_scoped_to_help({ path: access.userPath })}
      >
        <Icon icon={Route} class="api-key-open-icon" />
        <span>{m.sidebar_scoped_to({ path: access.userPath })}</span>
      </div>
    {/if}
    {#if access.role}
      <div class="access-scope" role="status" title={m.sidebar_role_help({ role: access.role })}>
        <Icon icon={ShieldUser} class="api-key-open-icon" />
        <span>{m.sidebar_role({ role: access.role })}</span>
      </div>
    {/if}
    {#if auth.externalLogoutURL}
      <div class="external-auth-section">
        {#if auth.externalUser}
          <div class="external-auth-user" title={auth.externalUser}>
            <Icon icon={UserRound} class="api-key-open-icon" />
            <span>{auth.externalUser}</span>
          </div>
        {/if}
        <a
          class="api-key-open-btn"
          href={gomodelPath(auth.externalLogoutURL)}
          aria-label={m.sidebar_action_sign_out()}
        >
          <Icon icon={LogOut} class="api-key-open-icon" />
          <span>{m.sidebar_action_sign_out()}</span>
        </a>
      </div>
    {/if}
    {#if auth.sessionUser}
      <div class="external-auth-section">
        <div class="external-auth-user" title={auth.sessionUser}>
          <Icon icon={UserRound} class="api-key-open-icon" />
          <span>{auth.sessionUser}</span>
        </div>
        <button
          type="button"
          class="api-key-open-btn"
          onclick={signOutOfDashboard}
          aria-label={m.sidebar_action_sign_out()}
        >
          <Icon icon={LogOut} class="api-key-open-icon" />
          <span>{m.sidebar_action_sign_out()}</span>
        </button>
      </div>
    {/if}
    {#if auth.needsAuth || auth.hasApiKey()}
      <div class="api-key-section">
        <button
          type="button"
          class="api-key-open-btn"
          onclick={() => auth.openDialog()}
          aria-label={unlockLabel}
        >
          <Icon icon={LockKeyhole} class="api-key-open-icon" />
          <span>{unlockLabel}</span>
        </button>
      </div>
    {/if}
  </div>
</aside>
<!-- A focusable separator is the ARIA window-splitter pattern. -->
<!-- svelte-ignore a11y_no_noninteractive_tabindex, a11y_no_noninteractive_element_interactions -->
<div
  class="sidebar-toggle"
  role="separator"
  tabindex="0"
  title={m.sidebar_resize_help()}
  aria-label={m.sidebar_resize_label()}
  aria-orientation="vertical"
  aria-valuemin={MIN_SIDEBAR_WIDTH}
  aria-valuemax={MAX_SIDEBAR_WIDTH}
  aria-valuenow={sidebar.width}
  onpointerdown={startResize}
  onpointermove={dragResize}
  onpointerup={finishResize}
  onpointercancel={finishResize}
  onlostpointercapture={finishResize}
  onkeydown={resizeWithKeyboard}
  onclick={toggleSidebar}
></div>

<style>
.sidebar {
    flex: 0 0 var(--sidebar-width);
    width: var(--sidebar-width);
    background: var(--bg-surface);
    border-right: 1px solid var(--border);
    display: flex;
    flex-direction: column;
    position: sticky;
    top: 0;
    max-height: 100%;
    overflow-y: auto;
    overflow-x: hidden;
    -webkit-overflow-scrolling: touch;
    z-index: 10;
    transition:
      flex-basis 0.2s,
      width 0.2s;
  }

.sidebar.sidebar-resizing {
    transition: none;
  }

.sidebar-header {
    padding: 20px;
    border-bottom: 1px solid var(--border);
    display: flex;
    align-items: center;
    gap: 10px;
  }

.sidebar-logo {
    width: 28px;
    height: 28px;
    flex-shrink: 0;
    color: var(--accent);
  }

.sidebar-logo :global(svg) {
    width: 100%;
    height: 100%;
  }

.sidebar-logo {
    position: relative;
  }

.license-badge {
    flex-shrink: 0;
    padding: 2px 6px;
    border-radius: 999px;
    background: var(--accent);
    color: #fff;
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.06em;
    line-height: 1.4;
  }

.license-chip {
    flex-shrink: 0;
    padding: 1px 6px;
    border: 1px solid var(--border);
    border-radius: 999px;
    color: var(--text-muted);
    font-size: 10.5px;
    font-weight: 700;
    line-height: 1.4;
    white-space: nowrap;
    cursor: default;
  }

.license-chip.license-warning {
    border-color: var(--warning);
    color: var(--warning);
  }

.license-chip.license-danger {
    border-color: var(--danger);
    color: var(--danger);
  }

/* Stands in for the badge and chip when the header has no room for them;
   the header's title carries the text. */
.license-dot {
    display: none;
    position: absolute;
    top: -3px;
    right: -5px;
    width: 9px;
    height: 9px;
    border-radius: 50%;
    background: var(--accent);
    box-shadow: 0 0 0 2px var(--bg-surface);
  }

.license-dot.license-warning {
    background: var(--warning);
  }

.license-dot.license-danger {
    background: var(--danger);
  }

/* Set by classOnOverflow at runtime, so it never carries the scope hash. */
.sidebar-header:global(.license-compact) .license-badge,
.sidebar-header:global(.license-compact) .license-chip {
    display: none;
  }

.sidebar-header:global(.license-compact) .license-dot {
    display: block;
  }

.sidebar-header :global(h1) {
    font-size: 18px;
    font-weight: 700;
    letter-spacing: -0.3px;
  }

.sidebar-nav {
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 12px;
    flex: 1;
  }

.nav-item {
    display: flex;
    align-items: center;
    gap: 10px;
    padding: 8px 12px;
    border-radius: var(--radius);
    color: var(--text-muted);
    text-decoration: none;
    font-size: 14px;
    font-weight: 500;
    transition: all 0.15s;
  }

.nav-item:hover {
    background: var(--bg-surface-hover);
    color: var(--text);
  }

.nav-item.active {
    background: var(--accent);
    color: #fff;
  }

/* Anchors the notification dot, which sits over the icon when the sidebar is
   collapsed and the label is hidden. */
.nav-item {
    position: relative;
  }

.nav-notify {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--warning);
    flex-shrink: 0;
  }

/* Collapsed: no label to sit beside, so pin it to the icon's corner. A ring
   in the sidebar's own background keeps it legible against the active
   item's accent fill. */
.sidebar.sidebar-collapsed .nav-notify {
    position: absolute;
    top: 6px;
    right: 6px;
    box-shadow: 0 0 0 2px var(--bg-surface);
  }

.nav-label {
    flex: 1;
    min-width: 0;
    white-space: nowrap;
    text-overflow: ellipsis;
    overflow: hidden;
  }

.sidebar-footer {
    padding: 16px;
    border-top: 1px solid var(--border);
  }

.api-key-section {
    display: grid;
    gap: 8px;
  }

.external-auth-section {
    display: grid;
    gap: 8px;
    margin-top: 8px;
}

.external-auth-user {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    color: var(--text-muted);
    font-size: 12px;
}

.external-auth-user span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
}

/* Scope indicator for a key bound to a user path: the subtree this
   dashboard session administers. */
.access-scope {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
    margin-top: 8px;
    color: var(--text-muted);
    font-size: 12px;
}

.access-scope span {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
}

.sidebar.sidebar-collapsed .sidebar-footer .access-scope {
    display: none;
}

.api-key-open-btn {
    width: 100%;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    gap: 8px;
    padding: 8px 10px;
    background: transparent;
    border: 1px solid var(--accent);
    border-radius: var(--radius);
    color: var(--accent);
    font-size: 13px;
    font-family: inherit;
    font-weight: 600;
    cursor: pointer;
    transition:
      background-color 0.15s,
      border-color 0.15s;
  }

.api-key-open-btn:hover {
    background: color-mix(in srgb, var(--accent) 10%, transparent);
    border-color: color-mix(in srgb, var(--accent) 78%, var(--text));
    color: color-mix(in srgb, var(--accent) 78%, var(--text));
  }

.api-key-open-btn:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--accent) 36%, transparent);
    outline-offset: 2px;
  }

/* Sidebar toggle handle */
.sidebar-toggle {
    flex: 0 0 6px;
    position: sticky;
    top: 0;
    width: 6px;
    height: 100%;
    padding: 0;
    background: transparent;
    border: none;
    cursor: ew-resize;
    z-index: 11;
    transition: background 0.15s;
  }

.sidebar-toggle:hover {
    background: color-mix(in srgb, var(--accent) 15%, transparent);
  }

.sidebar-toggle:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--accent) 36%, transparent);
    outline-offset: 2px;
  }

:global(body.sidebar-resizing) {
    cursor: ew-resize;
    user-select: none;
  }

.sidebar.sidebar-collapsed .sidebar-header {
    justify-content: center;
    padding: 16px;
  }

.sidebar.sidebar-collapsed .sidebar-header :global(h1),
.sidebar.sidebar-collapsed .license-badge,
.sidebar.sidebar-collapsed .license-chip {
    display: none;
  }

.sidebar.sidebar-collapsed .license-dot {
    display: block;
  }

.sidebar.sidebar-collapsed .sidebar-nav .nav-item {
    justify-content: center;
    padding: 10px;
  }

.sidebar.sidebar-collapsed .sidebar-nav .nav-label {
    display: none;
  }

.sidebar.sidebar-collapsed .sidebar-footer {
    padding: 8px;
  }

.sidebar.sidebar-collapsed .sidebar-footer .api-key-section {
    display: none;
  }

.sidebar.sidebar-collapsed .sidebar-footer .external-auth-section {
    display: none;
}

@media (max-width: 768px) {
  .sidebar {
          width: 60px;
          flex-basis: 60px;
        }

  .sidebar-header {
          justify-content: center;
          padding: 16px;
        }

  .sidebar-header :global(h1),
  .license-badge,
  .license-chip {
          display: none;
        }

  .license-dot {
          display: block;
        }

  .sidebar-nav .nav-item {
          justify-content: center;
          padding: 10px;
        }

  .sidebar-nav .nav-item .nav-label {
          display: none;
        }

  /* No label to sit beside once it is hidden, so the dot moves onto the
           icon exactly as it does in the collapsed desktop sidebar. */
  .sidebar-nav .nav-item .nav-notify {
          position: absolute;
          top: 6px;
          right: 6px;
          box-shadow: 0 0 0 2px var(--bg-surface);
        }

  .sidebar-footer {
          display: grid;
          gap: 8px;
          padding: 8px;
        }

  .sidebar-footer .api-key-section {
          display: grid;
        }

  .sidebar-footer .external-auth-section,
  .sidebar.sidebar-collapsed .sidebar-footer .external-auth-section {
          display: grid;
        }

  .sidebar-footer .external-auth-user,
  .sidebar-footer .access-scope {
          display: none;
        }

  .sidebar.sidebar-collapsed .sidebar-footer .api-key-section { display: grid; }

  .sidebar-footer .api-key-open-btn {
          width: 36px;
          height: 36px;
          min-height: 36px;
          justify-self: center;
          padding: 0;
        }

  .sidebar-footer .api-key-open-btn :global(span) {
          display: none;
        }

  .sidebar-toggle {
          display: none;
        }
}
</style>
