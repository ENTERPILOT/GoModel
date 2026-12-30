import { readFile } from "node:fs/promises";
import { createRequire } from "node:module";
import { test } from "node:test";
import assert from "node:assert/strict";
import { pathToFileURL } from "node:url";
import { compile } from "svelte/compiler";
import { render } from "svelte/server";

async function renderInactiveToggle(props) {
  const source = await readFile(
    new URL("../src/lib/components/molecules/InactiveToggle.svelte", import.meta.url),
    "utf8",
  );
  const { js, css } = compile(source, { generate: "server" });
  const code = js.code.replace(
    /from ['"]svelte\/internal\/server['"]/g,
    `from '${pathToFileURL(createRequire(import.meta.url).resolve("svelte/internal/server")).href}'`,
  );
  const component = await import(
    `data:text/javascript;base64,${Buffer.from(code).toString("base64")}`
  );

  return {
    body: render(component.default, { props: { label: "Show inactive", ...props } }).body,
    css: css.code,
  };
}

test("the inactive toggle keeps the count in layout while hidden", async () => {
  const { body: inactive, css } = await renderInactiveToggle({ checked: false, count: 29 });
  const { body: active } = await renderInactiveToggle({ checked: true, count: 29 });

  const inactiveCount = inactive.match(/<span[^>]*>\(29\)<\/span>/)[0];
  const activeCount = active.match(/<span[^>]*inactive-toggle-count-hidden[^>]*>\(29\)<\/span>/)[0];

  assert.ok(inactiveCount);
  assert.doesNotMatch(inactive, /inactive-toggle-count-hidden/);
  assert.equal(activeCount.replace(" inactive-toggle-count-hidden", ""), inactiveCount);
  assert.match(css, /\.inactive-toggle-count-hidden[^{}]*\{\s*visibility: hidden;\s*\}/);
  assert.doesNotMatch(css, /\.inactive-toggle-count[^{}]*\{[^}]*display:\s*none/);
});
