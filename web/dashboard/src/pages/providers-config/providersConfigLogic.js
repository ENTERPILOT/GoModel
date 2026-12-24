// Pure logic for the Providers (provider credentials) page, kept free of DOM
// and Svelte-runtime dependencies so it can be unit-tested directly.
//
// The editor form is driven by the per-type credential schemas served by
// GET /admin/provider-credentials/types: the gateway knows which fields each
// provider type actually reads, so the form offers exactly those and nothing
// else. Field names are shared across the schema, the PUT payload, and the
// `param` of a validation error, which is what lets a server-side rejection
// land on the input that caused it.

import { hasSecretReference } from "../../lib/utils/secretReference.js";
import * as m from "../../lib/paraglide/messages.js";
import { filterFields } from "../../lib/utils/textMatch.js";
import { PROVIDER_DOCS_UTM } from "../../lib/utils/providerDocs.js";
import { modelRowsToList, modelsToRows } from "./providerModels.js";

// Field names, mirroring internal/providers/credential_schema.go.
export const FIELD_API_KEYS = "api_keys";
export const FIELD_PROXY_URL = "proxy_url";
export const FIELD_SESSION_STICKY_KEYS = "session_sticky_keys";
export const FIELD_BILLABLE = "billable";
export const FIELD_BASE_URL = "base_url";
export const FIELD_SERVICE_ACCOUNT_JSON = "service_account_json";
export const FIELD_MODELS = "models";
export const FIELD_MODELS_MODE = "models_mode";
export const FIELD_MODEL_FILTER = "model_filter";

// The models_mode values, mirroring internal/providers/credential_schema.go.
// The schema serves them; the schema-less fallback form needs them too, or its
// select would offer only the default.
const MODELS_MODE_OPTIONS = ["fallback", "allowlist", "merge"];

// The docs table comparing the models modes, linked from the field's "?".
export const MODELS_MODE_DOCS_URL =
  "https://gomodel.enterpilot.io/docs/advanced/config-yaml?" + PROVIDER_DOCS_UTM + "#models-modes";

// Resolve translated metadata on access so locale changes cannot leave stale
// labels, hints, or placeholders. The metadata describes each credential field:
// what to call it, which control to render, and what to say about it. The
// gateway decides *whether* a field applies to a type; this decides how it
// looks. A field the gateway grows before this map knows about it still
// renders, as a labelled text input (see providerCredentialFieldMeta).
const PROVIDER_CREDENTIAL_FIELD_NAMES = [
  FIELD_API_KEYS,
  FIELD_SESSION_STICKY_KEYS,
  FIELD_BASE_URL,
  "api_version",
  "backend",
  "auth_type",
  "api_mode",
  "vertex_project",
  "vertex_location",
  "service_account_file",
  FIELD_SERVICE_ACCOUNT_JSON,
  "service_account_json_base64",
  "gcp_scope",
  FIELD_PROXY_URL,
  FIELD_MODELS,
  FIELD_MODELS_MODE,
  FIELD_MODEL_FILTER,
  FIELD_BILLABLE,
];

// Capability toggles that only exist when the gateway's credential schema
// advertises them. The schema-less fallback form neither shows nor sends them:
// an older gateway would drop the value, and a save that looks successful
// must not lose a setting. The gateway keeps a stored model_filter when the
// field is omitted, so a schema-less save preserves a filter it cannot render.
const SCHEMA_ONLY_TOGGLES = new Set([
  FIELD_SESSION_STICKY_KEYS,
  FIELD_MODEL_FILTER,
  FIELD_BILLABLE,
]);

