// Pure-logic tests for the budgets page helpers, ported from the legacy
// internal/admin/dashboard/static/js/modules/budgets.test.cjs (page portion;
// the budget-settings cases belong to the settings page).
import test from "node:test";
import assert from "node:assert/strict";

import {
  budgetAlertThresholds,
  budgetAlertThresholdsInput,
  budgetAlertThresholdsLabel,
  budgetAmountLabel,
  budgetBilledOnProviderCost,
  budgetCostBasis,
  budgetCostBasisOptions,
  budgetDeleteBody,
  budgetInputSubject,
  budgetInputUserPath,
  budgetKey,
  budgetOverrideDialogMessage,
  budgetPeriodBarClass,
  budgetPeriodClass,
  budgetPeriodDurationLabel,
  budgetPeriodFromSeconds,
  budgetPeriodIcon,
  budgetPeriodLabel,
  budgetPeriodTrackClass,
  budgetProjectedOver,
  budgetProjectedSpend,
  budgetPutBody,
  budgetResetOneBody,
  budgetScope,
  budgetScopeLabel,
  budgetScopeOptions,
  budgetScopeValueClass,
  budgetSourceTitle,
  budgetSubject,
  budgetSubjectFieldLabel,
  budgetSubjectPlaceholder,
  budgetUserPathValidationError,
  buildBudgetFormPayload,
  defaultBudgetForm,
  filterAndSortBudgets,
  findExistingBudget,
  normalizeBudgetAlerts,
  normalizeBudgetListPayload,
  parseBudgetAlertThresholds,
  normalizeBudgetUserPath,
  syncBudgetScope,
} from "../src/pages/budgets/budgets-helpers.js";
import { Calendar, CalendarDays, Clock, Settings2, Sun } from "lucide";

test("buildBudgetFormPayload normalizes user path and standard periods", () => {
  const { payload, error } = buildBudgetFormPayload({
    scope: "user_path",
    subject: "team/alpha",
    period: "weekly",
    period_seconds: 0,
    amount: "12.3456",
    source: "",
  });

  assert.equal(error, "");
  assert.equal(
    JSON.stringify(payload),
    JSON.stringify({
      scope: "user_path",
      subject: "/team/alpha",
      period_seconds: 604800,
      amount: 12.3456,
      per_child: false,
      cost_basis: "provider",
      alert_thresholds: [],
      source: "manual",
    }),
  );
});

test("buildBudgetFormPayload keeps a label subject verbatim", () => {
  const { payload, error } = buildBudgetFormPayload({
    scope: "label",
    subject: "  Mobile-App-iOS  ",
    period: "monthly",
    amount: "500",
    source: "manual",
  });

  assert.equal(error, "");
  // Only surrounding whitespace is trimmed: labels are matched exactly, so the
  // casing must survive and no leading slash may be added.
  assert.equal(payload.scope, "label");
  assert.equal(payload.subject, "Mobile-App-iOS");

  const blank = buildBudgetFormPayload({
    scope: "label",
    subject: "   ",
    period: "daily",
    amount: "5",
  });
  assert.equal(blank.payload, null);
  assert.equal(blank.error, "Label is required.");
});

test("buildBudgetFormPayload lowercases a provider subject and rejects qualified names", () => {
  const { payload, error } = buildBudgetFormPayload({
    scope: "provider",
    subject: " OpenAI-Prod ",
    period: "daily",
    amount: "100",
  });
  assert.equal(error, "");
  assert.equal(payload.scope, "provider");
  assert.equal(payload.subject, "openai-prod");
  assert.equal(payload.per_child, false);

  const blank = buildBudgetFormPayload({
    scope: "provider",
    subject: "  ",
    period: "daily",
    amount: "100",
  });
  assert.equal(blank.payload, null);
  assert.equal(blank.error, "Provider name is required.");

  const qualified = buildBudgetFormPayload({
    scope: "provider",
    subject: "openai/gpt-4o",
    period: "daily",
    amount: "100",
  });
  assert.equal(qualified.payload, null);
  assert.equal(
    qualified.error,
    "Provider name must not contain slashes or spaces.",
  );
});

