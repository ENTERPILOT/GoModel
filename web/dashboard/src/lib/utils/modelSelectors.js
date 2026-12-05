import { suggestedModelInventory } from "./minimaxModels.js";

// Model selector list helpers shared by the API Keys and Users pages.
// An allowlist is entered as free text (comma- or newline-separated) and sent
// to the backend as an array; the backend canonicalizes "anthropic/*" to
// "anthropic/" and "*" to "/", so the UI shows the wildcard forms back.

// parseModelSelectors splits free text (or an array of entries, each of
// which may itself hold comma-separated values) into a trimmed,
// de-duplicated list (order preserved).
export function parseModelSelectors(value) {
  const text = Array.isArray(value) ? value.join(",") : String(value || "");
  const selectors = [];
  for (const piece of text.split(/[,\n]/)) {
    const selector = piece.trim();
    if (selector && !selectors.includes(selector)) {
      selectors.push(selector);
    }
  }
  return selectors;
}

// displayModelSelector renders a canonical selector the way operators type
// it: provider-wide "anthropic/" as "anthropic/*", global "/" as "*".
export function displayModelSelector(selector) {
  const value = String(selector || "").trim();
  if (value === "/") {
    return "*";
  }
  if (value.endsWith("/")) {
    return value + "*";
  }
  return value;
}

// formatModelSelectors joins a canonical list into editor text, one per line.
export function formatModelSelectors(selectors) {
  return (Array.isArray(selectors) ? selectors : [])
    .map(displayModelSelector)
    .join("\n");
}

// modelSelectorOptions builds SearchSelect options from the shared model
// inventory: one provider-wide wildcard per provider first, then the virtual
// models, then every concrete selector, each group sorted. An allowlist entry
// that names a virtual model grants requests for that name, so a concrete
// selector spelled like one is left out. `describeProvider(name)` and
// `virtualDescription` supply the descriptions so this module stays free of
// message imports.
export function modelSelectorOptions(models, describeProvider = () => "", virtualModels = [], virtualDescription = "") {
  const list = Array.isArray(models) ? models : [];
  const providers = [...new Set(list.map((entry) => entry?.provider_name).filter(Boolean))].sort();
  const virtual = [
    ...new Set((Array.isArray(virtualModels) ? virtualModels : []).map((entry) => String(entry?.name || "").trim())),
  ]
    .filter(Boolean)
    .sort();
  const selectors = [...new Set(list.map((entry) => entry?.access?.selector || entry?.selector).filter(Boolean))]
    .filter((selector) => !virtual.includes(selector))
    .sort();
  return [
    ...providers.map((name) => ({ value: name + "/*", label: name + "/*", description: describeProvider(name) })),
    ...virtual.map((name) => ({ value: name, label: name, description: virtualDescription })),
    ...selectors.map((selector) => ({ value: selector, label: selector, description: "" })),
  ];
}

// modelPickerOptions builds SearchSelect options for a single-model field
// (a plugin's `model` input): every enabled selector from the shared
// inventory, sorted, described by its provider. Aliases and virtual models
// are typed in through the picker's custom entry.
export function modelPickerOptions(models) {
  const seen = new Map();
  const sorted = [...(Array.isArray(models) ? models : [])].sort((a, b) =>
    String(a?.selector || a?.model?.id || "").localeCompare(String(b?.selector || b?.model?.id || "")));
  for (const entry of suggestedModelInventory(sorted)) {
    const value = String(entry?.selector || entry?.model?.id || "").trim();
    if (!value || seen.has(value)) continue;
    if (entry?.access && entry.access.effective_enabled === false) continue;
    seen.set(value, { value, label: value, description: String(entry?.provider_name || "") });
  }
  return [...seen.values()];
}
