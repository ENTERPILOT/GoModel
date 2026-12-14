// Contribution calendar math. Pure functions taking today's date key so the
// grid is deterministic and testable with node. Date-key math is UTC-based,
// matching timezone.js.

import {
  addDaysToDateKey,
  dateKeyToDate,
  dateToDateKey,
} from "../../lib/utils/dateKeys.js";
import * as m from "../../lib/paraglide/messages.js";
import { getLocale } from "../../lib/paraglide/runtime.js";
import { formatDate, formatNumber } from "../../lib/i18n/locale.js";

// Re-exported so calendar callers keep one import for the whole grid API.
export { addDaysToDateKey, dateKeyToDate, dateToDateKey };

// Number of active intensity levels (1..CALENDAR_LEVELS); level 0 means no
// activity. Keep in sync with the --cal-level-* ramp and .level-N rules in
// dashboard.css.
const CALENDAR_LEVELS = 10;
// Exponent (<1) for the intensity scale; see calendarLevel() for rationale.
const CALENDAR_SCALE_EXPONENT = 0.7;

// The calendar covers the trailing year in the caller's timezone for the
// caller's credential, but only as far back as usage retention keeps rows:
// older days can never have data. A new day, a different timezone, a
// different credential or a different retention window moves the series it
// shows; switching the reporting window does not, so the overview must not
// ask for it again then.
export const CALENDAR_MAX_DAYS = 365;

// calendarWindowDays follows the same trailing-N-days convention as the usage
// API's days=N query. Retention is timestamp based, so the oldest day can
// still hold a partial day of rows; intentionally counting N calendar days
// keeps a preset at the retention cap (for example 90 days) reusable from the
// chart series instead of requiring a separate calendar request.
export function calendarWindowDays(retentionDays) {
  const days = Number(retentionDays);
  if (!Number.isFinite(days) || days <= 0) return CALENDAR_MAX_DAYS;
  return Math.min(CALENDAR_MAX_DAYS, Math.floor(days));
}

export function calendarLoadKey(generation, timeZone, dayKey, windowDays = CALENDAR_MAX_DAYS) {
  return generation + "|" + timeZone + "|" + dayKey + "|" + windowDays;
}

// calendarWindowStartKey is the first day in the trailing calendar window, or
// an empty string when the day or window is unusable.
export function calendarWindowStartKey(windowDays, todayKey) {
  const days = Number(windowDays);
  if (!todayKey || !Number.isFinite(days) || days < 1) return "";
  return addDaysToDateKey(todayKey, -(days - 1));
}

// calendarWindowRows keeps only rows inside the trailing calendar window, so a
// covering custom or longer preset series cannot add rows outside it.
export function calendarWindowRows(data, windowDays, todayKey) {
  if (!Array.isArray(data)) return [];
  const startKey = calendarWindowStartKey(windowDays, todayKey);
  if (!startKey) return data;
  return data.filter((row) => {
    const date = row && row.date;
    return typeof date === "string" && date >= startKey && date <= todayKey;
  });
}

// calendarReusesDaily reports whether the loaded daily series already covers
// the calendar window, so the calendar needs no request of its own. Only the
// daily interval yields one point per day. A custom range counts when it still
// spans the whole trailing window ending today.
export function calendarReusesDaily(range, windowDays, todayKey) {
  if (!range || range.interval !== "daily") return false;
  if (range.customStartDate || range.customEndDate) {
    if (!range.customStartDate || !range.customEndDate || !todayKey) {
      return false;
    }
    const startKey = dateToDateKey(range.customStartDate);
    const endKey = dateToDateKey(range.customEndDate);
    const windowStartKey = calendarWindowStartKey(windowDays, todayKey);
    if (!startKey || !endKey || !windowStartKey) return false;
    return startKey <= windowStartKey && endKey >= todayKey;
  }
  const days = Number(range.days);
  return Number.isFinite(days) && days >= windowDays;
}

// sameUsageSeriesScope reports whether the chart's daily series was fetched
// for the same credential, timezone, day, reporting query and interval. A
// series from another scope must never stand in for the calendar's rows.
export function sameUsageSeriesScope(scope, current) {
  return (
    Boolean(scope && current) &&
    scope.generation === current.generation &&
    scope.timeZone === current.timeZone &&
    scope.dayKey === current.dayKey &&
    scope.query === current.query &&
    scope.interval === current.interval
  );
}

// calendarCanAdoptDaily reports whether the loaded chart series is a
// successful response for the current scope and covers the calendar window.
export function calendarCanAdoptDaily(
  scope,
  data,
  range,
  currentScope,
  windowDays,
) {
  if (!scope || !Array.isArray(data)) return false;
  if (
    !calendarReusesDaily(range, windowDays, currentScope && currentScope.dayKey)
  ) {
    return false;
  }
  return sameUsageSeriesScope(scope, currentScope);
}

export function calendarNeedsLoad(loadedKey, loadKey) {
  return loadedKey !== loadKey;
}

export function calendarLevel(value, max) {
  if (value <= 0 || max <= 0) return 0;
  // Power scale (exponent < 1) against the busiest day. Token counts span
  // orders of magnitude. A linear ratio collapses every quiet day to the
  // lightest shade, while a pure log scale flattens the busy end so a 1M and
  // a 1.5M day land on the same shade. A ~0.7 exponent sits between the two:
  // it keeps high-volume days separated (so big days stay distinguishable)
  // while still lifting quiet days off the lightest level. Spreading the
  // result across CALENDAR_LEVELS buckets gives a gradual ramp instead of a
  // handful of coarse steps.
  const ratio = Math.pow(value / max, CALENDAR_SCALE_EXPONENT);
  const level = Math.ceil(ratio * CALENDAR_LEVELS);
  if (level < 1) return 1;
  if (level > CALENDAR_LEVELS) return CALENDAR_LEVELS;
  return level;
}