function providerCredentialFields() {
  return {
    [FIELD_API_KEYS]: {
      label: m.providers_api_keys(),
      control: "keys",
      hint: m.providers_api_keys_hint(),
    },
    [FIELD_SESSION_STICKY_KEYS]: {
      label: m.providers_session_sticky_keys(),
      control: "checkbox",
      hint: m.providers_session_sticky_hint(),
    },
    [FIELD_BASE_URL]: {
      label: m.providers_base_url(),
      control: "text",
    },
    api_version: {
      label: m.providers_api_version(),
      control: "text",
      placeholder: "e.g. 2024-10-01-preview",
      hint: m.providers_api_version_hint(),
    },
    backend: {
      label: m.providers_backend(),
      control: "select",
      hint: m.providers_backend_hint(),
    },
    auth_type: {
      label: m.providers_auth_type(),
      control: "select",
      hint: m.providers_auth_type_hint(),
    },
    api_mode: {
      label: m.providers_api_mode(),
      control: "select",
      hint: m.providers_api_mode_hint(),
    },
    vertex_project: {
      label: m.providers_vertex_project(),
      control: "text",
      placeholder: "my-gcp-project",
    },
    vertex_location: {
      label: m.providers_vertex_location(),
      control: "text",
      placeholder: "us-central1",
    },
    service_account_file: {
      label: m.providers_service_account_file(),
      control: "text",
      placeholder: "/path/to/service-account.json",
      hint: m.providers_service_account_file_hint(),
    },
    [FIELD_SERVICE_ACCOUNT_JSON]: {
      label: m.providers_service_account_json(),
      control: "textarea",
      placeholder: m.providers_paste_service_account(),
      hint: m.providers_service_account_json_hint(),
    },
    service_account_json_base64: {
      label: m.providers_service_account_json_base64(),
      control: "text",
      hint: m.providers_service_account_json_base64_hint(),
    },
    gcp_scope: {
      label: m.providers_gcp_scope(),
      control: "text",
      placeholder: "https://www.googleapis.com/auth/cloud-platform",
    },
    [FIELD_PROXY_URL]: {
      label: m.providers_proxy_url(),
      control: "proxy",
      placeholder: "socks5://user:pass@proxy.internal:1080",
      hint: m.providers_proxy_url_hint(),
    },
    [FIELD_MODELS]: {
      label: m.providers_models_field(),
      control: "models",
      hint: m.providers_models_hint(),
    },
    [FIELD_MODELS_MODE]: {
      label: m.providers_models_mode(),
      control: "select",
      hint: m.providers_models_mode_hint(),
      docsUrl: MODELS_MODE_DOCS_URL,
      docsLabel: m.providers_models_mode_docs(),
    },
    [FIELD_MODEL_FILTER]: {
      label: m.providers_model_filter(),
      control: "model-filter",
      hint: m.providers_model_filter_hint(),
    },
    [FIELD_BILLABLE]: {
      label: m.providers_billable(),
      control: "checkbox",
      hint: m.providers_billable_hint(),
    },
  };
}

// providerCredentialFieldMeta describes one field, falling back to a
// humanized label so an unknown field is still usable rather than invisible.
export function providerCredentialFieldMeta(name) {
  const known = providerCredentialFields()[name];
  if (known) {
    return known;
  }
  return {
    label: String(name || "")
      .split("_")
      .filter(Boolean)
      .map((word) => word.charAt(0).toUpperCase() + word.slice(1))
      .join(" "),
    control: "text",
  };
}

// defaultProviderCredentialForm returns a blank editor form. It carries every
// field the wire format has; which of them the operator sees comes from the
// selected type's schema.
export function defaultProviderCredentialForm() {
  return {
    name: "",
    type: "",
    api_keys: [],
    session_sticky_keys: true,
    base_url: "",
    api_version: "",
    backend: "",
    auth_type: "",
    api_mode: "",
    vertex_project: "",
    vertex_location: "",
    service_account_file: "",
    service_account_json: "",
    service_account_json_base64: "",
    gcp_scope: "",
    proxy_url: "",
    // Which form proxy_url is edited and sent in: one proxy for the provider,
    // or one per API key, held on the key rows.
    proxy_per_key: false,
    models: [],
    models_mode: "",
    model_filter: { include: "", exclude: "", max_price_per_mtok: "" },
    // The arrays the row arrived with. They preserve patterns that contain
    // embedded newlines when the operator saves an unrelated field.
    model_filter_original: {
      include: [],
      exclude: [],
      max_price_per_mtok: "",
    },
    billable: true,
    enabled: true,
  };
}

// filterProviderCredentials matches rows by name, type, or base URL.
export function filterProviderCredentials(rows, filter) {
  return filterFields(rows, filter, (row) => [row.name, row.type, row.base_url]);
}