test("budget scope metadata drives the selector and subject field", () => {
  assert.deepEqual(budgetScopeOptions(), [
    { value: "user_path", label: "User path" },
    { value: "label", label: "Label" },
    { value: "provider", label: "Provider" },
  ]);
  assert.equal(budgetScopeLabel({ scope: "label" }), "label");
  // A budget without an explicit scope predates label budgets: treat it as a
  // user-path budget, and read its subject from the legacy user_path field.
  assert.equal(budgetScope({}), "user_path");
  assert.equal(budgetSubject({ user_path: "/team" }), "/team");
  assert.equal(budgetSubject({ scope: "label", subject: "iOS" }), "iOS");
  assert.equal(budgetSubjectFieldLabel({ scope: "label" }), "Label");
  assert.equal(budgetSubjectPlaceholder({ scope: "user_path" }), "/team/alpha");
  assert.equal(budgetScopeLabel({ scope: "provider" }), "provider");
  assert.equal(budgetSubjectFieldLabel({ scope: "provider" }), "Provider Name");
});

test("budgetScopeValueClass picks the scope modifier for the shared subject style", () => {
  assert.equal(
    budgetScopeValueClass({ scope: "label", subject: "iOS" }),
    "budget-label",
  );
  assert.equal(
    budgetScopeValueClass({ scope: "user_path", subject: "/team" }),
    "budget-user-path",
  );
  // A row predating scopes still styles as a user path.
  assert.equal(
    budgetScopeValueClass({ user_path: "/team" }),
    "budget-user-path",
  );
});

test("syncBudgetScope resets the subject so a path is never sent as a label", () => {
  const form = { scope: "label", subject: "/team", per_child: true };
  syncBudgetScope(form);
  assert.equal(form.subject, "");
  assert.equal(form.per_child, false);

  form.scope = "user_path";
  syncBudgetScope(form);
  assert.equal(form.subject, "/");
});

test("buildBudgetFormPayload rejects invalid amounts and custom seconds", () => {
  const emptyAmount = buildBudgetFormPayload({
    ...defaultBudgetForm(),
    amount: "",
  });
  assert.equal(emptyAmount.payload, null);
  assert.equal(emptyAmount.error, "Amount must be greater than 0.");

  const badSeconds = buildBudgetFormPayload({
    scope: "user_path",
    subject: "/team",
    period: "custom",
    period_seconds: 0,
    amount: "5",
    source: "manual",
  });
  assert.equal(badSeconds.payload, null);
  assert.equal(badSeconds.error, "Period seconds must be greater than 0.");

  const badPath = buildBudgetFormPayload({
    ...defaultBudgetForm(),
    subject: "/team/../oops",
    amount: "5",
  });
  assert.equal(badPath.payload, null);
  assert.equal(badPath.error, 'User path cannot contain "." or ".." segments.');
});

test("user path validation and normalization mirror the legacy rules", () => {
  assert.equal(budgetUserPathValidationError(""), "User path is required.");
  assert.equal(
    budgetUserPathValidationError("/a/:b"),
    'User path cannot contain ":" segments.',
  );
  assert.equal(budgetUserPathValidationError("/team/alpha"), "");
  assert.equal(normalizeBudgetUserPath("team//alpha/"), "/team/alpha");
  assert.equal(normalizeBudgetUserPath("/"), "/");
});

test("budgetInputUserPath keeps the form input controlled with a leading slash", () => {
  assert.equal(defaultBudgetForm().subject, "/");
  assert.equal(budgetInputUserPath("team/alpha"), "/team/alpha");
  assert.equal(budgetInputUserPath("/platform/service"), "/platform/service");
  assert.equal(budgetInputUserPath(""), "/");
});

test("budgetInputSubject prepends a slash only for user_path and leaves label and provider verbatim", () => {
  assert.equal(budgetInputSubject("user_path", "team/alpha"), "/team/alpha");
  assert.equal(budgetInputSubject("", "team/alpha"), "/team/alpha");
  assert.equal(budgetInputSubject("label", "Mobile-App-iOS"), "Mobile-App-iOS");
  assert.equal(budgetInputSubject("label", null), "");
  assert.equal(budgetInputSubject("provider", "openai"), "openai");
  assert.equal(budgetInputSubject("provider", ""), "");
  assert.equal(budgetInputSubject("provider", null), "");

  const form = { ...defaultBudgetForm(), scope: "provider", amount: "100" };
  syncBudgetScope(form);
  form.subject = budgetInputSubject(form.scope, "OpenAI");
  assert.equal(form.subject, "OpenAI");
  const { payload, error } = buildBudgetFormPayload(form);
  assert.equal(error, "");
  assert.equal(payload.scope, "provider");
  assert.equal(payload.subject, "openai");
});

