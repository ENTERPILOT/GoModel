// Pure-logic tests for the Providers (provider credentials) page.
// Networking/dialog flows live in the Svelte state module and are not
// re-tested here.
import test from "node:test";
import assert from "node:assert/strict";
import { overwriteGetLocale } from "../src/lib/paraglide/runtime.js";

import {
  defaultProviderCredentialForm,
  filterProviderCredentials,
  providerCredentialTypeLabel,
  providerCredentialTypeOptions,
  providerCredentialSchema,
  providerCredentialFormFields,
  providerCredentialFieldMeta,
  providerCredentialAuthLabel,
  providerCredentialModelsLabel,
  providerCredentialKeysToRows,
  providerCredentialKeyRowsToArray,
  suggestProviderCredentialName,
  providerCredentialRowToForm,
  providerCredentialProxyPerKey,
  switchProviderCredentialProxyMode,
  resetProviderCredentialFields,
  validateProviderCredentialForm,
  buildProviderCredentialPayload,
  providerRowNonBillable,
  providerRowsHaveActions,
} from "../src/pages/providers-config/providersConfigLogic.js";

// Schemas shaped like GET /admin/provider-credentials/types serves them.
const OPENAI_SCHEMA = {
  type: "openai",
  default_base_url: "https://api.openai.com/v1",
  fields: [
    { name: "api_keys", required: true, advanced: false },
    { name: "base_url", required: false, advanced: true },
    { name: "session_sticky_keys", required: false, advanced: true },
    { name: "models", required: false, advanced: true },
  ],
};

const AZURE_SCHEMA = {
  type: "azure",
  fields: [
    { name: "api_keys", required: true, advanced: false },
    { name: "base_url", required: true, advanced: false },
    { name: "api_version", required: false, advanced: false },
    { name: "session_sticky_keys", required: false, advanced: true },
    { name: "models", required: false, advanced: true },
  ],
};

const VERTEX_SCHEMA = {
  type: "vertex",
  fields: [
    { name: "auth_type", required: false, advanced: false, options: ["gcp_adc", "gcp_service_account"] },
    { name: "vertex_project", required: false, advanced: false },
    { name: "vertex_location", required: false, advanced: false },
    { name: "service_account_json", required: false, advanced: false },
    { name: "base_url", required: false, advanced: true },
    { name: "models", required: false, advanced: true },
  ],
};

const SCHEMAS = [OPENAI_SCHEMA, AZURE_SCHEMA, VERTEX_SCHEMA];

test("buildProviderCredentialPayload sends a normalized PUT payload on create", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: " my-openai ",
    type: "openai",
    api_keys: [{ value: " sk-live-123 " }],
    base_url: " https://api.openai.com/v1 ",
    models: [{ value: " gpt-4o" }, { value: "" }, { value: "gpt-4o-mini, gpt-4o " }],
    enabled: true,
  };

  assert.deepEqual(validateProviderCredentialForm(form, "create", [], OPENAI_SCHEMA), {});
  const body = buildProviderCredentialPayload(form, OPENAI_SCHEMA);

  assert.equal(body.name, "my-openai");
  assert.equal(body.type, "openai");
  // API key values must be sent verbatim (no trimming): the server preserves
  // stored keys at positions holding an untouched "***********" mask.
  assert.deepEqual(body.api_keys, [" sk-live-123 "]);
  assert.equal(body.base_url, "https://api.openai.com/v1");
  assert.equal(body.session_sticky_keys, true);
  assert.deepEqual(body.models, ["gpt-4o", "gpt-4o-mini"]);
  assert.equal(body.enabled, true);
});

test("the payload carries the fields the provider type accepts", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    api_keys: [{ value: "sk-live-123" }],
  };

  assert.deepEqual(Object.keys(buildProviderCredentialPayload(form, OPENAI_SCHEMA)).sort(), [
    "api_keys",
    "base_url",
    "enabled",
    "models",
    "name",
    "session_sticky_keys",
    "type",
  ]);
});

// PUT replaces the whole row, so a value the form never showed would be
// dropped — and a field missing from a schema by mistake is exactly the one
// whose loss would go unnoticed.
test("a stored value the form does not render is sent back, not dropped", () => {
  const form = {
    ...providerCredentialRowToForm({
      name: "my-openai",
      type: "openai",
      api_keys: ["***********"],
      api_version: "2024-10-01-preview",
    }),
  };

  const body = buildProviderCredentialPayload(form, OPENAI_SCHEMA);
  assert.equal(body.api_version, "2024-10-01-preview");
  // Empty non-schema fields stay out of the payload.
  assert.equal("vertex_project" in body, false);
});

