import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { test } from "node:test";

const source = await readFile(
  new URL("../src/lib/stores/models.svelte.js", import.meta.url), "utf8",
);

// Execute the real store methods with promise-controlled API responses.
// The Svelte rune shim is sufficient here: assertions read the store directly.
const { createStore } = await import(
  "data:text/javascript," + encodeURIComponent(
    "export function createStore(getJSON, console, $state) {"
    + source
      .replace('import { getJSON, isAbortError } from "$lib/api/client.js";', "")
      .replace('import { filterFields } from "$lib/utils/textMatch.js";', "")
      .replace("export const modelsStore = new ModelsStore();", "return new ModelsStore();")
    + "\n}",
  )
);

function fixture() {
  const requests = [];
  const errors = [];
  const store = createStore(
    (url) => {
      assert.equal(url, "/admin/models/categories");
      return new Promise((resolve, reject) => requests.push({ resolve, reject }));
    },
    { error: (...args) => errors.push(args) },
    (value) => value,
  );
  return { store, requests, errors };
}

for (const lateOutcome of ["success", "http error", "exception"]) {
  test(`late category ${lateOutcome} cannot overwrite a newer response`, async () => {
    const { store, requests, errors } = fixture();
    const first = store.fetchCategories();
    const second = store.fetchCategories();
    requests[1].resolve({ ok: true, data: [{ category: "new", count: 2 }] });
    await second;
    if (lateOutcome === "success") {
      requests[0].resolve({ ok: true, data: [{ category: "old", count: 1 }] });
    } else if (lateOutcome === "http error") {
      requests[0].resolve({ ok: false });
    } else {
      requests[0].reject(new Error("late failure"));
    }
    await first;
    assert.deepEqual(store.categories, [{ category: "new", count: 2 }]);
    assert.deepEqual(errors, []);
  });
}

test("auth-stale category results leave the current categories intact", async () => {
  const { store, requests } = fixture();
  store.categories = [{ category: "current", count: 1 }];
  const response = store.fetchCategories();
  requests[0].resolve({ ok: true, stale: true, data: [] });
  await response;
  assert.deepEqual(store.categories, [{ category: "current", count: 1 }]);
});