test("budgetAmountLabel uses the data placeholder for invalid amounts", () => {
  assert.equal(budgetAmountLabel(null), "---");
  assert.equal(budgetAmountLabel(undefined), "---");
  assert.equal(budgetAmountLabel("abc"), "---");
  assert.equal(budgetAmountLabel(10), "$10.00");
});

test("normalizeBudgetListPayload reads budget rows from the list envelope", () => {
  const rows = [{ user_path: "/team", period_seconds: 86400, amount: 10 }];
  assert.deepEqual(normalizeBudgetListPayload({ budgets: rows }), rows);
  assert.deepEqual(normalizeBudgetListPayload(rows), rows);
  assert.deepEqual(normalizeBudgetListPayload(null), []);
  assert.deepEqual(normalizeBudgetListPayload({}), []);
});

test("findExistingBudget matches on the scope + subject + period key", () => {
  const budgets = [
    { scope: "user_path", subject: "/team", period_seconds: 86400, amount: 10 },
    { scope: "user_path", subject: "/team", period_seconds: 3600, amount: 2 },
    { scope: "label", subject: "/team", period_seconds: 86400, amount: 7 },
  ];
  const payload = {
    scope: "user_path",
    subject: "/team",
    period_seconds: 86400,
    amount: 12.5,
  };

  assert.equal(budgetKey(payload), "user_path:/team:86400");
  assert.equal(findExistingBudget(budgets, payload), budgets[0]);
  // Same subject spelling, different scope: a distinct budget.
  assert.equal(
    findExistingBudget(budgets, {
      scope: "label",
      subject: "/team",
      period_seconds: 86400,
    }),
    budgets[2],
  );
  assert.equal(
    findExistingBudget(budgets, {
      scope: "user_path",
      subject: "/other",
      period_seconds: 86400,
    }),
    null,
  );
});

test("budgetOverrideDialogMessage describes the override", () => {
  const existing = {
    user_path: "/team",
    period_seconds: 86400,
    amount: 10,
    period_label: "daily",
  };
  const payload = {
    user_path: "/team",
    period_seconds: 86400,
    amount: 12.5,
    source: "manual",
  };
  const message = budgetOverrideDialogMessage(payload, existing);

  assert.match(message, /A budget for "\/team Daily" already exists/);
  assert.match(message, /override the current \$10\.00 limit with \$12\.50/);
});

test("filterAndSortBudgets filters by user path or period and applies selected sorting", () => {
  const budgets = [
    { user_path: "/team/beta", period_seconds: 604800, period_label: "weekly" },
    { user_path: "/team/alpha", period_seconds: 86400, period_label: "daily" },
    {
      user_path: "/platform",
      period_seconds: 2592000,
      period_label: "monthly",
    },
    {
      user_path: "/team/alpha",
      period_seconds: 2592000,
      period_label: "monthly",
    },
    {
      user_path: "/experiments",
      period_seconds: 777777,
      period_label: "777777s",
    },
  ];

  assert.equal(
    JSON.stringify(filterAndSortBudgets(budgets, "TEAM/A", "user_path")),
    JSON.stringify([
      {
        user_path: "/team/alpha",
        period_seconds: 2592000,
        period_label: "monthly",
      },
      {
        user_path: "/team/alpha",
        period_seconds: 86400,
        period_label: "daily",
      },
    ]),
  );

  assert.equal(
    JSON.stringify(filterAndSortBudgets(budgets, "weekly", "user_path")),
    JSON.stringify([
      {
        user_path: "/team/beta",
        period_seconds: 604800,
        period_label: "weekly",
      },
    ]),
  );

  assert.equal(
    JSON.stringify(filterAndSortBudgets(budgets, "custom", "user_path")),
    JSON.stringify([
      {
        user_path: "/experiments",
        period_seconds: 777777,
        period_label: "777777s",
      },
    ]),
  );

  assert.equal(
    JSON.stringify(filterAndSortBudgets(budgets, "", "user_path")),
    JSON.stringify([
      {
        user_path: "/experiments",
        period_seconds: 777777,
        period_label: "777777s",
      },
      {
        user_path: "/platform",
        period_seconds: 2592000,
        period_label: "monthly",
      },
      {
        user_path: "/team/alpha",
        period_seconds: 2592000,
        period_label: "monthly",
      },
      {
        user_path: "/team/alpha",
        period_seconds: 86400,
        period_label: "daily",
      },
      {
        user_path: "/team/beta",
        period_seconds: 604800,
        period_label: "weekly",
      },
    ]),
  );

  assert.equal(
    JSON.stringify(filterAndSortBudgets(budgets, "", "period")),
    JSON.stringify([
      {
        user_path: "/platform",
        period_seconds: 2592000,
        period_label: "monthly",
      },
      {
        user_path: "/team/alpha",
        period_seconds: 2592000,
        period_label: "monthly",
      },
      {
        user_path: "/experiments",
        period_seconds: 777777,
        period_label: "777777s",
      },
      {
        user_path: "/team/beta",
        period_seconds: 604800,
        period_label: "weekly",
      },
      {
        user_path: "/team/alpha",
        period_seconds: 86400,
        period_label: "daily",
      },
    ]),
  );
});