// Switching type in the create form must not leave the abandoned type's
// values behind: the payload echoes back unrendered values, so they would
// reach the gateway with nothing on screen to explain them.
test("changing type drops the values the new type does not render", () => {
  const typedForGemini = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
    vertex_project: "left-over",
    service_account_json: '{"type":"service_account"}',
    models: [{ value: "gpt-4o" }],
  };

  const form = resetProviderCredentialFields(
    typedForGemini,
    providerCredentialFormFields(OPENAI_SCHEMA),
  );

  assert.equal(form.vertex_project, "");
  assert.equal(form.service_account_json, "");
  // Identity and the fields OpenAI does render survive.
  assert.equal(form.name, "my-openai");
  assert.equal(form.type, "openai");
  assert.deepEqual(form.models, [{ value: "gpt-4o" }]);
  assert.deepEqual(form.api_keys, [{ value: "sk-live" }]);
  assert.equal("vertex_project" in buildProviderCredentialPayload(form, OPENAI_SCHEMA), false);
});

test("an unavailable schema falls back to sending every field", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    vertex_project: "my-project",
  };

  const body = buildProviderCredentialPayload(form, null);
  assert.equal(body.vertex_project, "my-project");
  assert.equal(body.api_version, "");
  assert.equal("session_sticky_keys" in body, false);
});

test("an empty schema does not advertise session-sticky keys", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
  };

  for (const schema of [{ type: "openai", fields: [] }, { type: "openai" }]) {
    const body = buildProviderCredentialPayload(form, schema);
    assert.equal("session_sticky_keys" in body, false);
  }
});

test("payload preserves untouched masked API key positions on edit", () => {
  const existing = {
    name: "my-openai",
    type: "openai",
    api_keys: ["***********", "***********"],
    base_url: "https://api.openai.com/v1",
    models: ["gpt-4o"],
    enabled: true,
    managed: false,
  };

  const form = providerCredentialRowToForm(existing);
  // Untouched: both rows stay masked. Only a newly added third key is real.
  form.api_keys.push({ value: "sk-new-key" });

  const body = buildProviderCredentialPayload(form, OPENAI_SCHEMA);
  assert.deepEqual(body.api_keys, ["***********", "***********", "sk-new-key"]);
  assert.equal(body.name, "my-openai");
});

test("payload keeps each remaining stored key's mask after a middle key is removed", () => {
  const form = providerCredentialRowToForm({
    name: "my-openai",
    type: "openai",
    api_keys: ["***********#1", "***********#2", "***********#3"],
  });
  form.api_keys.splice(1, 1);

  const body = buildProviderCredentialPayload(form, OPENAI_SCHEMA);
  assert.deepEqual(body.api_keys, ["***********#1", "***********#3"]);
});

test("a proxy_url list puts each proxy on its key row, where it follows the key when a row is removed", () => {
  const schema = {
    type: "groq",
    fields: [
      { name: "api_keys", required: true, advanced: false },
      { name: "proxy_url", required: false, advanced: true },
    ],
  };
  const form = providerCredentialRowToForm({
    name: "groq",
    type: "groq",
    api_keys: ["***********#1", "***********#2", "***********#3"],
    proxy_url: [null, "socks5://user:xxxxx@10.0.0.2:1080", "http://egress-c:3128"],
  });
  assert.equal(form.proxy_per_key, true);
  assert.equal(form.proxy_url, "");
  assert.equal(form.api_keys[1].proxy, "socks5://user:xxxxx@10.0.0.2:1080");

  form.api_keys.splice(0, 1);
  form.api_keys[1].proxy = "  ";
  const body = buildProviderCredentialPayload(form, schema);

  assert.deepEqual(body.api_keys, ["***********#2", "***********#3"]);
  assert.deepEqual(body.proxy_url, ["socks5://user:xxxxx@10.0.0.2:1080"]);

  // Key rows without any proxy clear it, as an empty field does.
  form.api_keys[0].proxy = "";
  assert.equal(buildProviderCredentialPayload(form, schema).proxy_url, "");
});