// providerCredentialTypeOptions lists the selectable type names, always
// including the current selection even if it isn't (yet, or anymore) in the
// fetched schema list — e.g. while the schemas are still loading.
export function providerCredentialTypeOptions(schemas, currentType) {
  const list = (Array.isArray(schemas) ? schemas : [])
    .map((schema) => String((schema && schema.type) || "").trim())
    .filter(Boolean);
  const current = String(currentType || "").trim();
  if (current && !list.includes(current)) {
    list.push(current);
  }
  return list;
}

// AWS provider types read Base URL as a region first, and fall back to the
// gateway host's AWS credentials when no API key is set; their generic
// "Base URL" wording would hide both.
const AWS_PROVIDER_TYPES = new Set(["bedrock", "bedrock-mantle"]);

// Type labels for types whose name alone does not say which API they call.
// The type name stays in the label: it is what config.yaml takes.
function providerTypeLabels() {
  return {
    bedrock: m.providers_type_bedrock(),
    "bedrock-mantle": m.providers_type_bedrock_mantle(),
  };
}

// providerCredentialTypeLabel is the Type dropdown caption for one type.
export function providerCredentialTypeLabel(type) {
  return providerTypeLabels()[type] || type;
}

// awsFieldOverrides re-words the fields whose meaning differs on AWS types.
function awsFieldOverrides(name) {
  if (name === FIELD_BASE_URL) {
    // No placeholder: the empty-value default comes from the host's AWS
    // region settings, so any fixed value here could be the wrong one.
    return { label: m.providers_aws_region(), placeholder: "", hint: m.providers_aws_region_hint() };
  }
  if (name === FIELD_API_KEYS) {
    return { hint: m.providers_bedrock_api_key_hint() };
  }
  return {};
}

// providerCredentialSchema returns the credential schema of one type, or null
// when the schemas haven't loaded (or the type is unknown to this gateway).
export function providerCredentialSchema(schemas, type) {
  const wanted = String(type || "").trim();
  if (!wanted) {
    return null;
  }
  const match = (Array.isArray(schemas) ? schemas : []).find(
    (schema) => String((schema && schema.type) || "").trim() === wanted,
  );
  return match || null;
}

// providerCredentialFormFields resolves a schema into ready-to-render field
// descriptors, split into the fields worth showing up front and the ones
// folded behind "Advanced settings". A missing schema falls back to every
// known field, so a gateway that cannot serve schemas still gets a usable
// (if unfiltered) form.
export function providerCredentialFormFields(schema, defaultBaseURL) {
  const entries =
    schema && Array.isArray(schema.fields) && schema.fields.length > 0
      ? schema.fields
      : PROVIDER_CREDENTIAL_FIELD_NAMES.filter((name) => !SCHEMA_ONLY_TOGGLES.has(name)).map(
          (name) => ({
            name,
            advanced: name !== FIELD_API_KEYS,
            ...(name === FIELD_MODELS_MODE ? { options: MODELS_MODE_OPTIONS } : {}),
          }),
        );
  const fallbackBaseURL = defaultBaseURL || (schema && schema.default_base_url) || "";
  const aws = AWS_PROVIDER_TYPES.has(String((schema && schema.type) || "").trim());

  const primary = [];
  const advanced = [];
  for (const entry of entries) {
    const name = String((entry && entry.name) || "").trim();
    if (!name) {
      continue;
    }
    // Presentation first, then the schema's facts on top: what a field is
    // called and how it looks is this module's call, but whether it is
    // required and what it accepts is only ever the gateway's.
    const field = {
      ...providerCredentialFieldMeta(name),
      name,
      required: Boolean(entry && entry.required),
      options: Array.isArray(entry && entry.options) ? entry.options : [],
    };
    if (name === FIELD_BASE_URL && fallbackBaseURL) {
      field.placeholder = fallbackBaseURL;
      field.hint = m.providers_default_value({ value: fallbackBaseURL });
    }
    if (aws) {
      Object.assign(field, awsFieldOverrides(name));
    }
    if (field.options.length > 0) {
      field.control = "select";
    }
    (entry && entry.advanced ? advanced : primary).push(field);
  }
  return { primary, advanced };
}

// Form values that identify the provider rather than configure its type, so a
// change of type leaves them alone.
const IDENTITY_FIELDS = new Set(["name", "type", "enabled"]);

