// Shared model inventory (/admin/models) and categories. Several pages read
// this: Models renders it, editors use it for datalists, and the overview
// links into filtered views.

import { getJSON, isAbortError } from "$lib/api/client.js";
import { filterFields } from "$lib/utils/textMatch.js";

class ModelsStore {
  models = $state([]);
  categories = $state([]);
  activeCategory = $state("all");
  filter = $state("");
  // Start busy so a direct visit to the Models route can paint its loader
  // before the first inventory request starts.
  loading = $state(true);
  #controller = null;
  #categoryRequest = 0;

  async fetchModels() {
    if (this.#controller) this.#controller.abort();
    const controller = new AbortController();
    this.#controller = controller;
    this.loading = true;
    try {
      let url = "/admin/models";
      if (this.activeCategory && this.activeCategory !== "all") {
        url += "?category=" + encodeURIComponent(this.activeCategory);
      }
      const result = await getJSON(url, {
        label: "models",
        signal: controller.signal,
      });
      if (result.stale || controller.signal.aborted) return;
      this.models = result.ok && Array.isArray(result.data) ? result.data : [];
    } catch (e) {
      if (isAbortError(e)) return;
      console.error("Failed to fetch models:", e);
      this.models = [];
    } finally {
      if (this.#controller === controller) {
        this.#controller = null;
        this.loading = false;
      }
    }
  }

  async fetchCategories() {
    const request = ++this.#categoryRequest;
    try {
      const result = await getJSON("/admin/models/categories", {
        label: "categories",
      });
      if (result.stale || request !== this.#categoryRequest) return;
      this.categories =
        result.ok && Array.isArray(result.data) ? result.data : [];
    } catch (e) {
      if (request !== this.#categoryRequest) return;
      console.error("Failed to fetch categories:", e);
      this.categories = [];
    }
  }

  selectCategory(cat) {
    this.activeCategory = cat;
    this.filter = "";
    this.fetchModels();
  }

  categoryCount(cat) {
    const entry = this.categories.find((c) => c.category === cat);
    return entry ? entry.count : 0;
  }

  get filteredModels() {
    if (!this.filter) return this.models;
    return filterFields(this.models, this.filter, (m) => [
      m.model?.id ?? "",
      m.provider_name ?? "",
      m.provider_type ?? "",
      m.selector ?? "",
      m.model?.owned_by ?? "",
      ...(m.model?.metadata?.categories ?? []),
    ], (entry) => {
      // The old filter read the comma-joined list; that haystack stays
      // substring-only so a subsequence cannot span two categories.
      const categories = entry.model?.metadata?.categories ?? [];
      return categories.length ? [categories.join(",")] : [];
    });
  }
}

export const modelsStore = new ModelsStore();