test("one proxy_url is sent as a string, also for a provider with several keys", () => {
  const form = providerCredentialRowToForm({
    name: "my-openai",
    type: "openai",
    api_keys: ["***********#1", "***********#2"],
    proxy_url: "http://user:xxxxx@egress:3128",
  });
  assert.equal(form.proxy_per_key, false);
  assert.equal(buildProviderCredentialPayload(form, OPENAI_SCHEMA).proxy_url, "http://user:xxxxx@egress:3128");

  // A provider without key rows has no rows to hold a proxy per key.
  const keyless = { ...defaultProviderCredentialForm(), proxy_url: "http://egress:3128", proxy_per_key: true };
  assert.equal(providerCredentialProxyPerKey(keyless), false);
  assert.equal(buildProviderCredentialPayload(keyless, OPENAI_SCHEMA).proxy_url, "http://egress:3128");
});

test("switching the proxy between one and one per key carries the entered proxy over", () => {
  const one = providerCredentialRowToForm({
    name: "my-openai",
    type: "openai",
    api_keys: ["***********#1", "***********#2"],
    proxy_url: "http://user:xxxxx@egress:3128",
  });

  const perKey = switchProviderCredentialProxyMode(one, true);
  assert.deepEqual(buildProviderCredentialPayload(perKey, OPENAI_SCHEMA).proxy_url, [
    "http://user:xxxxx@egress:3128",
    "http://user:xxxxx@egress:3128",
  ]);
  assert.equal(one.api_keys[0].proxy, "", "the form switched from is left as it was");

  // Proxies already on the rows are kept rather than overwritten.
  perKey.api_keys[1].proxy = "socks5://10.0.0.2:1080";
  const back = switchProviderCredentialProxyMode(perKey, false);
  assert.equal(buildProviderCredentialPayload(back, OPENAI_SCHEMA).proxy_url, "http://user:xxxxx@egress:3128");
  assert.equal(switchProviderCredentialProxyMode(back, true).api_keys[1].proxy, "socks5://10.0.0.2:1080");

  // With no proxy for the provider yet, it takes the first a key row has.
  const fromRows = switchProviderCredentialProxyMode({ ...perKey, proxy_url: "" }, false);
  assert.equal(fromRows.proxy_url, "http://user:xxxxx@egress:3128");
});

test("service_account_json is sent verbatim while other fields are trimmed", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "vertex",
    type: "vertex",
    service_account_json: '  {"type": "service_account"}\n',
    vertex_project: " my-project ",
  };

  const body = buildProviderCredentialPayload(form, VERTEX_SCHEMA);
  assert.equal(body.service_account_json, '  {"type": "service_account"}\n');
  assert.equal(body.vertex_project, "my-project");
  assert.equal("session_sticky_keys" in body, false);
});

test("providerCredentialFormFields splits a schema into primary and advanced", () => {
  const { primary, advanced } = providerCredentialFormFields(OPENAI_SCHEMA);

  assert.deepEqual(primary.map((field) => field.name), ["api_keys"]);
  assert.deepEqual(advanced.map((field) => field.name), [
    "base_url",
    "session_sticky_keys",
    "models",
  ]);
  assert.equal(primary[0].required, true);
  assert.equal(primary[0].label, "API Keys");
  assert.equal(primary[0].control, "keys");
  assert.equal(advanced[1].control, "checkbox");
});

test("model_filter editor round-trips pattern lists and price cap", () => {
  const schema = {
    ...OPENAI_SCHEMA,
    fields: [...OPENAI_SCHEMA.fields, { name: "model_filter", required: false, advanced: true }],
  };
  const form = providerCredentialRowToForm({
    model_filter: {
      include: ["*:free", "qwen/*"],
      exclude: ["*-preview:free"],
      max_price_per_mtok: 0,
    },
  });
  assert.deepEqual(form.model_filter, {
    include: "*:free\nqwen/*",
    exclude: "*-preview:free",
    max_price_per_mtok: "0",
  });
  const body = buildProviderCredentialPayload({
    ...defaultProviderCredentialForm(),
    name: "router",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
    model_filter: { include: "*:free\nqwen/*,comma", exclude: "*-preview:free", max_price_per_mtok: 0 },
  }, schema);
  assert.deepEqual(body.model_filter, {
    include: ["*:free", "qwen/*,comma"],
    exclude: ["*-preview:free"],
    max_price_per_mtok: 0,
  });
});

