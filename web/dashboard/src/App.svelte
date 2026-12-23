<script>
  import { untrack } from "svelte";
  import Sidebar from "$lib/components/organisms/Sidebar.svelte";
  import AuthDialog from "$lib/components/organisms/AuthDialog.svelte";
  import TypedConfirmationDialog from "$lib/components/organisms/TypedConfirmationDialog.svelte";
  import FlashMessages from "$lib/components/organisms/FlashMessages.svelte";
  import DemoModeBanner from "$lib/components/molecules/DemoModeBanner.svelte";
  import { router } from "$lib/stores/router.svelte.js";
  import { auth } from "$lib/stores/auth.svelte.js";
  import { themeStore, sidebar, modals } from "$lib/stores/ui.svelte.js";
  import { timezone } from "$lib/stores/timezone.svelte.js";
  import { dateRange } from "$lib/stores/dateRange.svelte.js";
  import { runtimeConfig } from "$lib/stores/runtimeConfig.svelte.js";
  import { access } from "$lib/stores/access.svelte.js";
  import { modelsStore } from "$lib/stores/models.svelte.js";
  import { versionStore } from "$lib/stores/version.svelte.js";
  import { extensionManifest } from "$ext";
  import { mergePageComponents } from "$lib/extensions/merge.js";
  import { syncDocumentLocale } from "$lib/i18n/locale.js";

  import OverviewPage from "$pages/overview/OverviewPage.svelte";
  import UsagePage from "$pages/usage/UsagePage.svelte";
  import BudgetsPage from "$pages/budgets/BudgetsPage.svelte";
  import RateLimitsPage from "$pages/rate-limits/RateLimitsPage.svelte";
  import ModelsPage from "$pages/models/ModelsPage.svelte";
  import PlaygroundPage from "$pages/playground/PlaygroundPage.svelte";
  import WorkflowsPage from "$pages/workflows/WorkflowsPage.svelte";
  import RequestsPage from "$pages/requests/RequestsPage.svelte";
  import GuardrailsPage from "$pages/guardrails/GuardrailsPage.svelte";
  import McpServersPage from "$pages/mcp-servers/McpServersPage.svelte";
  import ProvidersConfigPage from "$pages/providers-config/ProvidersConfigPage.svelte";
  import AuthKeysPage from "$pages/auth-keys/AuthKeysPage.svelte";
  import UsersPage from "$pages/users/UsersPage.svelte";
  import SettingsPage from "$pages/settings/SettingsPage.svelte";
  import ConversationDrawer from "$pages/requests/ConversationDrawer.svelte";
  import { conversationDrawer } from "$pages/requests/conversationDrawer.svelte.js";

  const pageComponents = mergePageComponents(
    {
      overview: OverviewPage,
      usage: UsagePage,
      budgets: BudgetsPage,
      "rate-limits": RateLimitsPage,
      models: ModelsPage,
      playground: PlaygroundPage,
      workflows: WorkflowsPage,
      requests: RequestsPage,
      guardrails: GuardrailsPage,
      "mcp-servers": McpServersPage,
      "providers-config": ProvidersConfigPage,
      "auth-keys": AuthKeysPage,
      users: UsersPage,
      settings: SettingsPage,
    },
    extensionManifest.pages,
  );

  syncDocumentLocale();
  timezone.init();
  dateRange.init(); // after timezone.init(): "today" is timezone dependent
  auth.init();
  themeStore.init();
  sidebar.init();
  router.init();
  versionStore.init();

  // Shared inventory refetch on boot and whenever the API key changes.
  $effect(() => {
    void auth.refreshTick;
    runtimeConfig.fetch();
    access.fetch();
    modelsStore.fetchModels();
    modelsStore.fetchCategories();
  });

  // Permissions belong to the credential, so every change of it loads them
  // again, also one that refreshes nothing else (signing in externally).
  // untrack: only the credential is a dependency, not what the request reads.
  $effect(() => {
    void auth.generation;
    untrack(() => access.fetch());
  });

  // A credential cannot use a page whose read permission it lacks (the
  // endpoints answer 403), so a deep link to one lands on the overview instead.
  $effect(() => {
    if (access.loaded && !access.pageVisible(router.page)) {
      router.navigate("overview");
    }
  });

  // Body-level modal class (scroll lock while any overlay dialog is open).
  $effect(() => {
    document.body.classList.toggle("dashboard-modal-open", modals.anyOpen);
  });

  const PageComponent = $derived(pageComponents[router.page] || OverviewPage);
</script>

<Sidebar />
<main
  id="dashboard-content"
  class="content"
  class:interactions-open={conversationDrawer.conversationOpen}
>
  <DemoModeBanner />
  <PageComponent />
</main>
<ConversationDrawer />
<AuthDialog />
<TypedConfirmationDialog />
<FlashMessages />
