// External quick links rendered in the sidebar footer beside ThemeToggle.
// Plain JS with relative imports so `node --test` can exercise it without Vite.

import { BookOpen, Bug, MessageCircle, Sparkles } from "lucide";
import * as m from "../../paraglide/messages.js";

const DASHBOARD_UTM = "utm_source=gomodel_dashboard";

export const QUICK_LINKS = [
  {
    id: "docs",
    href: "https://gomodel.enterpilot.io/docs?" + DASHBOARD_UTM,
    icon: BookOpen,
    label: m.sidebar_quick_link_docs,
  },
  {
    id: "github",
    href: "https://github.com/ENTERPILOT/GoModel/issues",
    icon: Bug,
    label: m.sidebar_quick_link_github,
  },
  {
    id: "discord",
    href: "https://discord.gg/gaEB9BQSPH",
    icon: MessageCircle,
    label: m.sidebar_quick_link_discord,
  },
  {
    id: "pro",
    href: "https://gomodel.enterpilot.io/docs/pro/overview?" + DASHBOARD_UTM,
    icon: Sparkles,
    label: m.sidebar_quick_link_pro,
    hideWhenLicensed: true,
  },
];

// hasActiveLicense reports whether a licenseIndicator result is a license that
// still works. An expired one keeps its badge and an "expired" chip, and its
// owner may need the Pro link to renew, so it does not count.
export function hasActiveLicense(indicator) {
  return Boolean(indicator) && indicator.chip?.kind !== "expired";
}

// quickLinks returns the visible quick links for the current build.
// Licensed distributions already have Pro enabled, so the Pro promo link is omitted.
export function quickLinks({ licensed = false } = {}) {
  return QUICK_LINKS.filter((item) => !(licensed && item.hideWhenLicensed));
}
