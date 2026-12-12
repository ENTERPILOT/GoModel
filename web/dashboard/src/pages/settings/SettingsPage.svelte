<script>
  // Settings page: timezone override, budget reset anchors, tagging header
  // rules, usage pricing recalculation, runtime refresh, and the version
  // footer. Each section fetches its own data when the page becomes active
  // or auth.refreshTick changes.
  import { router } from "$lib/stores/router.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { timezone } from "$lib/stores/timezone.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { extensionManifest } from "$ext";
  import { appVersion } from "$lib/api/paths.js";
  import UpdateBanner from "$lib/components/molecules/UpdateBanner.svelte";
  import LocaleSelector from "$lib/components/molecules/LocaleSelector.svelte";
  import * as m from "$lib/paraglide/messages.js";
  import TimezoneSettings from "./TimezoneSettings.svelte";
  import BudgetSettings from "./BudgetSettings.svelte";
  import BudgetResetSettings from "./BudgetResetSettings.svelte";
  import TaggingSettings from "./TaggingSettings.svelte";
  import PricingRecalculation from "./PricingRecalculation.svelte";
  import RuntimeRefresh from "./RuntimeRefresh.svelte";
  import RuntimeSettings from "./RuntimeSettings.svelte";

  const PAGE = "settings";

  $effect(() => {
    void auth.refreshTick;
    if (router.page === PAGE) {
      timezone.ensureOptions();
      runtimeConfig.ensureLoaded();
    }
  });
</script>

<div>
  <div class="page-header">
    <div>
      <h2>{m.settings_title()}</h2>
    </div>
  </div>

  <UpdateBanner />

  <div class="settings-panel">
    <TimezoneSettings />
    <LocaleSelector />
    {#if access.loaded}
      <!-- Gateway-wide settings: each section shows only to a credential
           holding its permission over the whole gateway (so none for a key
           scoped to a user path), and none is mounted until the scope is
           known so they never fire requests that would be refused. -->
      {#if access.canGlobally("budgets:read")}<BudgetSettings />{/if}
      {#if access.canGlobally("budgets:write")}<BudgetResetSettings />{/if}
      {#if access.canGlobally("settings:read")}
        <TaggingSettings />
        <RuntimeSettings />
      {/if}
      {#if access.canGlobally("usage:write")}<PricingRecalculation />{/if}
      {#if access.canGlobally("providers:write")}<RuntimeRefresh />{/if}
      {#each extensionManifest.settingsSections || [] as section (section.id)}
        {@const SectionComponent = section.Component}
        {@const allowed =
          !section.permission ||
          (section.global
            ? access.canGlobally(section.permission)
            : access.can(section.permission))}
        {@const shown = allowed && (!section.visible || section.visible())}
        {#if SectionComponent && allowed && shown}
          <SectionComponent />
        {/if}
      {/each}
    {/if}
  </div>

  <p class="settings-version-footer mono">{appVersion()}</p>
</div>

<style>
  .settings-version-footer {
    margin-top: 24px;
    color: var(--text-muted);
    font-size: 12px;
    text-align: right;
  }

</style>