// resetProviderCredentialFields puts every value the given fields do not
// render back to its default. Changing type changes which fields exist, and
// buildProviderCredentialPayload deliberately echoes back values the form does
// not render — right when editing a stored row, wrong for something typed
// under the type just abandoned, which would reach the gateway with nothing on
// screen to explain it.
export function resetProviderCredentialFields(form, fields) {
  const rendered = new Set(
    [...(fields.primary || []), ...(fields.advanced || [])].map((field) => field.name),
  );
  const blank = defaultProviderCredentialForm();
  const next = { ...form };
  for (const name of Object.keys(blank)) {
    // The proxy mode is part of the proxy field.
    const field = name === "proxy_per_key" ? FIELD_PROXY_URL : name;
    if (!IDENTITY_FIELDS.has(name) && !rendered.has(field)) {
      next[name] = blank[name];
    }
  }
  return next;
}

// providerCredentialAuthLabel infers the auth mode of a row from which
// credential fields are populated.
export function providerCredentialAuthLabel(row) {
  const keyCount = Array.isArray(row && row.api_keys) ? row.api_keys.length : 0;
  if (keyCount > 0) {
    return m.providers_keys_count({ count: keyCount });
  }
  if (
    String((row && row.service_account_json) || "").trim() ||
    String((row && row.service_account_json_base64) || "").trim() ||
    String((row && row.service_account_file) || "").trim()
  ) {
    return m.providers_service_account();
  }
  if (String((row && row.vertex_project) || "").trim()) {
    return "ADC";
  }
  return m.providers_keyless();
}

// providerCredentialModelsLabel reports the configured model count, or that
// models are auto-discovered from the provider's /models endpoint.
export function providerCredentialModelsLabel(row) {
  const models = Array.isArray(row && row.models) ? row.models : [];
  if (models.length === 0) {
    return m.providers_auto_discovered();
  }
  return m.providers_models_count({ count: models.length });
}

// providerCredentialKeysToRows converts a stored api_keys array (usually masks
// like "sk-pr***********7Qa#N", N naming the stored key) into editable rows.
// Each row carries the proxy of its own key (a proxy_url list, by position),
// so the two stay together when a row is removed.
export function providerCredentialKeysToRows(apiKeys, proxyUrls) {
  const proxies = Array.isArray(proxyUrls) ? proxyUrls : [];
  return (Array.isArray(apiKeys) ? apiKeys : []).map((value, index) => ({
    value: String(value || ""),
    proxy: String(proxies[index] || ""),
  }));
}

// providerCredentialKeyRowsToProxies lists the proxy of each key row, aligned
// with providerCredentialKeyRowsToArray. Trailing rows without a proxy are
// left out, so key rows without any proxy give an empty list.
export function providerCredentialKeyRowsToProxies(rows) {
  const proxies = (Array.isArray(rows) ? rows : []).map((row) =>
    String((row && row.proxy) || "").trim(),
  );
  while (proxies.length > 0 && proxies[proxies.length - 1] === "") {
    proxies.pop();
  }
  return proxies;
}

// providerCredentialProxyPerKey reports whether the form edits one proxy per
// API key. Without key rows there is nothing to hold them, so the provider's
// one proxy is edited instead.
export function providerCredentialProxyPerKey(form) {
  return (
    Boolean(form && form.proxy_per_key) && Array.isArray(form.api_keys) && form.api_keys.length > 0
  );
}

// providerCredentialProxyValue is proxy_url on the wire: the provider's
// proxy, or a list with the proxy of each key row. Key rows without any proxy
// send "", which clears the proxy like an empty field does.
function providerCredentialProxyValue(form) {
  if (!providerCredentialProxyPerKey(form)) {
    return String((form && form.proxy_url) || "").trim();
  }
  const proxies = providerCredentialKeyRowsToProxies(form.api_keys);
  return proxies.length > 0 ? proxies : "";
}

