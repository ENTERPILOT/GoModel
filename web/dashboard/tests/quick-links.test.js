import test from "node:test";
import assert from "node:assert/strict";

import { QUICK_LINKS, hasActiveLicense, quickLinks } from "../src/lib/components/organisms/quickLinks.js";

test("quickLinks returns docs, github, discord, and pro links in order for unlicensed builds", () => {
  const links = quickLinks({ licensed: false });
  assert.deepEqual(
    links.map((item) => item.id),
    ["docs", "github", "discord", "pro"],
  );
  assert.equal(
    links[0].href,
    "https://gomodel.enterpilot.io/docs?utm_source=gomodel_dashboard",
  );
  assert.equal(links[1].href, "https://github.com/ENTERPILOT/GoModel/issues");
  assert.equal(links[2].href, "https://discord.gg/gaEB9BQSPH");
  assert.equal(
    links[3].href,
    "https://gomodel.enterpilot.io/docs/pro/overview?utm_source=gomodel_dashboard",
  );
});

test("quickLinks hides the Pro link when a license is already active", () => {
  const links = quickLinks({ licensed: true });
  assert.deepEqual(
    links.map((item) => item.id),
    ["docs", "github", "discord"],
  );
});

test("every quick link has a drawable lucide icon and a non-empty hover label", () => {
  for (const item of QUICK_LINKS) {
    assert.ok(
      Array.isArray(item.icon) && item.icon.length > 0,
      `${item.id} must provide a drawable lucide icon`,
    );
    assert.equal(typeof item.label, "function", `${item.id} label must be a message function`);
    const text = item.label();
    assert.equal(typeof text, "string");
    assert.ok(text.trim().length > 0, `${item.id} label must be non-empty`);
  }
});

test("hasActiveLicense counts badge, trial, expiring and grace licenses but not an expired one", () => {
  assert.equal(hasActiveLicense(null), false);
  assert.equal(hasActiveLicense({ badge: "Pro", chip: null }), true);
  for (const kind of ["trial", "expiring", "grace"]) {
    assert.equal(hasActiveLicense({ badge: "Pro", chip: { kind } }), true, kind);
  }
  assert.equal(hasActiveLicense({ badge: "Pro", chip: { kind: "expired" } }), false);
  assert.deepEqual(
    quickLinks({ licensed: hasActiveLicense({ badge: "Pro", chip: { kind: "expired" } }) }).map((item) => item.id),
    ["docs", "github", "discord", "pro"],
  );
});