test("filterAndSortBudgets groups user-path budgets before label budgets", () => {
  const budgets = [
    { scope: "label", subject: "iOS", period_seconds: 86400 },
    { scope: "user_path", subject: "/team", period_seconds: 86400 },
  ];

  assert.deepEqual(
    filterAndSortBudgets(budgets, "", "subject").map((item) => item.subject),
    ["/team", "iOS"],
  );
  // The scope chip is searchable alongside the subject.
  assert.deepEqual(
    filterAndSortBudgets(budgets, "label", "subject").map(
      (item) => item.subject,
    ),
    ["iOS"],
  );
});

test("budgetSourceTitle explains manual and config sources", () => {
  assert.equal(
    budgetSourceTitle({ source: "manual" }),
    "Created from the dashboard.",
  );
  assert.equal(
    budgetSourceTitle({ source: "config" }),
    "Loaded from configuration.",
  );
  assert.equal(
    budgetSourceTitle({ source: "import" }),
    "Budget source: import",
  );
});

test("budget period label, classes, icon, and duration distinguish standard and custom periods", () => {
  const matrix = [
    [3600, "Hourly", "hourly", Clock, "1 hour"],
    [86400, "Daily", "daily", Sun, "1 day"],
    [604800, "Weekly", "weekly", CalendarDays, "1 week"],
    [2592000, "Monthly", "monthly", Calendar, "1 month"],
  ];
  for (const [seconds, label, suffix, icon, duration] of matrix) {
    const item = { period_seconds: seconds };
    assert.equal(budgetPeriodLabel(item), label);
    assert.equal(budgetPeriodClass(item), "budget-period-label-" + suffix);
    assert.equal(
      budgetPeriodBarClass(item),
      "budget-bar-fill-period-" + suffix,
    );
    assert.equal(
      budgetPeriodTrackClass(item),
      "budget-bar-track-period-" + suffix,
    );
    assert.equal(budgetPeriodIcon(item), icon);
    assert.equal(budgetPeriodDurationLabel(item), duration);
  }

  assert.equal(
    budgetPeriodLabel({ period_seconds: 7200, period_label: "7200s" }),
    "Custom 7200s",
  );
  assert.equal(
    budgetPeriodClass({ period_seconds: 7200 }),
    "budget-period-label-custom",
  );
  assert.equal(
    budgetPeriodBarClass({ period_seconds: 7200 }),
    "budget-bar-fill-period-custom",
  );
  assert.equal(
    budgetPeriodTrackClass({ period_seconds: 7200 }),
    "budget-bar-track-period-custom",
  );
  assert.equal(budgetPeriodIcon({ period_seconds: 7200 }), Settings2);
  assert.equal(
    budgetPeriodDurationLabel({ period_seconds: 7200 }),
    "7200 seconds",
  );
  assert.equal(budgetPeriodDurationLabel({ period_seconds: 1 }), "1 second");
  assert.equal(budgetPeriodFromSeconds(7200), "custom");
});