// switchProviderCredentialProxyMode returns form switched between one proxy
// for the provider and one per API key. The side switched to starts from the
// other when it is still empty, so the proxy already entered carries over:
// every key row takes the provider's proxy, or the provider takes the first
// proxy a key row has.
export function switchProviderCredentialProxyMode(form, perKey) {
  const rows = (Array.isArray(form.api_keys) ? form.api_keys : []).map((row) => ({ ...row }));
  const proxies = rows.map((row) => String(row.proxy || "").trim());
  let proxyURL = String(form.proxy_url || "");
  if (perKey && proxies.every((proxy) => proxy === "")) {
    for (const row of rows) {
      row.proxy = proxyURL.trim();
    }
  } else if (!perKey && proxyURL.trim() === "") {
    proxyURL = proxies.find((proxy) => proxy !== "") || "";
  }
  return { ...form, api_keys: rows, proxy_url: proxyURL, proxy_per_key: Boolean(perKey) };
}

// providerCredentialKeyRowsToArray flattens editor rows back into the wire
// array. Values are NOT trimmed: an untouched mask must be sent
// verbatim so the server keeps stored key N, even after rows are removed.
export function providerCredentialKeyRowsToArray(rows) {
  return (Array.isArray(rows) ? rows : []).map((row) =>
    String((row && row.value) || ""),
  );
}

// suggestProviderCredentialName proposes a free provider name for the given
// type: the bare type name if no provider (declared or dashboard-managed)
// already uses it, otherwise "{type}-1", "{type}-2", ... picking the first
// unused suffix.
export function suggestProviderCredentialName(rows, type) {
  const base = String(type || "").trim();
  if (!base) {
    return "";
  }
  const taken = new Set(
    (Array.isArray(rows) ? rows : []).map((row) =>
      String((row && row.name) || "").trim(),
    ),
  );
  if (!taken.has(base)) {
    return base;
  }
  let n = 1;
  while (taken.has(base + "-" + n)) {
    n += 1;
  }
  return base + "-" + n;
}

// providerCredentialRowToForm prefills the editor form from a fetched row.
export function providerCredentialRowToForm(row) {
  // proxy_url is one proxy, or a list with one per API key.
  const proxy = row && row.proxy_url;
  const perKey = Array.isArray(proxy);
  const modelFilterInclude = Array.isArray(row && row.model_filter && row.model_filter.include)
    ? row.model_filter.include.slice()
    : [];
  const modelFilterExclude = Array.isArray(row && row.model_filter && row.model_filter.exclude)
    ? row.model_filter.exclude.slice()
    : [];
  return {
    name: String((row && row.name) || "").trim(),
    type: String((row && row.type) || "").trim(),
    api_keys: providerCredentialKeysToRows(row && row.api_keys, perKey ? proxy : []),
    session_sticky_keys: !row || row.session_sticky_keys !== false,
    base_url: String((row && row.base_url) || ""),
    api_version: String((row && row.api_version) || ""),
    backend: String((row && row.backend) || ""),
    auth_type: String((row && row.auth_type) || ""),
    api_mode: String((row && row.api_mode) || ""),
    vertex_project: String((row && row.vertex_project) || ""),
    vertex_location: String((row && row.vertex_location) || ""),
    service_account_file: String((row && row.service_account_file) || ""),
    service_account_json: String((row && row.service_account_json) || ""),
    service_account_json_base64: String(
      (row && row.service_account_json_base64) || "",
    ),
    gcp_scope: String((row && row.gcp_scope) || ""),
    proxy_url: perKey ? "" : String(proxy || ""),
    proxy_per_key: perKey,
    models: modelsToRows(row && row.models),
    models_mode: String((row && row.models_mode) || ""),
    model_filter: {
      include: modelFilterInclude.join("\n"),
      exclude: modelFilterExclude.join("\n"),
      max_price_per_mtok:
        row && row.model_filter && row.model_filter.max_price_per_mtok != null
          ? String(row.model_filter.max_price_per_mtok)
          : "",
    },
    model_filter_original: {
      include: modelFilterInclude,
      exclude: modelFilterExclude,
      max_price_per_mtok:
        row && row.model_filter && row.model_filter.max_price_per_mtok != null
          ? String(row.model_filter.max_price_per_mtok)
          : "",
    },
    billable: !row || row.billable !== false,
    enabled: !row || row.enabled !== false,
  };
}

// isRedactedCredentialValue recognizes the server's secret placeholder, which
// must round-trip untouched rather than be validated as a real value.
function isRedactedCredentialValue(value) {
  const trimmed = String(value || "").trim();
  return trimmed.length >= 3 && /^\*+$/.test(trimmed);
}

