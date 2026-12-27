// The activity calendar covers the trailing year, clamped to usage retention,
// in the caller's timezone for the caller's credential. Its series only
// changes when the day rolls over, the timezone changes, the credential
// changes or retention changes; switching the reporting window must not ask
// for it again, and a chart that already covers the window is reused.

import test from "node:test";
import assert from "node:assert/strict";

import {
  calendarCanAdoptDaily,
  calendarLoadKey,
  calendarNeedsLoad,
  calendarReusesDaily,
  calendarWindowDays,
  calendarWindowRows,
  calendarWindowStartKey,
  sameUsageSeriesScope,
} from "../src/pages/overview/calendarLogic.js";

const currentScope = {
  generation: 0,
  timeZone: "Europe/Berlin",
  dayKey: "2026-12-14",
  query: "days=90",
  interval: "daily",
};

const range = {
  days: 90,
  interval: "daily",
  customStartDate: null,
  customEndDate: null,
};

test("the load key covers the credential, the timezone, the day and the window", () => {
  assert.equal(calendarLoadKey(0, "UTC", "2026-12-14"), "0|UTC|2026-12-14|365");
  assert.equal(
    calendarLoadKey(0, "UTC", "2026-12-14", 90),
    "0|UTC|2026-12-14|90",
  );
});

test("the calendar window never exceeds a year and follows retention", () => {
  assert.equal(calendarWindowDays(0), 365);
  assert.equal(calendarWindowDays(null), 365);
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

test("a custom range is reused only when it covers the trailing window", () => {
  const todayKey = "2026-12-14";
  const range = {
    days: 30,
    interval: "daily",
    customStartDate: new Date("2026-09-16"),
    customEndDate: new Date("2026-12-14"),
  };
  assert.equal(calendarReusesDaily(range, 90, todayKey), true);
  assert.equal(
    calendarReusesDaily({ ...range, customStartDate: new Date("2026-09-17") }, 90, todayKey),
    false,
    "a range starting after the window is too short",
  );
  assert.equal(
    calendarReusesDaily({ ...range, customEndDate: new Date("2026-12-13") }, 90, todayKey),
    false,
    "a range ending before today does not cover the window",
  );
  assert.equal(calendarReusesDaily(range, 90), false, "today is required");
  assert.equal(
    calendarReusesDaily({ ...range, customEndDate: null }, 90, todayKey),
    false,
    "an incomplete custom range is not reused",
  );
  assert.equal(
    calendarReusesDaily({ ...range, interval: "hourly" }, 90, todayKey),
    false,
    "a bucketed series cannot feed the daily calendar",
  );
  assert.equal(calendarReusesDaily(range, 365, todayKey), false);
});

test("the calendar window start counts the trailing days ending today", () => {
  assert.equal(calendarWindowStartKey(90, "2026-12-14"), "2026-09-16");
  assert.equal(calendarWindowStartKey(1, "2026-12-14"), "2026-12-14");
  assert.equal(calendarWindowStartKey(90, ""), "");
  assert.equal(calendarWindowStartKey(0, "2026-12-14"), "");
});

test("reused rows are limited to the calendar window", () => {
  const rows = [
    { date: "2026-09-15", total_tokens: 1 },
    { date: "2026-09-16", total_tokens: 2 },
    { date: "2026-12-14", total_tokens: 3 },
    { date: "2026-12-15", total_tokens: 4 },
    { date: "not-a-day", total_tokens: 5 },
    { total_tokens: 6 },
  ];
  assert.deepEqual(
    calendarWindowRows(rows, 90, "2026-12-14").map((row) => row.date),
    ["2026-09-16", "2026-12-14"],
  );
  assert.deepEqual(calendarWindowRows(null, 90, "2026-12-14"), []);
  assert.deepEqual(calendarWindowRows(rows, 90, ""), rows);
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

test("a chart series is adopted only for the same scope", () => {
  assert.equal(sameUsageSeriesScope(currentScope, currentScope), true);
  assert.equal(
    sameUsageSeriesScope(currentScope, { ...currentScope, generation: 1 }),
    false,
  );
  assert.equal(
    sameUsageSeriesScope(currentScope, { ...currentScope, timeZone: "UTC" }),
    false,
  );
  assert.equal(
    sameUsageSeriesScope(currentScope, { ...currentScope, dayKey: "2026-12-13" }),
    false,
  );
  assert.equal(
    sameUsageSeriesScope(currentScope, { ...currentScope, query: "days=30" }),
    false,
  );
  assert.equal(
    sameUsageSeriesScope(currentScope, { ...currentScope, interval: "hourly" }),
    false,
  );
  assert.equal(sameUsageSeriesScope(null, currentScope), false);
  assert.equal(sameUsageSeriesScope(currentScope, null), false);
});

test("the calendar reuses only a successful series that covers the window", () => {
  const daily = [{ date: "2026-12-14", total_tokens: 10 }];
  assert.equal(
    calendarCanAdoptDaily(currentScope, daily, range, currentScope, 90),
    true,
  );
  assert.equal(
    calendarCanAdoptDaily(null, daily, range, currentScope, 90),
    false,
    "a failed chart load exposes no scope",
  );
  assert.equal(
    calendarCanAdoptDaily(currentScope, null, range, currentScope, 90),
    false,
    "a missing daily series is not adopted",
  );
  assert.equal(
    calendarCanAdoptDaily(currentScope, daily, range, currentScope, 365),
    false,
    "a 90-day series does not cover a 365-day calendar window",
  );
  assert.equal(
    calendarCanAdoptDaily(
      currentScope,
      daily,
      { ...range, interval: "hourly" },
      { ...currentScope, interval: "hourly" },
      90,
    ),
    false,
    "a bucketed series cannot feed the daily calendar",
  );
  assert.equal(
    calendarCanAdoptDaily(
      currentScope,
      daily,
      range,
      { ...currentScope, timeZone: "UTC" },
      90,
    ),
    false,
    "a series from another scope is not adopted",
  );
});