test("request bodies keep the exact /admin/budgets payload shapes", () => {
  const item = { scope: "user_path", subject: "/team", period_seconds: 86400 };
  assert.equal(
    JSON.stringify(budgetPutBody({ ...item, amount: 12.5 })),
    JSON.stringify({
      scope: "user_path",
      subject: "/team",
      budget_key: { period_seconds: 86400 },
      amount: 12.5,
      per_child: false,
      cost_basis: "provider",
      alert_thresholds: [],
    }),
  );
  assert.equal(
    JSON.stringify(budgetDeleteBody(item)),
    JSON.stringify({
      scope: "user_path",
      subject: "/team",
      budget_key: { period_seconds: 86400 },
    }),
  );
  assert.equal(
    JSON.stringify(budgetResetOneBody(item)),
    JSON.stringify({
      scope: "user_path",
      subject: "/team",
      period_seconds: 86400,
    }),
  );
  assert.equal(
    JSON.stringify(
      budgetPutBody({
        scope: "label",
        subject: "iOS",
        period_seconds: 86400,
        amount: 5,
      }),
    ),
    JSON.stringify({
      scope: "label",
      subject: "iOS",
      budget_key: { period_seconds: 86400 },
      amount: 5,
      per_child: false,
      cost_basis: "provider",
      alert_thresholds: [],
    }),
  );
});

test("per-child budgets are sent only for user-path scopes", () => {
  const userPath = buildBudgetFormPayload({
    ...defaultBudgetForm(),
    subject: "/users",
    amount: "10",
    per_child: true,
  });
  assert.equal(userPath.payload.per_child, true);
  assert.equal(budgetPutBody(userPath.payload).per_child, true);

  const label = buildBudgetFormPayload({
    ...defaultBudgetForm(),
    scope: "label",
    subject: "prod",
    amount: "10",
    per_child: true,
  });
  assert.equal(label.payload.per_child, false);
});

test("cost basis defaults to provider and round-trips billed", () => {
  assert.equal(budgetCostBasis({}), "provider");
  assert.equal(budgetCostBasis({ cost_basis: "provider" }), "provider");
  assert.equal(budgetCostBasis({ cost_basis: "unknown" }), "provider");
  assert.equal(budgetCostBasis({ cost_basis: "billed" }), "billed");
  assert.deepEqual(
    budgetCostBasisOptions().map((option) => option.value),
    ["provider", "billed"],
  );

  assert.equal(defaultBudgetForm().cost_basis, "provider");
  const billed = buildBudgetFormPayload({
    ...defaultBudgetForm(),
    scope: "label",
    subject: "acme",
    amount: "50",
    cost_basis: "billed",
  });
  assert.equal(billed.error, "");
  assert.equal(billed.payload.cost_basis, "billed");
  assert.equal(budgetPutBody(billed.payload).cost_basis, "billed");
});

test("filterAndSortBudgets finds billed budgets by their badge", () => {
  const budgets = [
    {
      scope: "label",
      subject: "acme",
      period_seconds: 86400,
      cost_basis: "billed",
    },
    {
      scope: "label",
      subject: "beta",
      period_seconds: 86400,
      cost_basis: "provider",
    },
  ];
  const filtered = filterAndSortBudgets(budgets, "billed", "subject");
  assert.deepEqual(
    filtered.map((item) => item.subject),
    ["acme"],
  );
});

test("budgetBilledOnProviderCost flags billed budgets enforced on provider cost", () => {
  assert.equal(
    budgetBilledOnProviderCost({
      cost_basis: "billed",
      enforced_cost_basis: "provider",
    }),
    true,
  );
  assert.equal(
    budgetBilledOnProviderCost({
      cost_basis: "billed",
      enforced_cost_basis: "billed",
    }),
    false,
  );
  assert.equal(budgetBilledOnProviderCost({ cost_basis: "billed" }), false);
  assert.equal(
    budgetBilledOnProviderCost({
      cost_basis: "provider",
      enforced_cost_basis: "provider",
    }),
    false,
  );
});

