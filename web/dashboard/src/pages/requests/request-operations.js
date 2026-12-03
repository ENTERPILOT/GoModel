// Request-type filter for the request log. Each type groups one or more gateway
// operations (core.Operation); the server drops stored rows of hidden
// operations, and requestTypeForPath mirrors internal/core/endpoint_operations.go
// so live rows are dropped the same way before they are persisted. Rows
// outside every type (e.g. authentication events) always stay visible.
// Pure logic with relative imports so node --test can load it directly.

import * as m from "../../lib/paraglide/messages.js";

export const REQUEST_TYPES = [
  { key: "chat", label: () => m.requests_type_chat(), operations: ["chat_completions"] },
  { key: "responses", label: () => m.requests_type_responses(), operations: ["responses", "conversations"] },
  { key: "embeddings", label: () => m.requests_type_embeddings(), operations: ["embeddings"] },
  {
    key: "audio",
    label: () => m.requests_type_audio(),
    operations: ["audio_speech", "audio_transcriptions", "audio_translations"],
  },
  { key: "images", label: () => m.requests_type_images(), operations: ["image_generations", "image_edits"] },
  { key: "systemone", label: () => m.requests_type_systemone(), operations: ["systemone", "decisions"] },
  { key: "batches", label: () => m.requests_type_batches(), operations: ["batches", "files"] },
  { key: "realtime", label: () => m.requests_type_realtime(), operations: ["realtime"] },
  { key: "passthrough", label: () => m.requests_type_passthrough(), operations: ["provider_passthrough"] },
  { key: "mcp", label: () => m.requests_type_mcp(), operations: ["mcp"] },
];

const TYPE_KEYS = new Set(REQUEST_TYPES.map((type) => type.key));

const EXACT_PATHS = {
  "/v1/chat/completions": "chat",
  "/v1/messages": "chat",
  "/v1/messages/count_tokens": "chat",
  // The Gemini routes are recorded under their path template: the request
  // path carries the model.
  "/v1beta/models/{model}:generateContent": "chat",
  "/v1beta/models/{model}:streamGenerateContent": "chat",
  "/v1beta/models/{model}:countTokens": "chat",
  "/v1/embeddings": "embeddings",
  "/v1/audio/speech": "audio",
  "/v1/audio/transcriptions": "audio",
  "/v1/audio/translations": "audio",
  "/v1/images/generations": "images",
  "/v1/images/edits": "images",
  "/v1/systemone": "systemone",
  "/v1/systemone/permute": "systemone",
  "/v1/systemone/separate": "systemone",
  "/v1/decisions": "systemone",
  "/v1/realtime": "realtime",
  "/v1/realtime/calls": "realtime",
  "/v1/realtime/client_secrets": "realtime",
  "/v1/realtime/translations": "realtime",
  "/v1/realtime/translations/calls": "realtime",
  "/v1/realtime/translations/client_secrets": "realtime",
};

const PATH_PREFIXES = [
  ["/v1/responses", "responses"],
  ["/v1/conversations", "responses"],
  ["/v1/messages/batches", "batches"],
  ["/v1/batches", "batches"],
  ["/v1/files", "batches"],
  ["/mcp", "mcp"],
  ["/p", "passthrough"],
];

// requestTypeForPath returns the type key of a request path, or "".
export function requestTypeForPath(path) {
  let clean = String(path || "").trim().split("?")[0];
  if (clean.length > 1 && clean.endsWith("/")) clean = clean.slice(0, -1);
  if (EXACT_PATHS[clean]) return EXACT_PATHS[clean];
  for (const [prefix, type] of PATH_PREFIXES) {
    if (clean === prefix || clean.startsWith(prefix + "/")) return type;
  }
  return "";
}

// normalizeHiddenTypes keeps known, unique keys.
export function normalizeHiddenTypes(hidden) {
  const keys = Array.isArray(hidden) ? hidden.filter((key) => TYPE_KEYS.has(key)) : [];
  return [...new Set(keys)];
}

// requestLogExcludeOperationsQuery renders the `exclude_operation` query value for
// the hidden types, or "" when nothing is hidden.
export function requestLogExcludeOperationsQuery(hidden) {
  const hiddenSet = new Set(normalizeHiddenTypes(hidden));
  return REQUEST_TYPES.filter((type) => hiddenSet.has(type.key))
    .flatMap((type) => type.operations)
    .join(",");
}

// requestEntryTypeVisible reports whether a (live) entry passes the filter.
export function requestEntryTypeVisible(entry, hidden) {
  const type = requestTypeForPath(entry && entry.path);
  return type === "" || !normalizeHiddenTypes(hidden).includes(type);
}
