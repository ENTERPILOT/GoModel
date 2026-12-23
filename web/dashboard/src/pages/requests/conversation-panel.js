export const DEFAULT_CONVERSATION_PANEL_WIDTH = 520;

// Below this viewport width the drawer cannot share the screen with the
// requests list (the same breakpoint the rest of the dashboard collapses at),
// so it opens straight into fullscreen there.
export const CONVERSATION_FULLSCREEN_MAX_VIEWPORT = 768;

// conversationOpensFullscreen reports whether a drawer opened at this
// viewport width should start in fullscreen rather than the split layout.
export function conversationOpensFullscreen(viewportWidth) {
  return finite(viewportWidth) <= CONVERSATION_FULLSCREEN_MAX_VIEWPORT;
}

export function conversationPanelBounds(viewportWidth, leadingWidth = 0) {
  const available = Math.max(0, finite(viewportWidth) - Math.max(0, finite(leadingWidth)));
  // Grow the content reserve continuously from a compact 128px strip to the
  // desktop target of 360px. This keeps both panes usable without a breakpoint
  // that can make the panel jump when the viewport changes by a single pixel.
  const min = Math.min(320, Math.max(180, Math.floor(available * 0.58)));
  const contentReserve = Math.min(360, Math.max(128, Math.floor(available * 0.35)));
  return { min, max: Math.max(min, available - contentReserve) };
}

export function clampConversationPanelWidth(width, viewportWidth, leadingWidth = 0) {
  const bounds = conversationPanelBounds(viewportWidth, leadingWidth);
  const requested = finite(width) || DEFAULT_CONVERSATION_PANEL_WIDTH;
  return Math.min(bounds.max, Math.max(bounds.min, Math.round(requested)));
}

export function conversationPanelWidthFromPointer(clientX, viewportWidth, leadingWidth = 0) {
  return clampConversationPanelWidth(
    finite(viewportWidth) - finite(clientX),
    viewportWidth,
    leadingWidth,
  );
}

export function conversationMessageNavigationTarget(
  messageTops,
  viewportTop,
  viewportBottom,
  direction,
) {
  if (!Array.isArray(messageTops) || messageTops.length === 0) {
    return { index: -1, align: "start" };
  }
  const top = finite(viewportTop);
  let current = 0;
  messageTops.forEach((messageTop, index) => {
    if (finite(messageTop) <= top + 1) current = index;
  });
  const step = Number(direction) < 0 ? -1 : 1;
  const index = Math.min(messageTops.length - 1, Math.max(0, current + step));
  const lastIndex = messageTops.length - 1;
  const lastMessageVisible = finite(messageTops[lastIndex]) < finite(viewportBottom);
  return {
    index,
    align: step > 0 && index === lastIndex && lastMessageVisible ? "end" : "start",
  };
}

// A scroll event may not have reached the store when a queued follow frame
// executes. Honor the live scroll position too (allow fractional rounding).
export function conversationCanFollowScroll(pinned, observedScrollTop, scrollTop) {
  return pinned && (observedScrollTop === null ||
    Math.abs(scrollTop - observedScrollTop) <= 1);
}

// Fullscreen replaces the keyed content while the old drawer animates out.
// Keep the pin, reset only the element-specific position, and ensure the old
// action's cleanup cannot clear its replacement.
export function registerConversationScrollContent(drawer, node) {
  drawer.conversationContentEl = node;
  drawer.conversationLastScrollTop = node.scrollTop;
  return {
    destroy() {
      if (drawer.conversationContentEl === node) drawer.conversationContentEl = null;
    },
  };
}

// A delayed event for the scroll we already recorded cannot change the
// reader's intent just because the latest message grew in the meantime.
export function conversationPinnedAfterScroll(
  pinned, observedScrollTop, scrollTop, latestVisible, force = false,
) {
  return force || observedScrollTop !== scrollTop ? latestVisible : pinned;
}

function finite(value) {
  const number = Number(value);
  return Number.isFinite(number) ? number : 0;
}
