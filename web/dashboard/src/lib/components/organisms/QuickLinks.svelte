<script>
  // Compact icon links to external resources (docs, issues, community, Pro)
  // that sit beside ThemeToggle in the sidebar footer. Hidden in the 60px
  // collapsed/mobile rail where only the single cycling theme button fits.
  import Icon from "$lib/components/atoms/Icon.svelte";
  import * as m from "$lib/paraglide/messages.js";
  import { quickLinks } from "./quickLinks.js";

  let { compact = false, licensed = false } = $props();

  const links = $derived(quickLinks({ licensed }));
</script>

<div
  class={["quick-links", { "is-compact": compact }]}
  role="group"
  aria-label={m.sidebar_quick_links_label()}
>
  {#each links as link (link.id)}
    <a
      class="quick-link"
      href={link.href}
      target="_blank"
      rel="noopener noreferrer"
      title={link.label()}
      aria-label={link.label()}
    >
      <Icon icon={link.icon} class="quick-link-icon" />
    </a>
  {/each}
</div>

<style>
  /* The sidebar can be resized to just above its collapsed width, so the
     links wrap onto more rows instead of being clipped. */
  .quick-links {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 2px;
    min-width: 0;
    max-width: 100%;
  }

  .quick-link {
    display: flex;
    align-items: center;
    justify-content: center;
    width: 24px;
    height: 24px;
    border-radius: 5px;
    color: var(--text-muted);
    text-decoration: none;
    transition:
      background-color 0.15s,
      color 0.15s;
  }

  .quick-link:hover {
    background: var(--bg-surface-hover);
    color: var(--text);
  }

  .quick-link:focus-visible {
    outline: 2px solid color-mix(in srgb, var(--accent) 36%, transparent);
    outline-offset: 2px;
  }

  .quick-links.is-compact {
    display: none;
  }

  @media (max-width: 768px) {
    .quick-links {
      display: none;
    }
  }
</style>