// validateProviderCredentialForm returns a {field: message} map, empty when
// the form can be submitted. Only rules the form can decide on its own live
// here — anything needing provider knowledge (which field combinations
// actually authenticate) is left to the gateway, which reports it back
// against the same field names.
export function validateProviderCredentialForm(form, mode, existingRows, schema) {
  const errors = {};
  const name = String((form && form.name) || "").trim();
  const type = String((form && form.type) || "").trim();

  if (!type) {
    errors.type = m.providers_type_required();
  }
  if (!name) {
    errors.name = m.providers_name_required();
  } else if (name.includes("/")) {
    errors.name = m.providers_name_slash();
  } else if (
    mode === "create" &&
    (Array.isArray(existingRows) ? existingRows : []).some(
      (row) => String((row && row.name) || "").trim() === name,
    )
  ) {
    errors.name = m.providers_already_exists({ name });
  }

  const { primary, advanced } = providerCredentialFormFields(schema);
  for (const field of [...primary, ...advanced]) {
    const message = validateProviderCredentialField(form, field);
    if (message) {
      errors[field.name] = message;
    }
  }
  return errors;
}

// validateProviderCredentialField checks one field of the form against its
// schema entry.
function validateProviderCredentialField(form, field) {
  if (field.name === FIELD_MODEL_FILTER) {
    const cap = String((form && form.model_filter && form.model_filter.max_price_per_mtok) ?? "").trim();
    if (cap && (!Number.isFinite(Number(cap)) || Number(cap) < 0)) {
      return m.providers_model_filter_price_invalid();
    }
    return "";
  }
  if (field.name === FIELD_API_KEYS) {
    const keys = providerCredentialKeyRowsToArray(form && form.api_keys);
    // "no key at all" first: a required field left as one blank row is a
    // missing key, not a stray row to tidy up.
    if (field.required && !keys.some((value) => value.trim())) {
      return m.providers_key_required();
    }
    if (keys.some((value) => !value.trim())) {
      return m.providers_key_blank();
    }
    return "";
  }
  if (field.name === FIELD_MODELS) {
    if (field.required && modelRowsToList(form && form.models).length === 0) {
      return m.providers_field_required({ field: field.label });
    }
    return "";
  }
  // One proxy or one per key row; the gateway validates each proxy URL.
  if (field.name === FIELD_PROXY_URL) {
    return "";
  }

  const value = String((form && form[field.name]) || "").trim();
  if (field.required && !value) {
    return m.providers_field_required({ field: field.label });
  }
  if (!value) {
    return "";
  }
  if (field.name === FIELD_BASE_URL && !value.includes("://") && /[./]/.test(value)) {
    return m.providers_url_scheme({ value });
  }
  if (
    field.name === FIELD_SERVICE_ACCOUNT_JSON &&
    !isRedactedCredentialValue(value) &&
    !hasSecretReference(value)
  ) {
    try {
      JSON.parse(value);
    } catch {
      return m.providers_json_invalid();
    }
  }
  // Enumerated fields are not checked against their options: the schema lists
  // the canonical values a form should offer, while providers accept further
  // spellings of each, and a stored one of those must survive an edit.
  return "";
}