test("a schema-less payload omits a stored model_filter so the gateway keeps it", () => {
  const form = providerCredentialRowToForm({
    name: "router",
    type: "openai",
    model_filter: { include: ["*:free"], max_price_per_mtok: 0 },
  });
  const body = buildProviderCredentialPayload({ ...form, api_keys: [{ value: "sk-live" }] }, null);
  // The gateway preserves an omitted filter; sending it to an older gateway
  // that cannot read it would look saved without applying it.
  assert.equal("model_filter" in body, false);
});

test("model_filter rejects invalid price caps", () => {
  const schema = {
    ...OPENAI_SCHEMA,
    fields: [...OPENAI_SCHEMA.fields, { name: "model_filter", required: false, advanced: true }],
  };
  for (const value of ["-1", "NaN", "Infinity", "1e"]) {
    const form = {
      ...defaultProviderCredentialForm(),
      name: "router",
      type: "openai",
      api_keys: [{ value: "sk-live" }],
      model_filter: { include: "", exclude: "", max_price_per_mtok: value },
    };
    assert.ok(validateProviderCredentialForm(form, "create", [], schema).model_filter);
  }
});

test("billable defaults on, maps from the row, and is always sent when advertised", () => {
  assert.equal(defaultProviderCredentialForm().billable, true);
  assert.equal(providerCredentialRowToForm({ billable: false }).billable, false);
  assert.equal(providerCredentialRowToForm({}).billable, true);

  const schema = {
    ...OPENAI_SCHEMA,
    fields: [...OPENAI_SCHEMA.fields, { name: "billable", required: false, advanced: true }],
  };
  const { advanced } = providerCredentialFormFields(schema);
  const billable = advanced.find((field) => field.name === "billable");
  assert.equal(billable.control, "checkbox");
  assert.equal(billable.label, "Billable");

  const form = {
    ...defaultProviderCredentialForm(),
    name: "customer-openai",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
  };
  assert.equal(buildProviderCredentialPayload(form, schema).billable, true);
  form.billable = false;
  assert.equal(buildProviderCredentialPayload(form, schema).billable, false);
  // A gateway that does not advertise the field never receives it.
  assert.equal("billable" in buildProviderCredentialPayload(form, OPENAI_SCHEMA), false);
  assert.equal("billable" in buildProviderCredentialPayload(form, null), false);

  assert.equal(providerRowNonBillable({ billable: false }), true);
  assert.equal(providerRowNonBillable({ billable: true }), false);
  assert.equal(providerRowNonBillable({}), false);
});

test("circuit breaker defaults to inheritance and round-trips as a tri-state", () => {
  assert.equal(defaultProviderCredentialForm().circuit_breaker_enabled, "");
  assert.equal(providerCredentialRowToForm({}).circuit_breaker_enabled, "");
  assert.equal(providerCredentialRowToForm({ circuit_breaker_enabled: null }).circuit_breaker_enabled, "");
  assert.equal(providerCredentialRowToForm({ circuit_breaker_enabled: true }).circuit_breaker_enabled, "true");
  assert.equal(providerCredentialRowToForm({ circuit_breaker_enabled: false }).circuit_breaker_enabled, "false");

  const schema = {
    ...OPENAI_SCHEMA,
    fields: [
      ...OPENAI_SCHEMA.fields,
      { name: "circuit_breaker_enabled", required: false, advanced: true },
    ],
  };
  const { advanced } = providerCredentialFormFields(schema);
  const field = advanced.find((entry) => entry.name === "circuit_breaker_enabled");
  assert.ok(field);
  assert.equal(field.control, "select");
  assert.deepEqual(field.options, ["true", "false"]);
  assert.equal(field.label, "Circuit breaker");
  assert.equal(field.optionLabels.true, "Enabled");
  assert.equal(field.optionLabels.false, "Disabled");
  assert.equal(field.defaultOptionLabel, "Inherit global default");

  const form = {
    ...defaultProviderCredentialForm(),
    name: "flaky",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
  };
  assert.equal(buildProviderCredentialPayload(form, schema).circuit_breaker_enabled, null);
  form.circuit_breaker_enabled = "false";
  assert.equal(buildProviderCredentialPayload(form, schema).circuit_breaker_enabled, false);
  form.circuit_breaker_enabled = "true";
  assert.equal(buildProviderCredentialPayload(form, schema).circuit_breaker_enabled, true);

  // A gateway that does not advertise the field never receives it.
  assert.equal("circuit_breaker_enabled" in buildProviderCredentialPayload(form, OPENAI_SCHEMA), false);
  assert.equal("circuit_breaker_enabled" in buildProviderCredentialPayload(form, null), false);
  assert.equal("model_filter" in buildProviderCredentialPayload(form, null), false);
});

