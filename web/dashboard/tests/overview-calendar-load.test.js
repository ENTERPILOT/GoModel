// The activity calendar covers the trailing year, clamped to usage retention,
// in the caller's timezone for the caller's credential. Its series only
// changes when the day rolls over, the timezone changes, the credential
// changes or retention changes; switching the reporting window must not ask
// for it again, and a chart that already covers the window is reused.

import test from "node:test";
import assert from "node:assert/strict";

import {
  calendarLoadKey,
  calendarNeedsLoad,
  calendarReusesDaily,
  calendarWindowDays,
} from "../src/pages/overview/calendarLogic.js";

test("the load key covers the credential, the timezone, the day and the window", () => {
  assert.equal(calendarLoadKey(0, "UTC", "2026-12-14"), "0|UTC|2026-12-14|365");
  assert.equal(
    calendarLoadKey(0, "UTC", "2026-12-14", 90),
    "0|UTC|2026-12-14|90",
  );
});

test("the calendar window never exceeds a year and follows retention", () => {
  assert.equal(calendarWindowDays(0), 365);
  assert.equal(calendarWindowDays(undefined), 365);
  assert.equal(calendarWindowDays(30), 30);
  assert.equal(calendarWindowDays(90), 90);
  assert.equal(calendarWindowDays(730), 365);
});

test("a daily range that covers the window is reused", () => {
  const range = { days: 90, interval: "daily", customStartDate: null, customEndDate: null };
  assert.equal(calendarReusesDaily(range, 90), true);
  assert.equal(calendarReusesDaily({ ...range, days: 365 }, 90), true);
});

test("a shorter or non-daily range is not reused", () => {
  const range = { days: 30, interval: "daily", customStartDate: null, customEndDate: null };
  assert.equal(calendarReusesDaily(range, 90), false);
  assert.equal(calendarReusesDaily({ ...range, interval: "hourly", days: 90 }, 90), false);
});

test("a custom range is not reused", () => {
  const range = {
    days: 90,
    interval: "daily",
    customStartDate: new Date("2026-09-01"),
    customEndDate: new Date("2026-12-01"),
  };
  assert.equal(calendarReusesDaily(range, 90), false);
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
