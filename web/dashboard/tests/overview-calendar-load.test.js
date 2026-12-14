// The activity calendar always covers the trailing 365 days in the caller's
// timezone for the caller's credential, so its series only changes when the
// day rolls over, the timezone changes or the credential changes. Switching
// the reporting window must not ask for it again.

import test from "node:test";
import assert from "node:assert/strict";

import {
  calendarLoadKey,
  calendarNeedsLoad,
} from "../src/pages/overview/calendarLogic.js";

test("the load key covers the credential, the timezone and the day", () => {
  assert.equal(calendarLoadKey(0, "UTC", "2026-12-14"), "0|UTC|2026-12-14");
});

test("the calendar loads when it has no data yet", () => {
  assert.equal(
    calendarNeedsLoad(null, calendarLoadKey(0, "UTC", "2026-12-13")),
    true,
  );
});

test("the calendar does not load again for the same scope", () => {
  assert.equal(
    calendarNeedsLoad("0|UTC|2026-12-13", "0|UTC|2026-12-13"),
    false,
  );
});

test("the calendar loads again after the day rolled over", () => {
  assert.equal(
    calendarNeedsLoad("0|UTC|2026-12-13", "0|UTC|2026-12-14"),
    true,
  );
});

test("the calendar loads again under a different timezone", () => {
  assert.equal(
    calendarNeedsLoad("0|UTC|2026-12-14", "0|Europe/Berlin|2026-12-14"),
    true,
  );
});

test("the calendar loads again for a different credential", () => {
  assert.equal(
    calendarNeedsLoad("0|UTC|2026-12-14", "1|UTC|2026-12-14"),
    true,
  );
});