test("session stickiness defaults on and can be disabled", () => {
  assert.equal(defaultProviderCredentialForm().session_sticky_keys, true);
  assert.equal(providerCredentialRowToForm({ session_sticky_keys: false }).session_sticky_keys, false);

  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
    session_sticky_keys: false,
  };
  assert.equal(buildProviderCredentialPayload(form, OPENAI_SCHEMA).session_sticky_keys, false);
});

test("a field with options renders as a select", () => {
  const { primary } = providerCredentialFormFields(VERTEX_SCHEMA);
  const authType = primary.find((field) => field.name === "auth_type");

  assert.equal(authType.control, "select");
  assert.deepEqual(authType.options, ["gcp_adc", "gcp_service_account"]);
  // Vertex authenticates with Google credentials: no API key field at all.
  assert.equal(primary.some((field) => field.name === "api_keys"), false);
});

test("the base URL placeholder shows the provider type's default", () => {
  const { advanced } = providerCredentialFormFields(OPENAI_SCHEMA, OPENAI_SCHEMA.default_base_url);
  const baseURL = advanced.find((field) => field.name === "base_url");

  assert.equal(baseURL.placeholder, "https://api.openai.com/v1");
  assert.equal(baseURL.hint, "Defaults to https://api.openai.com/v1");
});

test("a missing schema falls back to every known field", () => {
  const { primary, advanced } = providerCredentialFormFields(null);
  const names = [...primary, ...advanced].map((field) => field.name);

  assert.equal(names.includes("api_keys"), true);
  assert.equal(names.includes("vertex_project"), true);
  assert.deepEqual(primary.map((field) => field.name), ["api_keys"]);
  // Toggles the payload would not send without a schema are not offered either.
  assert.equal(names.includes("session_sticky_keys"), false);
  assert.equal(names.includes("billable"), false);
  assert.equal(names.includes("circuit_breaker_enabled"), false);
  assert.equal(names.includes("model_filter"), false);
});

test("providerCredentialFieldMeta humanizes a field the dashboard has no copy for", () => {
  assert.equal(providerCredentialFieldMeta("some_new_field").label, "Some New Field");
  assert.equal(providerCredentialFieldMeta("some_new_field").control, "text");
});

test("providerCredentialFieldMeta resolves translations on access", () => {
  overwriteGetLocale(() => "pl");
  try {
    assert.equal(providerCredentialFieldMeta("base_url").label, "Bazowy URL");
  } finally {
    overwriteGetLocale(() => "en");
  }
  assert.equal(providerCredentialFieldMeta("base_url").label, "Base URL");
});

test("providerCredentialSchema finds the selected type", () => {
  assert.equal(providerCredentialSchema(SCHEMAS, "azure"), AZURE_SCHEMA);
  assert.equal(providerCredentialSchema(SCHEMAS, "nope"), null);
  assert.equal(providerCredentialSchema(SCHEMAS, ""), null);
  assert.equal(providerCredentialSchema(null, "azure"), null);
});

test("validation reports each problem against its own field", () => {
  const errors = validateProviderCredentialForm(
    defaultProviderCredentialForm(),
    "create",
    [],
    OPENAI_SCHEMA,
  );

  assert.equal(errors.name, "Name is required.");
  assert.equal(errors.type, "Select a provider type.");
  assert.equal(errors.api_keys, "At least one API key is required for this provider type.");
});

test("a field the type does not require is not demanded", () => {
  // Vertex needs no API key, and its own field rules (project/location vs
  // base URL) are the gateway's call, so a bare form is submittable.
  const form = { ...defaultProviderCredentialForm(), name: "vertex", type: "vertex" };
  assert.deepEqual(validateProviderCredentialForm(form, "create", [], VERTEX_SCHEMA), {});
});

test("a required field of the selected type is demanded", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-azure",
    type: "azure",
    api_keys: [{ value: "sk-azure" }],
  };
  const errors = validateProviderCredentialForm(form, "create", [], AZURE_SCHEMA);

  assert.equal(errors.base_url, "Base URL is required for this provider type.");
});