// buildProviderCredentialPayload normalizes the editor form into the PUT
// /admin/provider-credentials body. Most fields are trimmed; api_keys and
// service_account_json are sent verbatim (mask preservation / raw JSON).
//
// PUT replaces the whole row, so every field the form renders is sent, empty
// or not — that is how clearing a value works. A field the type's schema does
// not render is sent back only when the row already had a value there: the
// operator cannot see it to confirm dropping it, and a field missing from a
// schema by mistake is precisely the one whose loss would be silent.
export function buildProviderCredentialPayload(form, schema) {
  const payload = {
    name: String((form && form.name) || "").trim(),
    type: String((form && form.type) || "").trim(),
    enabled: Boolean(form && form.enabled),
  };
  const { primary, advanced } = providerCredentialFormFields(schema);
  const hasAdvertisedFields = Boolean(
    schema && Array.isArray(schema.fields) && schema.fields.length > 0,
  );
  const rendered = new Set();
  for (const field of [...primary, ...advanced]) {
    // A missing schema is the compatibility fallback for gateways that predate
    // this capability. Do not send a toggle unless the gateway explicitly
    // advertised it.
    if (!hasAdvertisedFields && SCHEMA_ONLY_TOGGLES.has(field.name)) {
      continue;
    }
    rendered.add(field.name);
    const value = providerCredentialPayloadValue(form, field.name);
    if (field.name === FIELD_MODEL_FILTER && value === "") {
      continue;
    }
    payload[field.name] = value;
  }
  for (const name of PROVIDER_CREDENTIAL_FIELD_NAMES) {
    if (rendered.has(name)) {
      continue;
    }
    // This is a provider capability toggle rather than free-form stored data.
    // Do not send it to keyless schemas (or older gateways whose schema does
    // not advertise it), where its default true value would be spurious.
    if (SCHEMA_ONLY_TOGGLES.has(name)) {
      continue;
    }
    const value = providerCredentialPayloadValue(form, name);
    const hasValue = Array.isArray(value)
      ? value.length > 0
      : value && typeof value === "object"
        ? Boolean(
            value.include?.length ||
              value.exclude?.length ||
              value.max_price_per_mtok != null,
          )
        : String(value).trim() !== "";
    if (hasValue) {
      payload[name] = value;
    }
  }
  return payload;
}

// providerCredentialPayloadValue converts one form field to its wire value.
function providerCredentialPayloadValue(form, name) {
  switch (name) {
    case FIELD_API_KEYS:
      return providerCredentialKeyRowsToArray(form && form.api_keys);
    case FIELD_PROXY_URL:
      return providerCredentialProxyValue(form);
    case FIELD_MODELS:
      return modelRowsToList(form && form.models);
    case FIELD_MODEL_FILTER: {
      const filter = (form && form.model_filter) || {};
      const original = (form && form.model_filter_original) || {};
      const include = modelFilterPatterns(filter.include, original.include);
      const exclude = modelFilterPatterns(filter.exclude, original.exclude);
      const cap = String(filter.max_price_per_mtok ?? "").trim();
      const originalCap = String(original.max_price_per_mtok ?? "").trim();
      // An unchanged filter is omitted so a stale dashboard snapshot cannot
      // overwrite a filter changed by another operator.
      if (
        sameStringList(include, original.include) &&
        sameStringList(exclude, original.exclude) &&
        cap === originalCap
      ) {
        return "";
      }
      const modelFilter = { include, exclude };
      if (cap !== "") modelFilter.max_price_per_mtok = Number(cap);
      return modelFilter;
    }
    case FIELD_SESSION_STICKY_KEYS:
      return Boolean(form && form.session_sticky_keys);
    case FIELD_BILLABLE:
      return Boolean(form && form.billable);
    // Raw JSON must survive verbatim: trimming would still parse, but the
    // stored value should be exactly what the operator pasted.
    case FIELD_SERVICE_ACCOUNT_JSON:
      return (form && form.service_account_json) || "";
    default:
      return String((form && form[name]) || "").trim();
  }
}

// sameStringList compares two pattern lists without treating stored arrays and
// their form round-trip as different merely because one is a new array.
function sameStringList(left, right) {
  const a = Array.isArray(left) ? left : [];
  const b = Array.isArray(right) ? right : [];
  return a.length === b.length && a.every((value, index) => value === b[index]);
}

// modelFilterPatterns keeps the stored array when the textarea still shows the
// value it was initialized with. Otherwise a pattern containing an embedded
// newline would be split into several patterns on an unrelated save.
function modelFilterPatterns(value, original) {
  const text = String(value ?? "");
  if (Array.isArray(original) && text === original.join("\n")) {
    return original.slice();
  }
  return text
    .split("\n")
    .map((part) => part.trim())
    .filter(Boolean);
}

// providerRowsHaveActions reports whether any listed provider can be edited
// or deleted. Managed rows (config.yaml or env) never can, so a deployment
// with only managed providers has no use for an actions column.
export function providerRowsHaveActions(rows) {
  return (Array.isArray(rows) ? rows : []).some((row) => row && !row.managed);
}

// providerRowNonBillable reports whether a listed provider is configured with
// billable: false, so its usage is tracked but never billed or budgeted to
// the caller.
export function providerRowNonBillable(row) {
  return Boolean(row) && row.billable === false;
}