test("the billed on provider cost badge is searchable", () => {
  const budgets = [
    {
      scope: "label",
      subject: "acme",
      period_seconds: 86400,
      cost_basis: "billed",
      enforced_cost_basis: "provider",
    },
    {
      scope: "label",
      subject: "beta",
      period_seconds: 86400,
      cost_basis: "billed",
      enforced_cost_basis: "billed",
    },
  ];
  const found = filterAndSortBudgets(budgets, "on provider cost");
  assert.deepEqual(
    found.map((item) => item.subject),
    ["acme"],
  );
});

test("parseBudgetAlertThresholds reads percentages and rejects anything else", () => {
  const cases = [
    { input: "", want: [] },
    { input: "   ", want: [] },
    { input: undefined, want: [] },
    { input: "80", want: [80] },
    { input: "90, 50,90", want: [50, 90] },
    { input: "50% 80%; 100", want: [50, 80, 100] },
    { input: "1,100", want: [1, 100] },
    { input: "0", want: null },
    { input: "101", want: null },
    { input: "-5", want: null },
    { input: "80.5", want: null },
    { input: "high", want: null },
    { input: "%", want: null },
    { input: "80, %", want: null },
  ];
  for (const { input, want } of cases) {
    assert.deepEqual(parseBudgetAlertThresholds(input), want, String(input));
  }
});

test("the editor form sends its alert thresholds and refuses invalid ones", () => {
  const form = {
    ...defaultBudgetForm(),
    subject: "/team",
    amount: "10",
    alert_thresholds: "90, 50",
  };
  const { payload, error } = buildBudgetFormPayload(form);
  assert.equal(error, "");
  assert.deepEqual(payload.alert_thresholds, [50, 90]);
  assert.deepEqual(budgetPutBody(payload).alert_thresholds, [50, 90]);

  const invalid = buildBudgetFormPayload({ ...form, alert_thresholds: "150" });
  assert.equal(invalid.payload, null);
  assert.equal(
    invalid.error,
    "Alert thresholds must be whole numbers from 1 to 100, separated by commas.",
  );

  assert.equal(defaultBudgetForm().alert_thresholds, "");
  assert.equal(budgetAlertThresholdsInput({ alert_thresholds: [50, 90] }), "50, 90");
  assert.equal(budgetAlertThresholdsInput({}), "");
});

test("a budget's alert thresholds fall back to the deployment defaults", () => {
  const alerts = normalizeBudgetAlerts({
    budgets: [],
    alerts: { enabled: true, default_thresholds: [80, 100] },
  });
  assert.deepEqual(alerts, { enabled: true, default_thresholds: [80, 100] });
  assert.deepEqual(budgetAlertThresholds({}, alerts), [80, 100]);
  assert.deepEqual(budgetAlertThresholds({ alert_thresholds: [] }, alerts), [80, 100]);
  assert.deepEqual(budgetAlertThresholds({ alert_thresholds: [50] }, alerts), [50]);
  assert.equal(budgetAlertThresholdsLabel([80, 100]), "80%, 100%");
  assert.equal(budgetAlertThresholdsLabel([]), "");

  // A gateway that predates alerts sends no alerts object.
  for (const payload of [null, [], { budgets: [] }]) {
    assert.deepEqual(normalizeBudgetAlerts(payload), {
      enabled: false,
      default_thresholds: [],
    });
  }
  assert.deepEqual(budgetAlertThresholds({}, normalizeBudgetAlerts(null)), []);
});

test("the projection is shown only when the gateway sends one", () => {
  assert.equal(budgetProjectedSpend({ amount: 10 }), null);
  assert.equal(budgetProjectedSpend({ amount: 10, projected_spend: null }), null);
  assert.equal(budgetProjectedSpend({ amount: 10, projected_spend: "n/a" }), null);
  // Nothing spent: a projection of zero says nothing.
  assert.equal(budgetProjectedSpend({ amount: 10, projected_spend: 0 }), null);
  assert.equal(budgetProjectedSpend({ amount: 10, projected_spend: 12.5 }), 12.5);

  assert.equal(budgetProjectedOver({ amount: 10, projected_spend: 12.5 }), true);
  assert.equal(budgetProjectedOver({ amount: 10, projected_spend: 10 }), false);
  assert.equal(budgetProjectedOver({ amount: 10, projected_spend: 4 }), false);
  assert.equal(budgetProjectedOver({ amount: 10 }), false);
});