test("validation rejects blank key rows, bad names, and duplicates", () => {
  const strayRow = validateProviderCredentialForm(
    {
      ...defaultProviderCredentialForm(),
      name: "my-openai",
      type: "openai",
      api_keys: [{ value: "sk-live" }, { value: "   " }],
    },
    "create",
    [],
    OPENAI_SCHEMA,
  );
  assert.equal(strayRow.api_keys, "Remove the empty row instead of leaving a key blank.");

  // A required field left as a single blank row is a missing key, not a
  // stray row: the editor opens one empty row for a type that needs a key.
  const onlyBlank = validateProviderCredentialForm(
    {
      ...defaultProviderCredentialForm(),
      name: "my-openai",
      type: "openai",
      api_keys: [{ value: "   " }],
    },
    "create",
    [],
    OPENAI_SCHEMA,
  );
  assert.equal(onlyBlank.api_keys, "At least one API key is required for this provider type.");

  const slashed = validateProviderCredentialForm(
    { ...defaultProviderCredentialForm(), name: "my/openai", type: "openai" },
    "create",
    [],
    OPENAI_SCHEMA,
  );
  assert.match(slashed.name, /cannot contain/);

  const rows = [{ name: "my-openai" }];
  const duplicate = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
  };
  assert.equal(
    validateProviderCredentialForm(duplicate, "create", rows, OPENAI_SCHEMA).name,
    'Provider "my-openai" already exists.',
  );
  // The same name is expected on edit — that row is the one being edited.
  assert.deepEqual(validateProviderCredentialForm(duplicate, "edit", rows, OPENAI_SCHEMA), {});
});

test("a scheme-less host is rejected but a region is accepted", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "my-openai",
    type: "openai",
    api_keys: [{ value: "sk-live" }],
    base_url: "api.openai.com/v1",
  };
  assert.equal(
    validateProviderCredentialForm(form, "create", [], OPENAI_SCHEMA).base_url,
    "Include the scheme, e.g. https://api.openai.com/v1",
  );

  form.base_url = "us-east-1";
  assert.equal(validateProviderCredentialForm(form, "create", [], OPENAI_SCHEMA).base_url, undefined);
});

test("service account JSON must parse, and an untouched mask is left alone", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "vertex",
    type: "vertex",
    service_account_json: "not json",
  };
  assert.match(
    validateProviderCredentialForm(form, "create", [], VERTEX_SCHEMA).service_account_json,
    /not valid JSON/,
  );

  form.service_account_json = "***********";
  assert.equal(
    validateProviderCredentialForm(form, "create", [], VERTEX_SCHEMA).service_account_json,
    undefined,
  );
});

// The schema's options are what the form offers, not a whitelist: providers
// accept other spellings of the same value, so a stored one must not be
// flagged as invalid on the next edit. Only the gateway judges these.
test("an enumerated field accepts a value outside its options", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "vertex",
    type: "vertex",
    auth_type: "service_account",
  };
  assert.deepEqual(validateProviderCredentialForm(form, "create", [], VERTEX_SCHEMA), {});
});

test("filterProviderCredentials matches name, type, and base URL", () => {
  const rows = [
    { name: "my-openai", type: "openai", base_url: "https://api.openai.com/v1" },
    { name: "local-ollama", type: "ollama", base_url: "http://localhost:11434" },
  ];

  assert.deepEqual(
    filterProviderCredentials(rows, "ollama").map((row) => row.name),
    ["local-ollama"],
  );
  assert.deepEqual(
    filterProviderCredentials(rows, "openai.com").map((row) => row.name),
    ["my-openai"],
  );
  assert.equal(filterProviderCredentials(rows, "").length, 2);
});

test("providerCredentialAuthLabel infers auth mode from populated fields", () => {
  assert.equal(providerCredentialAuthLabel({ api_keys: ["***********"] }), "1 key");
  assert.equal(
    providerCredentialAuthLabel({ api_keys: ["***********", "***********"] }),
    "2 keys",
  );
  assert.equal(
    providerCredentialAuthLabel({ service_account_json: "***********" }),
    "service account",
  );
  assert.equal(
    providerCredentialAuthLabel({ service_account_file: "/etc/gcp.json" }),
    "service account",
  );
  assert.equal(providerCredentialAuthLabel({ vertex_project: "my-project" }), "ADC");
  assert.equal(providerCredentialAuthLabel({}), "keyless");
});