export function calendarLegendLevels() {
  // 0 (empty) .. CALENDAR_LEVELS, matching calendarLevel()'s range and the
  // --cal-level-* ramp so the legend always mirrors the grid.
  const levels = [];
  for (let i = 0; i <= CALENDAR_LEVELS; i++) {
    levels.push(i);
  }
  return levels;
}

export function buildCalendarGrid(calendarData, mode, todayKey) {
  const byDate = {};
  (calendarData || []).forEach((d) => {
    byDate[d.date] = d;
  });

  const start = dateKeyToDate(addDaysToDateKey(todayKey, -364));

  // Align start to Sunday so each week column reads top-to-bottom Sun, Mon,
  // ..., Sat — matching the Mon/Wed/Fri day labels (GitHub style).
  const dayOfWeek = start.getUTCDay(); // 0 = Sunday
  start.setUTCDate(start.getUTCDate() - dayOfWeek);

  const days = [];
  for (
    let d = new Date(start);
    dateToDateKey(d) <= todayKey;
    d.setUTCDate(d.getUTCDate() + 1)
  ) {
    const key = dateToDateKey(d);
    const entry = byDate[key];
    let value = 0;
    if (entry) {
      if (mode === "costs") {
        value = entry.total_cost != null ? entry.total_cost : 0;
      } else {
        value = entry.total_tokens || 0;
      }
    }
    days.push({ dateStr: key, value: value, level: 0, empty: false });
  }

  // Calculate levels relative to the busiest day so intensity reflects
  // magnitude (a 10K day reads much lighter than a 1M day).
  let max = 0;
  for (let i = 0; i < days.length; i++) {
    if (days[i].value > max) max = days[i].value;
  }

  for (let i = 0; i < days.length; i++) {
    days[i].level = calendarLevel(days[i].value, max);
  }

  // Build weeks (columns)
  const weeks = [];
  let week = [];
  for (let j = 0; j < days.length; j++) {
    week.push(days[j]);
    if (week.length === 7) {
      weeks.push(week);
      week = [];
    }
  }
  if (week.length > 0) {
    // Pad remaining week with empty slots
    while (week.length < 7) {
      week.push({ dateStr: "", value: 0, level: 0, empty: true });
    }
    weeks.push(week);
  }

  return weeks;
}

export function calendarMonthLabels(todayKey) {
  const start = dateKeyToDate(addDaysToDateKey(todayKey, -364));
  // Sunday-align to match buildCalendarGrid's week columns.
  const dayOfWeek = start.getUTCDay(); // 0 = Sunday
  start.setUTCDate(start.getUTCDate() - dayOfWeek);

  const monthFormatter = new Intl.DateTimeFormat(getLocale(), {
    month: "short",
    timeZone: "UTC",
  });
  const labels = [];
  const seenMonths = {};
  let totalWeeks = 0;

  for (
    let weekStart = new Date(start);
    dateToDateKey(weekStart) <= todayKey;
    weekStart.setUTCDate(weekStart.getUTCDate() + 7), totalWeeks++
  ) {
    let labelDay = null;

    if (totalWeeks === 0) {
      labelDay = new Date(weekStart);
    } else {
      for (let offset = 0; offset < 7; offset++) {
        const d = new Date(weekStart);
        d.setUTCDate(weekStart.getUTCDate() + offset);
        if (dateToDateKey(d) > todayKey) {
          break;
        }
        if (d.getUTCDate() === 1) {
          labelDay = d;
          break;
        }
      }
    }

    if (!labelDay) {
      continue;
    }

    const monthKey = labelDay.getUTCFullYear() + "-" + labelDay.getUTCMonth();
    if (seenMonths[monthKey]) {
      continue;
    }

    labels.push({
      label: monthFormatter.format(labelDay),
      col: totalWeeks,
      key: monthKey,
    });
    seenMonths[monthKey] = true;
  }

  for (let i = 0; i < labels.length; i++) {
    const nextCol = i + 1 < labels.length ? labels[i + 1].col : totalWeeks;
    labels[i].span = Math.max(1, nextCol - labels[i].col);
  }

  return labels;
}

export function calendarSummaryText(calendarData, mode) {
  let total = 0;
  const data = calendarData || [];
  for (let i = 0; i < data.length; i++) {
    const entry = data[i];
    if (!entry) {
      continue;
    }
    if (mode === "costs") {
      if (entry.total_cost) {
        total += entry.total_cost;
      }
      continue;
    }
    if (entry.total_tokens) {
      total += entry.total_tokens;
    }
  }
  if (mode === "costs") {
    return m.overview_calendar_cost_year({
      total: formatNumber(total, {
        minimumFractionDigits: 2,
        maximumFractionDigits: 2,
      }),
    });
  }
  return m.overview_calendar_tokens_year({ total: formatNumber(total) });
}

function calendarDateLabel(dateKey) {
  const date = new Date(String(dateKey || "") + "T00:00:00Z");
  if (Number.isNaN(date.getTime())) return String(dateKey || "");
  return formatDate(date, {
    day: "numeric",
    month: "short",
    year: "numeric",
    timeZone: "UTC",
  });
}

export function calendarTooltipText(day, mode) {
  if (!day || day.empty) return "";
  const date = calendarDateLabel(day.dateStr);
  if (mode === "costs") {
    return m.overview_calendar_cost_on_date({
      total: formatNumber(day.value || 0, {
        minimumFractionDigits: 4,
        maximumFractionDigits: 4,
      }),
      date,
    });
  }
  return m.overview_calendar_tokens_on_date({
    total: formatNumber(day.value || 0),
    date,
  });
}