test("providerCredentialModelsLabel reports counts or auto-discovery", () => {
  assert.equal(providerCredentialModelsLabel({ models: [] }), "auto-discovered");
  assert.equal(providerCredentialModelsLabel({}), "auto-discovered");
  assert.equal(providerCredentialModelsLabel({ models: ["gpt-4o"] }), "1 model");
  assert.equal(
    providerCredentialModelsLabel({ models: ["gpt-4o", "gpt-4o-mini"] }),
    "2 models",
  );
});

test("providerCredentialRowToForm prefills the form from a view row", () => {
  const form = providerCredentialRowToForm({
    name: "my-openai",
    type: "openai",
    api_keys: ["***********"],
    base_url: "https://api.openai.com/v1",
    models: ["gpt-4o", "gpt-4o-mini"],
    enabled: false,
    managed: false,
  });

  assert.equal(form.name, "my-openai");
  assert.equal(form.type, "openai");
  assert.deepEqual(form.api_keys, [{ value: "***********", proxy: "" }]);
  assert.deepEqual(form.models, [{ value: "gpt-4o" }, { value: "gpt-4o-mini" }]);
  assert.equal(form.enabled, false);
});

test("providerCredentialKeysToRows and back round-trip without trimming", () => {
  const rows = providerCredentialKeysToRows(["***********", " sk-raw "]);
  assert.deepEqual(rows, [
    { value: "***********", proxy: "" },
    { value: " sk-raw ", proxy: "" },
  ]);
  assert.deepEqual(providerCredentialKeyRowsToArray(rows), [
    "***********",
    " sk-raw ",
  ]);
  assert.deepEqual(providerCredentialKeysToRows(undefined), []);
  assert.deepEqual(providerCredentialKeyRowsToArray(undefined), []);
});

test("suggestProviderCredentialName prefers the bare type name when free", () => {
  assert.equal(
    suggestProviderCredentialName([{ name: "anthropic" }], "openai"),
    "openai",
  );
});

test('suggestProviderCredentialName falls back to "{type}-N" when the bare name is taken', () => {
  // openai and openai-1 are both taken (one declared/config, one dashboard-managed).
  assert.equal(
    suggestProviderCredentialName(
      [{ name: "openai" }, { name: "openai-1" }, { name: "other" }],
      "openai",
    ),
    "openai-2",
  );
});

test("suggestProviderCredentialName returns empty for an empty type", () => {
  assert.equal(suggestProviderCredentialName([{ name: "openai" }], ""), "");
  assert.equal(suggestProviderCredentialName([{ name: "openai" }], "   "), "");
});

test("providerCredentialTypeOptions always includes the current selection", () => {
  assert.deepEqual(providerCredentialTypeOptions(SCHEMAS, "ollama"), [
    "openai",
    "azure",
    "vertex",
    "ollama",
  ]);
  assert.deepEqual(providerCredentialTypeOptions(SCHEMAS, "openai"), [
    "openai",
    "azure",
    "vertex",
  ]);
  assert.deepEqual(providerCredentialTypeOptions(null, " "), []);
});

test("providerCredentialTypeOptions lists every server-supplied provider type", () => {
  const recentProviderSchemas = ["chutes", "cohere", "llmd", "sglang"].map((type) => ({
    type,
    fields: [],
  }));

  assert.deepEqual(providerCredentialTypeOptions(recentProviderSchemas, ""), [
    "chutes",
    "cohere",
    "llmd",
    "sglang",
  ]);
});

test("providerRowsHaveActions is false when every provider is managed", () => {
  assert.equal(providerRowsHaveActions([]), false);
  assert.equal(providerRowsHaveActions([{ name: "openai", managed: true }]), false);
  assert.equal(
    providerRowsHaveActions([{ name: "openai", managed: true }, { name: "mine", managed: false }]),
    true,
  );
  assert.equal(providerRowsHaveActions(undefined), false);
});

test("proxy_url round-trips through the form and is trimmed in the payload", () => {
  const schema = {
    ...OPENAI_SCHEMA,
    fields: [...OPENAI_SCHEMA.fields, { name: "proxy_url", required: false, advanced: true }],
  };
  const form = providerCredentialRowToForm({
    name: "my-openai",
    type: "openai",
    api_keys: ["***********"],
    proxy_url: "socks5://user:xxxxx@proxy:1080",
  });
  assert.equal(form.proxy_url, "socks5://user:xxxxx@proxy:1080");
  assert.equal(providerCredentialFieldMeta("proxy_url").control, "proxy");

  form.proxy_url = "  http://proxy.internal:3128  ";
  const body = buildProviderCredentialPayload(form, schema);
  assert.equal(body.proxy_url, "http://proxy.internal:3128");

  const blank = { ...defaultProviderCredentialForm(), name: "x", type: "openai" };
  assert.equal("proxy_url" in buildProviderCredentialPayload(blank, OPENAI_SCHEMA), false);
});

test("a service-account JSON secret reference is not parsed as JSON", () => {
  const form = {
    ...defaultProviderCredentialForm(),
    name: "vertex",
    type: "vertex",
    service_account_json: "${file:/run/secrets/vertex.json}",
  };
  assert.deepEqual(validateProviderCredentialForm(form, "create", [], VERTEX_SCHEMA), {});

  const invalid = { ...form, service_account_json: "{not json" };
  assert.equal(
    validateProviderCredentialForm(invalid, "create", [], VERTEX_SCHEMA).service_account_json,
    "Paste the service account JSON file's contents — this is not valid JSON.",
  );
});

test("models_mode renders as a select and round-trips through the payload", () => {
  const schema = {
    ...OPENAI_SCHEMA,
    fields: [
      ...OPENAI_SCHEMA.fields,
      { name: "models_mode", required: false, advanced: true, options: ["fallback", "allowlist", "merge"] },
    ],
  };
  const { advanced } = providerCredentialFormFields(schema);
  const field = advanced.find((entry) => entry.name === "models_mode");
  assert.ok(field);
  assert.equal(field.control, "select");
  assert.deepEqual(field.options, ["fallback", "allowlist", "merge"]);

  const form = providerCredentialRowToForm({
    name: "openrouter",
    type: "openai",
    api_keys: ["***********"],
    models: ["qwen/qwen3-vl-8b-instruct"],
    models_mode: "allowlist",
  });
  assert.equal(form.models_mode, "allowlist");
  assert.equal(buildProviderCredentialPayload(form, schema).models_mode, "allowlist");

  // Default (empty) means the gateway-wide mode applies.
  assert.equal(defaultProviderCredentialForm().models_mode, "");
  assert.equal(
    buildProviderCredentialPayload({ ...form, models_mode: "" }, schema).models_mode,
    "",
  );
});

test("the schema-less fallback form still offers the models_mode values", () => {
  const { advanced } = providerCredentialFormFields(null);
  const field = advanced.find((entry) => entry.name === "models_mode");
  assert.ok(field);
  assert.equal(field.control, "select");
  assert.deepEqual(field.options, ["fallback", "allowlist", "merge"]);
});

test("models_mode links to the docs table comparing the modes", () => {
  const meta = providerCredentialFieldMeta("models_mode");
  assert.equal(
    meta.docsUrl,
    "https://gomodel.enterpilot.io/docs/advanced/config-yaml?utm_source=gomodel_dashboard#models-modes",
  );
  assert.ok(meta.docsLabel);
  assert.equal(providerCredentialFieldMeta("proxy_url").docsUrl, undefined);
});

test("AWS types word Base URL as a region and say which API each Bedrock type calls", () => {
  for (const type of ["bedrock", "bedrock-mantle"]) {
    const { primary } = providerCredentialFormFields({
      type,
      fields: [
        { name: "api_keys", required: false, advanced: false },
        { name: "base_url", required: false, advanced: false },
      ],
    });
    const baseURL = primary.find((field) => field.name === "base_url");
    assert.equal(baseURL.label, "Region or endpoint", type);
    assert.equal(baseURL.placeholder, "", type);
    assert.match(baseURL.hint, /AWS credentials/, type);
    assert.match(primary.find((field) => field.name === "api_keys").hint, /Optional Amazon Bedrock API key/, type);
  }

  const { primary, advanced } = providerCredentialFormFields(OPENAI_SCHEMA);
  assert.equal([...primary, ...advanced].find((field) => field.name === "base_url").label, "Base URL");

  assert.equal(providerCredentialTypeLabel("bedrock"), "bedrock (Converse API)");
  assert.equal(providerCredentialTypeLabel("bedrock-mantle"), "bedrock-mantle (OpenAI-compatible API)");
  assert.equal(providerCredentialTypeLabel("openai"), "openai");
});
